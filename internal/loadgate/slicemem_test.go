package loadgate

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/pressure"

	"github.com/aiseeq/graft/v2/internal/lock"
)

// fakeSlice gives the fake machine a heavy slice of 1000 MiB, whose tasks read
// back perSecond MiB of evicted pages by the machine's own clock.
type fakeSlice struct {
	t                       *testing.T
	dir                     string
	now                     time.Time
	held, pinned, perSecond float64
	scopes                  map[string]int
	refaults                float64
}

// newFakeSlice has this process in a scope of its own when alone, which graft
// leaves there, and with others otherwise: then its work goes to the slice.
func newFakeSlice(t *testing.T, alone bool) *fakeSlice {
	t.Helper()
	proc := os.Getenv(ProcEnv)
	parent := fmt.Sprintf("/user.slice/user-%d.slice/user@%[1]d.service/agents.slice", os.Getuid())
	s := &fakeSlice{t: t, dir: filepath.Join(proc, "cgroup", parent, "agents-graft.slice"), now: time.Now()}
	s.write(filepath.Join(proc, "self", "cgroup"), "0::"+parent+"/console.scope\n")
	procs := fmt.Sprintln(os.Getpid())
	if !alone {
		procs += "1\n"
	}
	s.write(filepath.Join(proc, "cgroup", parent, "console.scope", "cgroup.procs"), procs)
	s.write(filepath.Join(s.dir, "memory.max"), fmt.Sprintln(1000<<20))
	return s
}

func (s *fakeSlice) clock(m *machine) {
	start := s.now
	m.now = func() time.Time { return s.now }
	m.bootNow = func() (bootStamp, error) { return bootStamp{BootID: "boot", At: time.Hour + s.now.Sub(start)}, nil }
	m.sleep = func(_ context.Context, d time.Duration) error {
		s.refaults += s.perSecond * d.Seconds() * (1 << 20) / float64(os.Getpagesize())
		s.now = s.now.Add(d)
		s.stat()
		return nil
	}
	m.sampleSleep = m.sleep
}

func (s *fakeSlice) write(path, content string) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *fakeSlice) stat() {
	s.write(filepath.Join(s.dir, "memory.current"), fmt.Sprintln(int64(s.held*(1<<20))))
	s.write(filepath.Join(s.dir, "memory.stat"), fmt.Sprintf("anon %d\nshmem %d\nworkingset_refault_file %d\n", int64(s.pinned*(1<<20))-300<<20, 300<<20, int64(s.refaults)))
	old, err := filepath.Glob(filepath.Join(s.dir, "*.scope"))
	if err != nil {
		s.t.Fatal(err)
	}
	for _, dir := range old {
		if err := os.RemoveAll(dir); err != nil {
			s.t.Fatal(err)
		}
	}
	for name, mib := range s.scopes {
		s.write(filepath.Join(s.dir, name, "memory.current"), fmt.Sprintln(mib<<20))
	}
}

