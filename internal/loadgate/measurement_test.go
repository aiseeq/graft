package loadgate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/pressure"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// The fake clock advances only on a sample or a queue pause. Every call
// starts a new machine, as independent graft processes do.
// setLimits gives m limits of its own instead of the user's file.
func setLimits(m *machine, limits pressure.Limits) {
	m.limits, m.limitsErr = limits, nil
	m.readLimits = func() (pressure.Limits, error) { return limits, nil }
}

func setSwapWindow(m *machine, window time.Duration) {
	limits := m.limits
	limits.SwapWindow = window
	setLimits(m, limits)
}

func measuredMachine(t *testing.T, now *time.Time, path string) *machine {
	t.Helper()
	m := newMachine(userconfig.DefaultLoad, io.Discard, "build", "projectA:build")
	setSwapWindow(m, time.Second)
	m.admissionStart = *now
	m.now = func() time.Time { return *now }
	m.bootNow = func() (bootStamp, error) {
		return bootStamp{BootID: "synthetic", At: time.Duration(now.UnixNano())}, nil
	}
	advance := func(_ context.Context, d time.Duration) error {
		if d < 0 || now.Sub(m.admissionStart) > time.Minute {
			t.Fatalf("unbounded wait at %v for %s", *now, d)
		}
		*now = now.Add(d)
		return nil
	}
	m.sampleSleep = advance
	m.sleep = func(ctx context.Context, d time.Duration) error {
		if holders, err := lock.Holders(path); err != nil || len(holders) > 0 {
			t.Fatalf("queue held during pause: %v, %v", holders, err)
		}
		return advance(ctx, d)
	}
	return m
}

