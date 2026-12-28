package loadgate

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

// queueOf runs a queue of n tasks, each expected to be cheap, on a machine
// with a limit of 20 that ran idle tasks before. A task puts its threads on
// the CPU ramp after its start and leaves after life. It returns when each
// started and the most tasks that were ready to run at once.
func queueOf(t *testing.T, n, idle, threads int, ramp, life, until time.Duration) (starts []time.Duration, peak int) {
	t.Helper()
	setRunnable, _, _ := fakeMachine(t)
	setRunnableLimit(t, 20)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	start := now
	r3Seed(t, path, "synthetic", now, idle)
	type task struct {
		at      time.Time
		release func() error
	}
	var running []task
	show := func() {
		load := idle
		running = slices.DeleteFunc(running, func(r task) bool {
			if now.Sub(r.at) < life {
				if now.Sub(r.at) >= ramp {
					load += threads
				}
				return false
			}
			if err := r.release(); err != nil {
				t.Fatal(err)
			}
			return true
		})
		peak = max(peak, load)
		setRunnable(load)
	}
	show()
	for range n {
		m := measuredMachine(t, &now, path)
		ByCost(stats.CostForecast{CoreS: 2, By: "class"})(m)
		advance := func(_ context.Context, d time.Duration) error {
			if now.Sub(start) >= until {
				return context.Canceled
			}
			now = now.Add(d)
			show()
			return nil
		}
		m.sleep, m.sampleSleep = advance, advance
		adm, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
		if errors.Is(err, context.Canceled) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		starts = append(starts, adm.AdmittedAt.Sub(start))
		running = append(running, task{at: adm.AdmittedAt, release: release})
	}
	now = now.Add(ramp) // what the last ones bring
	show()
	for _, r := range running {
		if err := r.release(); err != nil {
			t.Error(err)
		}
	}
	return starts, peak
}

// A queue that opens on a quiet machine does not let in a volley whose load
// comes later: the pauses grow with the measured load, whatever the forecasts
// say.
func TestQueueOpensWithoutAVolley(t *testing.T) {
	starts, peak := queueOf(t, 8, 6, 5, 4*time.Second, time.Hour, 40*time.Second)
	t.Logf("starts %v, at most %d ready to run", starts, peak)
	if len(starts) < 3 || peak > 28 {
		t.Fatalf("starts %v put %d on the CPU at once, want at least three tasks and at most 28 threads", starts, peak)
	}
}

// A stream of small tasks leaves admissions to those behind it: on a machine
// far below the limit one goes every two seconds.
func TestStreamOfSmallTasksKeepsPace(t *testing.T) {
	starts, peak := queueOf(t, 40, 2, 1, time.Second, 7*time.Second, 30*time.Second)
	t.Logf("starts %v, at most %d ready to run", starts, peak)
	if len(starts) < 14 {
		t.Fatalf("%d tasks started in 30 s, want at least 14: %v", len(starts), starts)
	}
}

// The pause is short while both means are below 0.6 of the limit, and whole
// when the last seconds, the window or an unknown count say otherwise.
func TestPauseFollowsMeasuredLoad(t *testing.T) {
	const whole, short = 5 * time.Second, 2 * time.Second
	for _, tc := range []struct {
		name          string
		before, after int // runnable in the first seven seconds and the last three
		want          time.Duration
	}{
		{"calm", 1, 1, short},
		{"below the share", 11, 11, short},
		{"at the share", 12, 12, whole},
		{"the last seconds are over", 1, 13, whole},
		{"the window is over", 18, 1, whole},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w runnableWindow
			at := time.Duration(time.Unix(1_800_000_000, 0).UnixNano())
			for i := range 11 {
				n := tc.before
				if i > 7 {
					n = tc.after
				}
				w.add(bootStamp{BootID: "synthetic", At: at + time.Duration(i)*time.Second}, n, 10*time.Second)
			}
			m := &machine{window: w, runnableKnown: true, runnableLimit: 20}
			m.l.Interval = whole
			for _, s := range w.Samples {
				m.runnable += float64(s.Sum) / float64(s.Readings) / float64(len(w.Samples))
			}
			if got := m.admissionPause(); got != tc.want {
				t.Errorf("pause %s at %g runnable, want %s", got, m.runnable, tc.want)
			}
			if m.runnableKnown = false; m.admissionPause() != whole {
				t.Error("a pause was cut on an unknown count")
			}
		})
	}
}

// The end of the task admitted last gives no pause away for one before it
// that still runs unseen.
func TestPauseCountsFromTheYoungestRunningTask(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alive time.Duration // the age of the task still running, 0 for none
		held  bool
	}{
		{"none runs", 0, false},
		{"one a second old", time.Second, true},
		{"one past the pause", 3 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, now, _ := idleMachine(t)
			if tc.alive > 0 {
				release := putAdmissionRecord(t, path, liveAdmission{bootStamp: syntheticStamp(now.Add(-tc.alive)), Task: "projectA:test"})
				defer func() { _ = release() }()
			}
			endedAdmission(t, path, now.Add(-500*time.Millisecond))
			m := measuredMachine(t, &now, path)
			m.runnableKnown, m.runnableLimit = true, 16
			b, err := m.checkInterval(path, busyness{})
			if err != nil || (b.why == WhySettle) != tc.held {
				t.Fatalf("%+v, %v; want held %v", b, err, tc.held)
			}
			if tc.held && !b.retryAt.Equal(now.Add(time.Second)) {
				t.Errorf("held until %s, want a second more", b.retryAt)
			}
		})
	}
	// A marker that cannot be read counts from the last admission.
	path, now, _ := idleMachine(t)
	release := putAdmissionRecord(t, path, liveAdmission{Task: "projectA:older"})
	defer func() { _ = release() }()
	endedAdmission(t, path, now.Add(-500*time.Millisecond))
	m := measuredMachine(t, &now, path)
	if b, err := m.checkInterval(path, busyness{}); err != nil || b.why != WhySettle {
		t.Errorf("beside a task with no start time: %+v, %v; want the pause", b, err)
	}
}
