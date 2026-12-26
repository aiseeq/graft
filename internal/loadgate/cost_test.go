package loadgate

import (
	"io"
	"path/filepath"
	"slices"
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
	dear := startIn(t.Context(), dir, "dear", path, "", io.Discard, ByCost(stats.CostForecast{CoreS: 2500, By: "step"}))
	awaitFiles(t, path+".queue.*.lticket", 1)
	notAdmitted(t, dear, 100*time.Millisecond, "the dear task on a busy machine")
	cheap := startIn(t.Context(), dir, "cheap", path, "", io.Discard, ByCost(stats.CostForecast{CoreS: 5, By: "profile"}))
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
	if got := delays["projectA:cheap/profile"]; got != [2]float64{5, 300} {
		t.Errorf("journal of the cheap task: forecast and delay %v", got)
	}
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

// A stream of cheap tasks does not take the admissions one by one: a pause is
// for the load of the last task to show, and theirs is too small for that. A
// task of an unknown cost, a dear one and the cheap ones together do pause.
func TestCheapTasksDoNotPause(t *testing.T) {
	cheap := stats.CostForecast{CoreS: 4, By: "class"}
	const pause = 5 * time.Second
	for _, tc := range []struct {
		name  string
		tasks []stats.CostForecast
		want  []time.Duration // from one admission to the next
	}{
		{"cheap ones", []stats.CostForecast{cheap, cheap, cheap}, []time.Duration{0, 0}},
		{"sixteen core seconds together", []stats.CostForecast{cheap, cheap, cheap, cheap, cheap, cheap}, []time.Duration{0, 0, 0, pause, 0}},
		{"a dear one after a cheap one", []stats.CostForecast{cheap, {CoreS: 500, By: "step"}, cheap}, []time.Duration{0, pause}},
		{"unknown cost", []stats.CostForecast{{CoreS: 4, By: stats.ForecastUnknown}, cheap}, []time.Duration{pause}},
		{"no order by cost", []stats.CostForecast{{}, cheap}, []time.Duration{pause}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRunnable, _, _ := fakeMachine(t)
			setRunnableLimit(t, 16)
			setRunnable(1)
			path := filepath.Join(t.TempDir(), "load.lock")
			now := time.Unix(1_800_000_000, 0)
			r3Seed(t, path, "synthetic", now, 1)
			var got []time.Duration
			var last time.Time
			for _, f := range tc.tasks {
				m := measuredMachine(t, &now, path)
				ByCost(f)(m)
				adm, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				if !last.IsZero() {
					got = append(got, adm.AdmittedAt.Sub(last))
				}
				last = adm.AdmittedAt
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("pauses between the admissions %v, want %v", got, tc.want)
			}
		})
	}
}

// The end of the task admitted last takes only its own work off: those before
// it still run unseen.
func TestCheapTasksPauseBesideEndedOnes(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnableLimit(t, 16)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	start := now
	r3Seed(t, path, "synthetic", now, 1)
	var running, pausedAt int
	for n := 1; pausedAt == 0 && n <= 20; n++ {
		m := measuredMachine(t, &now, path)
		ByCost(stats.CostForecast{CoreS: 4, By: "class"})(m)
		adm, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
		if err != nil {
			t.Fatal(err)
		}
		if adm.AdmittedAt.After(start) {
			pausedAt = running
		}
		if n%2 == 0 {
			if err := release(); err != nil {
				t.Fatal(err)
			}
			continue
		}
		running++
		defer release()
	}
	if pausedAt != 4 {
		t.Fatalf("the first pause came beside %d running tasks of 4 core seconds, want 4 under the limit 16", pausedAt)
	}
}
