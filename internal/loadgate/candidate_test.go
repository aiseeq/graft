package loadgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
)

func TestAdmissionCountsCandidateBesideLiveReserve(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 11)
	setLoadavg(t, 10)
	path := filepath.Join(t.TempDir(), "load.lock")
	release := admitOne(t, path, .5)
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, err := WaitWithSettle(ctx, "candidate", "projectA:candidate", nil, testLoad, path, "", 0, 2, io.Discard, "")
	if err == nil {
		t.Fatal("candidate passed at LA1 10 + unseen reserve 0.5 + candidate 2, limit 11")
	}
	last := lastWaitRecord(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	if last.Verdict != "wait" || field(last.Limit) != 11 || field(last.Candidate) != 2 || field(last.LiveReserve) != .5 || field(last.Unseen) < .49 || field(last.LA1) != 10 {
		t.Fatalf("recorded rejected decision = %+v", last)
	}
}

func TestExitHatchAdmissionCountsCandidate(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 12)
	setLoadavg(t, 11.5)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, err := WaitWithSettle(ctx, "candidate", "projectA:candidate", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), "", 0, 2.5, io.Discard, "")
	if err == nil {
		t.Fatal("candidate passed exit hatch at la1 11.5 + candidate 2.5, limit 12, before its three-minute deadline")
	}
}

func TestAdmissionExitHatchWithoutOurReserves(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 11)
	setLoadavg(t, 10)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, release, err := WaitWithSettle(ctx, "oversized", "projectA:oversized", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), "", 0, 30, io.Discard, "")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	last := lines[len(lines)-1]
	if last.Verdict != "admitted" || !last.ExitHatch || field(last.LA1) != 10 || field(last.Runnable) != 1 || field(last.Limit) != 11 || field(last.Unseen) != 0 || field(last.LiveReserve) != 0 || field(last.Candidate) != 30 || field(last.CandidateCapped) != 0 {
		t.Fatalf("exit-hatch decision = %+v", last)
	}
}

func TestAdmissionCountsCandidateAndBlocksAtEquality(t *testing.T) {
	for _, tc := range []struct {
		name      string
		candidate float64
		wantWait  bool
	}{
		{name: "below", candidate: 1.5},
		{name: "equal", candidate: 2, wantWait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRunnable, _, _ := fakeMachine(t)
			setRunnable(1)
			setRunnableLimit(t, 11)
			setLoadavg(t, 7)
			path := filepath.Join(t.TempDir(), "load.lock")
			release := admitOne(t, path, 2)
			defer release()
			setAdmissionFuture(t, path)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
			defer cancel()
			_, _, err := WaitWithSettle(ctx, "candidate", "projectA:candidate", nil, testLoad, path, "", 0, tc.candidate, io.Discard, "")
			if (err != nil) != tc.wantWait {
				t.Fatalf("candidate %.1f: err = %v, wantWait %v", tc.candidate, err, tc.wantWait)
			}
			if !tc.wantWait {
				return
			}
			last := lastWaitRecord(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
			if field(last.Candidate) != 2 || field(last.Unseen) < 1.99 || field(last.Limit) != 11 || math.Abs(field(last.LA1)-7) > .01 {
				t.Fatalf("equality decision = %+v", last)
			}
		})
	}
}

func TestReviewOversizedStarvation(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 11)
	setLoadavg(t, 0)
	path := filepath.Join(t.TempDir(), "load.lock")
	release := admitOne(t, path, .5)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, candidateRelease, err := WaitWithSettle(ctx, "oversized", "projectA:oversized", nil, testLoad, path, "", 0, 11, io.Discard, "")
	if err != nil {
		t.Fatalf("oversized candidate starved beside a small live task: %v", err)
	}
	defer candidateRelease()
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	last := lines[len(lines)-1]
	if field(last.Candidate) != 11 || field(last.CandidateCapped) != 0 || last.ExitHatch {
		t.Fatalf("oversized admission record = %+v", last)
	}
}

