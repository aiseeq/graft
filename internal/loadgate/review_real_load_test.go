package loadgate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReviewRealWindow(t *testing.T) {
	set, _, _ := fakeMachine(t)
	setRunnableLimit(t, 16)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1800000000, 0)
	run := func(m *machine) (Admission, error) {
		// Cancel the head eight seconds into a ten-second interval.
		m.l.Interval = 10 * time.Second
		a, done, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m)
		if done != nil {
			// The task runs on: the interval after it holds the next head.
			t.Cleanup(func() { _ = done() })
		}
		return a, err
	}
	first, err := run(measuredMachine(t, &now, path))
	if err != nil {
		t.Fatal(err)
	}
	start := first.AdmittedAt
	set(25)
	head := measuredMachine(t, &now, path)
	advance := head.sleep
	head.sleep = func(ctx context.Context, d time.Duration) error {
		if err := advance(ctx, d); err != nil {
			return err
		}
		if now.Sub(start) >= 8*time.Second {
			return context.Canceled
		}
		return nil
	}
	if _, err := run(head); !errors.Is(err, context.Canceled) || now.Sub(start) != 8*time.Second {
		t.Fatalf("head: %v at %v", err, now.Sub(start))
	}
	set(1)
	next := measuredMachine(t, &now, path)
	advance = next.sleep
	var meanAtBoundary float64
	next.sleep = func(ctx context.Context, d time.Duration) error {
		if now.Sub(start) == 10*time.Second {
			meanAtBoundary = next.runnable
		}
		return advance(ctx, d)
	}
	a, err := run(next)
	if err != nil {
		t.Fatal(err)
	}
	if gap := a.AdmittedAt.Sub(start); gap != 15*time.Second || meanAtBoundary != 17.8 {
		t.Errorf("admitted at %v: runnable=%g (%d buckets), last 10 points mean=%.1f >= 16",
			gap, meanAtBoundary, len(next.window.Samples), (7*25+3*1)/10.0)
	}
}

func TestReviewRealClock(t *testing.T) {
	fakeMachine(t)
	for _, shift := range []time.Duration{-30 * time.Second, 30 * time.Second} {
		path := filepath.Join(t.TempDir(), "load.lock")
		now := time.Unix(1800000000, 0)
		wallOffset := time.Duration(0)
		run := func() time.Time {
			m := measuredMachine(t, &now, path)
			m.bootNow = func() (bootStamp, error) {
				return bootStamp{BootID: "synthetic", At: time.Duration(now.UnixNano()) - wallOffset}, nil
			}
			a, done, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m)
			if err != nil {
				t.Fatal(err)
			}
			// The task runs on: the interval after it holds the next one.
			t.Cleanup(func() { _ = done() })
			return a.AdmittedAt
		}
		first := run()
		wallOffset = shift
		now = now.Add(shift)
		second := run()
		if gap := second.Sub(first) - shift; gap != 5*time.Second {
			t.Errorf("clock step %v: elapsed=%v, want exactly 5s", shift, gap)
		}
	}
}

func TestReviewRecoverLast(t *testing.T) {
	fakeMachine(t)
	for _, data := range []string{"{broken", "2020-01-01T00:00:00Z", `{"boot_id":"previous-boot","boottime_ns":1234}`} {
		t.Run(data, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "load.lock")
			if err := os.WriteFile(path+".last", []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1_800_000_000, 0)
			m := measuredMachine(t, &now, path)
			advance := m.sleep
			repaired := false
			m.sleep = func(ctx context.Context, d time.Duration) error {
				if !repaired {
					raw, err := os.ReadFile(path + ".last")
					var stamp bootStamp
					want, _ := m.bootNow()
					if err != nil || json.Unmarshal(raw, &stamp) != nil || stamp != want {
						t.Fatalf("timestamp before waiting %s, %v; want %+v", raw, err, want)
					}
					repaired = true
				}
				return advance(ctx, d)
			}
			adm, done, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m)
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			if d := adm.AdmittedAt.Sub(m.admissionStart); !repaired || d != m.l.Settle || field(m.decision.SinceLastS) != m.l.Settle.Seconds() {
				t.Fatalf("admitted after %v, previous admission %v seconds ago", d, field(m.decision.SinceLastS))
			}
		})
	}
}

// Queue ordering tests start with a complete set of observations so they
// exercise the handover without waiting for a cold window.
func seedCalmWindow(t *testing.T, path string, length time.Duration, runnable int) {
	t.Helper()
	now, err := bootNow()
	if err != nil {
		t.Fatal(err)
	}
	var w runnableWindow
	for elapsed := length; elapsed >= 0; elapsed -= time.Second {
		w.add(bootStamp{BootID: now.BootID, At: now.At - elapsed}, runnable, length)
	}
	data, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".runnable", data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestWarmWindowNoExtraWait(t *testing.T) {
	fakeMachine(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	// Cancel at the admission boundary on a busy CPU and then release
	// the CPU limit. The new head can use the full preceding window.
	setLoadavg(t, 25)
	m := measuredMachine(t, &now, path)
	start := now
	advance := m.sleep
	m.sleep = func(ctx context.Context, d time.Duration) error {
		if now.Sub(start) >= m.l.Settle {
			return context.Canceled
		}
		return advance(ctx, d)
	}
	if _, _, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m); !errors.Is(err, context.Canceled) {
		t.Fatalf("head: %v", err)
	}
	setLoadavg(t, 0)
	next := measuredMachine(t, &now, path)
	adm, done, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", next)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if adm.Waited() || !adm.AdmittedAt.Equal(start.Add(m.l.Settle)) {
		t.Fatalf("warm head waited: %+v", adm)
	}
	// No readings for an hour, and LA1 near the limit of 22. The cold arrival
	// must cover a whole window.
	now = now.Add(time.Hour)
	setLoadavg(t, 17)
	late := measuredMachine(t, &now, path)
	adm, done, err = waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", late)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if gap := adm.AdmittedAt.Sub(late.admissionStart); gap != late.l.Settle {
		t.Fatalf("late arrival waited %v", gap)
	}
}

// A probe can't repair the stamp outside load.lock. Once the real head
// repairs it, cancelling that head must not restart the interval.
func TestRepairSurvivesCancelledHead(t *testing.T) {
	fakeMachine(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	if err := os.WriteFile(path+".last", []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	start := now
	m := measuredMachine(t, &now, path)
	m.l.Interval = 12 * time.Second
	if b, err := m.checkInterval(path, busyness{}); err != nil || b.why != WhySettle {
		t.Fatalf("probe: %+v, %v", b, err)
	}
	if raw, err := os.ReadFile(path + ".last"); err != nil || string(raw) != "broken" {
		t.Fatalf("probe changed stamp: %s, %v", raw, err)
	}
	advance := m.sleep
	m.sleep = func(ctx context.Context, d time.Duration) error {
		if err := advance(ctx, d); err != nil {
			return err
		}
		if now.Sub(start) >= 6*time.Second {
			return context.Canceled
		}
		return nil
	}
	if _, _, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m); !errors.Is(err, context.Canceled) {
		t.Fatalf("head: %v", err)
	}
	next := measuredMachine(t, &now, path)
	next.l.Interval = m.l.Interval
	adm, done, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", next)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if adm.AdmittedAt.Sub(start) != m.l.Interval || adm.Waits[WhySettle] != 6*time.Second {
		t.Fatalf("replacement head: %+v", adm)
	}
}
