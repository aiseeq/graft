package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// Every attempt logs its status path. The payload records launches separately,
// outside the tree so the write detector sees only intentional host writes.
func queueWorker(t *testing.T, p *pcFirst, mode string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "pc")
	writeTestFile(t, script, `dir=$(dirname "$0")
mode=$1
status=$2
[ "$3" = "--control-fd=3" ] || exit 91
shift 6
echo "$status" >> "$dir/paths"
attempt=$(wc -l < "$dir/paths")
finish() {
  printf '{"reason":"%s","stage":"queue","queue_wait_ms":1,"queue_at":"2026-01-01T00:00:00Z","queue_end":"2026-01-01T00:00:00.001Z","started":%s,"exit":%s}\n' "$1" "$2" "$3" > "$status"
  exit "$3"
}
case "$mode" in
  direct|late-first|stop) ;;
  *) if [ "$attempt" = 1 ]; then echo refused; finish queue_timeout false 125; fi ;;
esac
case "$mode" in
  late-first|late-retry)
    if [ "$attempt" -gt 1 ]; then
      for ticket in "$XDG_CACHE_HOME"/graft/load.lock.queue.*.lticket; do
        [ -f "$ticket" ] && echo "$ticket" >> "$dir/tickets"
      done
    fi ;;
  fifo)
    for ticket in "$XDG_CACHE_HOME"/graft/load.lock.queue.*.lticket; do
      [ -f "$ticket" ] && echo "$ticket" >> "$dir/tickets"
    done
    if [ "$attempt" = 2 ]; then finish cancelled false 125; fi ;;
  local|started|missing|invalid|parent|stuck)
    # In the parent case StopOnCancel races our read. Keep recording
    # the socket reply even if TERM arrives before the shell runs.
    if [ "$mode" = parent ]; then trap '' TERM; fi
    if [ "$mode" = stuck ]; then trap 'echo TERM >> "$dir/signals"; exit 143' TERM; fi
    touch "$dir/queued"
    IFS= read -r reply <&3 || exit 92
    echo "$reply" >> "$dir/replies"
    case "$mode" in
      stuck)
        while [ ! -e "$dir/rescue" ]; do sleep 0.02; done
        exit 92 ;;
      started) finish ok true 0 ;;
      missing) exit 125 ;;
      invalid) echo '{}' > "$status"; exit 125 ;;
    esac
    finish cancelled false 125 ;;
esac
printf 'READY\n' >&3
IFS= read -r reply <&3 || exit 93
echo "$reply" >> "$dir/replies"
[ "$reply" = GO ] || finish cancelled false 125
case "$mode" in
  late-first|late-retry)
    if [ "$attempt" -lt 3 ]; then finish queue_timeout false 125; fi ;;
  stop)
    trap 'echo TERM >> "$dir/signals"; finish ok true 143' TERM
    touch "$dir/running"
    i=0
    while [ "$i" -lt 100 ]; do sleep 0.02; i=$((i+1)); done
    finish ok true 0 ;;
esac
if [ "$mode" = direct ] && [ -e "$dir/git" ]; then
  printf '\036graft-host-git:status\n' >&2
  finish ok true 128
fi
"$@"
code=$?
[ "$mode" != lost ] || exit 125
finish ok true "$code"
`)
	setPCFirstRemoteRun(t, queueCommand(dir, mode))
	// A path outside the tree in the script's text would keep the payload here.
	writeTestFile(t, filepath.Join(p.root, "starts.path"), dir+"/starts\n")
	writeTestFile(t, filepath.Join(p.root, "count.sh"), "echo x >> \"$(cat starts.path)\"\n")
	return dir
}

func queueCommand(dir, mode string) []string {
	return []string{"sh", filepath.Join(dir, "pc"), mode, "{status}", "--control-fd={control}", "--tree", "{root}", "--"}
}

func queuePayload() []string {
	return []string{"sh", "-c", `sh count.sh; echo "$GRAFT_THREADS"`}
}

// A command the host admitted passes that on to a graft it starts; a host that
// does not say it admits leaves the nested graft to queue there.
func TestHostCommandCarriesTheAdmissionOfTheHost(t *testing.T) {
	for name, tc := range map[string]struct {
		control string
		want    string
	}{
		"admitted": {"--control-fd={control}", "1\n"},
		"unsaid":   {"", "unset\n"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			script := filepath.Join(t.TempDir(), "pc")
			writeTestFile(t, script, `status=$1
if [ "$2" = "--control-fd=3" ]; then
  printf 'READY\n' >&3
  IFS= read -r reply <&3 && [ "$reply" = GO ] || exit 93
  shift
fi
shift 4
"$@"
code=$?
printf '{"reason":"ok","stage":"run","queue_wait_ms":0,"started":true,"exit":%s}\n' "$code" > "$status"
exit "$code"
`)
			run := []string{"sh", script, "{status}"}
			if tc.control != "" {
				run = append(run, tc.control)
			}
			setPCFirstRemoteRun(t, append(run, "--tree", "{root}", "--"))
			t.Setenv(AdmittedEnv, "")
			var out, log bytes.Buffer
			r := p.runner(&config.Config{}, &out, &log)
			if err := r.Exec(t.Context(), p.root, []string{"sh", "-c", `echo "${GRAFT_ADMITTED:-unset}"`}, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, log.String())
			}
			if out.String() != tc.want {
				t.Errorf("GRAFT_ADMITTED on the host = %q, want %q\n%s", out.String(), tc.want, log.String())
			}
		})
	}
}

