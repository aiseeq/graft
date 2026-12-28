package loadgate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// idleMachine is a machine with a limit of 16 whose last admission, with no
// live marker, and whose last runnable sample are five minutes old.
func idleMachine(t *testing.T) (path string, now time.Time, setRunnable func(int)) {
	t.Helper()
	setRunnable, _, _ = fakeMachine(t)
	setRunnableLimit(t, 16)
	path = filepath.Join(t.TempDir(), "load.lock")
	now = time.Unix(1_800_000_000, 0)
	r3Seed(t, path, "synthetic", now.Add(-5*time.Minute), 1)
	lastAdmittedAt(t, path, now.Add(-5*time.Minute))
	return path, now, setRunnable
}

// aboveCalm is fakeMachine with 14 tasks ready to run of the 22 allowed: the
// pause after an admission is the whole of load.interval.
func aboveCalm(t *testing.T) {
	t.Helper()
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(14)
}

func syntheticStamp(at time.Time) bootStamp {
	return bootStamp{BootID: "synthetic", At: time.Duration(at.UnixNano())}
}

func lastAdmittedAt(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := writeStamp(path, syntheticStamp(at)); err != nil {
		t.Fatal(err)
	}
}

// volley queues n tasks at once on the machine of idleMachine and returns
// when each started, from the moment they came. Tasks run on; started is
// called at each start. A wait over a minute ends the volley.
func volley(t *testing.T, path string, now *time.Time, n int, started func(int)) []time.Duration {
	t.Helper()
	start := *now
	var at []time.Duration
	for range n {
		m := measuredMachine(t, now, path)
		advance := m.sleep
		m.sleep = func(ctx context.Context, d time.Duration) error {
			if now.Sub(m.admissionStart) >= 50*time.Second {
				return context.Canceled
			}
			return advance(ctx, d)
		}
		adm, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
		if errors.Is(err, context.Canceled) {
			return at
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = release() })
		at = append(at, adm.AdmittedAt.Sub(start))
		started(len(at))
	}
	return at
}

// The first task of an idle machine does not collect the whole window: LA1
// has seen the last minute. The second fills the window, as the load of the
// first one has not reached LA1 yet, and the others follow at the short pause.
func TestVolleyOnIdleMachine(t *testing.T) {
	path, now, _ := idleMachine(t)
	got := volley(t, path, &now, 5, func(int) {})
	t.Logf("five tasks on an idle machine start at %v", got)
	want := []time.Duration{time.Second, 10 * time.Second, 12 * time.Second, 14 * time.Second, 16 * time.Second}
	if !slices.Equal(got, want) {
		t.Fatalf("starts %v, want %v", got, want)
	}
	var short []string
	for _, rec := range admissions(t) {
		if rec.Verdict == "admitted" {
			short = append(short, rec.ShortWindow)
		}
	}
	wantShort := "1s of 10s: runnable 1 and load average 1m 0.00 are below 12 (0.75 of the limit 16), no task admitted in the last 1m0s still runs"
	if len(short) != 5 || short[0] != wantShort || strings.Join(short[1:], "") != "" {
		t.Fatalf("recorded grounds %q, want only the first admission with %q", short, wantShort)
	}
}

// Each task of the volley puts six tasks on the CPU at once and LA1 does not
// show them yet. The runnable mean stops the volley at the limit.
func TestVolleyStopsAtRunnableLimit(t *testing.T) {
	path, now, setRunnable := idleMachine(t)
	got := volley(t, path, &now, 5, func(running int) { setRunnable(6 * running) })
	t.Logf("five tasks of six threads start at %v", got)
	if len(got) != 4 || got[1]-got[0] < 5*time.Second || got[1] < 10*time.Second {
		t.Fatalf("starts %v, want four, the second after a full window", got)
	}
}

