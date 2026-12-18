package loadgate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// The fake clock advances only on a sample or a queue pause. Every call
// starts a new machine, as independent graft processes do.
func measuredMachine(t *testing.T, now *time.Time, path string) *machine {
	t.Helper()
	m := newMachine(userconfig.DefaultLoad, io.Discard, "build", "projectA:build")
	m.limits.SwapWindow = time.Second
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
		adm, release, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m)
		if err != nil {
			t.Fatal(err)
		}
		// Keep the first one running. Completion of later tasks must neither
		// shorten the interval nor require the earlier command to finish.
		if i == 0 {
			defer release()
		} else if err := release(); err != nil {
			t.Fatal(err)
		}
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
	_, done, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m)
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
	adm, _, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m)
	if !errors.Is(err, context.Canceled) || adm.Waits[WhyLoad] <= 0 || field(m.decision.Runnable) != 16 {
		t.Fatalf("at threshold: %+v, %v", adm, err)
	}
	if _, err := os.Stat(path + ".last"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refusal updated last admission: %v", err)
	}
	setRunnable(15)
	setLoadavg(t, 21)
	if b, err := m.measure(t.Context(), true, path); err != nil || b.why != "" {
		t.Fatalf("LA1 below 22 threads: %+v, %v", b, err)
	}
	setLoadavg(t, 22)
	if b, err := m.measure(t.Context(), true, path); err != nil || b.why != WhyLoad {
		t.Fatalf("LA1 at 22 threads: %+v, %v", b, err)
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
			adm, release, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m)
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
