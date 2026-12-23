package tasks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

const gateHostTask = "heavy: true, remote: true, run: [[bash, check.sh]]"
const gateFailTask = "heavy: true, remote: false, run: [[test, -d, go.mod], [test, -r, go.mod]]"

// The report alone cannot tell which local step took the ticket. Check the
// order of the recorded steps too, prefixing host steps with @.
func TestGateAdmissionFirstLocalStep(t *testing.T) {
	const (
		ab     = "[{task: a}, {task: b}, [test, -s, go.mod]]"
		arg    = "[{task: a}, [test, -s, go.mod], {task: b}]"
		local  = "heavy: true, remote: false, run: [[test, -r, go.mod]]"
		cached = "cache: tree, " + local
		deep   = "run: [{task: b}, [test, -r, go.mod]]"
	)
	for _, c := range []struct{ name, gate, a, order string }{
		{"deep", ab, deep, "b a gate"},
		{"deep_heavy", ab, "heavy: true, remote: false, " + deep, "b a gate"},
		{"deps", ab, "deps: [b], " + local, "b a gate"},
		{"cache_task", ab, cached, "b gate"},
		{"cache_argv", arg, cached, "gate b"},
		{"skip_task", ab, local, "b gate"},
		{"skip_argv", arg, local, "gate b"},
		{"remote_task", ab, gateHostTask, "@a b gate"},
		{"remote_argv", arg, gateHostTask, "@a gate b"},
		{"split_task", ab, gateHostTask, "@a b gate"},
		{"split_argv", arg, gateHostTask, "@a gate b"},
		{"split_deep", "[{task: pre}, {task: a}, [test, -s, go.mod]]", deep, "@pre b a gate"},
		{"argv_first", "[[test, -s, go.mod], {task: a}, {task: b}]", local, "gate a b"},
		{"two_frames", ab, "heavy: true, remote: false, run: [[test, -r, go.mod], [test, -f, go.mod]]", "a a b gate"},
		{"fail_stop", ab, gateFailTask, "a"},
		{"fail_keep", ab, "keep_going: true, " + gateFailTask, "a a"},
		{"fail_deep_keep", ab, "keep_going: true, " + deep, "b a"},
		{"refused", ab, local, ""},
		{"only_b", "[{task: a}]", "run: [{task: b}]", "b"},
		{"only_dep", "[{task: a}]", "deps: [b]", "b"},
		{"builtin_first", "[{task: a}, {task: b}]", local, "gate a b"},
		{"warm_task", ab, "run: [[test, -r, go.mod]]", "b gate"},
		{"warm_argv", arg, "run: [[test, -r, go.mod]]", "gate b"},
		{"nested_cache", "[{task: a}]", deep, "a"},
		{"nested_skip", "[{task: a}]", deep, "a"},
		{"first_then_deep", ab, "run: [[test, -r, go.mod], {task: b}]", "a b gate"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var log bytes.Buffer
			r := gateAdmissionRunner(t, c.name, c.gate, c.a, &log)
			defer r.Close()
			prepareGateAdmission(t, r, c.name)
			err := r.Gate(t.Context())
			failed := strings.HasPrefix(c.name, "fail_")
			refused := c.name == "refused"
			cache := strings.Contains(c.name, "cache")
			if (err != nil) != (failed || refused) || strings.Contains(log.String(), "passed on this tree") != cache {
				t.Fatalf("gate error=%v, want a cache hit: %v\n%s", err, cache, log.String())
			}
			checkGateAdmission(t, c.name, c.order, failed, refused)
		})
	}
}