func TestMeasuredAdmissionInterval(t *testing.T) {
	fakeMachine(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	var previous time.Time
	for i := range 4 {
		m := measuredMachine(t, &now, path)
		switch i {
		case 2:
			m.l.Interval = 3 * time.Second
		case 3:
			m.l.Interval = 13 * time.Second
		}
		adm, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
		if err != nil {
			t.Fatal(err)
		}
		// Every task keeps running: the interval waits for the load of the
		// last one to show, and none of them has to finish first.
		defer release()
		if i == 0 {
			if m.decision.SinceLastS != nil || adm.Waits[WhySettle] != m.l.Settle || !adm.AdmittedAt.Equal(m.admissionStart.Add(m.l.Settle)) {
				t.Fatalf("first admission %+v", adm)
			}
		} else {
			want := m.l.Interval
			if got := adm.AdmittedAt.Sub(previous); got != want || field(m.decision.SinceLastS) != want.Seconds() || adm.Waits[WhySettle] != want {
				t.Fatalf("gap %s, decision %+v, waits %v, want %s", got, m.decision, adm.Waits, want)
			}
		}
		previous = adm.AdmittedAt
	}
	lines := admissions(t)
	last := lines[len(lines)-1]
	if last.Verdict != "admitted" || field(last.SinceLastS) != 13 || field(last.Runnable) != 1 || field(last.LA1) != 0 || last.WaitedS != 13 || last.Waits[WhySettle] != 13 {
		t.Fatalf("last decision %+v", last)
	}
}

// Five busy readings after a calm admission bring the shared ten-second
// mean to exactly 16. Reaching the next interval must not admit a task.
func TestMeasuredThresholdAtInterval(t *testing.T) {
	set, _, _ := fakeMachine(t)
	setRunnableLimit(t, 16)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	r3Seed(t, path, "synthetic", now, 1)
	m := measuredMachine(t, &now, path)
	stamp, _ := m.bootNow()
	if err := writeStamp(path, stamp); err != nil {
		t.Fatal(err)
	}
	advance := m.sleep
	m.sleep = func(ctx context.Context, d time.Duration) error {
		if now.Sub(m.admissionStart) >= 5*time.Second {
			return context.Canceled
		}
		set(31)
		return advance(ctx, d)
	}
	_, done, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
	if done != nil {
		defer done()
	}
	if !errors.Is(err, context.Canceled) || field(m.decision.SinceLastS) != 5 || field(m.decision.Runnable) != 16 {
		t.Fatalf("at interval: %+v, %v", m.decision, err)
	}
}

func TestMeasuredThreshold(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnableLimit(t, 16)
	setRunnable(16)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	m := measuredMachine(t, &now, path)
	m.sleep = func(context.Context, time.Duration) error {
		now = now.Add(time.Second)
		return context.Canceled
	}
	adm, _, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
	if !errors.Is(err, context.Canceled) || adm.Waits[WhyLoad] <= 0 || field(m.decision.Runnable) != 16 {
		t.Fatalf("at threshold: %+v, %v", adm, err)
	}
	if _, err := os.Stat(path + ".last"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refusal updated last admission: %v", err)
	}
	setRunnable(15)
	setLoadavg(t, 15.99)
	if b, err := m.measure(t.Context(), true, path); err != nil || b.why != "" {
		t.Fatalf("LA1 below limit 16: %+v, %v", b, err)
	}
	setLoadavg(t, 16)
	if b, err := m.measure(t.Context(), true, path); err != nil || b.why != WhyLoad {
		t.Fatalf("LA1 at limit 16: %+v, %v", b, err)
	}
}

// A ten-second runnable mean below the pressure.yaml limit can miss the gaps
// between bursts of a multi-process task. LA1 at or above that same limit
// holds the task even while it is below the machine's 22 threads.
func TestLA1StopsAtPressureLimit(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnableLimit(t, 12)
	setRunnable(11)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	m := measuredMachine(t, &now, path)
	setLoadavg(t, 21.53)
	b, err := m.measure(t.Context(), true, path)
	want := "load average 1m 21.53 is at or above 12 (pressure.yaml runnable)"
	if err != nil || b.why != WhyLoad || b.key != "pressure:cpu:la1_over" || b.text != want {
		t.Fatalf("runnable 11, LA1 21.53 under limit 12 and 22 threads: %+v, %v; want wait %q", b, err, want)
	}
	setLoadavg(t, 12)
	if b, err := m.measure(t.Context(), true, path); err != nil || b.why != WhyLoad {
		t.Fatalf("LA1 at limit 12: %+v, %v; want wait", b, err)
	}
	setLoadavg(t, 11.99)
	if b, err := m.measure(t.Context(), true, path); err != nil || b.why != "" {
		t.Fatalf("LA1 11.99 under limit 12: %+v, %v; want admission", b, err)
	}
}

// Half mode halves the LA1 stop as it does the runnable limit.
func TestLA1StopInHalfMode(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnableLimit(t, 12)
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "akit")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "half-until"), []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	m := measuredMachine(t, &now, path)
	setRunnable(6)
	setLoadavg(t, 0)
	b, err := m.measure(t.Context(), true, path)
	if err != nil || b.why != WhyLoad || b.key != "pressure:cpu:runnable_over:half" || m.runnableLimit != 6 {
		t.Fatalf("runnable 6 at half limit 6: %+v, limit %v, %v; want runnable wait", b, m.runnableLimit, err)
	}
	setRunnable(5)
	setLoadavg(t, 5.99)
	if b, err := m.measure(t.Context(), true, path); err != nil || b.why != "" {
		t.Fatalf("runnable 5, LA1 5.99 under half limit 6: %+v, %v; want admission", b, err)
	}
	setLoadavg(t, 6)
	b, err = m.measure(t.Context(), true, path)
	want := "load average 1m 6.00 is at or above 6 (pressure.yaml runnable, halved in half mode)"
	if err != nil || b.why != WhyLoad || b.text != want {
		t.Fatalf("LA1 6 in half mode: %+v, %v; want wait %q", b, err, want)
	}
}