// TestHeavyTaskWaitsForTheSlicesMemory: tasks that fill the slice and read
// what it evicted again hold the next one, whatever the IO they cause, and the
// queue names them.
func TestHeavyTaskWaitsForTheSlicesMemory(t *testing.T) {
	calm := pressure.Verdict{Load: pressure.Load{Runnable: 1, Threads: 22}}
	busyDisk := pressure.Verdict{Measure: pressure.IO, Value: 21.8, Limit: 10, Load: pressure.Load{Runnable: 1, Threads: 22, IOFull: 21.8, IOWindow: 5 * time.Second}}
	frozen := pressure.Verdict{Measure: pressure.IO, Load: pressure.Load{Runnable: 1, Threads: 22, Disk: &pressure.DiskNow{Open: true}}}
	quiet := pressure.Verdict{Measure: pressure.Quiet, Load: pressure.Load{Runnable: 1, Threads: 22}}
	tasks := map[string]int{"graft-heavy-11.scope": 600, "graft-heavy-12.scope": 300}
	for _, tc := range []struct {
		name                    string
		verdict                 pressure.Verdict
		held, pinned, perSecond float64
		scopes                  map[string]int
		alone                   bool
		want                    string // the wait, "" for an admission at once
	}{
		{name: "short", verdict: calm, held: 999, pinned: 700, perSecond: 540, scopes: tasks, want: WhyMemory},
		{name: "short, the disk busy with it", verdict: busyDisk, held: 999, pinned: 700, perSecond: 540, scopes: tasks, want: WhyMemory},
		{name: "just short", verdict: calm, held: 951, pinned: 501, perSecond: 65, scopes: tasks, want: WhyMemory},
		{name: "read again slowly", verdict: calm, held: 999, pinned: 700, perSecond: 63, scopes: tasks},
		{name: "not full", verdict: calm, held: 949, pinned: 700, perSecond: 540, scopes: tasks},
		{name: "a large file read over and over", verdict: calm, held: 999, pinned: 499, perSecond: 1000, scopes: tasks},
		{name: "full of cache, the disk busy", verdict: busyDisk, held: 999, pinned: 10, scopes: tasks, want: WhyIO},
		{name: "nothing to evict", verdict: calm, held: 960, pinned: 951, scopes: tasks, want: WhyMemory},
		{name: "no task left", verdict: calm, held: 999, pinned: 700, perSecond: 540},
		{name: "the task stays out of the slice", verdict: calm, held: 999, pinned: 700, perSecond: 540, scopes: tasks, alone: true},
		{name: "out of the slice, the disk busy with it", verdict: busyDisk, held: 999, pinned: 700, perSecond: 540, scopes: tasks, alone: true, want: WhyMemory},
		{name: "the disk frozen", verdict: frozen, held: 999, pinned: 700, perSecond: 540, scopes: tasks, want: WhyIO},
		{name: "quiet mode", verdict: quiet, held: 999, pinned: 700, perSecond: 540, scopes: tasks, want: WhyQuiet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeMachine(t)
			runtimeDir := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
			var output bytes.Buffer
			m := newMachine(testLoad, &output, "candidate", "projectA:exec")
			setLimits(m, pressure.Limits{Runnable: 11, MaxIOFull: 10})
			meter := &admissionMeter{verdicts: []pressure.Verdict{tc.verdict}}
			m.meter = meter
			s := newFakeSlice(t, tc.alone)
			s.clock(m)
			s.write(filepath.Join(runtimeDir, "graft", "heavy", "graft-heavy-11.scope"), "projectB:test-race\n")
			s.held, s.pinned, s.perSecond, s.scopes = tc.held, tc.pinned, tc.perSecond, tc.scopes
			s.stat()
			path := filepath.Join(t.TempDir(), "load.lock")
			clock, polls, reason, text := m.sleep, 0, "", ""
			m.sleep = func(ctx context.Context, d time.Duration) error {
				if items, err := lock.QueueDetails(ctx, path); err == nil && len(items) == 1 && items[0].State != nil && items[0].State.Reason != "" {
					reason, text = items[0].State.Reason, items[0].State.ReasonText
					if polls++; polls == 3 {
						// The tasks need less: the slice is full of what they leave.
						s.pinned, s.perSecond = 700, 0
						meter.verdicts = []pressure.Verdict{calm}
					}
				}
				return clock(ctx, d)
			}
			admission, release, err := waitWithMachine(context.Background(), nil, path, &output, "", m)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := release(); err != nil {
					t.Error(err)
				}
			}()
			if reason != tc.want {
				t.Fatalf("the queue says %q (%s), want %q; waits %v\n%s", reason, text, tc.want, admission.Waits, output.String())
			}
			if tc.want != "" && polls > 4 {
				t.Errorf("%d polls, want the wait to end with its cause after 3", polls)
			}
			if tc.want == WhyMemory {
				rest := fmt.Sprintf("projectB:test-race 600 MiB, graft-heavy-12.scope 300 MiB, others %.0f MiB", tc.held-900)
				for _, want := range []string{"agents-graft.slice", fmt.Sprintf("%.0f MiB of 1000 MiB", tc.held), rest} {
					if !strings.Contains(text, want) {
						t.Errorf("%q does not say %q", text, want)
					}
				}
			}
		})
	}
}