func TestRemoteQueueKeepsTicketUntilPCReady(t *testing.T) {
	p := newPCFirst(t)
	dir := queueWorker(t, p, "fifo")
	var out, log bytes.Buffer
	r := p.runner(&config.Config{}, &out, &log)
	r.remoteRetryDelay = 50 * time.Millisecond
	r.admitTask = nil // real load.lock queue, held throughout both retries
	path, err := LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	held, err := lock.Acquire(ctx, path, time.Second, "another task", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if err := r.Exec(ctx, p.root, queuePayload(), true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, log.String())
	}
	paths := strings.Fields(readTestFile(t, filepath.Join(dir, "paths")))
	if len(paths) != 3 || paths[0] == paths[1] || paths[1] == paths[2] || paths[0] == paths[2] {
		t.Fatalf("worker attempts: %v", paths)
	}
	for _, path := range paths {
		if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
			t.Fatalf("status directory left for %s: %v", path, err)
		}
	}
	tickets := strings.Fields(readTestFile(t, filepath.Join(dir, "tickets")))
	if len(tickets) != 2 || tickets[0] != tickets[1] {
		t.Fatalf("FIFO ticket changed: %v", tickets)
	}
	if left, err := filepath.Glob(path + ".queue.*.lticket"); err != nil || len(left) != 0 {
		t.Fatalf("left tickets %v, %v", left, err)
	}
	if out.String() != "4\n" || readTestFile(t, filepath.Join(dir, "starts")) != "x\n" || readTestFile(t, filepath.Join(dir, "replies")) != "GO\n" {
		t.Fatalf("stdout=%q log=%s", out.String(), log.String())
	}
	journal := readTestFile(t, filepath.Join(filepath.Dir(path), "admissions.jsonl"))
	if strings.Count(journal, `"verdict":"withdrawn"`) != 1 || strings.Contains(journal, `"verdict":"admitted"`) {
		t.Fatalf("local verdicts: %s", journal)
	}
	steps := stepRecords(t)
	if len(steps) != 3 || steps[0].Reason != "queue_timeout" || steps[1].Reason != "cancelled" || steps[2].Host != "hostA" || steps[2].Exit != 0 {
		t.Fatalf("steps: %+v", steps)
	}
	checkQueuePlacement(t, filepath.Dir(path), steps)
}

func checkQueuePlacement(t *testing.T, dir string, steps []stats.Record) {
	t.Helper()
	id := steps[0].StepID
	for i, n := range []int{1, 3, 4} {
		s := steps[i]
		if id == "" || s.StepID != id || s.Attempt != n || s.WorkerStatus == nil || s.WorkerStatus.Started != (n == 4) || len(s.HostWaits) == 0 {
			t.Fatalf("worker attempt %d: %+v", n, s)
		}
	}
	if c := steps[2].Control; c == nil || !c.Ready || c.Answer != "GO" || c.WriteFailed {
		t.Fatalf("winner control: %+v", c)
	}
	broken := strings.Split(strings.TrimSpace(readTestFile(t, filepath.Join(dir, "remote-broken.jsonl"))), "\n")
	if len(broken) != 2 {
		t.Fatalf("broken attempts: %q", broken)
	}
	for i, n := range []int{1, 3} {
		var key stats.Placement
		if err := json.Unmarshal([]byte(broken[i]), &key); err != nil || key.StepID != id || key.Attempt != n {
			t.Fatalf("failure key: %+v (%v)", key, err)
		}
	}
	var local struct {
		stats.Placement
		QueueAt time.Time `json:"queue_at"`
	}
	data := readTestFile(t, filepath.Join(dir, "admissions.jsonl"))
	if err := json.Unmarshal([]byte(data), &local); err != nil || local.StepID != id || local.Attempt != 2 || local.QueueAt.IsZero() {
		t.Fatalf("ticket: %+v (%v)", local, err)
	}
	report, err := stats.LoadAdmissions(filepath.Join(dir, "stats.jsonl"), time.Time{}, time.Time{})
	if err != nil || report.Withdrawn.Tickets != 1 || report.Admitted.Tickets != 0 || report.CallerSteps != 1 || report.CallerWait <= 0 {
		t.Fatalf("recorded race: %+v (%v)", report, err)
	}
}

