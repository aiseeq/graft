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
// perSecond evicted pages again by the machine's own clock.
type fakeSlice struct {
	t         *testing.T
	dir       string
	now       time.Time
	refaults  float64
	perSecond float64
}

func newFakeSlice(t *testing.T, m *machine) *fakeSlice {
	t.Helper()
	proc := os.Getenv(ProcEnv)
	const parent = "/user.slice/user-1000.slice/user@1000.service/agents.slice"
	s := &fakeSlice{t: t, dir: filepath.Join(proc, "cgroup", parent, "agents-graft.slice"), now: time.Now()}
	s.write(filepath.Join(proc, "self", "cgroup"), "0::"+parent+"/console.scope\n")
	s.write(filepath.Join(s.dir, "memory.max"), fmt.Sprintln(1000<<20))
	m.now = func() time.Time { return s.now }
	m.sleep = func(_ context.Context, d time.Duration) error {
		s.refaults += s.perSecond * d.Seconds()
		s.now = s.now.Add(d)
		s.stat()
		return nil
	}
	s.stat()
	return s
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
	s.write(filepath.Join(s.dir, "memory.stat"), fmt.Sprintf("anon 5\nworkingset_refault_anon %d\nworkingset_refault_file %d\n", 7, int(s.refaults)))
}

func (s *fakeSlice) hold(mib int, scopes map[string]int) {
	s.write(filepath.Join(s.dir, "memory.current"), fmt.Sprintln(mib<<20))
	old, err := filepath.Glob(filepath.Join(s.dir, "*.scope"))
	if err != nil {
		s.t.Fatal(err)
	}
	for _, dir := range old {
		if err := os.RemoveAll(dir); err != nil {
			s.t.Fatal(err)
		}
	}
	for name, mib := range scopes {
		s.write(filepath.Join(s.dir, name, "memory.current"), fmt.Sprintln(mib<<20))
	}
}

// TestHeavyTaskWaitsForTheSlicesMemory: tasks that fill the slice and read
// what it evicted again hold the next one, whatever the IO they cause, and the
// queue names them.
func TestHeavyTaskWaitsForTheSlicesMemory(t *testing.T) {
	calm := pressure.Verdict{Load: pressure.Load{Runnable: 1, Threads: 22}}
	busyDisk := pressure.Verdict{Measure: pressure.IO, Value: 21.8, Limit: 10, Load: pressure.Load{Runnable: 1, Threads: 22, IOFull: 21.8, IOWindow: 5 * time.Second}}
	tasks := map[string]int{"graft-heavy-11.scope": 600, "graft-heavy-12.scope": 390}
	for _, tc := range []struct {
		name      string
		verdict   pressure.Verdict
		held      int
		scopes    map[string]int
		perSecond float64
		want      string // the wait, "" for an admission at once
	}{
		{name: "short", verdict: calm, held: 999, scopes: tasks, perSecond: 5000, want: WhyMemory},
		{name: "short, and the disk busy with it", verdict: busyDisk, held: 999, scopes: tasks, perSecond: 5000, want: WhyMemory},
		{name: "full of cache nobody reads again", verdict: calm, held: 999, scopes: tasks, perSecond: 100},
		{name: "full of cache, the disk busy", verdict: busyDisk, held: 999, scopes: tasks, perSecond: 100, want: WhyIO},
		{name: "read again below the ceiling", verdict: calm, held: 900, scopes: tasks, perSecond: 5000},
		{name: "no task left", verdict: calm, held: 999, perSecond: 5000},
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
			s := newFakeSlice(t, m)
			s.write(filepath.Join(runtimeDir, "graft", "heavy", "graft-heavy-11.scope"), "projectB:test-race\n")
			s.hold(tc.held, tc.scopes)
			s.perSecond = tc.perSecond
			path := filepath.Join(t.TempDir(), "load.lock")
			clock, polls, reason, text := m.sleep, 0, "", ""
			m.sleep = func(ctx context.Context, d time.Duration) error {
				if items, err := lock.QueueDetails(ctx, path); err == nil && len(items) == 1 && items[0].State != nil && items[0].State.Reason != "" {
					reason, text = items[0].State.Reason, items[0].State.ReasonText
					if polls++; polls == 3 {
						// The largest task ends: the other has room.
						s.hold(400, map[string]int{"graft-heavy-12.scope": 390})
						s.perSecond = 0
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
			if tc.want == WhyMemory {
				for _, want := range []string{"agents-graft.slice", "999 MiB of 1000 MiB", "projectB:test-race 600 MiB, graft-heavy-12.scope 390 MiB"} {
					if !strings.Contains(text, want) {
						t.Errorf("%q does not say %q", text, want)
					}
				}
			}
		})
	}
}
