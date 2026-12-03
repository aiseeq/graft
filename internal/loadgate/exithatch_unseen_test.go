package loadgate

import (
	"io"
	"path/filepath"
	"testing"
	"time"
)

// freezeReserveAge holds the clock the unseen share is aged by.
func freezeReserveAge(t *testing.T, now func() time.Time) {
	t.Helper()
	old := reserveAgeNow
	reserveAgeNow = now
	t.Cleanup(func() { reserveAgeNow = old })
}

func exitHatchMachine(now *time.Time, avg1, candidate float64) *machine {
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:candidate")
	m.runnable, m.runnableLimit, m.runnableKnown = 1, 12, true
	m.avg1, m.avg1Known, m.candidate = avg1, true, candidate
	m.now = func() time.Time { return *now }
	return m
}

// pollUntilAdmitted polls the queue check every poll interval for one exit
// hatch delay and more; update runs before each poll.
func pollUntilAdmitted(t *testing.T, m *machine, path string, now *time.Time, update func()) {
	t.Helper()
	m.l.Poll = 5 * time.Second // the queue's own poll, not testLoad's: each one reads the reserves
	if b, err := m.reservesBusy(path); err != nil || b.why != WhyReserve || !m.exitHatch || !m.exitHatchSince.Equal(*now) {
		t.Fatalf("first check = %+v exitHatch=%v since=%s err=%v; want the exit hatch series to start", b, m.exitHatch, m.exitHatchSince, err)
	}
	start := *now
	for now.Sub(start) <= exitHatchDelay+time.Minute {
		*now = now.Add(m.pollInterval())
		update()
		b, err := m.reservesBusy(path)
		if err != nil {
			t.Fatal(err)
		}
		if b.why == "" {
			if now.Sub(start) < exitHatchDelay {
				t.Fatalf("admitted after %s, before the exit hatch delay %s", now.Sub(start), exitHatchDelay)
			}
			return
		}
	}
	t.Fatalf("not admitted by the exit hatch after %s of qualifying measures", now.Sub(start))
}

// A task admitted and measured hours ago leaves a residue of e^-age/τ unseen
// cores that never reaches zero; the exit hatch must still open beside it
// (the queue stood for hours on 29.11 behind a candidate of 6.5 at la1 8–11).
func TestExitHatchOpensBesideLongRunningTask(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 12)
	setLoadavg(t, 8)
	now := time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)
	freezeReserveAge(t, func() time.Time { return now })
	path := filepath.Join(t.TempDir(), "load.lock")
	old := now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	release := putAdmissionRecord(t, path, reserveData{Cores: .5, Rate: 3, EMA: 0, At: old, ObservedCores: 3, ObservedAt: old, Admitted: old, Task: "long-task"})
	defer func() { _ = release() }()
	m := exitHatchMachine(&now, 8, 6.5)
	pollUntilAdmitted(t, m, path, &now, func() {})
}

// A long task that keeps measuring a little above its EMA has a small fresh
// unseen part at every poll; the exit hatch counts it and still opens.
func TestExitHatchOpensBesideTaskWithFreshSmallUnseen(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 12)
	setLoadavg(t, 8)
	now := time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)
	freezeReserveAge(t, func() time.Time { return now })
	path := filepath.Join(t.TempDir(), "load.lock")
	admitted := now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	var release func() error
	measure := func() {
		if release != nil {
			_ = release()
		}
		at := now.Format(time.RFC3339Nano)
		release = putAdmissionRecord(t, path, reserveData{Cores: .5, Rate: 3.3, EMA: 3, At: at, ObservedCores: 3.3, ObservedAt: at, Admitted: admitted, Task: "long-task"})
	}
	measure()
	defer func() { _ = release() }()
	m := exitHatchMachine(&now, 8, 6.5)
	pollUntilAdmitted(t, m, path, &now, measure)
}