// What LA1 cannot vouch for keeps the full window.
func TestShortWindowGrounds(t *testing.T) {
	put := func(t *testing.T, path string, a liveAdmission) {
		t.Helper()
		a.Task = "projectA:test"
		release := putAdmissionRecord(t, path, a)
		t.Cleanup(func() { _ = release() })
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, path string, now time.Time, setRunnable func(int))
		past  string
		want  time.Duration
	}{
		{name: "idle", want: time.Second},
		{name: "LA1 under the margin", want: time.Second, setup: func(t *testing.T, _ string, _ time.Time, _ func(int)) { setLoadavg(t, 11.99) }},
		{name: "LA1 at the margin", want: 10 * time.Second, setup: func(t *testing.T, _ string, _ time.Time, _ func(int)) { setLoadavg(t, 12) }},
		{name: "runnable under the margin", want: time.Second, setup: func(_ *testing.T, _ string, _ time.Time, set func(int)) { set(11) }},
		{name: "runnable at the margin", want: 10 * time.Second, setup: func(_ *testing.T, _ string, _ time.Time, set func(int)) { set(12) }},
		{name: "LA1 unknown", past: "the user said so", want: 10 * time.Second, setup: func(t *testing.T, _ string, _ time.Time, _ func(int)) {
			if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
				t.Fatal(err)
			}
		}},
		// The LA1 limit is the 22 threads then.
		{name: "LA1 at the margin of the threads", want: 10 * time.Second, setup: func(t *testing.T, _ string, _ time.Time, _ func(int)) {
			setRunnableLimit(t, 100)
			setLoadavg(t, 16.5)
		}},
		{name: "LA1 at the margin of half mode", want: 10 * time.Second, setup: func(t *testing.T, _ string, _ time.Time, _ func(int)) {
			dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "akit")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "half-until"), []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			setLoadavg(t, 6)
		}},
		// The first reading comes at once, the decision a second later.
		{name: "last admission a minute ago", want: time.Second, setup: func(t *testing.T, path string, now time.Time, _ func(int)) {
			lastAdmittedAt(t, path, now.Add(-time.Minute))
		}},
		{name: "last admission fresh, its marker unknown", want: 10 * time.Second, setup: func(t *testing.T, path string, now time.Time, _ func(int)) {
			lastAdmittedAt(t, path, now.Add(-45*time.Second))
		}},
		{name: "last task ended, the one before fresh", want: 10 * time.Second, setup: func(t *testing.T, path string, now time.Time, _ func(int)) {
			put(t, path, liveAdmission{bootStamp: syntheticStamp(now.Add(-45 * time.Second))})
			endedAdmission(t, path, now.Add(-20*time.Second))
		}},
		{name: "last task ended, the one before old", want: time.Second, setup: func(t *testing.T, path string, now time.Time, _ func(int)) {
			put(t, path, liveAdmission{bootStamp: syntheticStamp(now.Add(-time.Minute))})
			endedAdmission(t, path, now.Add(-20*time.Second))
		}},
		{name: "a running task of an older graft", want: 10 * time.Second, setup: func(t *testing.T, path string, now time.Time, _ func(int)) {
			put(t, path, liveAdmission{Admitted: now.Add(-time.Hour)})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, now, setRunnable := idleMachine(t)
			if tc.setup != nil {
				tc.setup(t, path, now, setRunnable)
			}
			m := measuredMachine(t, &now, path)
			adm, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, tc.past, m)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			lines := admissions(t)
			last := lines[len(lines)-1]
			if got := adm.AdmittedAt.Sub(m.admissionStart); got != tc.want || last.Verdict != "admitted" || (last.ShortWindow != "") != (tc.want == time.Second) {
				t.Fatalf("admitted after %s, want %s; recorded %s on %q", got, tc.want, last.Verdict, last.ShortWindow)
			}
		})
	}
}

