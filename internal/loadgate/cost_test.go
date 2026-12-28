package loadgate

import (
	"io"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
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
	dear := startIn(t.Context(), dir, "dear", path, "", io.Discard, ByCost(stats.CostForecast{CoreS: 2500, By: "step"}))
	awaitFiles(t, path+".queue.*.lticket", 1)
	notAdmitted(t, dear, 100*time.Millisecond, "the dear task on a busy machine")
	cheap := startIn(t.Context(), dir, "cheap", path, "", io.Discard, ByCost(stats.CostForecast{CoreS: 5, By: "profile"}))
	awaitFiles(t, path+".queue.*.lticket", 2)
	if got := queueHolders(t, path); !slices.Equal(got, []string{"cheap", "dear"}) {
		t.Fatalf("queue = %v", got)
	}
	awaitCosts(t, path, 5, 2500)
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
	if got := delays["projectA:cheap/profile"]; got != [2]float64{5, 300} {
		t.Errorf("journal of the cheap task: forecast and delay %v", got)
	}
}

// awaitCosts waits until the tickets of the queue tell these costs, the head
// first: the one behind the head has no other state.
func awaitCosts(t *testing.T, path string, want ...float64) {
	t.Helper()
	var got []float64
	for range 100 {
		tickets, err := lock.QueueTickets(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		got = nil
		for _, ticket := range tickets {
			if ticket.CostCoreS != nil {
				got = append(got, *ticket.CostCoreS)
			}
		}
		if slices.Equal(got, want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("costs of the queue = %v, want %v", got, want)
}

// TestMergeStepHasNoDelay: a dear step of a merge goes ahead of a dear task
// that came before it, and behind a deploy's step that comes after it.
func TestMergeStepHasNoDelay(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1000)
	path := filepath.Join(t.TempDir(), "load.lock")
	dir := newProject(t, "projectA")
	t.Setenv(EnvPriority, "")
	var waiting []<-chan waitOutcome
	for i, reason := range []string{"", QueueFirstMerge, "graft deploy prod"} {
		t.Setenv(EnvQueueFirst, reason)
		p, first, err := PriorityFromEnv()
		if err != nil || first != (i == 2) {
			t.Fatalf("%q: priority %v, %v", reason, first, err)
		}
		name := []string{"ordinary", "merge", "deploy"}[i]
		if first {
			waiting = append(waiting, startWait(t.Context(), name, &p, path, "", io.Discard))
		} else {
			waiting = append(waiting, startIn(t.Context(), dir, name, path, "", io.Discard, ByCost(stats.CostForecast{CoreS: 2500, By: "step"})))
		}
		awaitFiles(t, path+".queue.*.lticket", i+1)
	}
	if got := queueHolders(t, path); !slices.Equal(got, []string{"deploy", "merge", "ordinary"}) {
		t.Fatalf("queue = %v", got)
	}
	setRunnable(0)
	for _, i := range []int{2, 1, 0} {
		out := receiveOutcome(t, waiting[i], 10*time.Second, "a task of the queue")
		if out.err != nil {
			t.Fatal(out.err)
		}
		releaseOutcome(t, out)
	}
	for _, rec := range admissions(t) {
		if rec.Verdict == "admitted" && rec.Kind == "projectA:merge" && (rec.DelayS != 0 || rec.ForecastCoreS != 2500 || rec.Priority) {
			t.Errorf("journal of the merge step: %+v", rec)
		}
	}
}

func TestPriorityHasNoDelayInTheJournal(t *testing.T) {
	fakeMachine(t)
	m := &machine{delay: time.Hour}
	if ordinary, first := m.admissionRecord(false).DelayS, m.admissionRecord(true).DelayS; ordinary != 3600 || first != 0 {
		t.Errorf("delay %g s for an ordinary task and %g s for a priority one; want 3600 and 0", ordinary, first)
	}
}

// A cost past what a duration holds waits the cap, not a negative time.
func TestByCostOfAHugeCost(t *testing.T) {
	for _, coreS := range []float64{60, 9e8, 1e308} {
		m := &machine{}
		ByCost(stats.CostForecast{CoreS: coreS})(m)
		if m.delay != costCap {
			t.Errorf("%g core seconds: delay %s, want %s", coreS, m.delay, costCap)
		}
	}
}
