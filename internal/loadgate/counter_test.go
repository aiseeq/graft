package loadgate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// kernelWork is the run and wait time the fake kernel has counted, shared
// evenly by its CPUs.
type kernelWork struct {
	version, cpus int
	seconds       float64
	// asleep is the part of the time passed the machine was suspended for.
	asleep time.Duration
	// paused runs as the waiting head starts each pause.
	paused func()
}

func (k *kernelWork) write(t *testing.T) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "version %d\ntimestamp 1\n", k.version)
	for i := range k.cpus {
		half := int64((1000 + k.seconds/float64(k.cpus)) * 1e9 / 2)
		fmt.Fprintf(&b, "cpu%d 0 0 0 0 0 0 %d %d 7\ndomain0 SMT 3 1 2 3\n", i, half, half)
	}
	dir := os.Getenv(ProcEnv)
	if err := os.WriteFile(filepath.Join(dir, "schedstat.tmp"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "schedstat.tmp"), filepath.Join(dir, "schedstat")); err != nil {
		t.Fatal(err)
	}
}

// after has a head that comes gap after a task which runs on, and returns
// how long it waited. work is what the kernel counts in the gap; change may
// alter the machine at its end.
func after(t *testing.T, gap time.Duration, work float64, change func(k *kernelWork, path string, now time.Time)) (time.Duration, admissionRecord, string) {
	t.Helper()
	setRunnable, _, _ := fakeMachine(t)
	setRunnableLimit(t, 16)
	setRunnable(1)
	k := &kernelWork{version: 17, cpus: 2}
	k.write(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1_800_000_000, 0)
	r3Seed(t, path, "synthetic", now, 1)
	first := measuredMachine(t, &now, path)
	// Time goes on between two looks at the clock, as it does outside tests:
	// the admission is later than the last sample before it.
	stamp := first.bootNow
	first.bootNow = func() (bootStamp, error) {
		now = now.Add(time.Millisecond)
		return stamp()
	}
	_, release, err := waitWithMachine(t.Context(), nil, path, io.Discard, "", first)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	now = now.Add(gap)
	k.seconds += work
	k.write(t)
	if change != nil {
		change(k, path, now)
	}
	m := measuredMachine(t, &now, path)
	awake := m.bootNow
	m.bootNow = func() (bootStamp, error) {
		stamp, err := awake()
		stamp.asleep = k.asleep
		return stamp, err
	}
	if k.paused != nil {
		sleep := m.sleep
		m.sleep = func(ctx context.Context, d time.Duration) error {
			k.paused()
			return sleep(ctx, d)
		}
	}
	var log strings.Builder
	m.log = &log
	adm, done, err := waitWithMachine(t.Context(), nil, path, &log, "", m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = done() })
	lines := admissions(t)
	return adm.AdmittedAt.Sub(m.admissionStart), lines[len(lines)-1], log.String()
}