func TestExitHatchCandidateNeedsThreeMinutesAtFiveSeconds(t *testing.T) {
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.runnable, m.runnableLimit, m.runnableKnown = 1, 12, true
	m.avg1, m.avg1Known = 11.5, true
	m.candidate, m.candidateKnown = 2.5, true
	m.l.Poll = 5 * time.Second
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	m.decision.Candidate = new(m.candidate)
	m.decision.CandidateCapped = new(m.candidate)
	if b := m.exitHatchBusy(2.5, 0); b.why != WhyReserve || !m.exitHatchSince.Equal(now) {
		t.Fatalf("candidate at first sample = %+v since=%s", b, m.exitHatchSince)
	}
	for range 35 {
		now = now.Add(5 * time.Second)
		if b := m.exitHatchBusy(2.5, 0); b.why != WhyReserve || m.exitHatchAfter {
			t.Fatalf("candidate at %s = %+v, after=%v; want wait before 3 minutes", now.Sub(m.exitHatchSince), b, m.exitHatchAfter)
		}
	}
	if now.Sub(m.exitHatchSince) != 175*time.Second {
		t.Fatalf("series before three minutes: elapsed=%s", now.Sub(m.exitHatchSince))
	}
	now = now.Add(5 * time.Second)
	if b := m.exitHatchBusy(2.5, 0); b.why != "" || !m.exitHatchAfter {
		t.Fatalf("candidate at 3 minutes = %+v, after=%v; want admission", b, m.exitHatchAfter)
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m.recordAdmitted(Admission{}, false)
	path := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl")
	lines := readAdmissionLines(t, path)
	if len(lines) != 1 || !lines[0].ExitHatchAfter || field(lines[0].Candidate) != 2.5 {
		t.Fatalf("persisted timed admission = %+v", lines)
	}
	rec := m.admissionRecord(false)
	if !rec.ExitHatch || !rec.ExitHatchAfter || rec.Candidate == nil || *rec.Candidate != 2.5 {
		t.Fatalf("timed admission record = %+v", rec)
	}
}

func TestExitHatchResetReasonsAreRecorded(t *testing.T) {
	fakeMachine(t)
	setRunnableLimit(t, 12)
	start := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	t.Run("runnable_limit_unknown", func(t *testing.T) {
		m, path, _ := hatchResetMachine(t, start)
		m.runnableLimit = 0
		if _, err := m.reservesBusy(path); err != nil {
			t.Fatal(err)
		}
		checkHatchResetRecord(t, start, "runnable_limit_unknown", 17, nil, false)
	})
	t.Run("unmeasured_reserve", func(t *testing.T) {
		m, path, _ := hatchResetMachine(t, start)
		data, _ := json.Marshal(reserveData{Cores: 1, Admitted: time.Now().Format(time.RFC3339Nano), Task: "projectA:PROJ-123"})
		release, err := lock.Reserve(filepath.Dir(path), admittedPattern(path), data)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if _, err := m.reservesBusy(path); err != nil {
			t.Fatal(err)
		}
		checkHatchResetRecord(t, start, "unmeasured_reserve", 17, nil, false)
	})
	t.Run("live_reserve", func(t *testing.T) {
		m, path, _ := hatchResetMachine(t, start)
		data, _ := json.Marshal(reserveData{Cores: 1})
		release, err := lock.Reserve(filepath.Dir(path), filepath.Base(path)+".*.reserve", data)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if _, err := m.reservesBusy(path); err != nil {
			t.Fatal(err)
		}
		checkHatchResetRecord(t, start, "live_reserve", 17, nil, false)
	})
	for _, reason := range []string{"runnable_unknown", "la1_unknown", "la1_unseen", "fits", "gap"} {
		t.Run(reason, func(t *testing.T) {
			m, _, now := hatchResetMachine(t, start)
			m.runnable, m.runnableLimit, m.runnableKnown = 1, 12, true
			m.avg1, m.avg1Known = 11.5, true
			gap := (*float64)(nil)
			wantLength := float64(17)
			switch reason {
			case "runnable_unknown":
				m.runnableKnown = false
			case "la1_unknown":
				m.avg1Known = false
			case "la1_unseen":
				m.avg1 = 12
			case "fits":
				m.avg1 = 1
			case "gap":
				late := now.Add(4 * time.Minute)
				m.now = func() time.Time { return late }
				gapSeconds := late.Sub(now).Seconds()
				gap = &gapSeconds
			}
			m.exitHatchBusy(2.5, 0)
			checkHatchResetRecord(t, start, reason, wantLength, gap, false)
		})
	}
	t.Run("handover", func(t *testing.T) {
		m, path, now := hatchResetMachine(t, start)
		holder, err := lock.TryAcquire(path, "projectA:blocker")
		if err != nil || holder == nil {
			t.Fatalf("lock holder: %v", err)
		}
		ticket, err := lock.JoinFIFO(context.Background(), path, "projectA:candidate", false)
		if err != nil {
			_ = holder.Release()
			t.Fatal(err)
		}
		m.seat = &seat{holder: "projectA:candidate", loadPath: path, loadTicket: ticket, log: io.Discard}
		late := now.Add(4 * time.Minute)
		m.now = func() time.Time { return late }
		go func() { time.Sleep(20 * time.Millisecond); _ = holder.Release() }()
		mark := now
		p := &Priority{For: "deploy", Unlimited: true}
		if err := m.resumeSeat(context.Background(), p, &mark, WhyReserve); err != nil {
			t.Fatal(err)
		}
		defer m.seat.close()
		gapSeconds := late.Sub(now).Seconds()
		checkHatchResetRecord(t, start, "handover", 17, &gapSeconds, true)
	})
}

func hatchResetMachine(t *testing.T, start time.Time) (*machine, string, time.Time) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.runnableLimit = 12
	now := start.Add(17 * time.Second)
	m.now = func() time.Time { return now }
	m.exitHatch = true
	m.exitHatchSince = start
	m.exitHatchLast = now
	path := filepath.Join(t.TempDir(), "load.lock")
	return m, path, now
}

func checkHatchResetRecord(t *testing.T, start time.Time, reason string, length float64, gap *float64, priority bool) {
	t.Helper()
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	if len(lines) != 1 {
		t.Fatalf("reset rows = %d, want exactly one: %+v", len(lines), lines)
	}
	rec := lines[0]
	if rec.Verdict != "hatch_reset" || rec.Why != reason || rec.ExitHatchReset != reason {
		t.Fatalf("reset record = %+v; want %q", rec, reason)
	}
	if rec.ExitHatchSeriesS == nil || *rec.ExitHatchSeriesS != length {
		t.Fatalf("series length = %v; want %g seconds", rec.ExitHatchSeriesS, length)
	}
	if rec.ExitHatchSince == nil || !rec.ExitHatchSince.Equal(start) {
		t.Fatalf("series start = %v; want %s", rec.ExitHatchSince, start)
	}
	if (rec.ExitHatchGapS == nil) != (gap == nil) || gap != nil && *rec.ExitHatchGapS != *gap {
		t.Fatalf("gap length = %v; want %v", rec.ExitHatchGapS, gap)
	}
	if rec.Priority != priority {
		t.Fatalf("priority = %t; want %t", rec.Priority, priority)
	}
}