// The unseen part counts in the exit hatch as in the forecast: a candidate
// that fits beside the load average alone but not beside its unseen part waits,
// and unseen that brings the load to the limit restarts the series.
func TestExitHatchCountsUnseen(t *testing.T) {
	now := time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)
	m := exitHatchMachine(&now, 8, 3.6)
	if b := m.exitHatchBusy(3.6, .5); b.why != WhyReserve {
		t.Fatalf("la1 8 + unseen 0.5 + candidate 3.6 at limit 12 = %+v, want a wait", b)
	}
	if b := m.exitHatchBusy(3.6, 0); b.why != "" {
		t.Fatalf("la1 8 + candidate 3.6 at limit 12 = %+v, want admission", b)
	}
	if b := m.exitHatchBusy(6.5, .5); b.why != WhyReserve || !m.exitHatchSince.Equal(now) {
		t.Fatalf("series start = %+v since=%s", b, m.exitHatchSince)
	}
	now = now.Add(m.pollInterval())
	if b := m.exitHatchBusy(6.5, 4); b.why != WhyReserve || !m.exitHatchSince.IsZero() {
		t.Fatalf("la1 8 + unseen 4 at limit 12 = %+v since=%s, want the series reset", b, m.exitHatchSince)
	}
}

// One high instant runnable reading in the series holds that poll only: the
// hatch still opens after its delay at a poll whose reading is low; runnable
// high for longer than the series gap starts the series again.
func TestExitHatchSurvivesSingleRunnableSpike(t *testing.T) {
	now := time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)
	m := exitHatchMachine(&now, 8, 6.5)
	poll := 5 * time.Second
	m.l.Poll = poll
	start := now
	if b := m.exitHatchBusy(6.5, 0); b.why != WhyReserve || !m.exitHatchSince.Equal(start) {
		t.Fatalf("series start = %+v since=%s", b, m.exitHatchSince)
	}
	for now.Sub(start) < exitHatchDelay {
		now = now.Add(poll)
		m.runnable = 1
		if now.Sub(start) == time.Minute {
			m.runnable = 21
		}
		b := m.exitHatchBusy(6.5, 0)
		if m.runnable >= 12 {
			if b.why != WhyReserve || !m.exitHatchSince.Equal(start) {
				t.Fatalf("spike = %+v since=%s; want a hold that keeps the series from %s", b, m.exitHatchSince, start)
			}
			continue
		}
		if now.Sub(start) < exitHatchDelay && b.why == "" {
			t.Fatalf("admitted after %s, before the delay", now.Sub(start))
		}
	}
	if !m.exitHatchAfter {
		t.Fatalf("not admitted after %s with one spike; since=%s", now.Sub(start), m.exitHatchSince)
	}
	m.resetExitHatchSeries("test_reset")
	m.runnable = 1
	m.exitHatchBusy(6.5, 0)
	m.runnable = 21
	for range 8 {
		now = now.Add(poll)
		m.exitHatchBusy(6.5, 0)
	}
	m.runnable = 1
	now = now.Add(poll)
	m.exitHatchBusy(6.5, 0)
	if !m.exitHatchSince.Equal(now) {
		t.Fatalf("series after 40s of high runnable started at %s; want a fresh start at %s", m.exitHatchSince, now)
	}
}

// reservesBusy hands the unseen cores to the exit hatch: a task whose reserve
// has just ended but whose measured rate the load average does not show yet
// holds a candidate that would fit beside the load average alone.
func TestReservesBusyCountsUnseenWithoutLiveReserve(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 12)
	setLoadavg(t, 8)
	now := time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)
	freezeReserveAge(t, func() time.Time { return now })
	path := filepath.Join(t.TempDir(), "load.lock")
	at := now.Add(-time.Second).Format(time.RFC3339Nano)
	release := putAdmissionRecord(t, path, reserveData{Cores: 4, Rate: 4, EMA: .1, At: at, ObservedCores: 4, ObservedAt: at, Admitted: now.Add(-5 * time.Second).Format(time.RFC3339Nano), Task: "fresh-a"})
	defer func() { _ = release() }()
	m := exitHatchMachine(&now, 8, 3.5)
	if b, err := m.reservesBusy(path); err != nil || b.why != WhyReserve {
		t.Fatalf("la1 8 + unseen 3.9 + candidate 3.5 at limit 12 = %+v, %v; want a wait", b, err)
	}
}

// A runnable spike does not hide the load average: la1 at the limit in the
// same poll resets the series.
func TestExitHatchRunnableSpikeStillResetsOnLoadAverage(t *testing.T) {
	now := time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)
	m := exitHatchMachine(&now, 8, 6.5)
	m.l.Poll = 5 * time.Second
	m.exitHatchBusy(6.5, 0)
	now = now.Add(5 * time.Second)
	m.runnable, m.avg1 = 21, 13
	if b := m.exitHatchBusy(6.5, 0); b.why != WhyReserve || !m.exitHatchSince.IsZero() {
		t.Fatalf("runnable 21 and la1 13 = %+v since=%s; want a reset", b, m.exitHatchSince)
	}
}