func TestGateAdmissionReleasedWithoutLocalStep(t *testing.T) {
	r := gateAdmissionRunner(t, "skip", "[{task: b}]", "run: [[test, -r, go.mod]]", io.Discard)
	defer r.Close()
	r.done["b"] = true
	if err := r.Gate(t.Context()); err != nil {
		t.Fatal(err)
	}
	gate := readGateRecord(t)
	if gate.StepID == "" || gate.Steps != 0 {
		t.Fatalf("want an admitted gate without steps, got key=%+v steps=%d", gate.Placement, gate.Steps)
	}
	if err := r.RunDeps(t.Context(), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	steps := stepRecords(t)
	if len(steps) != 1 || steps[0].StepID != "" {
		t.Fatalf("step outside gate inherited a ticket: %+v", steps)
	}
}

func gateAdmissionRunner(t *testing.T, name, gate, a string, log io.Writer) *Runner {
	t.Helper()
	p := newPCFirst(t)
	m := newHeavyMachine(t, lateStart)
	if err := os.Remove(filepath.Join(m.procRoot, "self", "cgroup")); err != nil {
		t.Fatal(err)
	}
	b := "heavy: true, remote: false, run: [[test, -f, go.mod]]"
	switch name {
	case "fail_deep_keep":
		b = gateFailTask
	case "nested_cache":
		b = "cache: tree, " + b
	}
	var pre string
	if name == "split_deep" {
		pre = "  pre: {" + gateHostTask + "}"
	} else if name == "remote_retry_deep" {
		pre = "  wrapper: {run: [{task: a}]}"
	}
	cfg, err := config.Parse(fmt.Appendf(nil, `schema: 1
version: {mode: none}
go_fmt: {enabled: false, reason: isolate placement}
go_vet: {enabled: false, reason: isolate placement}
gate: %s
tasks:
  a: {%s}
  b: {%s}
%s
`, gate, a, b, pre))
	if err != nil {
		t.Fatal(err)
	}
	if name == "builtin_first" {
		cfg.GoFmt.Enabled = nil
		writeTestFile(t, filepath.Join(p.root, "sample.go"), "package sample\n")
	}
	// A project host keeps the gate whole. A user host splits it.
	if strings.HasPrefix(name, "remote_") || strings.HasPrefix(name, "split_") {
		mode := "direct"
		if strings.HasPrefix(name, "remote_retry_") {
			mode = "late-first"
		}
		dir := queueWorker(t, p, mode)
		writeTestFile(t, filepath.Join(p.root, "check.sh"), "test -f go.mod\n")
		if strings.HasPrefix(name, "remote_") {
			cfg.RemoteHeavy = &config.RemoteHeavy{Host: "hostA", Up: []string{"/bin/true"}, Run: queueCommand(dir, mode), Threads: 4, When: "always"}
		}
	}
	r := p.runner(cfg, io.Discard, log)
	r.admitTask = nil
	r.Load = m.runner(log).Load
	r.repoName = "testrepo"
	return r
}

func prepareGateAdmission(t *testing.T, r *Runner, name string) {
	t.Helper()
	ctx := t.Context()
	switch name {
	case "warm_task", "warm_argv":
		saved := r.Stats
		r.Stats = nil
		if err := r.RunDeps(ctx, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		r.Stats = saved
	case "skip_task", "skip_argv":
		r.done["a"] = true
	case "nested_skip":
		r.done["b"] = true
	case "cache_task", "cache_argv", "nested_cache":
		task := "a"
		if name == "nested_cache" {
			task = "b"
		}
		key, _, err := r.cacheKey(ctx, task, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.keep(ctx, key, task, nil, stats.Usage{})
	case "refused":
		path, err := loadLock()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
}

func checkGateAdmission(t *testing.T, scenario, wantOrder string, failed, refused bool) {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	var decision struct {
		stats.Placement
		Verdict, Kind string
	}
	data := readTestFile(t, filepath.Join(filepath.Dir(path), "admissions.jsonl"))
	if err := json.Unmarshal([]byte(data), &decision); err != nil {
		t.Fatalf("want one decision: %v\n%s", err, data)
	}
	if decision.StepID == "" || decision.Attempt != 1 {
		t.Fatalf("missing or invalid ticket: %+v", decision)
	}
	wantKind := "testrepo:gate"
	if scenario == "split_task" || scenario == "split_deep" {
		wantKind = "testrepo:b"
	}
	if decision.Kind != wantKind {
		t.Errorf("admission kind %q, want %q", decision.Kind, wantKind)
	}
	gate := readGateRecord(t)
	records, _, err := stats.LoadTail(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	var first, pairs, keyAt, frames int
	for _, step := range records {
		if step.Kind == stats.KindTask && step.Placement == decision.Placement {
			frames++
		}
		if step.Kind != stats.KindStep {
			continue
		}
		i := len(order)
		name := step.Task
		if step.Host != "" {
			name = "@" + name
			if step.StepID == "" || step.StepID == decision.StepID || step.Attempt < 1 || step.Exit != 0 {
				t.Errorf("host step %s: key=%+v, exit=%d", name, step.Placement, step.Exit)
			}
		} else {
			if first == 0 {
				first = i + 1
			}
			if (step.Exit != 0) != (failed && first == i+1) {
				t.Errorf("step %d (%s): unexpected exit %d", i+1, name, step.Exit)
			}
		}
		order = append(order, name)
		if step.Placement == decision.Placement {
			pairs++
			keyAt = i + 1
		}
	}
	if got := strings.Join(order, " "); got != wantOrder {
		t.Errorf("step order %q, want %q", got, wantOrder)
	}
	if scenario == "two_frames" && frames != 2 {
		t.Errorf("ticket recorded by %d tasks, want gate and a", frames)
	}
	report, err := stats.LoadAdmissions(path, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := report.Check(); err != nil || report.Malformed != 0 {
		t.Errorf("balance=%v, malformed=%d", err, report.Malformed)
	}
	c2, u := report.Groups["C2"].Tickets, report.Groups["U"].Tickets
	if refused {
		if decision.Verdict != "refused" || report.Refused.Tickets != 1 || report.Admitted.Tickets != 0 || c2 != 0 || u != 0 || gate.StepID != "" {
			t.Errorf("refused gate: decision=%+v gate=%+v C2=%d U=%d", decision, gate.Placement, c2, u)
		}
		return
	}
	if decision.Verdict != "admitted" || decision.Placement != gate.Placement || report.Admitted.Tickets != 1 || report.Refused.Tickets != 0 {
		t.Errorf("decision=%+v gate=%+v admitted=%d refused=%d", decision, gate.Placement, report.Admitted.Tickets, report.Refused.Tickets)
	}
	if pairs != 1 || keyAt != first || c2 != 1 || u != 0 || report.Unlinked != 0 {
		t.Errorf("first=%d keyAt=%d pairs=%d C2=%d U=%d unlinked=%d, want one pair on first local step, C2=1 U=0", first, keyAt, pairs, c2, u, report.Unlinked)
	}
}

// Compare a gate admitted up front with a split gate that queues after A.
func TestGateAdmissionLocalTaskBeforeArgv(t *testing.T) {
	for _, c := range []struct{ name, gate, order string }{
		{"whole", "[{task: b}, [test, -s, go.mod]]", "b gate"},
		{"split_task", "[{task: a}, {task: b}, [test, -s, go.mod]]", "@a b gate"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var log bytes.Buffer
			r := gateAdmissionRunner(t, c.name, c.gate, gateHostTask, &log)
			defer r.Close()
			if err := r.Gate(t.Context()); err != nil {
				t.Fatalf("%v\n%s", err, log.String())
			}
			checkGateAdmission(t, c.name, c.order, false, false)
		})
	}
}

// A times out after GO and retries locally, or succeeds on the host in direct.
// B always runs here. Only the first local step can take the gate ticket.
func TestGateAdmissionRetry(t *testing.T) {
	for _, c := range []struct {
		name, gate                     string
		hostIndex, firstLocal, callers int
	}{
		{"later", "[{task: b}, {task: a}]", 1, 0, 2},
		{"first", "[{task: a}]", 0, 1, 1},
		{"deep", "[{task: wrapper}]", 0, 1, 1},
		{"direct", "[{task: a}, {task: b}]", 0, 1, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			scenario := "remote_retry_" + c.name
			if c.name == "direct" {
				scenario = "remote_direct"
			}
			var log bytes.Buffer
			r := gateAdmissionRunner(t, scenario, c.gate, gateHostTask, &log)
			defer r.Close()
			if err := r.Gate(t.Context()); err != nil {
				t.Fatalf("%v\n%s", err, log.String())
			}

			path, err := stats.Path()
			if err != nil {
				t.Fatal(err)
			}
			var gate struct {
				stats.Placement
				Verdict, Kind string
				Spans         []stats.WaitSpan `json:"wait_spans"`
			}
			dir := filepath.Dir(path)
			if err := json.Unmarshal([]byte(readTestFile(t, filepath.Join(dir, "admissions.jsonl"))), &gate); err != nil {
				t.Fatalf("want one decision: %v", err)
			}
			if gate.Verdict != "admitted" || gate.Kind != "testrepo:gate" || gate.StepID == "" || gate.Attempt != 1 || readGateRecord(t).Placement != gate.Placement {
				t.Fatalf("wrong gate ticket: %+v", gate)
			}
			steps := stepRecords(t)
			if len(steps) != c.hostIndex+2 {
				t.Fatalf("unexpected steps: %+v", steps)
			}
			for i, s := range steps {
				linked := s.Placement == gate.Placement || s.GatePlacement == gate.Placement
				if linked != (i == c.firstLocal) || (s.Host != "") != (i == c.hostIndex) {
					t.Errorf("step %d: host=%q placement=%+v gate=%+v, want ticket %+v only on step %d", i, s.Host, s.Placement, s.GatePlacement, gate.Placement, c.firstLocal)
				}
			}
			host, next := steps[c.hostIndex], steps[c.hostIndex+1]
			if host.StepID == "" || host.Attempt != 1 || host.WorkerStatus == nil || host.HostWaitEnd.IsZero() || host.Control == nil || !host.Control.Ready || host.Control.Answer != "GO" || host.Control.WriteFailed || next.Exit != 0 {
				t.Fatalf("expected READY/GO then local success: %+v", steps)
			}
			if c.name == "direct" {
				if !host.WorkerStatus.Started || host.Exit != 0 || host.StepID == next.StepID || next.Task != "b" {
					t.Fatal("successful host step and local task must be distinct")
				}
			} else {
				var broken stats.Placement
				if err := json.Unmarshal([]byte(readTestFile(t, filepath.Join(dir, "remote-broken.jsonl"))), &broken); err != nil {
					t.Fatal(err)
				}
				if broken != host.Placement || host.WorkerStatus.Started || host.WorkerStatus.Reason != "queue_timeout" || host.Exit != 125 || host.Step != next.Step || host.Task != next.Task {
					t.Fatalf("expected a retry of the timed out command: broken=%+v steps=%+v", broken, steps)
				}
				if next.StepID != host.StepID || next.Attempt != host.Attempt+1 {
					t.Errorf("attempt chain broken: %+v -> %+v", host.Placement, next.Placement)
				}
			}

			report, err := stats.LoadAdmissions(path, time.Time{}, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if err := report.Check(); err != nil || report.Malformed != 0 || report.Admitted.Tickets != 1 || report.Groups["C2"].Tickets != 1 || report.Groups["U"].Tickets != 0 || report.Unlinked != 0 {
				t.Errorf("gate accounting: %+v (%v)", report, err)
			}
			want := gateRetryWait(t, gate.Spans, host)
			t.Logf("host=%+v local=%+v gate=%+v C2=%d U=%d callers=%d wait=%s want=%s", host.Placement, next.Placement, gate.Placement, report.Groups["C2"].Tickets, report.Groups["U"].Tickets, report.CallerSteps, report.CallerWait, want)
			if report.CallerSteps != c.callers || report.UnknownBounds != 0 || report.CallerWait != want {
				t.Errorf("caller wait=%s over %d steps (%d unknown), want %s over %d steps", report.CallerWait, report.CallerSteps, report.UnknownBounds, want, c.callers)
			}
		})
	}
}

// Independently integrate the local spans. The worker's known millisecond
// follows them, so none of it can disappear into a local overlap.
func gateRetryWait(t *testing.T, spans []stats.WaitSpan, host stats.Record) time.Duration {
	t.Helper()
	start, err := time.Parse(time.RFC3339Nano, host.WorkerStatus.QueueAt)
	if err != nil {
		t.Fatal(err)
	}
	end, err := time.Parse(time.RFC3339Nano, host.WorkerStatus.QueueEnd)
	if err != nil || end.Sub(start) != time.Millisecond {
		t.Fatalf("worker fixture duration=%s (%v)", end.Sub(start), err)
	}
	slices.SortFunc(spans, func(a, b stats.WaitSpan) int { return a.Start.Compare(b.Start) })
	wait := time.Millisecond
	var high time.Time
	for _, span := range spans {
		if span.End.After(host.HostWaitEnd.Add(-time.Millisecond)) {
			t.Fatal("expected disjoint gate and worker intervals")
		}
		if high.After(span.Start) {
			span.Start = high
		}
		if span.End.After(span.Start) {
			wait += span.End.Sub(span.Start)
			high = span.End
		}
	}
	return wait
}