// The LA1 stop is the pressure.yaml limit or the thread count, the lower,
// and half mode halves what that gives.
func TestLA1LimitHalvesAfterThreads(t *testing.T) {
	half := time.Unix(1_800_000_000, 0)
	for _, c := range []struct {
		runnable float64
		threads  int
		half     bool
		want     float64
		source   string
	}{
		{12, 22, false, 12, "pressure.yaml runnable"},
		{12, 22, true, 6, "pressure.yaml runnable, halved in half mode"},
		{12, 5, false, 5, "machine threads"},
		{12, 5, true, 2.5, "machine threads, halved in half mode"},
		{24, 22, false, 22, "machine threads"},
		{24, 22, true, 11, "machine threads, halved in half mode"},
		{0, 22, true, 11, "machine threads, halved in half mode"},
		{0, 0, true, 0, "machine threads"},
	} {
		load := pressure.Load{Threads: c.threads}
		if c.half {
			load.HalfUntil = half
		}
		got, source := la1Limit(pressure.Limits{Runnable: c.runnable}, load)
		if got != c.want || source != c.source {
			t.Errorf("runnable %g, threads %d, half %v: %g (%s), want %g (%s)", c.runnable, c.threads, c.half, got, source, c.want, c.source)
		}
	}
}

// A pressure.yaml limit above the thread count leaves the LA1 stop at the
// thread count, 22, and half mode halves that, to 11.
func TestLA1StopAtThreadsHalvedInHalfMode(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnableLimit(t, 24)
	setRunnable(1)
	lock := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	m := measuredMachine(t, &now, lock)
	for _, c := range []struct {
		half      bool
		under, at float64
		want      string
	}{
		{false, 21.99, 22, "load average 1m 22.00 is at or above 22 (machine threads)"},
		{true, 10.99, 11, "load average 1m 11.00 is at or above 11 (machine threads, halved in half mode)"},
	} {
		if c.half {
			dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "akit")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "half-until"), []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		setLoadavg(t, c.under)
		if b, err := m.measure(t.Context(), true, lock); err != nil || b.why != "" {
			t.Fatalf("half %v, LA1 %g under the stop: %+v, %v; want admission", c.half, c.under, b, err)
		}
		setLoadavg(t, c.at)
		b, err := m.measure(t.Context(), true, lock)
		if err != nil || b.why != WhyLoad || b.text != c.want {
			t.Fatalf("half %v, LA1 %g: %+v, %v; want wait %q", c.half, c.at, b, err, c.want)
		}
	}
}