// The kernel counted the load while no head sampled it. A head goes by that
// when the limit holds even if all of it came in the last ten seconds, and
// otherwise fills the window as before. A gap shorter than the window goes into
// the window itself as the mean the kernel counted.
func TestKernelCountersCoverTheGap(t *testing.T) {
	const full = 10 * time.Second
	rewrite := func(f func(*kernelWork)) func(*kernelWork, string, time.Time) {
		return func(k *kernelWork, _ string, _ time.Time) { f(k); k.write(t) }
	}
	schedstat := func(text string) func(*kernelWork, string, time.Time) {
		return func(*kernelWork, string, time.Time) {
			if err := os.WriteFile(filepath.Join(os.Getenv(ProcEnv), "schedstat"), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		gap    time.Duration
		work   float64
		change func(*kernelWork, string, time.Time)
		want   time.Duration
		// kept: the counters fill the gap in the window itself.
		kept bool
	}{
		{name: "under the limit", gap: 12 * time.Second, work: 159},
		{name: "at the limit", gap: 12 * time.Second, work: 160, want: full},
		{name: "long calm gap", gap: 50 * time.Second, work: 100},
		{name: "calm, then thirty for ten seconds", gap: 40 * time.Second, work: 30*2 + 10*30, want: full},
		{name: "gap shorter than the window", gap: 7 * time.Second, work: 50, kept: true},
		{name: "gap no longer than the interval", gap: 2 * time.Second, work: 14, want: 3 * time.Second, kept: true},
		// Three seconds of one and seven of thirty: the mean falls below
		// sixteen as the head samples one more of its own.
		{name: "short gap over the limit", gap: 7 * time.Second, work: 210, want: 5 * time.Second, kept: true},
		{name: "short gap, a CPU gone", gap: 7 * time.Second, work: 1, want: full, change: rewrite(func(k *kernelWork) { k.cpus = 1 })},
		{name: "asleep in a short gap", gap: 7 * time.Second, work: 1, want: full, change: func(k *kernelWork, _ string, _ time.Time) {
			setLoadavg(t, 13)
			k.asleep = 5 * time.Second
		}},
		{name: "another format", gap: 12 * time.Second, work: 1, want: full, change: rewrite(func(k *kernelWork) { k.version = 18 })},
		{name: "a CPU gone", gap: 12 * time.Second, work: 1, want: full, change: rewrite(func(k *kernelWork) { k.cpus = 1 })},
		{name: "a CPU added", gap: 12 * time.Second, work: 1, want: full, change: rewrite(func(k *kernelWork) { k.cpus = 3 })},
		{name: "counter went back", gap: 12 * time.Second, work: -1, want: full},
		{name: "one CPU went back", gap: 12 * time.Second, want: full, change: schedstat("version 17\ncpu0 0 0 0 0 0 0 1010000000000 0 7\ncpu1 0 0 0 0 0 0 999000000000 0 7\n")},
		{name: "no counters", gap: 12 * time.Second, want: full, change: func(*kernelWork, string, time.Time) {
			if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "schedstat")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "an admission of a graft without counters since", gap: 20 * time.Second, work: 1, want: full, change: func(_ *kernelWork, path string, now time.Time) {
			lastAdmittedAt(t, path, now.Add(-12*time.Second))
		}},
		{name: "no record of the last admission", gap: 12 * time.Second, work: 1, want: full, change: func(_ *kernelWork, path string, _ time.Time) {
			if err := os.Remove(path + ".last"); err != nil {
				t.Fatal(err)
			}
		}},
		// The boot before this one ran for about as long.
		{name: "counters of another boot", gap: 12 * time.Second, work: 1, want: full, change: func(_ *kernelWork, path string, _ time.Time) {
			w, err := readWindow(path + ".runnable")
			if err != nil || w.Counter == nil {
				t.Fatalf("%+v, %v; want a window with counters", w, err)
			}
			w.BootID = "before"
			data, err := json.Marshal(w)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+".runnable", data, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		// Two seconds of forty runnable, then an hour of sleep. LA1 is too
		// high for the short window.
		{name: "asleep in the gap", gap: time.Hour, work: 80, want: full, change: func(k *kernelWork, _ string, _ time.Time) {
			setLoadavg(t, 13)
			k.asleep = time.Hour - 2*time.Second
		}},
		{name: "two clocks read apart", gap: 12 * time.Second, work: 1, change: func(k *kernelWork, _ string, _ time.Time) {
			k.asleep = -sleepJitter
		}},
		// LA1 holds the head at first. By the next reading it does not, but
		// what the kernel counted since the first one is not known.
		{name: "counters lost while the head waits", gap: 12 * time.Second, work: 1, want: full, change: func(k *kernelWork, _ string, _ time.Time) {
			setLoadavg(t, 17)
			k.paused = func() {
				setLoadavg(t, 1)
				schedstat("version 17\ncpu0 0 0 0 0 0 0 many 1 7\n")(nil, "", time.Time{})
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, rec, log := after(t, tc.gap, tc.work, tc.change)
			got = got.Round(10 * time.Millisecond) // the clock steps between looks
			if got != tc.want || rec.Verdict != "admitted" || strings.HasPrefix(rec.ShortWindow, "kernel counters: ") != (tc.want != full && !tc.kept) {
				t.Fatalf("admitted after %s, want %s; grounds %q; log %q", got, tc.want, rec.ShortWindow, log)
			}
		})
	}
}

// Counters that cannot be read are told once and cost nothing but the gain.
func TestBrokenKernelCounters(t *testing.T) {
	got, _, log := after(t, 12*time.Second, 1, func(*kernelWork, string, time.Time) {
		if err := os.WriteFile(filepath.Join(os.Getenv(ProcEnv), "schedstat"), []byte("version 17\ncpu0 0 0 0 0 0 0 many 1 7\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if got != 10*time.Second || strings.Count(log, "kernel counters not read") != 1 {
		t.Fatalf("admitted after %s, log %q; want 10s and one note", got, log)
	}
}

// With the counters a volley is no denser: they cover no gap once a task of
// it was admitted.
func TestVolleyWithKernelCounters(t *testing.T) {
	path, now, _ := idleMachine(t)
	k := &kernelWork{version: 17, cpus: 2}
	k.write(t)
	m := measuredMachine(t, &now, path)
	// A head sampled the machine five minutes ago and nobody has since.
	if err := m.capture(t.Context(), path, true); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	k.seconds += 30
	k.write(t)
	got := volley(t, path, &now, 5, func(int) {})
	t.Logf("five tasks on an idle machine with kernel counters start at %v", got)
	if want := []time.Duration{0, 10 * time.Second, 15 * time.Second, 20 * time.Second, 25 * time.Second}; !slices.Equal(got, want) {
		t.Fatalf("starts %v, want %v", got, want)
	}
}

// The seconds the kernel counted do not dilute the reading taken now, and
// without comparable ones there is nothing to continue.
func TestBridgeKeepsTheReadingOfNow(t *testing.T) {
	const length = 10 * time.Second
	at := func(ms int) bootStamp {
		return bootStamp{BootID: "synthetic", At: time.Duration(ms) * time.Millisecond}
	}
	count := func(ms int, seconds float64) *cpuCounter {
		return &cpuCounter{At: at(ms).At, CPUs: map[string]uint64{"cpu0": uint64((1000 + seconds) * 1e9)}}
	}
	full := func() runnableWindow {
		var w runnableWindow
		for ms := 1100; ms <= 11100; ms += 1000 {
			w.add(at(ms), 0, length)
		}
		w.Counter = count(11100, 0)
		return w
	}
	w := full()
	w.bridge(at(13700), count(13700, 5.2), length)
	w.add(at(13700), 100, length)
	last := w.Samples[len(w.Samples)-1]
	if last.Sum != 100 || last.Readings != 1 || w.remaining(length) != 0 {
		t.Errorf("the reading of now became %+v of a window with %s to fill, want 100 of a full one", last, w.remaining(length))
	}
	if gap := w.Samples[len(w.Samples)-2]; gap.At != at(12100).At || gap.Sum != 2*gap.Readings {
		t.Errorf("the gap became %+v, want a mean of 2 at 12.1 s", gap)
	}
	for name, now := range map[string]bootStamp{"another boot": {BootID: "other", At: at(13700).At}, "a gap of the window": at(21100)} {
		w := full()
		w.bridge(now, &cpuCounter{At: now.At, CPUs: count(0, 5).CPUs}, length)
		if w.Updated != at(11100).At {
			t.Errorf("%s: the window went on to %s", name, w.Updated)
		}
	}
}