func TestExitHatchWaitRecordIncludesSeriesStart(t *testing.T) {
	fakeMachine(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	start := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m.recordWait(context.Background(), busyness{why: WhyReserve, text: "candidate blocked by reserve", key: "reserve_blocked"}, false)
	m.exitHatchSince = start
	m.recordWait(context.Background(), busyness{why: WhyReserve, text: "candidate does not fit", key: reasonCandidateDoesNotFit}, false)
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	if len(lines) != 2 || lines[1].ExitHatchSince == nil || !lines[1].ExitHatchSince.Equal(start) {
		t.Fatalf("wait records = %+v; want a new same-measure row with series start %s", lines, start)
	}
}

func TestQueueTicketStoresLatestWaitDecision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := lock.JoinFIFO(context.Background(), path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	candidate := 2.5
	since := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m := newMachine(testLoad, io.Discard, "build", "projectA:exec")
	m.candidate, m.candidateKnown, m.exitHatchSince = candidate, true, since
	m.seat = &seat{loadTicket: ticket}
	m.recordQueueWait(context.Background(), busyness{why: WhyReserve, text: "candidate blocked by reserve"})
	items, err := lock.QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 {
		t.Fatalf("QueueDetails = %+v, %v", items, err)
	}
	got := items[0].State
	if got == nil || got.Profile != m.kind || got.Candidate == nil || *got.Candidate != candidate || got.Reason != WhyReserve || got.ReasonText != "candidate blocked by reserve" || got.ExitHatchSince == nil || !got.ExitHatchSince.Equal(since) {
		t.Fatalf("ticket state = %+v", got)
	}
	m.recordQueueWait(context.Background(), busyness{why: WhyIO, text: "disk pressure"})
	items, err = lock.QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 || items[0].State.Reason != WhyIO {
		t.Fatalf("updated ticket state = %+v, %v", items, err)
	}
	m.recordQueueWait(context.Background(), busyness{})
	items, err = lock.QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 || items[0].State.Reason != "" || items[0].State.ReasonText != "" || items[0].State.ExitHatchSince != nil {
		t.Fatalf("admitted head retained a wait state: %+v, %v", items, err)
	}
}

func TestPriorityWaitNamesLiveAdmissions(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 7)
	setLoadavg(t, 1)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Now().Format(time.RFC3339Nano)
	pastLoad := ".graft.yaml past_load: tl abc12345:1"
	releasePriority1 := putAdmissionRecord(t, path, reserveData{Cores: 2, Rate: 2, EMA: 2, At: now, Admitted: now, Task: "projectA:exec:bash", Priority: true, PastLoad: pastLoad})
	defer releasePriority1()
	releasePriority2 := putAdmissionRecord(t, path, reserveData{Cores: 2, Rate: 2, EMA: 2, At: now, Admitted: time.Now().Add(time.Second).Format(time.RFC3339Nano), Task: "projectA:exec:bash", Priority: true, PastLoad: pastLoad})
	defer releasePriority2()
	ordinaryAdmitted := time.Now().Add(-time.Second).Format(time.RFC3339Nano)
	releaseOrdinary := putAdmissionRecord(t, path, reserveData{Cores: 1, Rate: 1, EMA: 1, At: now, Admitted: ordinaryAdmitted, Task: "ordinary:exec:test"})
	defer releaseOrdinary()
	releaseReserve, err := lock.Reserve(filepath.Dir(path), filepath.Base(path)+".*.reserve", mustJSON(t, reserveData{Cores: 2.5, Admitted: now, Task: "projectA:gate", Priority: true, PastLoad: pastLoad}))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseReserve()
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	m.candidate, m.candidateKnown = 3.5, true
	got, err := m.measureOrReserve(context.Background(), true, path)
	want := "runnable 1 plus 2.5 of the live reserves plus 3.5 of this task reaches 7; priority admissions running: projectA:exec:bash ×2, projectA:gate (past_load: tl abc12345:1)"
	if err != nil || got.text != want {
		t.Fatalf("wait text = %q, %v; want %q", got.text, err, want)
	}
	plain := busyness{why: WhyReserve, text: "candidate does not fit"}
	got, err = m.namePriorityWait(filepath.Join(t.TempDir(), "load.lock"), plain)
	if err != nil || got.text != plain.text {
		t.Fatalf("wait without priority = %q, %v; want unchanged %q", got.text, err, plain.text)
	}
}

func TestPriorityWaitNamesOldAdmissionOnLoad(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 23)
	setLoadavg(t, 29)
	path := filepath.Join(t.TempDir(), "load.lock")
	old := time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	release := putAdmissionRecord(t, path, reserveData{
		Cores: 2, Rate: 2, EMA: 2, At: old, Admitted: old,
		Task: "projectA:exec:old", Priority: true, PastLoad: ".graft.yaml past_load: tl abc12345:1",
	})
	defer release()
	unseen, err := unseenAdmittedCores(path, func(time.Time) float64 { return 0 })
	if err != nil || unseen != 0 {
		t.Fatalf("old admission unseen cores = %v, %v; want 0", unseen, err)
	}

	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	m.candidate, m.candidateKnown = 1, true
	got, err := m.measureOrReserve(context.Background(), true, path)
	want := "load average 1m 29.00 is at or above 23 (pressure.yaml runnable); priority admissions running: projectA:exec:old (past_load: tl abc12345:1)"
	if err != nil || got.why != WhyLoad || got.text != want {
		t.Fatalf("load wait = %+v, %v; want text %q", got, err, want)
	}
}