// Without a runnable limit in pressure.yaml the LA1 stop is the machine's
// thread count, halved in half mode.
func TestLA1StopsAtThreadsWithoutPressureLimit(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "akit", "pressure.yaml")
	if err := os.WriteFile(path, []byte("max_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setRunnable(11)
	lock := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	m := measuredMachine(t, &now, lock)
	setLoadavg(t, 21.99)
	if b, err := m.measure(t.Context(), true, lock); err != nil || b.why != "" {
		t.Fatalf("LA1 21.99 under 22 threads: %+v, %v; want admission", b, err)
	}
	setLoadavg(t, 22)
	b, err := m.measure(t.Context(), true, lock)
	want := "load average 1m 22.00 is at or above 22 (machine threads)"
	if err != nil || b.why != WhyLoad || b.text != want {
		t.Fatalf("LA1 at 22 threads: %+v, %v; want wait %q", b, err, want)
	}
}

func TestMeasuredExternalLoad(t *testing.T) {
	setRunnable, setIO, _ := fakeMachine(t)
	setRunnableLimit(t, 16)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	m := measuredMachine(t, &now, path)
	// No PID entries. Only procs_running reflects this load. A last-point
	// dip must not hide it, nor should a final spike veto a calm window.
	check := func(points [3]int, want float64, why string) {
		t.Helper()
		setRunnable(points[0])
		samples := 0
		m.sampleSleep = func(_ context.Context, d time.Duration) error {
			if d != time.Second {
				t.Fatalf("sample spacing %s", d)
			}
			now = now.Add(d)
			samples++
			setRunnable(points[samples])
			return nil
		}
		b, err := m.measure(t.Context(), true, path)
		if err != nil || b.why != why || samples != 2 || field(m.decision.Runnable) != want || field(m.decision.LA1) != 0 {
			t.Fatalf("%v: %v, %v, runnable %v", points, b, err, field(m.decision.Runnable))
		}
	}
	check([3]int{25, 22, 1}, 16, WhyLoad)
	check([3]int{14, 14, 19}, 47.0/3, "")
	setIO("25")
	check([3]int{14, 14, 19}, 47.0/3, WhyIO)
}

// The preceding task has just started. The machine clock also drives the
// synthetic /proc, so a missed second of load cannot be hidden by test timing.
func TestRunnableSettleWindow(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		window, highFrom, highThrough, admitAt int
		mean                                   float64
	}{
		// The final two seconds alone would make a three-point average busy.
		{"two-second spike", 10, 9, 10, 10, (8*4 + 2*35) / 10.0},
		// At t=10 the last two seconds are calm. At t=14 the last four
		// busy points still count, giving (4*35 + 6*4)/10 = 16.4.
		{"sustained then calm", 10, 0, 8, 18, 4},
		{"configured window", 6, 5, 6, 6, (4*4 + 2*35) / 6.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRunnable, _, _ := fakeMachine(t)
			setRunnableLimit(t, 16)
			path := filepath.Join(t.TempDir(), "load.lock")
			start := time.Unix(1_800_000_000, 0)
			if err := os.WriteFile(path+".last", []byte(start.Format(time.RFC3339Nano)), 0600); err != nil {
				t.Fatal(err)
			}
			now := start
			m := measuredMachine(t, &now, path)
			m.l.Settle = time.Duration(tc.window) * time.Second
			m.l.Interval = m.l.Settle
			m.l.Poll = 4 * time.Second
			update := func() {
				sec := int(now.Sub(start) / time.Second)
				if sec >= tc.highFrom && sec <= tc.highThrough {
					setRunnable(35)
				} else {
					setRunnable(4)
				}
			}
			update()
			advance := m.sampleSleep
			tick := func(ctx context.Context, d time.Duration) error {
				if err := advance(ctx, d); err != nil {
					return err
				}
				update()
				return nil
			}
			m.sleep, m.sampleSleep = tick, tick
			adm, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if gap := adm.AdmittedAt.Sub(start); gap != time.Duration(tc.admitAt)*time.Second || field(m.decision.Runnable) != tc.mean {
				t.Fatalf("admitted at %s, mean %g, want %ds and %g", gap, field(m.decision.Runnable), tc.admitAt, tc.mean)
			}
		})
	}
}

// The interval waits for the load of the last admitted task to show in the
// readings. Once that task has ended there is nothing left to show: the next
// one is admitted at once while the load is below the limits. While it still
// runs, the next one waits out the interval as before.
func TestIntervalEndsWithLastTask(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ended bool
		gap   time.Duration
	}{
		{"last task ended", true, time.Second},
		{"last task running", false, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeMachine(t)
			path := filepath.Join(t.TempDir(), "load.lock")
			now := time.Unix(1_800_000_000, 0)
			first, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", measuredMachine(t, &now, path))
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if tc.ended {
				if err := release(); err != nil {
					t.Fatal(err)
				}
			}
			now = now.Add(time.Second)
			m := measuredMachine(t, &now, path)
			next, done, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", m)
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			var said []string
			for _, rec := range admissions(t) {
				if rec.Verdict == "wait" {
					said = append(said, rec.Why)
				}
			}
			waited := slices.Contains(said, "less than 5s since the last admission")
			if got := next.AdmittedAt.Sub(first.AdmittedAt); got != tc.gap || waited == tc.ended || next.Waits[WhySettle] != tc.gap-time.Second || field(m.decision.SinceLastS) != tc.gap.Seconds() {
				t.Fatalf("admitted %s after the last one (want %s), settle waits %s, since last %v, wait reasons %q", got, tc.gap, next.Waits[WhySettle], field(m.decision.SinceLastS), said)
			}
		})
	}
}
