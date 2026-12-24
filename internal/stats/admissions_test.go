package stats

import (
	"encoding/json"
	"fmt"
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
	return Record{Placement: Placement{id, n}, Run: "same", Time: decisionTime(end), Kind: KindStep, Task: "exec", Host: "pc", HostWaitEnd: decisionTime(end), WorkerStatus: &WorkerStatus{Reason: reason, Started: reason == "ok", QueueWaitMS: (end - start) * 1000, QueueAt: decisionTime(start).Format(time.RFC3339Nano), QueueEnd: decisionTime(end).Format(time.RFC3339Nano)}, HostWaits: []WaitSpan{interval("host", start, end)}}
}

func admissionSample(rows []admission, steps ...Record) AdmissionReport {
	ts := make(traces)
	for _, s := range steps {
		ts.record(placementStep{
			Placement: s.Placement, GatePlacement: s.GatePlacement, Kind: s.Kind, Task: s.Task, Time: s.Time, Here: s.Here,
			Host: s.Host, Control: s.Control, WorkerStatus: s.WorkerStatus, HostWaitEnd: s.HostWaitEnd,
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
	if got := admissionSample([]admission{a}).Replay; got.Displacement != 0 || got.Admitted != 1 || got.Errors != 0 {
		t.Fatalf("quiet [1,6) followed by service [6,8): %+v", got)
	}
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
		{entry: decisionTime(1), end: decisionTime(6), service: 5 * time.Second, refused: false},
		{entry: decisionTime(2), end: decisionTime(7), service: 1 * time.Second, refused: true},
		{entry: decisionTime(3), end: decisionTime(9), service: 2 * time.Second, refused: false},
		{entry: decisionTime(15), end: decisionTime(20), service: 5 * time.Second, refused: false},
	}
	if d := replayQueue(heads, time.Time{}).Displacement; d != 0 {
		t.Fatalf("unchanged replay displaced %s", d)
	}
	if d := replayQueue(heads, decisionTime(4)).Displacement; d != 5*time.Second {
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

func TestAdmissionControlGateFirstRetry(t *testing.T) {
	gate := ticket("gate", 1, interval("queue", 1, 6))
	gate.Kind = "projectA:gate"
	pc := hostStep("check", 1, "queue_timeout", 4, 9)
	local := localStep(ticket("check", 2), "pc path broken: queue_timeout")
	local.GatePlacement = gate.Placement
	write := admissionJournalWriter(t)
	write("admissions.jsonl", gate)
	path := write("stats.jsonl", pc, local)
	// The ticket selects the whole step, even across the window boundary.
	// [1,6) and [4,9) contribute eight seconds to one caller.
	r, err := LoadAdmissions(path, decisionTime(6), decisionTime(7))
	if err != nil || r.Groups["C2"].Queue != 5*time.Second || r.Unlinked != 0 || r.CallerSteps != 1 || r.CallerWait != 8*time.Second {
		t.Fatalf("first retry: %+v (%v)", r, err)
	}
	r, err = LoadAdmissions(path, decisionTime(7), time.Time{})
	if err != nil || r.CallerSteps != 0 || r.CallerWait != 0 {
		t.Fatalf("retry counted again at completion: %+v (%v)", r, err)
	}
	// The optional PC journal still joins by the original worker key.
	host := ticket("check", 1, interval("load", 20, 22))
	host.Verdict = "refused"
	pcPath := write("pc.jsonl", host)
	r, err = LoadAdmissionsWithPC(path, pcPath, time.Time{}, time.Time{})
	if err != nil || r.CallerSteps != 1 || r.CallerWait != 7*time.Second {
		t.Fatalf("worker bounds: %+v (%v)", r, err)
	}
	pc.HostWaitEnd = time.Time{}
	r = admissionSample([]admission{gate}, pc, local)
	if r.UnknownBounds != 1 || r.CallerSteps != 0 || r.CallerWait != 0 {
		t.Fatalf("missing worker receipt must exclude both waits: %+v", r)
	}
	r = admissionSample([]admission{gate}, pc, pc, local)
	if r.Groups["U"].Tickets != 1 || r.Unlinked != 1 || r.CallerSteps != 0 {
		t.Fatalf("ambiguous retry: %+v", r)
	}
}

func TestAdmissionControlLocalReasons(t *testing.T) {
	for _, tc := range []struct{ here, want string }{
		{"this machine would not make it wait", "B1"},
		{`"python3 -c print(1)" writes where it runs, and the host's files stay there`, "B2"},
		{`"go test -run Test/^case" names /^case`, "B3"},
		{"cache.files are local", "C4"},
		{"it runs outside a git work tree, and its Go module is not sent to the host: token.txt may hold keys, passwords or tokens", "C4"},
		{"report is a file", "C5"},
		{"remote: false", "C6"},
		{"here", "U"},
	} {
		if got := localGroup(tc.here, "projectA:exec:python3"); got != tc.want {
			t.Errorf("group for %q = %s, want %s", tc.here, got, tc.want)
		}
	}
}

func TestAdmissionActualPCBounds(t *testing.T) {
	local := ticket("race", 2, interval("queue", 10, 20))
	pc := hostStep("race", 1, "queue_timeout", 10, 20)
	// Old records located the wait at transport launch in second zero.
	pc.HostWaits = []WaitSpan{interval("host", 0, 10)}
	here := localStep(local, "here")
	r := admissionSample([]admission{local}, here, pc)
	if r.CallerWait != 10*time.Second || r.CallerSteps != 1 || r.UnknownBounds != 0 {
		t.Fatalf("overlap: %+v", r)
	}
	pc.WorkerStatus.QueueAt = ""
	r = admissionSample([]admission{local}, here, pc)
	if r.CallerWait != 0 || r.CallerSteps != 0 || r.UnknownBounds != 1 {
		t.Fatalf("incomplete status: %+v", r)
	}

	write := admissionJournalWriter(t)
	write("admissions.jsonl", local)
	path := write("stats.jsonl", here, pc)
	host := ticket("race", 1, interval("load", 10, 20))
	host.Verdict = "refused"
	wrong := ticket("race", 3, interval("queue", 0, 10))
	pcPath := write("pc.jsonl", host, wrong)
	read := func() AdmissionReport {
		t.Helper()
		r, err := LoadAdmissionsWithPC(path, pcPath, time.Time{}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := read(); r.CallerWait != 10*time.Second || r.CallerSteps != 1 || r.UnknownBounds != 0 {
		t.Fatalf("PC journal: %+v", r)
	}
	write("pc.jsonl", wrong)
	if r := read(); r.UnknownBounds != 1 || r.CallerSteps != 0 {
		t.Fatalf("wrong attempt: %+v", r)
	}
	write("pc.jsonl", host, host)
	if r := read(); r.UnknownBounds != 1 || r.CallerSteps != 0 {
		t.Fatalf("duplicate: %+v", r)
	}
}

func TestAdmissionReplayEvidence(t *testing.T) {
	a := ticket("head", 1, interval("load", 1, 6))
	b := ticket("second", 1, interval("queue", 2, 6), interval("load", 6, 8))
	replay := func() QueueReplay { return admissionSample([]admission{a, b}).Replay }
	if got := replay(); got.Displacement != 0 || got.Admitted != 2 || got.Errors != 0 {
		t.Fatalf("unchanged FIFO: %+v", got)
	}
	a.Waits["load"] = 6
	if got := replay(); got.Displacement != 2*time.Second {
		t.Fatalf("longer service must delay both decisions: %+v", got)
	}
	a.Waits["load"] = 5
	b.QueueAt = decisionTime(0)
	if got := replay(); got.Errors != 1 {
		t.Fatalf("arrival inversion: %+v", got)
	}
	b.QueueAt = decisionTime(9)
	if got := replay(); got.Errors != 1 || got.Admitted != 1 {
		t.Fatalf("decision before entry: %+v", got)
	}
	b.QueueAt = time.Time{}
	if got := replay(); got.Missing != 1 || got.Admitted != 1 {
		t.Fatalf("missing entry: %+v", got)
	}
}

func TestAdmissionQuietReplayOverlap(t *testing.T) {
	a := ticket("head", 1, interval("quiet", 1, 6), interval("load", 6, 8))
	b := ticket("behind", 1, interval("queue", 2, 8), interval("reserve", 8, 9))
	heads := []queueHead{a.head(), b.head()}
	for _, tc := range []struct{ busy, delay int64 }{{0, 0}, {4, 0}, {6, 0}, {7, 2}} {
		got := replayQueue(heads, decisionTime(tc.busy))
		if got.Displacement != time.Duration(tc.delay)*time.Second || got.Admitted != 2 || got.Errors != 0 {
			t.Fatalf("busy until %d: %+v", tc.busy, got)
		}
	}
	mid := ticket("paused", 1, interval("load", 1, 3), interval("quiet", 3, 5), interval("load", 5, 6), interval("quiet", 6, 9), interval("reserve", 9, 10))
	if r := admissionSample([]admission{mid}).Replay; r.Displacement != 0 || r.Admitted != 1 {
		t.Fatalf("repeated quiet during service: %+v", r)
	}
}

func TestAdmissionPCClockSkew(t *testing.T) {
	local := ticket("race", 2, interval("queue", 10, 20))
	for _, skew := range []int64{-10, 10} {
		pc := hostStep("race", 1, "queue_timeout", 10+skew, 20+skew)
		pc.HostWaitEnd = decisionTime(20)
		pc.Time = decisionTime(55) // end of transport is not the READY receipt
		check := func(source string, r AdmissionReport) {
			t.Helper()
			if r.CallerWait != 10*time.Second || r.CallerSteps != 1 || r.UnknownBounds != 0 {
				t.Fatalf("%s clock offset %d: %+v", source, skew, r)
			}
		}
		check("status", admissionSample([]admission{local}, localStep(local, "here"), pc))
		pc.HostWaitEnd = decisionTime(21)
		if r := admissionSample([]admission{local}, localStep(local, "here"), pc); r.CallerWait != 11*time.Second {
			t.Fatalf("one second of delivery delay should shift the overlap: %+v", r)
		}
		pc.HostWaitEnd = decisionTime(20)
		pc.WorkerStatus.QueueAt, pc.WorkerStatus.QueueEnd = "", ""
		check("duration", admissionSample([]admission{local}, localStep(local, "here"), pc))
		// The PC journal must supply its own duration, even when the
		// transport's measurement includes some additional time.
		pc.WorkerStatus.QueueWaitMS = 15000
		write := admissionJournalWriter(t)
		host := ticket("race", 1, interval("load", 10+skew, 20+skew))
		host.Verdict = "refused"
		write("admissions.jsonl", local)
		path := write("stats.jsonl", pc, localStep(local, "here"))
		pcPath := write("pc.jsonl", host)
		r, err := LoadAdmissionsWithPC(path, pcPath, time.Time{}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		check("journal", r)
		pc.HostWaitEnd = time.Time{}
		write("stats.jsonl", pc, localStep(local, "here"))
		r, err = LoadAdmissionsWithPC(path, pcPath, time.Time{}, time.Time{})
		if err != nil || r.UnknownBounds != 1 || r.CallerSteps != 0 || r.CallerWait != 0 {
			t.Fatalf("missing receipt: %+v (%v)", r, err)
		}
	}
}

func admissionJournalWriter(t *testing.T) func(string, ...any) string {
	t.Helper()
	dir := t.TempDir()
	return func(name string, rows ...any) string {
		t.Helper()
		path := filepath.Join(dir, name)
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, row := range rows {
			if err := json.NewEncoder(f).Encode(row); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
}

// Two worker attempts before the local winner: the gate link holds on attempt 3.
func TestAdmissionControlGateThirdAttempt(t *testing.T) {
	gate := ticket("gate", 1, interval("queue", 1, 4))
	gate.Kind = "projectA:gate"
	local := localStep(ticket("check", 3), "pc path broken: queue_timeout")
	local.GatePlacement = gate.Placement
	report := admissionSample([]admission{gate},
		hostStep("check", 1, "queue_timeout", 6, 7),
		hostStep("check", 2, "queue_timeout", 8, 9), local)
	if report.Groups["C2"].Tickets != 1 || report.Groups["U"].Tickets != 0 ||
		report.Unlinked != 0 || report.CallerSteps != 1 || report.CallerWait != 5*time.Second {
		t.Fatalf("two worker attempts before local winner: %+v", report)
	}
}

func TestRecentAdmissionWaitsSkipsMissingForecast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admissions.jsonl")
	now := time.Date(2026, 12, 24, 13, 6, 0, 0, time.UTC)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		_, err = f.WriteString(`{"time":"2026-12-24T13:00:00Z","verdict":"admitted","waited_s":` + fmt.Sprint(i) + `}` + "\n")
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := RecentAdmissionWaits(path, 5, now); ok || err != nil {
		t.Fatal("missing forecasts counted as zero cost")
	}
}

func TestRecentAdmissionWaitsSkipsMissingJournal(t *testing.T) {
	if _, _, ok, err := RecentAdmissionWaits(filepath.Join(t.TempDir(), "admissions.jsonl"), 5, time.Now()); ok || err != nil {
		t.Fatal("missing journal supplied a wait estimate")
	}
	if _, _, ok, err := RecentAdmissionWaits(t.TempDir(), 5, time.Now()); ok || err == nil {
		t.Fatalf("a journal that cannot be read: ok %v, error %v", ok, err)
	}
}
