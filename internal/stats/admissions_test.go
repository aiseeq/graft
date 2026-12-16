package stats

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func decisionTime(sec int64) time.Time { return time.Unix(sec, 0).UTC() }

func interval(why string, start, end int64) WaitSpan {
	return NewWaitSpan(decisionTime(start), decisionTime(end), why)
}

func ticket(id string, n int, spans ...WaitSpan) admission {
	a := admission{Placement: Placement{id, n}, Kind: "projectA:exec:go", Verdict: "admitted", Time: decisionTime(10), Waits: make(map[string]float64), Spans: spans}
	for _, s := range spans {
		a.Waits[s.Why] += s.End.Sub(s.Start).Seconds()
	}
	if len(spans) > 0 {
		a.QueueAt, a.Time = spans[0].Start, spans[len(spans)-1].End
		a.WaitedS = a.Time.Sub(a.QueueAt).Seconds()
	}
	return a
}

func localStep(a admission, here string) Record {
	return Record{Placement: a.Placement, Run: "same", Time: a.Time, Kind: KindStep, Task: "exec", Here: here}
}

func hostStep(id string, n int, reason string, start, end int64) Record {
	return Record{Placement: Placement{id, n}, Run: "same", Time: decisionTime(end), Kind: KindStep, Task: "exec", Host: "pc", WorkerStatus: &WorkerStatus{Reason: reason, Started: reason == "ok", QueueWaitMS: (end - start) * 1000}, HostWaits: []WaitSpan{interval("host", start, end)}}
}

func admissionSample(rows []admission, steps ...Record) AdmissionReport {
	ts := make(traces)
	for _, s := range steps {
		ts.record(placementStep{
			Placement: s.Placement, Kind: s.Kind, Task: s.Task, Time: s.Time, Here: s.Here,
			Host: s.Host, Control: s.Control, WorkerStatus: s.WorkerStatus, HostWaits: s.HostWaits,
		})
	}
	for _, a := range rows {
		if tr := ts.get(a.Placement); tr != nil {
			tr.tickets[a.Attempt] = true
		}
	}
	var r AdmissionReport
	r.summarize(rows, ts, time.Time{}, time.Time{})
	return r
}

func TestAdmissionControlGateLateTimeout(t *testing.T) {
	a := ticket("lex", 1, interval("queue", 1, 9))
	a.Kind = "projectA:check"
	gate := Record{Placement: a.Placement, Kind: KindTask, Task: GateTask, Run: "same", Here: "pc path broken: queue_timeout", PCSteps: 1}
	r := admissionSample([]admission{a}, localStep(a, ""), hostStep("vet", 1, "queue_timeout", 10, 190), gate)
	if r.Groups["C2"].Queue != 8*time.Second || r.Subtotal("A").Tickets != 0 || r.CallerWait != 8*time.Second {
		t.Fatalf("late vet changed local check: %+v", r)
	}
}

func TestAdmissionControlRetry(t *testing.T) {
	for _, tc := range []struct {
		reason string
		retry  bool
		want   string
	}{
		{"queue_timeout", true, "A1"}, {"queue_timeout", false, "A2"}, {"transfer", false, "A3"}, {"ok", false, "A3"},
	} {
		a := ticket("one", 2, interval("queue", 2, 10))
		steps := []Record{localStep(a, "here"), hostStep("one", 1, tc.reason, 0, 2)}
		if tc.retry {
			steps = append(steps, hostStep("one", 3, "cancelled", 5, 10))
		}
		r := admissionSample([]admission{a}, steps...)
		if r.Groups[tc.want].Queue != 8*time.Second {
			t.Errorf("%+v: %+v", tc, r)
		}
	}
}

func TestAdmissionControlQuiet(t *testing.T) {
	a := ticket("head", 1, interval("quiet", 1, 6), interval("load", 6, 8))
	b := ticket("behind", 1, interval("queue", 1, 9))
	r := admissionSample([]admission{b, a}, localStep(a, "remote: false"), localStep(b, "here"))
	v := r.Groups["C6"]
	if v.Behind != 2*time.Second || v.Quiet != 5*time.Second || v.Wait != 7*time.Second || v.Queue != 0 || r.Admitted.Queue != 8*time.Second || r.CallerWait != 15*time.Second {
		t.Fatalf("quiet mixed with queue or head: %+v", r)
	}
}

func TestAdmissionControlRepeatedRun(t *testing.T) {
	a := ticket("first", 1, interval("queue", 0, 10))
	b := ticket("second", 1, interval("queue", 7, 10))
	r := admissionSample([]admission{a, b}, localStep(b, "uses the test database"), localStep(a, "GRAFT_HEAVY=local (--local)"))
	if r.Groups["C1"].Queue != 10*time.Second || r.Groups["C3"].Queue != 3*time.Second || r.CallerWait != 13*time.Second || r.CallerSteps != 2 {
		t.Fatalf("distinct steps with same run: %+v", r)
	}
}

func TestAdmissionControlUnmatched(t *testing.T) {
	a := ticket("orphan", 1, interval("queue", 1, 2))
	b := ticket("", 0, interval("queue", 2, 4))
	c := ticket("duplicate", 1, interval("queue", 4, 8))
	wrong := localStep(a, "GRAFT_HEAVY=local")
	wrong.Attempt++
	double := localStep(c, "uses the test database")
	r := admissionSample([]admission{a, b, c}, wrong, localStep(b, "GRAFT_HEAVY=local"), double, double)
	if r.Groups["U"].Tickets != 3 || r.Groups["U"].Queue != 7*time.Second || r.Unlinked != 3 || r.CallerSteps != 0 || r.Check() != nil {
		t.Fatalf("orphan or ambiguous ticket: %+v", r)
	}
}