func TestRemoteQueueLocalAdmissionCancelsWorker(t *testing.T) {
	for _, mode := range []string{"local", "started", "missing", "invalid", "parent", "stuck"} {
		t.Run(mode, func(t *testing.T) {
			p := newPCFirst(t)
			dir := queueWorker(t, p, mode)
			var out, log bytes.Buffer
			r := p.runner(&config.Config{}, &out, &log)
			r.remoteRetryDelay = time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if mode == "stuck" {
				// Cancel only once the local reserve is held and the worker
				// has read CANCEL. Let a broken implementation return too.
				go cancelOnMarker(ctx, cancel, filepath.Join(dir, "replies"))
				rescue := time.AfterFunc(4*time.Second, func() {
					_ = os.WriteFile(filepath.Join(dir, "rescue"), nil, 0o600)
				})
				defer rescue.Stop()
			}
			var admissions, releases, starts int
			r.admitTask = func(ctx context.Context, name string) (loadgate.Admission, func() error, error) {
				admissions++
				for {
					if _, err := os.Stat(filepath.Join(dir, "queued")); err == nil {
						break
					}
					select {
					case <-ctx.Done():
						return loadgate.Admission{}, nil, ctx.Err()
					case <-time.After(time.Millisecond):
					}
				}
				if mode == "parent" {
					cancel()
				}
				return loadgate.Admission{Resolve: func(remote bool, err error) {
					if !remote && err == nil {
						starts++
					}
				}}, func() error { releases++; return nil }, nil
			}
			err := r.Exec(ctx, p.root, queuePayload(), true, false)
			if admissions != 1 || releases != 1 || readTestFile(t, filepath.Join(dir, "replies")) != "CANCEL\n" {
				t.Fatalf("admissions %d releases %d, err %v\n%s", admissions, releases, err, log.String())
			}
			if mode == "parent" && !errors.Is(err, context.Canceled) {
				t.Fatalf("parent cancellation: %v", err)
			}
			if mode == "stuck" {
				signals, readErr := os.ReadFile(filepath.Join(dir, "signals"))
				if !errors.Is(err, context.Canceled) || readErr != nil || string(signals) != "TERM\n" {
					t.Fatalf("after CANCEL err=%v signals=%q releases=%d\n%s", err, signals, releases, log.String())
				}
			}
			if mode == "local" {
				steps := stepRecords(t)
				if len(steps) != 3 || steps[0].StepID == "" || steps[0].StepID != steps[2].StepID || steps[2].Attempt != 2 || steps[1].Attempt != 3 || steps[1].Control == nil || steps[1].Control.Answer != "CANCEL" || steps[1].Control.Ready {
					t.Fatalf("local winner: %+v", steps)
				}
				if err != nil || starts != 1 || out.String() != "1\n" || readTestFile(t, filepath.Join(dir, "starts")) != "x\n" {
					t.Fatalf("starts %d stdout %q err %v\n%s", starts, out.String(), err, log.String())
				}
			} else if _, statErr := os.Stat(filepath.Join(dir, "starts")); err == nil || starts != 0 || out.Len() != 0 || !os.IsNotExist(statErr) {
				t.Fatalf("unsafe fallback, starts %d stdout %q err %v\n%s", starts, out.String(), err, log.String())
			}
		})
	}
}

func gateRetryWorker(t *testing.T, p *pcFirst, mode string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "pc")
	writeTestFile(t, script, "#!/bin/sh\n"+`dir=$(dirname "$0")
mode=$1
status=$2
[ "$3" = "--control-fd=3" ] || exit 91
shift 6
case "$*" in *FIRST*) key=first ;; *SECOND*) key=second ;; *) exit 92 ;; esac
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'
countfile="$dir/$key.count"
attempt=0
[ ! -f "$countfile" ] || attempt=$(cat "$countfile")
attempt=$((attempt + 1))
echo "$attempt" > "$countfile"
finish() {
  printf '{"reason":"%s","stage":"queue","queue_wait_ms":1,"started":%s,"exit":%s}\n' "$1" "$2" "$3" > "$status"
  exit "$3"
}
if [ "$key" = first ] && [ "$mode" = control ]; then
  finish control false 125
fi
if [ "$key" = first ] && [ "$mode" = cancel ] && [ "$attempt" = 1 ]; then
  finish queue_timeout false 125
fi
if [ "$key" = first ] && [ "$mode" = cancel ]; then
  touch "$dir/cancel-ready"
  while [ ! -e "$dir/admission-returned" ]; do sleep 0.001; done
  sleep 0.1
fi
if [ "$key" = first ] && [ "$mode" = reason ]; then
  if [ "$attempt" = 1 ]; then finish queue_timeout false 125; fi
  if [ "$attempt" = 2 ]; then touch "$dir/first-exec"; finish exec false 125; fi
fi
if [ "$key" = first ] && [ "$mode" = retry-start ] && [ "$attempt" = 1 ]; then
  mv "$0" "$0.saved"
  finish queue_timeout false 125
fi
if [ "$key" = second ] && [ "$mode" != cancel ] && [ "$attempt" -lt 3 ]; then finish queue_timeout false 125; fi
printf 'READY\n' >&3
IFS= read -r reply <&3 || exit 93
printf '%s:%s\n' "$key" "$reply" >> "$dir/replies"
[ "$reply" = GO ] || finish cancelled false 125
"$@"
code=$?
printf '{"reason":"ok","stage":"run","queue_wait_ms":0,"started":true,"exit":%s}\n' "$code" > "$status"
exit "$code"
`)
	command := []string{"sh", script, mode, "{status}", "--control-fd={control}", "--tree", "{root}", "--"}
	if mode == "retry-start" {
		command = []string{script, mode, "{status}", "--control-fd={control}", "--tree", "{root}", "--"}
	}
	setPCFirstRemoteRun(t, command)
	return dir
}

func gateWithTwoRemoteSteps() *config.Config {
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate:  []config.Step{{Task: "one"}, {Task: "two"}},
		Tasks: map[string]*config.Task{
			"one": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo FIRST"}, Source: "FIRST"}}},
			"two": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo SECOND"}, Source: "SECOND"}}},
		},
	}
	remote := true
	cfg.Tasks["one"].Remote = &remote
	cfg.Tasks["two"].Remote = &remote
	return cfg
}