func TestOldAdmissionRecordReadsAsOrdinary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	release, err := lock.Reserve(filepath.Dir(path), admittedPattern(path), []byte(`{"cores":1,"admitted":"2026-12-04T00:00:00Z","task":"legacy"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	files, err := lock.LiveDataRaw(filepath.Dir(path), admittedPattern(path))
	if err != nil {
		t.Fatal(err)
	}
	byAdmission, err := admittedEstimates(files)
	if err != nil {
		t.Fatal(err)
	}
	for _, estimate := range byAdmission {
		if estimate.priority {
			t.Fatalf("legacy record became priority: %+v", estimate)
		}
	}
}

func TestPriorityWaitDeduplicatesAdmissionAndReserve(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	identity := admissionIdentity{priority: true, pastLoad: ".graft.yaml past_load: tl abc12345:1"}
	first, err := startAdmission(path, "projectA:gate", 1, time.Hour, io.Discard, true, identity)
	if err != nil {
		t.Fatal(err)
	}
	defer first.release()
	first.start()

	wait := busyness{why: WhyReserve, text: "waiting"}
	got, err := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate").namePriorityWait(path, wait)
	want := "waiting; priority admissions running: projectA:gate (past_load: tl abc12345:1)"
	if err != nil || got.text != want {
		t.Fatalf("wait with one admission = %q, %v; want %q", got.text, err, want)
	}

	second, err := startAdmission(path, "projectA:gate", 1, time.Hour, io.Discard, true, identity)
	if err != nil {
		t.Fatal(err)
	}
	defer second.release()
	got, err = newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate").namePriorityWait(path, wait)
	want = "waiting; priority admissions running: projectA:gate ×2 (past_load: tl abc12345:1)"
	if err != nil || got.text != want {
		t.Fatalf("wait with two admissions = %q, %v; want %q", got.text, err, want)
	}
}

func TestPriorityWaitNamesResumingAdmissionOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	// A resume writes the new admitted record before it removes the old one.
	for _, admitted := range []string{"2026-01-01T10:00:00Z", "2026-01-01T10:05:00Z"} {
		a := &admittedRecord{dir: filepath.Dir(path), pattern: admittedPattern(path), name: "projectA:gate", cores: 1, priority: true, pastLoad: ".graft.yaml past_load: tl abc12345:1", admissionID: "2026-01-01T10:00:00Z", admitted: admitted}
		rel, err := a.write(a.data(false), "admitted task")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rel() }()
	}
	got, err := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate").namePriorityWait(path, busyness{why: WhyReserve, text: "waiting"})
	want := "waiting; priority admissions running: projectA:gate (past_load: tl abc12345:1)"
	if err != nil || got.text != want {
		t.Fatalf("wait during a resume = %q, %v; want %q", got.text, err, want)
	}
}

func TestUnseenCoresCountResumingAdmissionOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	// During resume both files exist briefly: the new record is written before
	// the waiting record is removed. They are still one admission.
	for _, admitted := range []string{"2026-01-01T10:00:00Z", "2026-01-01T10:05:00Z"} {
		a := &admittedRecord{dir: filepath.Dir(path), pattern: admittedPattern(path), name: "projectA:gate", cores: 2, admissionID: "stable-admission-id", admitted: admitted}
		rel, err := a.write(a.data(false), "admitted task")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rel() }()
	}
	cores, err := unseenAdmittedCores(path, func(time.Time) float64 { return 1 })
	if err != nil || cores != 2 {
		t.Fatalf("unseen admitted cores during resume = %v, %v; want one 2-core admission", cores, err)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestQueueTicketStoresReserveExplanation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := lock.JoinFIFO(context.Background(), path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	m := newMachine(testLoad, io.Discard, "build", "projectA:exec")
	m.seat = &seat{loadTicket: ticket}
	first := "candidate 2.5 does not fit without reserves"
	second := "runnable 10 plus 1.0 of live reserves reaches 11"
	m.recordQueueWait(context.Background(), busyness{why: WhyReserve, text: first})
	items, err := lock.QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 || items[0].State == nil || items[0].State.ReasonText != first {
		t.Fatalf("queue state for %q = %+v, %v", first, items, err)
	}
	m.recordQueueWait(context.Background(), busyness{why: WhyReserve, text: second})
	items, err = lock.QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 || items[0].State == nil || items[0].State.ReasonText != first {
		t.Fatalf("text-only update within throttle interval changed queue state: %+v, %v", items, err)
	}
}

func TestQueueTicketThrottlesTextOnlyStateChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := lock.JoinFIFO(context.Background(), path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	m := newMachine(testLoad, io.Discard, "build", "projectA:exec")
	m.candidate, m.candidateKnown = 2.5, true
	m.seat = &seat{loadTicket: ticket}
	m.recordQueueWait(context.Background(), busyness{why: WhyReserve, text: "candidate 2.5 blocked by reserve 1"})
	stateFiles, err := filepath.Glob(path + ".queue.*.lticket.state")
	if err != nil || len(stateFiles) != 1 {
		t.Fatalf("queue state files = %v, %v", stateFiles, err)
	}
	statePath := stateFiles[0]
	firstInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	m.recordQueueWait(context.Background(), busyness{why: WhyReserve, text: "candidate 2.5 blocked by reserve 1.1"})
	secondInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(firstInfo, secondInfo) {
		t.Fatal("text-only queue state change rewrote sidecar within 30 seconds")
	}
	m.recordQueueWait(context.Background(), busyness{why: WhyLoad, text: "load pressure 9"})
	thirdInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(secondInfo, thirdInfo) {
		t.Fatal("queue state category change did not rewrite sidecar")
	}
}

func TestExitHatchPollChangeDoesNotRestartThreeMinuteTimer(t *testing.T) {
	fakeMachine(t)
	setRunnableLimit(t, 12)
	for _, initialPoll := range []time.Duration{10 * time.Millisecond, time.Second} {
		t.Run(initialPoll.String(), func(t *testing.T) {
			m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
			m.runnableLimit = 12
			m.candidate, m.candidateKnown = 2.5, true
			m.l.Poll = initialPoll
			start := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
			now := start
			m.now = func() time.Time { return now }
			meter := &pollChangeMeter{now: &now, start: start, machine: m, changeAfter: 10 * time.Second}
			m.meter = meter
			m.sleep = func(_ context.Context, d time.Duration) error {
				now = now.Add(d)
				return nil
			}
			if err := m.admitWithReserves(context.Background(), nil, filepath.Join(t.TempDir(), "load.lock")); err != nil {
				t.Fatalf("poll changed from %s: %v", initialPoll, err)
			}
			elapsed := now.Sub(start)
			if elapsed < exitHatchDelay || elapsed > exitHatchDelay+5*time.Second || !m.exitHatchAfter {
				t.Fatalf("poll changed from %s, admitted after %s (%d readings); want 3:00–3:05", initialPoll, elapsed, meter.n)
			}
		})
	}
}

func TestExitHatchUnknownCPUMeasurementResetsReadings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		skipped error
	}{
		{name: "unknown la1", skipped: pressure.ErrNoLoadAvg},
		{name: "unknown runnable", skipped: pressure.ErrNoRunnable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeMachine(t)
			m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
			m.runnable, m.runnableLimit, m.runnableKnown = 1, 12, true
			m.avg1, m.avg1Known = 11.5, true
			m.candidate, m.candidateKnown = 2.5, true
			m.l.Poll = 5 * time.Second
			now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
			m.now = func() time.Time { return now }
			for range 3 {
				m.exitHatchBusy(2.5, 0)
				now = now.Add(5 * time.Second)
			}
			runnable := 1
			if tc.name == "unknown la1" {
				runnable = 11
			}
			m.recordLoadDecision(pressure.Verdict{Load: pressure.Load{Runnable: runnable, Avg1: 11.5, Threads: 22}, Skipped: []error{tc.skipped}})
			m.runnableLimit = 12
			b, err := m.reservesBusy(filepath.Join(t.TempDir(), "load.lock"))
			if err != nil || b.why != WhyReserve || !m.exitHatchSince.IsZero() || m.exitHatchAfter {
				t.Fatalf("unknown CPU sample = %+v since=%s after=%t err=%v; want blocked and reset", b, m.exitHatchSince, m.exitHatchAfter, err)
			}
		})
	}
}

func TestAdmissionUnknownLA1DoesNotFitOnRunnableAlone(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(10) // the fake /proc/stat adds the measurement process itself
	setRunnableLimit(t, 12)
	if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
		t.Fatal(err)
	}
	m := newMachine(testLoad, io.Discard, "unknown-la1", "projectA:unknown-la1")
	m.candidate, m.candidateKnown = .5, true
	m.sleep = func(context.Context, time.Duration) error { return context.Canceled }
	err := m.admitWithReserves(context.Background(), nil, filepath.Join(t.TempDir(), "load.lock"))
	if !errors.Is(err, context.Canceled) || !m.exitHatch || m.exitHatchAfter || !m.exitHatchSince.IsZero() || !m.runnableKnown || m.runnable+m.candidate >= m.runnableLimit {
		t.Fatalf("unknown-la1 admission err=%v hatch=%t after=%t since=%s runnable=%.1f candidate=%.1f limit=%.1f known=%t; runnable+candidate must fit, but unknown la1 must keep it waiting", err, m.exitHatch, m.exitHatchAfter, m.exitHatchSince, m.runnable, m.candidate, m.runnableLimit, m.runnableKnown)
	}
}

func TestExitHatchThreeMinuteFloorAtLongPoll(t *testing.T) {
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.runnable, m.runnableLimit, m.runnableKnown = 1, 12, true
	m.avg1, m.avg1Known = 11.5, true
	m.l.Poll = 3 * time.Minute
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	if b := m.exitHatchBusy(2.5, 0); b.why != WhyReserve || !m.exitHatchSince.Equal(now) {
		t.Fatalf("first reading at 3-minute poll = %+v since=%s; want wait for elapsed floor", b, m.exitHatchSince)
	}
	now = now.Add(3 * time.Minute)
	if b := m.exitHatchBusy(2.5, 0); b.why != "" || !m.exitHatchAfter {
		t.Fatalf("second reading at 3 minutes = %+v after=%t; want admission", b, m.exitHatchAfter)
	}
}

func TestExitHatchTimerResetsWhenBaselineFailsOrCandidateFits(t *testing.T) {
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.runnable, m.runnableLimit, m.runnableKnown = 1, 13, true
	m.avg1, m.avg1Known = 11.5, true
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	if b := m.exitHatchBusy(2.5, 0); b.why == "" {
		t.Fatal("non-fitting candidate unexpectedly passed")
	}
	now = now.Add(time.Minute)
	m.avg1 = 13
	if b := m.exitHatchBusy(2.5, 0); b.why == "" || !m.exitHatchSince.IsZero() {
		t.Fatalf("failed baseline = %+v, since=%s; want block and reset", b, m.exitHatchSince)
	}
	m.avg1 = 11.5
	now = now.Add(time.Minute)
	if b := m.exitHatchBusy(2.5, 0); b.why == "" {
		t.Fatal("candidate unexpectedly fit")
	}
	if !m.exitHatchSince.Equal(now) {
		t.Fatalf("qualifying series started at %s; want %s", m.exitHatchSince, now)
	}
	now = now.Add(time.Minute)
	if b := m.exitHatchBusy(1, 0); b.why != "" || !m.exitHatchSince.IsZero() {
		t.Fatalf("candidate that fits = %+v, since=%s; want immediate pass and reset", b, m.exitHatchSince)
	}
}

func TestExitHatchTimerResetsWhenLiveReserveAppears(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 13)
	setLoadavg(t, 11.5)
	path := filepath.Join(t.TempDir(), "load.lock")
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.runnable, m.runnableLimit, m.runnableKnown = 1, 13, true
	m.avg1, m.avg1Known = 11.5, true
	m.candidate, m.candidateKnown = 2.5, true
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	if b, err := m.reservesBusy(path); err != nil || b.why != WhyReserve {
		t.Fatalf("initial empty-reserve check = %+v, err=%v; want wait", b, err)
	}
	now = now.Add(time.Minute)
	res, err := startAdmission(path, "live-task", .5, time.Hour, io.Discard, false, admissionIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	if b, err := m.reservesBusy(path); err != nil || b.why != WhyReserve || !m.exitHatchSince.IsZero() {
		t.Fatalf("live-reserve check = %+v, since=%s, err=%v; want reserve wait and reset", b, m.exitHatchSince, err)
	}
	if err := res.release(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if b, err := m.reservesBusy(path); err != nil || b.why != WhyReserve {
		t.Fatalf("empty-reserve check after release = %+v, err=%v; want wait", b, err)
	}
	if !m.exitHatchSince.Equal(now) {
		t.Fatalf("series after reserve release started at %s; want fresh start %s", m.exitHatchSince, now)
	}
}

func TestExitHatchReserveOfNewAdmissionResetsTimer(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 13)
	setLoadavg(t, 11.5)
	path := filepath.Join(t.TempDir(), "load.lock")
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.runnable, m.runnableLimit, m.runnableKnown = 1, 13, true
	m.avg1, m.avg1Known, m.candidate = 11.5, true, 2.5
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	if b, err := m.reservesBusy(path); err != nil || b.why != WhyReserve {
		t.Fatalf("initial empty-reserve check = %+v, err=%v", b, err)
	}
	now = now.Add(time.Minute)
	res, err := startAdmission(path, "unseen-task", .5, time.Hour, io.Discard, false, admissionIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(admittedFilesPattern(path))
	if err != nil || len(files) != 1 {
		t.Fatalf("admitted files = %v, %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var reserve reserveData
	if err := json.Unmarshal(data, &reserve); err != nil {
		t.Fatal(err)
	}
	measuredAt := now.Format(time.RFC3339Nano)
	reserve.Rate, reserve.EMA, reserve.At = .5, 0, measuredAt
	reserve.ObservedCores, reserve.ObservedAt = .5, measuredAt
	data, err = json.Marshal(reserve)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files[0], data, 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := m.reservesBusy(path); err != nil || b.why != WhyReserve || !m.exitHatchSince.IsZero() {
		t.Fatalf("unseen reserve did not reset series: %+v since=%s err=%v", b, m.exitHatchSince, err)
	}
	if err := res.release(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if b, err := m.reservesBusy(path); err != nil || b.why != WhyReserve || !m.exitHatchSince.Equal(now) {
		t.Fatalf("series after unseen disappeared = %+v since=%s err=%v; want fresh start %s", b, m.exitHatchSince, err, now)
	}
}

func TestExitHatchLongPollingGapResetsSeries(t *testing.T) {
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.runnable, m.runnableLimit, m.runnableKnown = 1, 12, true
	m.avg1, m.avg1Known = 11.5, true
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	if b := m.exitHatchBusy(2.5, 0); b.why == "" {
		t.Fatal("candidate passed on initial check")
	}
	now = now.Add(4 * time.Minute)
	if b := m.exitHatchBusy(2.5, 0); b.why == "" || !m.exitHatchSince.Equal(now) || m.exitHatchAfter {
		t.Fatalf("gap did not restart series: %+v since=%s after=%t", b, m.exitHatchSince, m.exitHatchAfter)
	}
}

func TestExitHatchLongGapBeforeNonCPUReadingDoesNotExpireByTime(t *testing.T) {
	fakeMachine(t)
	setRunnableLimit(t, 12)
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.l.Poll = 5 * time.Second
	m.candidate, m.candidateKnown = 2.5, true
	m.meter = &admissionMeter{verdicts: []pressure.Verdict{
		{Load: pressure.Load{Runnable: 1, Avg1: 11.5, Threads: 22}},
		{Measure: pressure.IO, Value: 20, Limit: 10, Load: pressure.Load{Runnable: 1, Avg1: 11.5, Threads: 22}},
	}}
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	path := filepath.Join(t.TempDir(), "load.lock")
	first, err := m.measureOrReserve(context.Background(), true, path)
	if err != nil || first.why != WhyReserve || !m.exitHatchSince.Equal(now) {
		t.Fatalf("first sample = %+v since=%s err=%v; want first refusal", first, m.exitHatchSince, err)
	}
	now = now.Add(4 * time.Minute)
	second, err := m.measureOrReserve(context.Background(), true, path)
	if err != nil || second.why != WhyIO || !m.exitHatchSince.Equal(now) || m.exitHatchAfter {
		t.Fatalf("single non-CPU sample after gap = %+v since=%s after=%t err=%v; want blocked with fresh series", second, m.exitHatchSince, m.exitHatchAfter, err)
	}
}

func TestExitHatchNonCPUPressureCountsWhenCPUConditionsHold(t *testing.T) {
	fakeMachine(t)
	setRunnableLimit(t, 12)
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.meter = &admissionMeter{verdicts: []pressure.Verdict{
		{Measure: pressure.IO, Value: 20, Limit: 10, Load: pressure.Load{Runnable: 1, Avg1: 11.5, Threads: 22}},
		{Load: pressure.Load{Runnable: 1, Avg1: 11.5, Threads: 22}},
	}}
	m.runnable, m.runnableLimit, m.runnableKnown, m.avg1, m.avg1Known = 1, 12, true, 11.5, true
	m.candidate, m.candidateKnown = 2.5, true
	m.l.Poll = 5 * time.Second
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	if b := m.exitHatchBusy(2.5, 0); b.why == "" {
		t.Fatal("candidate passed initial CPU forecast")
	}
	started := m.exitHatchLast
	path := filepath.Join(t.TempDir(), "load.lock")
	for i := range 36 {
		now = now.Add(5 * time.Second)
		b, err := m.measureOrReserve(context.Background(), true, path)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && (b.why != WhyIO || !m.exitHatchLast.After(started)) {
			t.Fatalf("IO reading = %+v last=%s; want blocked qualifying sample", b, m.exitHatchLast)
		}
		if i == 35 && (b.why != "" || !m.exitHatchAfter) {
			t.Fatalf("candidate after 37 qualifying measurements including IO = %+v after=%t", b, m.exitHatchAfter)
		}
	}
}

type costMeter struct {
	now  *time.Time
	cost time.Duration
	n    int
}

type pollChangeMeter struct {
	now         *time.Time
	start       time.Time
	machine     *machine
	changeAfter time.Duration
	n           int
}

func (m *pollChangeMeter) Check(context.Context, pressure.Limits, string, bool) (pressure.Verdict, error) {
	*m.now = m.now.Add(time.Millisecond)
	m.n++
	if m.now.Sub(m.start) >= m.changeAfter {
		m.machine.l.Poll = 5 * time.Second
	}
	return pressure.Verdict{Load: pressure.Load{Runnable: 1, Avg1: 11.5, Threads: 22}, Skipped: []error{pressure.ErrNoIOPressure}}, nil
}

func (m *costMeter) Check(context.Context, pressure.Limits, string, bool) (pressure.Verdict, error) {
	*m.now = m.now.Add(m.cost)
	m.n++
	return pressure.Verdict{Load: pressure.Load{Runnable: 1, Avg1: 11.5, Threads: 22}, Skipped: []error{pressure.ErrNoIOPressure}}, nil
}

func TestExitHatchEndToEndWithMeasurementCost(t *testing.T) {
	fakeMachine(t)
	setRunnableLimit(t, 12)
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.l.Poll = 5 * time.Second
	m.candidate, m.candidateKnown = 2.5, true
	start := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	now := start
	m.now = func() time.Time { return now }
	for _, cost := range []time.Duration{time.Millisecond, 2 * time.Second} {
		t.Run(cost.String(), func(t *testing.T) {
			now = start
			m.exitHatch = false
			m.resetExitHatchSeries("test_reset")
			meter := &costMeter{now: &now, cost: cost}
			m.meter = meter
			m.sleep = func(context.Context, time.Duration) error {
				now = now.Add(5 * time.Second)
				return nil
			}
			if err := m.admitWithReserves(context.Background(), nil, filepath.Join(t.TempDir(), "load.lock")); err != nil {
				t.Fatalf("admit after three continuous minutes: %v", err)
			}
			elapsed := now.Sub(start)
			if elapsed < exitHatchDelay || elapsed > exitHatchDelay+5*time.Second || !m.exitHatchAfter {
				t.Fatalf("admitted after %s, measurements=%d after=%t; want 3:00–3:05", elapsed, meter.n, m.exitHatchAfter)
			}
		})
	}
}

func TestExitHatchNonCPUReadingsResetOnReserveAndCPUFailure(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 12)
	setLoadavg(t, 0)
	path := filepath.Join(t.TempDir(), "load.lock")
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.l.Poll = 5 * time.Second
	m.runnable, m.runnableLimit, m.runnableKnown, m.avg1, m.avg1Known = 1, 12, true, 11.5, true
	m.candidate, m.candidateKnown = 2.5, true
	m.meter = &admissionMeter{verdicts: []pressure.Verdict{
		{Measure: pressure.IO, Value: 20, Limit: 10, Load: pressure.Load{Runnable: 1, Avg1: 11.5, Threads: 22}},
		{Measure: pressure.Quiet, Value: 1, Limit: 0, Load: pressure.Load{Runnable: 1, Avg1: 15, Threads: 22}},
		{Measure: pressure.IO, Value: 20, Limit: 10, Load: pressure.Load{Runnable: 1, Avg1: 11.5, Threads: 22}},
	}}
	for range 3 {
		m.exitHatchBusy(2.5, 0)
	}
	if m.exitHatchSince.IsZero() {
		t.Fatal("expected active timed series")
	}
	release := admitOne(t, path, .5)
	setLoadavg(t, 11.5)
	b, err := m.measureOrReserve(context.Background(), true, path)
	if err != nil || b.why != WhyIO || !m.exitHatchSince.IsZero() {
		t.Fatalf("IO with live reserve = %+v since=%s err=%v; want blocked and reset", b, m.exitHatchSince, err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		b, err = m.measureOrReserve(context.Background(), true, path)
		if err != nil || b.why == "" {
			t.Fatalf("non-CPU sample %d = %+v, %v; want blocked", i, b, err)
		}
		if i == 0 && !m.exitHatchSince.IsZero() {
			t.Fatalf("sample %d reason=%q since=%s; CPU limit should reset series", i, b.why, m.exitHatchSince)
		}
		if i == 1 && m.exitHatchSince.IsZero() {
			t.Fatalf("sample %d reason=%q; qualifying CPU sample should start series", i, b.why)
		}
	}
}

func TestBusyNowIncludesCandidateInExitHatch(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 12)
	setLoadavg(t, 11.5)
	path := filepath.Join(t.TempDir(), "load.lock")
	busy, err := BusyNowWithReservesAndCores(context.Background(), "next", "projectA:next", testLoad, path, true, 0, io.Discard)
	if err != nil || !busy {
		t.Fatalf("BusyNow = %t, %v; Wait's expected candidate does not fit at la1 11.5, limit 12", busy, err)
	}
}

func TestFiveCandidatesStayBlockedByUnseenAndCandidateForecast(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 11)
	setLoadavg(t, 10)
	path := filepath.Join(t.TempDir(), "load.lock")
	var currentRelease func() error
	for i := range 5 {
		m := newMachine(testLoad, io.Discard, fmt.Sprintf("candidate-%d", i), "projectA:candidate")
		m.runnable, m.runnableLimit, m.runnableKnown, m.avg1, m.avg1Known = 10, 11, true, 10, true
		m.candidate, m.candidateKnown = .5, true
		m.decision.Candidate, m.decision.CandidateCapped = new(m.candidate), new(m.candidate)
		if currentRelease != nil {
			b, err := m.reservesBusy(path)
			if err != nil || b.why != WhyReserve || field(m.decision.Candidate) != .5 || field(m.decision.LiveReserve)+field(m.decision.Unseen) < .49 {
				t.Fatalf("candidate %d refusal while prior admitted reserve is live: %+v candidate=%.2f live=%.2f unseen=%.2f err=%v", i, b, field(m.decision.Candidate), field(m.decision.LiveReserve), field(m.decision.Unseen), err)
			}
			if err := currentRelease(); err != nil {
				t.Fatal(err)
			}
		}
		b, err := m.reservesBusy(path)
		if err != nil || b.why != "" || m.exitHatchAfter {
			t.Fatalf("candidate %d did not fit after previous release: %+v err=%v", i, b, err)
		}
		currentRelease = admitOne(t, path, .5)
		files, err := filepath.Glob(admittedFilesPattern(path))
		if err != nil || len(files) != 1 {
			t.Fatalf("candidate %d live reservations=%v, err=%v; each previous reservation must be released", i, files, err)
		}
	}
	if err := currentRelease(); err != nil {
		t.Fatal(err)
	}
}

func TestBusyNowUsesExplicitCandidate(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 12)
	setLoadavg(t, 9)
	path := filepath.Join(t.TempDir(), "load.lock")
	busy, err := BusyNowWithReservesAndCores(context.Background(), "exec", "projectA:exec", testLoad, path, true, 6, io.Discard)
	if err != nil || !busy {
		t.Fatalf("BusyNow with --cores 6 = %t, %v; candidate should reach limit", busy, err)
	}
}

// TestPriorityBudgetCanExpireBeforeExitHatchAndPastLoadBypassesIt: a deploy's
// task whose budget is spent says so and waits on over the limit, starting
// neither at once nor before the three-minute hatch; --past-load passes it.
func TestPriorityBudgetCanExpireBeforeExitHatchAndPastLoadBypassesIt(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 11)
	setLoadavg(t, 10)
	path := filepath.Join(t.TempDir(), "load.lock")
	p := &Priority{For: "deploy", Budget: newBudget(t, 0)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := newNoteLog()
	done := make(chan waitOutcome, 1)
	go func() {
		adm, release, err := WaitWithSettle(ctx, "deploy-step", "projectA:deploy-step", p, testLoad, path, "", 0, 2.5, log, "")
		done <- waitOutcome{name: "deploy-step", adm: adm, release: release, err: err}
	}()
	log.awaitNote(t)
	notAdmitted(t, done, 200*time.Millisecond, "the deploy step with its budget spent over the limit")
	cancelWaiting(t, cancel, done, "the deploy step with its budget spent")
	setLoadavg(t, 30)
	_, release, err := WaitWithSettle(context.Background(), "authorized", "projectA:authorized", nil, testLoad, path, "", 0, 2.5, io.Discard, "ticket approved")
	if err != nil {
		t.Fatalf("--past-load admission = %v", err)
	}
	defer release()
}

func TestCandidateCountsAgainstRunnableWithLiveReserve(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(10)
	setRunnableLimit(t, 11)
	setLoadavg(t, 0)
	path := filepath.Join(t.TempDir(), "load.lock")
	release := admitOne(t, path, .5)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, err := WaitWithSettle(ctx, "runnable-boundary", "projectA:runnable-boundary", nil, testLoad, path, "", 0, 1, io.Discard, "")
	if err == nil {
		t.Fatal("candidate passed runnable 10 + live reserve 0.5 + candidate 1 at limit 11")
	}
}

func TestReviewBusyJournal(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 11)
	setLoadavg(t, 12)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, err := WaitWithSettle(ctx, "busy-journal", "projectA:busy-journal", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), "", 0, 2, io.Discard, "")
	if err == nil {
		t.Fatal("busy load unexpectedly admitted")
	}
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	for _, rec := range lines {
		if rec.Verdict != "wait" {
			continue
		}
		if field(rec.LA1) != 12 || field(rec.Runnable) != 1 || field(rec.Limit) != 11 || field(rec.Candidate) != 2 || field(rec.Unseen) != 0 || field(rec.LiveReserve) != 0 {
			t.Fatalf("busy wait record = %+v", rec)
		}
		return
	}
	t.Fatalf("no wait record for busy load: %+v", lines)
}

func TestAdmissionJournalFirstCPUWindow(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 11)
	setLoadavg(t, 0)
	path := filepath.Join(t.TempDir(), "load.lock")
	res, err := startAdmission(path, "first-measure", .5, time.Hour, io.Discard, false, admissionIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	defer res.release()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, err = WaitWithSettle(ctx, "waiting", "projectA:waiting", nil, testLoad, path, "", 0, 2, io.Discard, "")
	if err == nil {
		t.Fatal("wait for first CPU measure unexpectedly admitted")
	}
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	for _, rec := range lines {
		if rec.Verdict != "wait" || rec.Measure != WhyReserve {
			continue
		}
		if field(rec.LA1) != 0 || field(rec.Runnable) != 1 || field(rec.Limit) != 11 || field(rec.Unseen) < .49 || field(rec.LiveReserve) != .5 || field(rec.Candidate) != 2 || field(rec.CandidateCapped) != 2 {
			t.Fatalf("first CPU window record = %+v", rec)
		}
		return
	}
	t.Fatalf("no first-CPU-window wait record: %+v", lines)
}

func field(v *float64) float64 {
	if v == nil {
		return math.NaN()
	}
	return *v
}

func lastWaitRecord(t *testing.T, path string) admissionRecord {
	t.Helper()
	lines := readAdmissionLines(t, path)
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Verdict == "wait" {
			return lines[i]
		}
	}
	t.Fatalf("no wait record: %+v", lines)
	return admissionRecord{}
}

func setAdmissionFuture(t *testing.T, lockPath string) {
	t.Helper()
	files, err := filepath.Glob(admittedFilesPattern(lockPath))
	if err != nil || len(files) == 0 {
		t.Fatalf("admitted files = %v, %v", files, err)
	}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var record reserveData
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(time.Minute).Format(time.RFC3339Nano)
		record.Admitted = future
		if record.At != "" {
			record.At = future
		}
		if record.ObservedAt != "" {
			record.ObservedAt = future
		}
		data, err = json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnknownLA1WithLiveReserveWaits(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 12)
	setLoadavg(t, 0)
	path := filepath.Join(t.TempDir(), "load.lock")
	release := admitOne(t, path, .5)
	defer release()
	if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, err := WaitWithSettle(ctx, "unknown-la1-reserve", "projectA:unknown-la1-reserve", nil, testLoad, path, "", 0, 1, io.Discard, "")
	if err == nil {
		t.Fatal("candidate passed beside a live reserve while the 1-minute load average was unknown")
	}
}