// TestLookAtAFullSliceKeepsTheSamples: the second that a look at a full slice
// takes is sampled too, or a slice that is full at every other poll would keep
// the head waiting for its window.
func TestLookAtAFullSliceKeepsTheSamples(t *testing.T) {
	calm := pressure.Verdict{Load: pressure.Load{Runnable: 1, Threads: 22}}
	run := func(t *testing.T, held func(poll int) float64) time.Duration {
		t.Helper()
		fakeMachine(t)
		load := testLoad
		load.Settle = 5 * time.Second
		m := newMachine(load, &bytes.Buffer{}, "candidate", "projectA:exec")
		setLimits(m, pressure.Limits{Runnable: 11, MaxIOFull: 10})
		m.meter = &admissionMeter{verdicts: []pressure.Verdict{calm}}
		s := newFakeSlice(t, false)
		s.clock(m)
		s.pinned, s.scopes = 700, map[string]int{"graft-heavy-11.scope": 600}
		polls, start := 0, s.now
		s.held = held(0)
		s.stat()
		meter := m.meter
		m.meter = meterFunc(func(ctx context.Context, l pressure.Limits, kind string, fresh bool) (pressure.Verdict, error) {
			polls++
			s.held = held(polls)
			s.stat()
			if s.now.Sub(start) > 10*time.Minute {
				return pressure.Verdict{}, fmt.Errorf("not admitted in 10 minutes and %d polls", polls)
			}
			return meter.Check(ctx, l, kind, fresh)
		})
		_, release, err := waitWithMachine(context.Background(), nil, filepath.Join(t.TempDir(), "load.lock"), &bytes.Buffer{}, "", m)
		if err != nil {
			t.Fatal(err)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
		return s.now.Sub(start)
	}
	free := run(t, func(int) float64 { return 400 })
	for name, held := range map[string]func(int) float64{
		"always":      func(int) float64 { return 999 },
		"in turns":    func(poll int) float64 { return 900 + 99*float64(poll%2) },
		"every third": func(poll int) float64 { return 999 - 99*float64(min(poll%3, 1)) },
	} {
		if waited := run(t, held); waited > free+2*time.Second {
			t.Errorf("full %s: admitted after %s, %s when it has room", name, waited, free)
		}
	}
}

type meterFunc func(context.Context, pressure.Limits, string, bool) (pressure.Verdict, error)

func (f meterFunc) Check(ctx context.Context, l pressure.Limits, kind string, fresh bool) (pressure.Verdict, error) {
	return f(ctx, l, kind, fresh)
}

// TestProbeOfAFullSlice: the probe that places a task keeps all its samples and
// records the speed; the trim of a cache does not look at the slice at all.
func TestProbeOfAFullSlice(t *testing.T) {
	calm := pressure.Verdict{Load: pressure.Load{Runnable: 1, Threads: 22}}
	probe := func(diskOnly bool, held float64) (*machine, *fakeSlice, busyness) {
		fakeMachine(t)
		load := testLoad
		load.Settle, load.Poll = 5*time.Second, 5*time.Second
		m := newMachine(load, &bytes.Buffer{}, "candidate", "projectA:exec")
		setLimits(m, pressure.Limits{Runnable: 11, MaxIOFull: 10, SwapWindow: time.Second})
		m.ignoreCPUPressure = diskOnly
		m.meter = &admissionMeter{verdicts: []pressure.Verdict{calm}}
		s := newFakeSlice(t, false)
		s.clock(m)
		s.held, s.pinned, s.perSecond, s.scopes = held, 700, 540, map[string]int{"graft-heavy-11.scope": 600}
		s.stat()
		b, err := m.busy(context.Background(), true)
		if err != nil {
			t.Fatal(err)
		}
		return m, s, b
	}
	free, _, b := probe(false, 400)
	if b.why != "" || free.sliceReread != nil {
		t.Errorf("a slice with room: %+v, speed %v", b, free.sliceReread)
	}
	short, s, b := probe(false, 999)
	if b.why != WhyMemory || len(short.window.Samples) != len(free.window.Samples) {
		t.Errorf("a short slice: %+v with %d samples, want %d", b, len(short.window.Samples), len(free.window.Samples))
	}
	if rec := short.admissionRecord(false); rec.SliceRereadMBs == nil || int(*rec.SliceRereadMBs+0.5) != 540 {
		t.Errorf("the journal has the speed %v, want 540", rec.SliceRereadMBs)
	}
	s.held = 400
	s.stat()
	if b, err := short.busy(context.Background(), true); err != nil || b.why != "" || short.admissionRecord(false).SliceRereadMBs != nil {
		t.Errorf("with room again: %+v, %v, speed %v", b, err, short.sliceReread)
	}
	if _, _, b := probe(true, 999); b.why != "" {
		t.Errorf("the trim of a cache waits for %+v", b)
	}
}

// TestUnreadSliceDoesNotHoldTheQueue: a slice graft cannot read is told once.
func TestUnreadSliceDoesNotHoldTheQueue(t *testing.T) {
	fakeMachine(t)
	var output bytes.Buffer
	m := newMachine(testLoad, &output, "candidate", "projectA:exec")
	m.meter = &admissionMeter{verdicts: []pressure.Verdict{{Load: pressure.Load{Runnable: 1, Threads: 22}}}}
	s := newFakeSlice(t, false)
	s.clock(m)
	s.write(filepath.Join(s.dir, "memory.max"), "many\n")
	for range 2 {
		if b, err := m.busy(context.Background(), true); err != nil || b.why != "" {
			t.Fatalf("busy = %+v, %v", b, err)
		}
	}
	if n := strings.Count(output.String(), "the memory of the heavy tasks is not checked: the memory of agents-graft.slice"); n != 1 {
		t.Errorf("told %d times, want once:\n%s", n, output.String())
	}
}
