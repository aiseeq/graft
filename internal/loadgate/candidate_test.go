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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
)

func TestQueueTicketStoresLatestWaitDecision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := lock.JoinFIFO(context.Background(), path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	runnable := 2.5
	since := 3.5
	m := newMachine(testLoad, io.Discard, "build", "projectA:exec")
	m.decision.Runnable, m.decision.SinceLastS = &runnable, &since
	m.seat = &seat{loadTicket: ticket}
	m.recordQueueWait(context.Background(), busyness{why: WhySettle, text: "load high"})
	items, err := lock.QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 {
		t.Fatalf("QueueDetails = %+v, %v", items, err)
	}
	got := items[0].State
	if got == nil || got.Profile != m.kind || got.Runnable == nil || *got.Runnable != runnable || got.Reason != WhySettle || got.ReasonText != "load high" || got.SinceLastS == nil || *got.SinceLastS != since {
		t.Fatalf("ticket state = %+v", got)
	}
	m.recordQueueWait(context.Background(), busyness{why: WhyIO, text: "disk pressure"})
	items, err = lock.QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 || items[0].State.Reason != WhyIO {
		t.Fatalf("updated ticket state = %+v, %v", items, err)
	}
	// Time since the last admission belongs to every decision, including
	// the one that clears the wait reason.
	m.decision.SinceLastS = new(10.0)
	m.recordQueueWait(context.Background(), busyness{})
	items, err = lock.QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 || items[0].State.Reason != "" || items[0].State.ReasonText != "" || items[0].State.SinceLastS == nil || *items[0].State.SinceLastS != 10 {
		t.Fatalf("admitted head retained a wait state: %+v, %v", items, err)
	}
}