func TestGateLocalQueueWinnerRetriesPCForLaterStep(t *testing.T) {
	p := newPCFirst(t)
	dir := gateRetryWorker(t, p, "control")
	var out, log bytes.Buffer
	r := p.runner(gateWithTwoRemoteSteps(), &out, &log)
	r.remoteRetryDelay = 10 * time.Millisecond
	var admissions int
	r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		admissions++
		if admissions == 1 {
			return loadgate.Admission{}, func() error { return nil }, nil
		}
		<-ctx.Done()
		return loadgate.Admission{}, nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := r.Gate(ctx); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if p.callCount(t) != 4 || readTestFile(t, filepath.Join(dir, "first.count")) != "1\n" || readTestFile(t, filepath.Join(dir, "second.count")) != "3\n" {
		t.Fatalf("PC attempts first=%q second=%q calls=%d; want first control refusal and three second-step attempts\n%s", readMaybeTestFile(t, filepath.Join(dir, "first.count")), readMaybeTestFile(t, filepath.Join(dir, "second.count")), p.callCount(t), log.String())
	}
	if !strings.Contains(out.String(), "FIRST\n") || !strings.Contains(out.String(), "SECOND\n") || !strings.Contains(log.String(), "busy: control, running here") || strings.Contains(log.String(), "path broken") {
		t.Fatalf("output=%q log=%s", out.String(), log.String())
	}
}

