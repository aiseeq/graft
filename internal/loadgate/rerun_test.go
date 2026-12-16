package loadgate

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
)

func newRerunMachine(t *testing.T, path string) *machine {
	t.Helper()
	m := &machine{name: "e2e", kind: "projectA:e2e", log: io.Discard}
	place, err := TryRerun(path, m.kind)
	if err != nil {
		t.Fatal(err)
	}
	Rerun(place)(m)
	return m
}

func TestRerunExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	synctest.Test(t, func(t *testing.T) {
		running := 0
		start := func(want bool) func() error {
			t.Helper()
			m := newRerunMachine(t, path)
			adm, done, err := m.waitRerun(t.Context(), nil, func(_ context.Context, p *Priority) (Admission, func() error, error) {
				if (p != nil && p.Unlimited) != want || m.passesCPU() != want {
					t.Fatalf("at %v: priority %+v, want %t", time.Now(), p, want)
				}
				running++
				return Admission{}, func() error { running--; return nil }, nil
			})
			if err != nil || adm.RerunPriority != want {
				t.Fatalf("admission %+v, %v", adm, err)
			}
			return done
		}
		first := start(true)
		<-time.After(10*time.Minute - time.Nanosecond)
		synctest.Wait()
		if err := start(false)(); err != nil {
			t.Fatal(err)
		}
		<-time.After(time.Nanosecond)
		synctest.Wait()
		next := start(true)
		if running != 2 {
			t.Fatalf("expiry stopped the first run: %d still running", running)
		}
		if err := first(); err != nil {
			t.Fatal(err)
		}
		if err := start(false)(); err != nil {
			t.Fatal(err)
		}
		if err := next(); err != nil {
			t.Fatal(err)
		}
		if err := start(true)(); err != nil || running != 0 {
			t.Fatalf("normal release: running=%d err=%v", running, err)
		}
	})
}

func assertNextRerunPriority(t *testing.T, path string) {
	t.Helper()
	m := newRerunMachine(t, path)
	adm, done, err := m.waitRerun(t.Context(), nil, func(_ context.Context, p *Priority) (Admission, func() error, error) {
		if p == nil || !p.Unlimited || !m.passesCPU() {
			t.Fatal("next rerun did not get priority")
		}
		return Admission{}, released, nil
	})
	if err != nil || !adm.RerunPriority {
		t.Fatalf("next admission %+v, %v", adm, err)
	}
	if err := done(); err != nil {
		t.Fatal(err)
	}
}

func TestRerunCanceledInQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := newRerunMachine(t, path)
	_, _, err := m.waitRerun(ctx, nil, func(limited context.Context, p *Priority) (Admission, func() error, error) {
		if p == nil || !m.passesCPU() {
			t.Fatal("expected only a priority wait")
		}
		cancel()
		return Admission{}, nil, limited.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait returned %v", err)
	}
	assertNextRerunPriority(t, path)
}

func TestRerunExpiryBeforeAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	synctest.Test(t, func(t *testing.T) {
		m := newRerunMachine(t, path)
		if m.rerunPlace == nil {
			t.Fatal("expected to hold the place during setup")
		}
		<-time.After(10 * time.Minute)
		synctest.Wait()
		assertNextRerunPriority(t, path)
		adm, done, err := m.waitRerun(t.Context(), nil, func(_ context.Context, p *Priority) (Admission, func() error, error) {
			if p != nil || m.passesCPU() {
				t.Fatal("expired place still gave priority")
			}
			return Admission{}, released, nil
		})
		if err != nil || adm.RerunPriority {
			t.Fatalf("expired admission %+v, %v", adm, err)
		}
		if err := done(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRerunExpiryInQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	synctest.Test(t, func(t *testing.T) {
		m := newRerunMachine(t, path)
		at, calls := time.Now(), 0
		_, _, err := m.waitRerun(t.Context(), nil, func(ctx context.Context, p *Priority) (Admission, func() error, error) {
			calls++
			if calls == 1 {
				if p == nil || !m.passesCPU() {
					t.Fatal("no priority")
				}
				<-ctx.Done()
				return Admission{}, nil, ctx.Err()
			}
			if p != nil || m.passesCPU() || time.Since(at) != 10*time.Minute {
				t.Fatalf("priority after waiting %v: %+v", time.Since(at), p)
			}
			assertNextRerunPriority(t, path)
			return Admission{}, released, nil
		})
		if err != nil || calls != 2 {
			t.Fatalf("wait returned %v after %d calls", err, calls)
		}
	})
}

func TestRerunPressure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	release, err := lock.Reserve(filepath.Dir(path), "load.lock.*.reserve", []byte(`{"cores":99}`))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, tc := range []struct {
		name, why string
		load      pressure.Load
	}{
		{"cpu and reserves", "", pressure.Load{}},
		{"quiet", WhyQuiet, pressure.Load{QuietUntil: time.Now().Add(time.Hour)}},
		{"freeze", WhyIO, pressure.Load{Disk: &pressure.DiskNow{Open: true, OpenMs: 37}}},
		{"io", WhyIO, pressure.Load{IOFull: 35, IOWindow: 5 * time.Second}},
		{"writeback", WhyWriteback, pressure.Load{DirtyMB: 200, DirtyLimitMB: 64}},
		{"swap", WhySwap, pressure.Load{MemSome: 30, SwapKBs: 4096}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMachine(testLoad, io.Discard, "e2e", "projectA:e2e")
			m.rerun, m.rerunPriority = true, true
			m.limitsErr = nil
			m.limits = pressure.Limits{Runnable: 11, MaxIOFull: 10, MaxDirtyMB: 64, MaxMemSome: 10, MaxSwapKBs: 1024}
			tc.load.Runnable, tc.load.Threads = 99, 22
			m.meter = &admissionMeter{verdicts: []pressure.Verdict{{Load: tc.load, Measure: pressure.CPU}}}
			got, err := m.measureOrReserve(t.Context(), true, path)
			if err != nil || got.why != tc.why {
				t.Fatalf("got %+v, %v, want %q", got, err, tc.why)
			}
		})
	}
}

func TestRerunPlaceHolderDoesNotLookLikeLoadLockHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	place, err := TryRerun(path, "projectA:e2e")
	if err != nil || place == nil {
		t.Fatalf("take rerun place: place=%v err=%v", place, err)
	}
	defer place.Release()
	if holders, err := lock.Holders(path); err != nil || len(holders) != 0 {
		t.Fatalf("rerun place appeared as load.lock holder: %v, %v", holders, err)
	}

	// A nested graft can take the ordinary lock while its parent owns only
	// the rerun place.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	nested, err := lock.AcquireFIFO(ctx, path, time.Second, "nested graft", io.Discard)
	if err != nil {
		t.Fatalf("nested graft mistook rerun place for parent load.lock: %v", err)
	}
	if err := nested.Release(); err != nil {
		t.Fatal(err)
	}

	// A second rerun sees the occupied place and falls back to ordinary
	// placement; its holder still must not be reported as a load.lock owner.
	other, err := TryRerun(path, "projectA:other")
	if err != nil || other != nil {
		t.Fatalf("occupied rerun place: place=%v err=%v", other, err)
	}
	if holders, err := lock.Holders(path); err != nil || len(holders) != 0 {
		t.Fatalf("rerun place appeared after occupied probe: %v, %v", holders, err)
	}
}