func TestPriorityWaitNamesLiveAdmissions(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(7)
	setRunnableLimit(t, 7)
	setLoadavg(t, 1)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Now()
	pastLoad := "tl abc12345:1"
	releasePriority1 := putAdmissionRecord(t, path, liveAdmission{Admitted: now, Task: "projectA:exec:bash", Priority: true, PastLoad: pastLoad})
	defer releasePriority1()
	releasePriority2 := putAdmissionRecord(t, path, liveAdmission{Admitted: time.Now().Add(time.Second), Task: "projectA:exec:bash", Priority: true, PastLoad: pastLoad})
	defer releasePriority2()
	ordinaryAdmitted := time.Now().Add(-time.Second)
	releaseOrdinary := putAdmissionRecord(t, path, liveAdmission{Admitted: ordinaryAdmitted, Task: "ordinary:exec:test"})
	defer releaseOrdinary()
	defer putAdmissionRecord(t, path, liveAdmission{Task: "projectA:gate", Admitted: now, Priority: true, PastLoad: pastLoad})()
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	got, err := m.measure(context.Background(), true, path)
	want := "runnable 7 is at or above 7 (pressure.yaml runnable); priority admissions running: projectA:exec:bash ×2, projectA:gate (past_load: tl abc12345:1)"
	if err != nil || got.text != want {
		t.Fatalf("wait text = %q, %v; want %q", got.text, err, want)
	}
	plain := busyness{why: WhySettle, text: "load high"}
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
	old := time.Now().Add(-time.Hour)
	release := putAdmissionRecord(t, path, liveAdmission{
		Admitted: old,
		Task:     "projectA:exec:old", Priority: true, PastLoad: "tl abc12345:1",
	})
	defer release()
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	got, err := m.measure(context.Background(), true, path)
	want := "load average 1m 29.00 is at or above 22 (machine threads); priority admissions running: projectA:exec:old (past_load: tl abc12345:1)"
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
	byAdmission, err := liveAdmissions(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, estimate := range byAdmission {
		if estimate.Priority {
			t.Fatalf("legacy record became priority: %+v", estimate)
		}
	}
}

func TestPriorityWaitNamesResumingAdmissionOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	// A resume writes the new admitted record before it removes the old one.
	for _, admitted := range []string{"2026-01-01T10:00:00Z", "2026-01-01T10:05:00Z"} {
		release, err := lock.Reserve(filepath.Dir(path), admittedPattern(path), fmt.Appendf(nil, `{"task":"projectA:gate","priority":true,"past_load":"tl abc12345:1","admitted":%q,"admission_id":"same"}`, admitted))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	got, err := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate").namePriorityWait(path, busyness{why: WhySettle, text: "waiting"})
	want := "waiting; priority admissions running: projectA:gate (past_load: tl abc12345:1)"
	if err != nil || got.text != want {
		t.Fatalf("wait during a resume = %q, %v; want %q", got.text, err, want)
	}
}

func TestPriorityWaitIgnoresUnreadableAdmissionMarker(t *testing.T) {
	priorityAdmissionReadWarning = sync.Once{} // said once a process, and the test may repeat
	path := filepath.Join(t.TempDir(), "load.lock")
	marker := path + ".self.admitted"
	if err := os.Symlink(filepath.Base(marker), marker); err != nil {
		t.Fatal(err)
	}
	var warning strings.Builder
	m := newMachine(testLoad, &warning, "candidate", "ordinary:exec:candidate")
	wait := busyness{why: WhyLoad, text: "load is high"}
	got, err := m.namePriorityWait(path, wait)
	if err != nil || got != wait {
		t.Fatalf("wait with unreadable marker = %+v, %v; want unchanged wait", got, err)
	}
	if warning.Len() == 0 {
		t.Fatal("unreadable marker did not produce a warning")
	}
	first := warning.String()
	_, err = m.namePriorityWait(path, wait)
	if err != nil || warning.String() != first {
		t.Fatalf("second unreadable marker warning = %q, %v; want one warning", warning.String(), err)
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

func TestQueueTicketStoresWaitExplanation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := lock.JoinFIFO(context.Background(), path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	m := newMachine(testLoad, io.Discard, "build", "projectA:exec")
	m.seat = &seat{loadTicket: ticket}
	first := "interval not elapsed"
	second := "interval still not elapsed"
	m.recordQueueWait(context.Background(), busyness{why: WhySettle, text: first})
	items, err := lock.QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 || items[0].State == nil || items[0].State.ReasonText != first {
		t.Fatalf("queue state for %q = %+v, %v", first, items, err)
	}
	m.recordQueueWait(context.Background(), busyness{why: WhySettle, text: second})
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
	m.seat = &seat{loadTicket: ticket}
	m.recordQueueWait(context.Background(), busyness{why: WhySettle, text: "interval left 1"})
	stateFiles, err := filepath.Glob(path + ".queue.*.lticket.state")
	if err != nil || len(stateFiles) != 1 {
		t.Fatalf("queue state files = %v, %v", stateFiles, err)
	}
	statePath := stateFiles[0]
	firstInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	m.recordQueueWait(context.Background(), busyness{why: WhySettle, text: "interval left 1.1"})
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

func field(v *float64) float64 {
	if v == nil {
		return math.NaN()
	}
	return *v
}

func putAdmissionRecord(t *testing.T, path string, d liveAdmission) func() error {
	t.Helper()
	release, err := lock.Reserve(filepath.Dir(path), admittedPattern(path), mustJSON(t, d))
	if err != nil {
		t.Fatal(err)
	}
	return release
}

func TestReviewBusyJournal(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 11)
	setLoadavg(t, 22)
	ctx := untilWaitRecorded(t, "projectA:busy-journal")
	_, _, err := Wait(ctx, "busy-journal", "projectA:busy-journal", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), io.Discard, "")
	if err == nil {
		t.Fatal("busy load unexpectedly admitted")
	}
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	for _, rec := range lines {
		if rec.Verdict != "wait" {
			continue
		}
		if field(rec.LA1) != 22 || field(rec.Runnable) != 1 || field(rec.Limit) != 11 || rec.Measure != WhyLoad {
			t.Fatalf("busy wait record = %+v", rec)
		}
		return
	}
	t.Fatalf("no wait record for busy load: %+v", lines)
}

func TestAdmissionUnknownLA1DoesNotFitOnRunnableAlone(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(10)
	setRunnableLimit(t, 12)
	if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
		t.Fatal(err)
	}
	m := newMachine(testLoad, io.Discard, "unknown-la1", "projectA:unknown-la1")
	m.sleep = func(context.Context, time.Duration) error { return context.Canceled }
	err := m.admit(t.Context(), nil, filepath.Join(t.TempDir(), "load.lock"))
	if !errors.Is(err, context.Canceled) || m.avg1Known || !m.runnableKnown || m.runnable >= m.runnableLimit || m.lastWaitText != "load average 1m is unknown" {
		t.Fatalf("missing LA1, runnable %v below %v, wait %q: %v", m.runnable, m.runnableLimit, m.lastWaitText, err)
	}
}