// endedAdmission leaves the stamp of a task admitted at at and gone since.
func endedAdmission(t *testing.T, path string, at time.Time) {
	t.Helper()
	marker := filepath.Base(path) + ".gone.admitted"
	if err := writeLast(path, lastAdmission{bootStamp: syntheticStamp(at), Admitted: marker}); err != nil {
		t.Fatal(err)
	}
}

// A marker that cannot be read says nothing about its task.
func TestUnreadableMarkerKeepsThePauses(t *testing.T) {
	path, now, _ := idleMachine(t)
	marker := filepath.Base(path) + ".loop.admitted"
	if err := os.Symlink(marker, filepath.Join(filepath.Dir(path), marker)); err != nil {
		t.Fatal(err)
	}
	if err := writeLast(path, lastAdmission{bootStamp: syntheticStamp(now.Add(-time.Second)), Admitted: marker}); err != nil {
		t.Fatal(err)
	}
	m := measuredMachine(t, &now, path)
	b, err := m.checkInterval(path, busyness{})
	if err != nil || b.why != WhySettle || b.text != "less than 5s since the last admission" || !b.retryAt.Equal(now.Add(4*time.Second)) {
		t.Fatalf("a failed probe of the last task's marker: %+v, %v; want the rest of the interval", b, err)
	}
	// Beside an old admission the same marker keeps the full window, and the
	// log says why.
	lastAdmittedAt(t, path, now.Add(-5*time.Minute))
	var log strings.Builder
	m.log = &log
	if b, err := m.measure(t.Context(), true, path); err != nil || b.why != "" {
		t.Fatal(b, err)
	}
	m.seat, m.window = &seat{}, runnableWindow{Since: 1, Updated: 1 + shortWindow}
	b = m.checkWindow(path)
	if b.text != "collecting runnable measurements for another 9s" || !strings.Contains(log.String(), "running tasks not read, filling the whole runnable window: ") {
		t.Fatalf("%+v beside a marker that cannot be read, log %q; want the full window", b, log.String())
	}
}

// A task that runs on for a minute is in LA1: it no longer holds the next
// head to the full window.
func TestShortWindowBesideLongTask(t *testing.T) {
	path, now, _ := idleMachine(t)
	run := func(int) {}
	volley(t, path, &now, 1, run)
	now = now.Add(2 * time.Minute)
	if got := volley(t, path, &now, 2, run); !slices.Equal(got, []time.Duration{time.Second, 10 * time.Second}) {
		t.Fatalf("starts %v beside a task two minutes old, want 1s and 10s", got)
	}
}

// A head that waits finds at its next reading, not before, that the last task
// has ended: a task gone in the middle of a pause does not cut it short.
func TestLastTaskEndsInsideThePause(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		interval, endsAt, want time.Duration // after the last admission; the head comes at 1s
	}{
		{"the interval ends first", 5 * time.Second, 2500 * time.Millisecond, 5 * time.Second},
		{"the poll ends first", 13 * time.Second, 2500 * time.Millisecond, 6 * time.Second},
		{"runs on", 13 * time.Second, time.Hour, 13 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aboveCalm(t)
			path := filepath.Join(t.TempDir(), "load.lock")
			now := time.Unix(1_800_000_000, 0)
			r3Seed(t, path, "synthetic", now, 14)
			first, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", measuredMachine(t, &now, path))
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			now = now.Add(time.Second)
			m := measuredMachine(t, &now, path)
			m.l.Interval = tc.interval
			advance, ended := m.sleep, false
			m.sleep = func(ctx context.Context, d time.Duration) error {
				if err := advance(ctx, d); err != nil {
					return err
				}
				if !ended && now.Sub(first.AdmittedAt) >= tc.endsAt {
					ended = true
					return release()
				}
				return nil
			}
			next, done, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			if got := next.AdmittedAt.Sub(first.AdmittedAt); got != tc.want {
				t.Fatalf("started %s after the last admission, want %s", got, tc.want)
			}
		})
	}
}
