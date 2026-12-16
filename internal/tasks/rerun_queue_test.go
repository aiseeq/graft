//go:build linux

package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// Keep the synthetic deploy ahead of each arrival until we have seen the
// ticket order. No assertion depends on how soon a goroutine runs.
func TestRerunQueue(t *testing.T) {
	p := newCheckProject(t, `verify: {full: [e2e]}
tasks:
  e2e:
    heavy: true
    remote: false
    tests: go
    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}
    run: [[sh, .git/run, '{args}']]
`)
	p.write(".git/run", `printf '%s\n' '{"Action":"pass","Package":"projectA","Test":"X"}' '{"Action":"pass","Package":"projectA"}'
`)
	p.record("e2e", time.Minute, stats.ResultFail, nil, taskcache.Test{"go", "projectA", "X"})
	p.write("fix", "PROJ-123")
	_, command, ok := strings.Cut(p.verify(false), "1. graft e2e -- ")
	command, _, _ = strings.Cut(command, "\n")
	args, err := config.SplitCommand(command)
	if !ok || err != nil || command != "-run '^X$' projectA" {
		t.Fatalf("rerun command %q, %v", command, err)
	}

	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 1)
	finish := make(chan struct{})
	rerunMachine(t, entered, finish)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	join := func(name string, priority bool) *lock.Ticket {
		ticket, err := lock.JoinFIFO(ctx, path, name, priority)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ticket.Leave() })
		return ticket
	}
	join("ordinary", false)
	start := func(parent context.Context, argv []string, priority bool) (*Runner, <-chan error) {
		t.Helper()
		ctx, stop := context.WithCancel(parent)
		deploy := join("deploy", true)
		var log bytes.Buffer
		r := NewRunner(p.root, p.cfg, &log, &log)
		r.Stats = stats.NewRecorder(&log)
		r.Load = func() (userconfig.MachineLoad, error) {
			return userconfig.MachineLoad{Threads: 2, Poll: time.Millisecond, Settle: time.Second}, nil
		}
		done := make(chan error, 1)
		go func() {
			err := errors.Join(r.Run(ctx, "e2e", argv), r.Close())
			if err != nil {
				err = fmt.Errorf("%w: %s", err, log.String())
			}
			done <- err
			close(done)
		}()
		t.Cleanup(func() { stop(); <-done })
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			queue, err := lock.Queue(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if len(queue) == 3 {
				if !strings.HasPrefix(queue[0], "deploy,") || strings.HasPrefix(queue[1], "graft e2e ") != priority {
					t.Fatalf("args %q, want priority %t, got %v", argv, priority, queue)
				}
				break
			}
			select {
			case err := <-done:
				t.Fatalf("run ended before its turn: %v", err)
			case <-tick.C:
			}
		}
		if err := deploy.Leave(); err != nil {
			t.Fatal(err)
		}
		return r, done
	}

	// A broad run must wait even when nobody holds rerun priority.
	broadCtx, stopBroad := context.WithCancel(ctx)
	_, broad := start(broadCtx, []string{"-run", ".", "projectA"}, false)
	stopBroad()
	if err := <-broad; !errors.Is(err, context.Canceled) {
		t.Fatalf("broad run didn't wait: %v", err)
	}
	first, done := start(ctx, args, true)
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("not admitted: %v", err)
	}
	if lines, err := loadgate.RunningReruns(path, time.Now()); err != nil || len(lines) != 1 || !strings.Contains(lines[0], "rerun e2e admitted") {
		t.Fatalf("live rerun: %v, %v", lines, err)
	}
	_, second := start(ctx, args, false)
	close(finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rec, ok := first.Stats.LastTask("e2e"); !ok || !rec.Rerun || !rec.RerunPriority || rec.PastLoad != "" {
		t.Fatalf("rerun stats: %+v", rec)
	}
	cancel()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Fatalf("second didn't wait: %v", err)
	}
}