func TestAdmissionControlBalance(t *testing.T) {
	a := ticket("admitted", 1, interval("queue", 1, 4), interval("reserve", 4, 6))
	b := ticket("withdrawn", 2, interval("queue", 2, 6))
	b.Verdict = "withdrawn"
	c := ticket("refused", 1, interval("queue", 3, 4))
	c.Verdict = "refused"
	r := admissionSample([]admission{a, b, c}, localStep(a, "price probe here"), hostStep("withdrawn", 1, "queue_timeout", 0, 2), hostStep("withdrawn", 3, "ok", 3, 6))
	if err := r.Check(); err != nil || r.Admitted.Wait != 5*time.Second || r.Withdrawn.Queue != 4*time.Second || r.Refused.Queue != time.Second || r.Groups["B1"].Tickets != 1 || r.CallerWait != 12*time.Second {
		t.Fatalf("wrong partition: %+v, %v", r, err)
	}
	delete(r.Groups, "B1")
	if err := r.Check(); err == nil || !strings.Contains(err.Error(), "tickets +1, queue 3s, wait 5s") {
		t.Fatalf("missing delta: %v", err)
	}
}

func TestAdmissionControlReplay(t *testing.T) {
	heads := []queueHead{
		{decisionTime(1), decisionTime(6), false},
		{decisionTime(2), decisionTime(7), true},
		{decisionTime(3), decisionTime(9), false},
		{decisionTime(15), decisionTime(20), false},
	}
	if d := replayQueue(heads, time.Time{}); d != 0 {
		t.Fatalf("unchanged replay displaced %s", d)
	}
	if d := replayQueue(heads, decisionTime(4)); d != 5*time.Second {
		t.Fatalf("displacement %s, want 3s + 2s and an idle gap", d)
	}
}

func TestAdmissionControlCallerUnion(t *testing.T) {
	a := ticket("race", 2, interval("queue", 3, 7), interval("queue", 10, 15))
	r := admissionSample([]admission{a}, localStep(a, "here"), hostStep("race", 1, "queue_timeout", 0, 3), hostStep("race", 3, "queue_timeout", 5, 8), hostStep("race", 4, "cancelled", 11, 13), hostStep("other", 1, "ok", 2, 6))
	// The race costs [0,8) and [10,15). A different caller pays 4s.
	if r.CallerWait != 17*time.Second || r.CallerSteps != 2 {
		t.Fatalf("overlap or pause lost: %+v", r)
	}
}

func TestAdmissionControlRotations(t *testing.T) {
	dir := t.TempDir()
	write := func(file string, v any) {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := ticket("selected", 2, interval("queue", 2, 10))
	late := localStep(a, "here")
	late.Time = decisionTime(40)
	write("admissions.jsonl.1", a)
	write("admissions.jsonl", ticket("excluded", 1, interval("queue", 9, 11)))
	write("stats.jsonl.1", hostStep("selected", 1, "queue_timeout", 0, 2))
	write("stats.jsonl", late)
	write("remote-broken.jsonl", map[string]any{"step_id": "selected", "attempt": 3, "reason": "run could not start"})
	r, err := LoadAdmissions(filepath.Join(dir, "stats.jsonl"), decisionTime(10), decisionTime(11))
	if err != nil || r.Groups["A1"].Tickets != 1 || r.Admitted.Tickets != 1 || r.CallerWait != 10*time.Second || r.Malformed != 0 {
		t.Fatalf("window and rotations: %+v, %v", r, err)
	}
}

func TestAdmissionControlPartialAttempts(t *testing.T) {
	a := ticket("missing", 2, interval("queue", 3, 9))
	b := ticket("gap", 2, interval("queue", 4, 10))
	r := admissionSample([]admission{a, b}, localStep(a, "here"), localStep(b, "here"), hostStep("gap", 1, "queue_timeout", 0, 4), hostStep("gap", 4, "cancelled", 7, 10))
	if r.Groups["U"].Tickets != 2 || r.Unlinked != 2 || r.CallerSteps != 0 {
		t.Fatalf("incomplete attempts were credited: %+v", r)
	}
}

func TestAdmissionControlGateFallbackWithoutAnotherTicket(t *testing.T) {
	a := ticket("local", 1, interval("queue", 0, 3))
	a.Kind = "projectA:gate"
	later := localStep(ticket("later", 2), "pc path broken: queue_timeout")
	r := admissionSample([]admission{a}, localStep(a, "here"), hostStep("later", 1, "queue_timeout", 5, 10), later)
	if r.Groups["C2"].Tickets != 1 || r.Subtotal("A").Tickets != 0 || r.CallerWait != 8*time.Second || r.CallerSteps != 2 {
		t.Fatalf("later host wait should count for its own step: %+v", r)
	}
}

func TestAdmissionControlLocalReasons(t *testing.T) {
	for _, tc := range []struct{ here, want string }{
		{"this machine would not make it wait", "B1"},
		{`"python3 -c print(1)" writes where it runs, and the host's files stay there`, "B2"},
		{`"go test -run Test/^case" names /^case`, "B3"},
		{"cache.files are local", "C4"},
		{"report is a file", "C5"},
		{"remote: false", "C6"},
		{"here", "U"},
	} {
		if got := localGroup(tc.here, "projectA:exec:python3"); got != tc.want {
			t.Errorf("group for %q = %s, want %s", tc.here, got, tc.want)
		}
	}
}