func TestGateLocalQueueWinnerCancelKeepsLaterPCSteps(t *testing.T) {
	p := newPCFirst(t)
	dir := gateRetryWorker(t, p, "cancel")
	var out, log bytes.Buffer
	r := p.runner(gateWithTwoRemoteSteps(), &out, &log)
	r.remoteRetryDelay = 10 * time.Millisecond
	var admissions int
	r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		admissions++
		if admissions > 1 {
			<-ctx.Done()
			return loadgate.Admission{}, nil, ctx.Err()
		}
		for {
			if _, err := os.Stat(filepath.Join(dir, "cancel-ready")); err == nil {
				if err := os.WriteFile(filepath.Join(dir, "admission-returned"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return loadgate.Admission{}, func() error { return nil }, nil
			}
			select {
			case <-ctx.Done():
				return loadgate.Admission{}, nil, ctx.Err()
			case <-time.After(time.Millisecond):
			}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := r.Gate(ctx); err != nil {
		t.Fatalf("gate: %v PC=%q first=%q second=%q replies=%q\n%s", err, p.sent(t), readMaybeTestFile(t, filepath.Join(dir, "first.count")), readMaybeTestFile(t, filepath.Join(dir, "second.count")), readMaybeTestFile(t, filepath.Join(dir, "replies")), log.String())
	}
	if p.callCount(t) != 3 || readTestFile(t, filepath.Join(dir, "first.count")) != "2\n" || readTestFile(t, filepath.Join(dir, "second.count")) != "1\n" {
		t.Fatalf("PC calls=%d first=%q second=%q\n%s", p.callCount(t), readMaybeTestFile(t, filepath.Join(dir, "first.count")), readMaybeTestFile(t, filepath.Join(dir, "second.count")), log.String())
	}
	if !strings.Contains(readTestFile(t, filepath.Join(dir, "replies")), "first:CANCEL\n") || !strings.Contains(log.String(), "busy: cancelled, running here") || strings.Contains(log.String(), "path broken") || !strings.Contains(out.String(), "SECOND\n") {
		t.Fatalf("output=%q replies=%q log=%s", out.String(), readMaybeTestFile(t, filepath.Join(dir, "replies")), log.String())
	}
}

func TestGateRetryExecReasonBreaksPathAfterQueueTimeout(t *testing.T) {
	p := newPCFirst(t)
	dir := gateRetryWorker(t, p, "reason")
	var out, log bytes.Buffer
	r := p.runner(gateWithTwoRemoteSteps(), &out, &log)
	r.remoteRetryDelay = 10 * time.Millisecond
	var admissions int
	r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		admissions++
		if admissions == 1 {
			for {
				if _, err := os.Stat(filepath.Join(dir, "first-exec")); err == nil {
					return loadgate.Admission{}, func() error { return nil }, nil
				}
				select {
				case <-ctx.Done():
					return loadgate.Admission{}, nil, ctx.Err()
				case <-time.After(time.Millisecond):
				}
			}
		}
		<-ctx.Done()
		return loadgate.Admission{}, nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := r.Gate(ctx); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if p.callCount(t) != 2 || readTestFile(t, filepath.Join(dir, "first.count")) != "2\n" || strings.Contains(p.sent(t), "SECOND") {
		t.Fatalf("PC attempts=%d first=%q sent=%q; expected exec refusal to break path before step two\n%s", p.callCount(t), readMaybeTestFile(t, filepath.Join(dir, "first.count")), p.sent(t), log.String())
	}
	if !strings.Contains(out.String(), "FIRST\n") || !strings.Contains(out.String(), "SECOND\n") || !strings.Contains(log.String(), "path broken: exec, running here") {
		t.Fatalf("output=%q log=%s", out.String(), log.String())
	}
}

func TestRemoteQueueLocalWinnerWithUnwrittenCancelBreaksPath(t *testing.T) {
	ctx := context.Background()
	q := &localQueue{done: make(chan struct{}), cancel: func() {}, log: &stepLog{dst: io.Discard}}
	cmd := exec.Command("worker")
	retryCmd := exec.Command("retry")
	r := &Runner{
		Stderr:           io.Discard,
		remoteHeavy:      &config.RemoteHeavy{Host: "pc"},
		gateSplit:        true,
		remoteRetryDelay: time.Millisecond,
		frames:           []*frame{{task: "one"}},
		remoteControls:   map[*exec.Cmd]*workerControl{retryCmd: {writeErr: io.ErrClosedPipe}},
		remoteStatuses:   map[*exec.Cmd]remoteWorkerStatusResult{},
	}
	c := r.remoteControls[retryCmd]
	c.cancelledByLocal.Store(true)
	_, _ = r.raceQueues(ctx, q, cmd, func() *exec.Cmd { return retryCmd }, nil, func(*exec.Cmd) error {
		r.remoteStatuses[retryCmd] = remoteWorkerStatusResult{valid: true, status: remoteWorkerStatus{Started: false, Reason: "cancelled"}}
		close(q.done)
		return nil
	}, "cancelled")
	if r.remoteBusyReason != "" || r.remoteBrokenReason != "cancelled" {
		t.Fatalf("unwritten CANCEL was treated as busy: busy=%q broken=%q", r.remoteBusyReason, r.remoteBrokenReason)
	}
}

func TestGateRetryEmptyReasonBreaksPathAfterQueueTimeout(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx := context.Background()
	q := &localQueue{done: make(chan struct{}), cancel: func() {}, log: &stepLog{dst: io.Discard}}
	initial, retryCmd := exec.Command("initial"), exec.Command("retry")
	r := &Runner{
		Stderr:           io.Discard,
		remoteHeavy:      &config.RemoteHeavy{Host: "pc"},
		gateSplit:        true,
		frames:           []*frame{{task: "one"}},
		remoteRetryDelay: time.Millisecond,
		remoteControls:   map[*exec.Cmd]*workerControl{retryCmd: {}},
		remoteStatuses:   map[*exec.Cmd]remoteWorkerStatusResult{},
	}
	r.remoteControls[initial] = &workerControl{}
	_, _ = r.raceQueues(ctx, q, initial, func() *exec.Cmd { return retryCmd }, nil, func(cmd *exec.Cmd) error {
		r.remoteStatuses[cmd] = remoteWorkerStatusResult{valid: true, status: remoteWorkerStatus{Started: false, Reason: ""}}
		close(q.done)
		return nil
	}, "queue_timeout")
	if r.remoteBusyReason != "" || r.remoteBrokenReason != "worker refused without a reason" {
		t.Fatalf("empty refusal inherited prior reason: busy=%q broken=%q", r.remoteBusyReason, r.remoteBrokenReason)
	}
}

func TestGateRetryStartFailureBreaksPathAfterQueueTimeout(t *testing.T) {
	p := newPCFirst(t)
	dir := gateRetryWorker(t, p, "retry-start")
	var out, log bytes.Buffer
	r := p.runner(gateWithTwoRemoteSteps(), &out, &log)
	r.remoteRetryDelay = 10 * time.Millisecond
	r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		select {
		case <-time.After(100 * time.Millisecond):
			return loadgate.Admission{}, func() error { return nil }, nil
		case <-ctx.Done():
			return loadgate.Admission{}, nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := r.Gate(ctx); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if p.callCount(t) != 1 || readTestFile(t, filepath.Join(dir, "first.count")) != "1\n" || strings.Contains(p.sent(t), "SECOND") {
		t.Fatalf("PC attempts=%d first=%q sent=%q; expected retry launch failure to break path before step two\n%s", p.callCount(t), readMaybeTestFile(t, filepath.Join(dir, "first.count")), p.sent(t), log.String())
	}
	if !strings.Contains(out.String(), "FIRST\n") || !strings.Contains(out.String(), "SECOND\n") || !strings.Contains(log.String(), "path broken: run could not start:") {
		t.Fatalf("output=%q log=%s", out.String(), log.String())
	}
}

func TestRemoteQueueRetryStartFailureBreaksQueueReason(t *testing.T) {
	ctx := context.Background()
	r := &Runner{
		Stderr:           io.Discard,
		remoteHeavy:      &config.RemoteHeavy{Host: "pc"},
		frames:           []*frame{{task: "one"}},
		remoteRetryDelay: time.Millisecond,
		remoteControls:   map[*exec.Cmd]*workerControl{},
		remoteStatuses:   map[*exec.Cmd]remoteWorkerStatusResult{},
	}
	initial := exec.Command("initial")
	r.remoteControls[initial] = &workerControl{}
	r.remoteStatuses[initial] = remoteWorkerStatusResult{valid: true, status: remoteWorkerStatus{Reason: "queue_timeout"}}
	q := &localQueue{
		wait: func(ctx context.Context) (loadgate.Admission, func() error, error) {
			select {
			case <-time.After(30 * time.Millisecond):
				return loadgate.Admission{}, func() error { return nil }, nil
			case <-ctx.Done():
				return loadgate.Admission{}, nil, ctx.Err()
			}
		},
		log: &stepLog{dst: io.Discard},
	}
	q.resume(ctx)
	_, err := r.raceQueues(ctx, q, initial, func() *exec.Cmd { return exec.Command("missing-worker") }, nil, func(cmd *exec.Cmd) error {
		return &exec.Error{Name: cmd.Path, Err: exec.ErrNotFound}
	}, "queue_timeout")
	if err == nil || !strings.Contains(r.remoteBrokenReason, "run could not start:") || r.remoteBusyReason != "" {
		t.Fatalf("retry start error was not classified as a broken path: err=%v broken=%q busy=%q", err, r.remoteBrokenReason, r.remoteBusyReason)
	}
}

func TestBusyRerunDoesNotClaimReusedSplitAdmission(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.gateSplit = true
	r.splitLeave = func() error { return nil }
	frame := &frame{task: "one"}
	r.frames = append(r.frames, frame)
	step := config.Step{Argv: []string{"sh", "-c", ":"}, Source: "noop"}
	if err := r.rerunGateStepHere(context.Background(), frame, "hostA busy: queue_timeout", step, &config.Task{}, nil, false, true); err != nil {
		t.Fatal(err)
	}
	if r.splitFallbackAdmission {
		t.Fatal("reused split admission was marked as acquired by the rerun")
	}
}

func readMaybeTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func TestRemoteQueueRetryStartFailure(t *testing.T) {
	for _, winner := range []string{"local", "pc"} {
		t.Run(winner, func(t *testing.T) {
			p := newPCFirst(t)
			dir := queueWorker(t, p, "pc")
			// Remove the launcher on the first refusal so the second
			// attempt fails in Start, before a worker can run.
			launcher := filepath.Join(dir, "launcher")
			writeTestFile(t, launcher, "#!/bin/sh\nmv \"$0\" \"$0.saved\" || exit 91\nexec sh \"$@\"\n")
			command := queueCommand(dir, "pc")
			command[0] = launcher
			setPCFirstRemoteRun(t, command)
			var out, log bytes.Buffer
			local, admit := context.WithCancel(t.Context())
			defer admit()
			observe := onWrite(func(line string) {
				if strings.Contains(line, launcher) && strings.Contains(line, "start") {
					if winner == "local" {
						admit()
					} else if err := os.Rename(launcher+".saved", launcher); err != nil {
						t.Error(err)
					}
				}
			})
			r := p.runner(&config.Config{}, &out, io.MultiWriter(&log, observe))
			r.remoteRetryDelay = 30 * time.Millisecond
			var admissions, releases int
			r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
				admissions++
				select {
				case <-local.Done():
					return loadgate.Admission{}, func() error { releases++; return nil }, nil
				case <-ctx.Done():
					return loadgate.Admission{}, nil, ctx.Err()
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err := r.Exec(ctx, p.root, queuePayload(), true, false)
			wantOut, wantReleases, workers := "1\n", 1, 1
			if winner == "pc" {
				wantOut, wantReleases, workers = "4\n", 0, 2
			}
			if err != nil || admissions != 1 || releases != wantReleases || out.String() != wantOut || !strings.Contains(log.String(), launcher) {
				t.Fatalf("retry start failure: err=%v admissions=%d releases=%d stdout=%q\n%s", err, admissions, releases, out.String(), log.String())
			}
			if strings.Count(readTestFile(t, filepath.Join(dir, "paths")), "\n") != workers || readTestFile(t, filepath.Join(dir, "starts")) != "x\n" {
				t.Fatalf("unexpected launch count\n%s", log.String())
			}
		})
	}
}

func TestRemoteQueueTaskKeepsWinnerExit(t *testing.T) {
	p := newPCFirst(t)
	dir := queueWorker(t, p, "pc")
	argv := queuePayload()
	argv[2] += "; exit 125"
	task := &config.Task{Heavy: true, Run: []config.Step{{Argv: argv, Source: "run checks"}}}
	var out, log bytes.Buffer
	r := p.runner(&config.Config{Tasks: map[string]*config.Task{"checks": task}}, &out, &log)
	r.remoteRetryDelay = time.Millisecond
	r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		<-ctx.Done()
		// Simulate a reserve granted concurrently with READY.
		return loadgate.Admission{Resolve: func(remote bool, err error) {
			if !remote && err == nil {
				t.Error("started losing admission")
			}
		}}, func() error { p.admitted++; return nil }, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err := r.Run(ctx, "checks", nil)
	var exit *exec.ExitError
	if p.admitted != 1 || !errors.As(err, &exit) || exit.ExitCode() != 125 || out.String() != "4\n" || readTestFile(t, filepath.Join(dir, "starts")) != "x\n" {
		t.Fatalf("err=%v stdout=%q\n%s", err, out.String(), log.String())
	}
}

func TestRemoteQueueWithoutControlFallsBackOnce(t *testing.T) {
	p := newPCFirst(t)
	dir := queueWorker(t, p, "pc")
	setPCFirstRemoteRun(t, []string{"sh", filepath.Join(dir, "pc"), "legacy", "{status}", "--control-fd=3", "--tree", "{root}", "--"})
	var out, log bytes.Buffer
	r := p.runner(&config.Config{}, &out, &log)
	r.remoteRetryDelay = time.Millisecond
	r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		p.admitted++
		select {
		case <-ctx.Done():
			return loadgate.Admission{}, nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
			return loadgate.Admission{}, func() error { return nil }, nil
		}
	}
	if err := r.Exec(t.Context(), p.root, queuePayload(), true, false); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if p.admitted != 1 || out.String() != "refused\n1\n" || strings.Count(readTestFile(t, filepath.Join(dir, "paths")), "\n") != 1 {
		t.Fatalf("stdout=%q admissions=%d\n%s", out.String(), p.admitted, log.String())
	}
}

func TestRemoteQueueRunGitAndHostWrite(t *testing.T) {
	t.Run("Git retry", func(t *testing.T) {
		p := newPCFirst(t)
		dir := queueWorker(t, p, "direct")
		writeTestFile(t, filepath.Join(dir, "git"), "")
		path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
		data := readTestFile(t, path)
		run, _, _ := strings.Cut(strings.Split(data, "  run: ")[1], "\n")
		writeTestFile(t, path, data+"  run_git: "+strings.Replace(run, `"direct"`, `"with_git"`, 1)+"\n")
		var out, log bytes.Buffer
		r := p.runner(&config.Config{}, &out, &log)
		if err := r.Exec(t.Context(), p.root, queuePayload(), true, false); err != nil {
			t.Fatalf("%v\n%s", err, log.String())
		}
		if out.String() != "4\n" || p.admitted != 0 || readTestFile(t, filepath.Join(dir, "replies")) != "GO\nGO\n" || !strings.Contains(log.String(), "repeating step via run_git") {
			t.Fatalf("stdout=%q admissions=%d\n%s", out.String(), p.admitted, log.String())
		}
	})
	t.Run("tree write", func(t *testing.T) {
		p := newPCFirst(t)
		dir := queueWorker(t, p, "direct")
		var log bytes.Buffer
		r := p.runner(&config.Config{}, io.Discard, &log)
		if err := r.Exec(t.Context(), p.root, []string{"sh", "-c", `out=result.txt; printf x >> "$out"; ln -sf result.txt link`}, true, false); err != nil {
			t.Fatalf("%v\n%s", err, log.String())
		}
		if p.admitted != 1 || readTestFile(t, filepath.Join(p.root, "result.txt")) != "xx" || readTestFile(t, filepath.Join(dir, "replies")) != "GO\n" {
			t.Fatalf("admissions=%d\n%s", p.admitted, log.String())
		}
	})
}

func TestRemoteQueueLocalTaskKeepsAdmission(t *testing.T) {
	p := newPCFirst(t)
	dir := queueWorker(t, p, "pc")
	step := config.Step{Argv: queuePayload(), Source: "run checks"}
	task := &config.Task{Heavy: true, KeepGoing: true, Run: []config.Step{step, step}}
	var out, log bytes.Buffer
	r := p.runner(&config.Config{Tasks: map[string]*config.Task{"checks": task}}, &out, &log)
	if err := r.Run(t.Context(), "checks", nil); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if p.admitted != 1 || out.String() != "1\n1\n" || readTestFile(t, filepath.Join(dir, "starts")) != "x\nx\n" || len(stepRecords(t)) != 3 {
		t.Fatalf("admissions=%d stdout=%q\n%s", p.admitted, out.String(), log.String())
	}
}

func TestRemoteQueueWaitEndsAtDecision(t *testing.T) {
	start := time.Now()
	at := start.Add(3 * time.Second)
	c := workerControl{decision: at}
	use := stats.Usage{WaitSpans: []stats.WaitSpan{
		stats.NewWaitSpan(start, start.Add(2*time.Second), loadgate.WhyQueue),
		stats.NewWaitSpan(start.Add(time.Second), at.Add(5*time.Second), WhyHost),
	}}
	var err error
	code, reason := 125, "cancelled"
	c.checkStatus(remoteWorkerStatusResult{valid: true}, start, &use, &code, &reason, &err)
	if use.Wait != 3*time.Second || use.WaitWhy[WhyHost] != time.Second {
		t.Fatalf("wait=%s causes=%v", use.Wait, use.WaitWhy)
	}
}

// A worker stopped by a signal in the queue reports a started command and no
// queue wait. Only a command that had its GO has worked.
func TestRemoteQueueWaitOfAStepStoppedInTheQueue(t *testing.T) {
	start := time.Now()
	for _, tc := range []struct {
		name string
		sent bool
		want time.Duration
	}{{"in the queue", false, 3 * time.Second}, {"at work", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			c := workerControl{decision: start.Add(3 * time.Second)}
			c.goSent.Store(tc.sent)
			var use stats.Usage
			var err error
			code, reason := 143, ""
			c.checkStatus(remoteWorkerStatusResult{valid: true, status: remoteWorkerStatus{Reason: "worker", Started: true, Exit: 143}}, start, &use, &code, &reason, &err)
			if use.Wait != tc.want || use.WaitWhy[WhyHost] != tc.want {
				t.Fatalf("wait=%s causes=%v, want %s", use.Wait, use.WaitWhy, tc.want)
			}
		})
	}
}

func TestRemoteQueueSplitLightRemainder(t *testing.T) {
	p := newPCFirst(t)
	dir := queueWorker(t, p, "pc")
	task := &config.Task{Heavy: true, Run: []config.Step{{Argv: queuePayload(), Source: "check"}}}
	var out, log bytes.Buffer
	r := p.runner(&config.Config{Tasks: map[string]*config.Task{"checks": task}}, &out, &log)
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", Run: queueCommand(dir, "pc"), When: "always", Threads: 4}
	r.gateSplit, r.userRemote = true, true
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	leave, err := r.enterLightRemainder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	r.remoteRetryDelay = time.Millisecond
	r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		<-ctx.Done()
		return loadgate.Admission{}, nil, ctx.Err()
	}
	if err := r.Run(ctx, "checks", nil); err != nil || out.String() != "4\n" || !r.lightRemainder || r.splitLeave != nil || r.remoteDown != "" {
		t.Fatalf("err=%v stdout=%q light=%t down=%q\n%s", err, out.String(), r.lightRemainder, r.remoteDown, log.String())
	}
}

func TestRemoteQueueLostStatusAfterGO(t *testing.T) {
	p := newPCFirst(t)
	dir := queueWorker(t, p, "lost")
	var out, log bytes.Buffer
	r := p.runner(&config.Config{}, &out, &log)
	r.remoteRetryDelay = time.Millisecond
	r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		<-ctx.Done()
		return loadgate.Admission{}, nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err := r.Exec(ctx, p.root, queuePayload(), true, false)
	if err == nil || !strings.Contains(err.Error(), "исход на PC неизвестен") || out.String() != "4\n" || readTestFile(t, filepath.Join(dir, "starts")) != "x\n" || readTestFile(t, filepath.Join(dir, "replies")) != "GO\n" {
		t.Fatalf("err=%v stdout=%q\n%s", err, out.String(), log.String())
	}
}

func TestRemoteQueueTimeoutAfterGO(t *testing.T) {
	for _, mode := range []string{"late-first", "late-retry"} {
		t.Run(mode, func(t *testing.T) {
			p := newPCFirst(t)
			dir := queueWorker(t, p, mode)
			var out, log bytes.Buffer
			r := p.runner(&config.Config{}, &out, &log)
			r.remoteRetryDelay = 50 * time.Millisecond
			r.admitTask = nil
			path, err := LoadLock()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			held, err := lock.Acquire(ctx, path, time.Second, "another task", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Release()
			if err := r.Exec(ctx, p.root, queuePayload(), true, false); err != nil {
				t.Fatalf("late timeout after GO: %v, replies=%q\n%s", err, readTestFile(t, filepath.Join(dir, "replies")), log.String())
			}
			tickets := strings.Fields(readTestFile(t, filepath.Join(dir, "tickets")))
			// Both tickets have the one number the queue gave out.
			last, err := strconv.ParseUint(strings.TrimSpace(readTestFile(t, path+".queue.next")), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			place := fmt.Sprintf(".queue.%020d.", last)
			if len(tickets) != 2 || !strings.Contains(tickets[0], place) || !strings.Contains(tickets[1], place) {
				t.Fatalf("lost original FIFO position: %v; want both at %s", tickets, place)
			}
			if out.String() != "4\n" || readTestFile(t, filepath.Join(dir, "starts")) != "x\n" {
				t.Fatalf("stdout %q, log=%s", out.String(), log.String())
			}
			journal := readTestFile(t, filepath.Join(filepath.Dir(path), "admissions.jsonl"))
			if strings.Count(journal, `"verdict":"withdrawn"`) != 1 || strings.Contains(journal, `"verdict":"refused"`) {
				t.Fatalf("local verdicts: %s", journal)
			}
		})
	}
}

func cancelOnMarker(ctx context.Context, cancel context.CancelFunc, path string) {
	for {
		if _, err := os.Stat(path); err == nil {
			cancel()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Millisecond):
		}
	}
}

func TestRemoteQueueParentStopsWorkerAfterGO(t *testing.T) {
	p := newPCFirst(t)
	dir := queueWorker(t, p, "stop")
	var log bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &log)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go cancelOnMarker(ctx, cancel, filepath.Join(dir, "running"))
	err := r.Exec(ctx, p.root, queuePayload(), true, false)
	signals, readErr := os.ReadFile(filepath.Join(dir, "signals"))
	if err == nil || readErr != nil || string(signals) != "TERM\n" || p.admitted != 0 {
		t.Fatalf("after GO err=%v signals=%q admissions=%d\n%s", err, signals, p.admitted, log.String())
	}
}

func TestRemoteQueueParentRefusesAdmission(t *testing.T) {
	p := newPCFirst(t)
	dir := queueWorker(t, p, "parent")
	var log bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &log)
	r.remoteRetryDelay = 50 * time.Millisecond
	r.admitTask = nil
	path, err := LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	held, err := lock.Acquire(ctx, path, time.Second, "another task", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	go cancelOnMarker(ctx, cancel, filepath.Join(dir, "queued"))
	if err := r.Exec(ctx, p.root, queuePayload(), true, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v\n%s", err, log.String())
	}
	journal := readTestFile(t, filepath.Join(filepath.Dir(path), "admissions.jsonl"))
	if strings.Contains(journal, "remote placement") || strings.Contains(journal, "withdrawn") || !strings.Contains(journal, `"verdict":"refused"`) || !strings.Contains(journal, "context canceled") {
		t.Fatalf("parent cancellation: %s", journal)
	}
}

func TestRemoteQueueLocalAlreadyAdmitted(t *testing.T) {
	local := make(chan struct{})
	close(local)
	ready := make(chan bool, 1)
	ready <- true
	if choosePC(t.Context(), ready, local) {
		t.Fatal("GO despite completed local admission, want CANCEL")
	}
}

func TestWorkerControlRetryableReasons(t *testing.T) {
	for _, tc := range []struct {
		reason  string
		started bool
		goSent  bool
		want    bool
	}{
		{"queue_timeout", false, false, true},
		{"cancelled", false, false, true},
		{"control", false, false, true},
		{"control", true, false, false},
		{"exec", false, false, false},
		{"exec", false, true, true},
	} {
		c := &workerControl{}
		c.goSent.Store(tc.goSent)
		got := c.retryable(remoteWorkerStatusResult{valid: true, status: remoteWorkerStatus{Reason: tc.reason, Started: tc.started}})
		if got != tc.want {
			t.Fatalf("reason=%q started=%v go=%v: retryable=%v, want %v", tc.reason, tc.started, tc.goSent, got, tc.want)
		}
	}
}