func TestRerunRemoteAlways(t *testing.T) {
	p := newCheckProject(t, `verify: {full: [e2e]}
remote_heavy: {host: pc, when: always, up: [true], run: [sh, .git/pc]}
tasks:
  e2e:
    heavy: true
    tests: go
    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}
    run: [[sh, .git/run, '{args}']]
`)
	p.write(".git/pc", "export MACHINE=pc\nexec \"$@\"\n")
	p.write(".git/run", `echo "${MACHINE:-here}" >> .git/placements
printf '%s\n' '{"Action":"pass","Package":"projectA","Test":"TestX"}' '{"Action":"pass","Package":"projectA"}'
`)
	t.Setenv("MACHINE", "")
	p.record("e2e", time.Minute, stats.ResultFail, nil, taskcache.Test{"go", "projectA", "TestX"})
	args := []string{"-run", "^TestX$", "projectA"}
	entered, finish := make(chan struct{}, 1), make(chan struct{})
	rerunMachine(t, entered, finish)
	newRunner := func(log *bytes.Buffer) *Runner {
		r := NewRunner(p.root, p.cfg, log, log)
		r.Stats = stats.NewRecorder(log)
		r.Load = func() (userconfig.MachineLoad, error) {
			return userconfig.MachineLoad{Threads: 2, Poll: time.Millisecond, Settle: time.Second}, nil
		}
		return r
	}
	var local, remote bytes.Buffer
	first, second := newRunner(&local), newRunner(&remote)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- errors.Join(first.Run(ctx, "e2e", args), first.Close())
		close(done)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("expected local admission, got %v: %s", err, local.String())
	}
	// Hold the first admission until the other run has actually used the host.
	second.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, nil, errors.New("second rerun tried the local queue")
	}
	if err := errors.Join(second.Run(ctx, "e2e", args), second.Close()); err != nil {
		t.Fatalf("second run: %v: %s", err, remote.String())
	}
	close(finish)
	if err := <-done; err != nil {
		t.Fatalf("first run: %v: %s", err, local.String())
	}
	rec, ok := first.Stats.LastTask("e2e")
	if !ok || !rec.Rerun || !rec.RerunPriority || rec.Host != "" || rec.StepID == "" || rec.Attempt != 1 {
		t.Fatalf("first rerun: %+v", rec)
	}
	checkRerunAdmission(t, rec.Placement)
	if rec, ok := second.Stats.LastTask("e2e"); !ok || !rec.Rerun || rec.RerunPriority || rec.Host != "pc" {
		t.Fatalf("second rerun: %+v", rec)
	}
	if got, err := os.ReadFile(filepath.Join(p.root, ".git/placements")); err != nil || string(got) != "pc\nhere\n" {
		t.Fatalf("placements: %q, %v", got, err)
	}
}

// The priority rerun and its placement must survive on the same decision.
func checkRerunAdmission(t *testing.T, want stats.Placement) {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	log := readTestFile(t, filepath.Join(filepath.Dir(path), "admissions.jsonl"))
	for line := range strings.Lines(log) {
		var row struct {
			stats.Placement
			Verdict  string `json:"verdict"`
			Rerun    bool   `json:"rerun"`
			Priority bool   `json:"priority"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row.Placement == want && row.Verdict == "admitted" && row.Rerun && row.Priority {
			return
		}
	}
	t.Fatalf("missing priority rerun admission for %+v in %s", want, log)
}

func rerunMachine(t *testing.T, entered chan<- struct{}, finish <-chan struct{}) {
	t.Helper()
	m := &heavyMachine{procRoot: t.TempDir()}
	const quiet = "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n"
	m.write(t, "stat", "cpu 1 1 1 1\ncpu0 1 1 1 1\ncpu1 1 1 1 1\nprocs_running 99\n")
	m.write(t, "loadavg", "99.00 0.00 0.00 1/100 1\n")
	m.write(t, "pressure/memory", quiet)
	m.write(t, "pressure/io", quiet)
	m.write(t, "meminfo", "Dirty: 1024 kB\nWriteback: 0 kB\n")
	m.write(t, "vmstat", "nr_free_pages 1\npswpin 0\npswpout 0\n")
	m.write(t, "sys/vm/dirty_background_bytes", "67108864\n")
	t.Setenv(loadgate.ProcEnv, m.procRoot)
	t.Setenv(loadgate.EnvPriority, "")
	t.Setenv(AdmittedEnv, "")
	t.Setenv(HeavyEnv, "")
	old := configureHeavy
	t.Cleanup(func() { configureHeavy = old })
	configureHeavy = func(ctx context.Context, _ int, _ string, _ iosched.Request) (iosched.Placement, error) {
		entered <- struct{}{}
		select {
		case <-finish:
			return iosched.Placement{}, nil
		case <-ctx.Done():
			return iosched.Placement{}, ctx.Err()
		}
	}
}
