package loadgate

import (
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

// TestByCostLetsTheCheapTaskFirst: the dear task that heads the queue of a
// busy machine gives its turn to a cheap one that joins later, and is taken
// after it. The journal keeps the forecast, and a delay of no more than an
// hour.
func TestByCostLetsTheCheapTaskFirst(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1000)
	path := filepath.Join(t.TempDir(), "load.lock")
	dir := newProject(t, "projectA")
	dear := startIn(t.Context(), dir, "dear", path, "", "", io.Discard, ByCost(stats.CostForecast{CoreS: 2500, By: "step"}))
	awaitFiles(t, path+".queue.*.lticket", 1)
	notAdmitted(t, dear, 100*time.Millisecond, "the dear task on a busy machine")
	cheap := startIn(t.Context(), dir, "cheap", path, "", "", io.Discard, ByCost(stats.CostForecast{CoreS: 5, By: "profile"}))
	awaitFiles(t, path+".queue.*.lticket", 2)
	if got := queueHolders(t, path); !slices.Equal(got, []string{"cheap", "dear"}) {
		t.Fatalf("queue = %v", got)
	}
	setRunnable(0)
	first := receiveOutcome(t, cheap, 10*time.Second, "the cheap task")
	if first.err != nil {
		t.Fatal(first.err)
	}
	second := receiveOutcome(t, dear, 10*time.Second, "the dear task")
	if second.err != nil {
		t.Fatal(second.err)
	}
	if !first.adm.AdmittedAt.Before(second.adm.AdmittedAt) {
		t.Errorf("the cheap task was admitted at %s, the dear one at %s", first.adm.AdmittedAt, second.adm.AdmittedAt)
	}
	releaseOutcome(t, first)
	releaseOutcome(t, second)
	delays := map[string][2]float64{}
	for _, rec := range admissions(t) {
		if rec.Verdict == "admitted" {
			delays[rec.Kind+"/"+rec.ForecastBy] = [2]float64{rec.ForecastCoreS, rec.DelayS}
		}
	}
	if got := delays["projectA:dear/step"]; got != [2]float64{2500, 3600} {
		t.Errorf("journal of the dear task: forecast and delay %v", got)
	}
	if got := delays["projectA:cheap/profile"]; got != [2]float64{5, 50} {
		t.Errorf("journal of the cheap task: forecast and delay %v", got)
	}
}

// TestCostDelayIsOfTheLoadQueue: tasks wait for their settle turn in order of
// arrival, and a seat that queues for the load anew keeps its delay.
func TestCostDelayIsOfTheLoadQueue(t *testing.T) {
	fakeMachine(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	settlePath := filepath.Join(t.TempDir(), "settle.lock")
	dir := newProject(t, "projectA")
	holder := holdLock(t, settlePath)
	dear := startIn(t.Context(), dir, "dear", path, settlePath, "", io.Discard, ByCost(stats.CostForecast{CoreS: 2500}))
	awaitFiles(t, settlePath+".queue.*.lticket", 1)
	cheap := startIn(t.Context(), dir, "cheap", path, settlePath, "", io.Discard, ByCost(stats.CostForecast{CoreS: 5}))
	awaitFiles(t, settlePath+".queue.*.lticket", 2)
	if got := queueHolders(t, settlePath); !slices.Equal(got, []string{"dear", "cheap"}) {
		t.Errorf("settle queue = %v", got)
	}
	releaseLock(t, holder)
	for _, done := range []<-chan waitOutcome{dear, cheap} {
		out := receiveOutcome(t, done, 10*time.Second, "a task with a settle turn")
		if out.err != nil {
			t.Fatal(out.err)
		}
		releaseOutcome(t, out)
	}

	s := &seat{holder: "dear", log: io.Discard, loadPath: path, delay: time.Hour, rush: &rushWatch{dir: dir, log: io.Discard}}
	defer func() {
		if err := s.close(); err != nil {
			t.Error(err)
		}
	}()
	before := time.Now()
	if _, err := s.rejoinLoad(t.Context()); err != nil {
		t.Fatal(err)
	}
	number, err := strconv.ParseInt(ticketNumbers(t, path)[0], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if number < before.Add(time.Hour).UnixMilli() {
		t.Errorf("queued anew at %s, not an hour behind %s", time.UnixMilli(number), before)
	}
}

// TestPriorityHasNoDelayInTheJournal: the delay is of the ordinary tickets.
func TestPriorityHasNoDelayInTheJournal(t *testing.T) {
	fakeMachine(t)
	m := &machine{delay: time.Hour}
	if ordinary, first := m.admissionRecord(false).DelayS, m.admissionRecord(true).DelayS; ordinary != 3600 || first != 0 {
		t.Errorf("delay %g s for an ordinary task and %g s for a priority one; want 3600 and 0", ordinary, first)
	}
}
