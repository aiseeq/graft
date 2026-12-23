package loadgate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/gofrs/flock"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// continueHost is a machine with load.continue on and a clock the test moves.
type continueHost struct {
	t           *testing.T
	now         time.Time
	path        string
	limits      *userconfig.ContinueLoad
	log         bytes.Buffer
	setRunnable func(int)
	setIO       func(string)
	setSwap     func(int64)
}

func newContinueHost(t *testing.T) *continueHost {
	h := &continueHost{t: t, now: time.Unix(1_800_000_000, 0), path: filepath.Join(t.TempDir(), "load.lock"), limits: new(userconfig.DefaultContinue)}
	h.setRunnable, h.setIO, h.setSwap = fakeMachine(t)
	h.memory(12e9, 1e9)
	return h
}

func (h *continueHost) memory(available, free int64) {
	h.t.Helper()
	data := fmt.Sprintf("MemFree: %d kB\nMemAvailable: %d kB\nDirty: 1024 kB\nWriteback: 0 kB\n", free>>10, available>>10)
	if err := os.WriteFile(filepath.Join(os.Getenv(ProcEnv), "meminfo"), []byte(data), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// step is the machine as step id sees it, with after named as the one before.
func (h *continueHost) step(id, after string) *machine {
	m := measuredMachine(h.t, &h.now, h.path)
	m.limits.SwapWindow = 20 * time.Millisecond
	m.l.Continue, m.log = h.limits, &h.log
	ContinueStep(id, after)(m)
	return m
}

// admit takes the whole way of a step to its admission.
func (h *continueHost) admit(id, after string) (*machine, Admission, func() error) {
	h.t.Helper()
	m := h.step(id, after)
	// A step that should pass and queues instead can wait for what the test
	// itself holds.
	ctx, cancel := context.WithTimeout(h.t.Context(), 20*time.Second)
	defer cancel()
	adm, release, err := waitWithMachine(ctx, nil, h.path, "", 0, &h.log, "", m)
	if err != nil {
		h.t.Fatalf("admitting %s: %v\n%s", id, err, h.log.String())
	}
	return m, adm, release
}

// run admits a step, runs it for d and leaves its mark.
func (h *continueHost) run(id, after string, d time.Duration) (passed bool) {
	h.t.Helper()
	m, adm, release := h.admit(id, after)
	h.now = h.now.Add(d)
	h.ok(release())
	h.ok(adm.StepEnd())
	return m.passed
}

// passes reports whether step id is admitted past the queue. It does not
// queue one that is not.
func (h *continueHost) passes(id, after string, p *Priority) bool {
	h.t.Helper()
	_, release, err := h.step(id, after).passQueue(h.t.Context(), p, h.path)
	if err != nil {
		fmt.Fprintln(&h.log, err)
		return false
	}
	h.ok(release())
	return true
}

func (h *continueHost) mark(id string, m stepMark) {
	h.t.Helper()
	if m.BootID == "" {
		m.bootStamp = syntheticStamp(h.now)
	}
	h.ok(leaveMark(markDir(h.path), id, h.limits, m))
}

func (h *continueHost) markFile(id string) string {
	return filepath.Join(markDir(h.path), id+markSuffix)
}

func (h *continueHost) ok(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// TestContinuesSkipsQueue: the next step starts while other tasks wait and
// one of them holds the lock of the queue, and leaves the queue's own state.
func TestContinuesSkipsQueue(t *testing.T) {
	h := newContinueHost(t)
	h.setRunnable(3)
	setLoadavg(t, 1.5)
	if h.run("a", "", 40*time.Second) {
		t.Fatal("the first step of a check did not queue")
	}
	last, err := os.ReadFile(h.path + ".last")
	h.ok(err)
	ticket, err := lock.JoinFIFO(t.Context(), h.path, "other task", false)
	h.ok(err)
	defer ticket.Leave()
	held := holdLock(t, h.path)
	h.now = h.now.Add(10 * time.Second)
	if !h.run("b", "a", 20*time.Second) {
		t.Fatalf("the next step queued:\n%s", h.log.String())
	}
	h.ok(held.Release())

	if after, err := os.ReadFile(h.path + ".last"); err != nil || !bytes.Equal(after, last) {
		t.Errorf("the pass moved the last admission of the queue: %s, %v; was %s", after, err, last)
	}
	if fileExists(h.markFile("a")) {
		t.Error("the mark stays after the pass")
	}
	records := admissions(t)
	rec := records[len(records)-1]
	if rec.Verdict != "admitted" || !rec.Continues || records[0].Continues || len(rec.Waits) != 0 ||
		field(rec.Runnable) != 3 || field(rec.LA1) != 1.5 || field(rec.Limit) != 20 || field(rec.MemAvailableMB) != 12e9/(1<<20) {
		t.Errorf("admission record %+v", rec)
	}
	data, err := os.ReadFile(h.markFile("b"))
	h.ok(err)
	var mark stepMark
	h.ok(json.Unmarshal(data, &mark))
	if mark.bootStamp != syntheticStamp(h.now) || mark.Work < time.Minute || mark.Work > 62*time.Second ||
		field(mark.Runnable) != 3 || field(mark.LA1) != 1.5 || field(mark.MemAvailableMB) != 12e9/(1<<20) {
		t.Errorf("end mark %s", data)
	}
}

// TestContinuesLimits: a step at a limit queues, one just inside it passes.
func TestContinuesLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(h *continueHost)
		mark stepMark
		want string // in the reason, "" for a pass
	}{
		{name: "inside all", set: func(h *continueHost) {
			h.setRunnable(19)
			setLoadavg(h.t, 19.99)
			h.memory(10e9+1024, 0)
			admittedRecordAt(h.t, h.path, `{"continues":true}`)
			admittedRecordAt(h.t, h.path, `{}`)
		}, mark: stepMark{Work: 2*time.Minute - 1}},
		{name: "third pass", set: func(h *continueHost) {
			admittedRecordAt(h.t, h.path, `{"continues":true}`)
			admittedRecordAt(h.t, h.path, `{"continues":true}`)
		}, want: "load.continue.passes"},
		{name: "damaged admission counts", set: func(h *continueHost) {
			admittedRecordAt(h.t, h.path, `{"continues":true}`)
			admittedRecordAt(h.t, h.path, `{`)
		}, want: "load.continue.passes"},
		{name: "runnable", set: func(h *continueHost) { h.setRunnable(20) }, want: "load.continue.load"},
		{name: "load average", set: func(h *continueHost) { setLoadavg(h.t, 20) }, want: "load.continue.load"},
		{name: "half mode", set: func(h *continueHost) {
			path, err := pressure.HalfPath()
			h.ok(err)
			h.ok(os.MkdirAll(filepath.Dir(path), 0o755))
			h.ok(os.WriteFile(path, []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644))
			h.setRunnable(10)
		}, want: "at or above 10 (load.continue.load)"},
		{name: "load average unknown", set: func(h *continueHost) {
			if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
				h.t.Fatal(err)
			}
		}, want: "unknown"},
		{name: "memory", set: func(h *continueHost) { h.memory(10e9-1024, 60e9) }, want: "load.continue.free"},
		{name: "memory unknown", set: func(h *continueHost) {
			writeProc(h.t, "meminfo", "MemFree: 60000000 kB\nDirty: 0 kB\nWriteback: 0 kB\n")
		}, want: "memory is unknown"},
		{name: "work of the chain", mark: stepMark{Work: 2 * time.Minute}, want: "load.continue.work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newContinueHost(t)
			h.mark("a", tc.mark)
			if tc.set != nil {
				tc.set(h)
			}
			if passed := h.passes("b", "a", nil); passed != (tc.want == "") || !strings.Contains(h.log.String(), tc.want) {
				t.Fatalf("passed = %v, want the reason %q:\n%s", passed, tc.want, h.log.String())
			}
		})
	}
}

func writeProc(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(os.Getenv(ProcEnv), name), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestContinuesFromStepEnd: the pause counts from the end of the step before,
// not from its admission, to the arrival of the next one.
func TestContinuesFromStepEnd(t *testing.T) {
	h := newContinueHost(t)
	h.run("a", "", 100*time.Second)
	h.now = h.now.Add(h.limits.Gap)
	if !h.run("b", "a", time.Second) {
		t.Fatalf("a step within the gap after a long one queued:\n%s", h.log.String())
	}
	h.now = h.now.Add(h.limits.Gap + 1)
	if h.run("c", "b", time.Second) {
		t.Fatal("a step past the gap did not queue")
	}
	if !strings.Contains(h.log.String(), "load.continue.gap") {
		t.Errorf("the reason is not told:\n%s", h.log.String())
	}
}

// TestContinuesOnce: of two processes that name one step, one takes its mark.
func TestContinuesOnce(t *testing.T) {
	if dir := os.Getenv("GRAFT_TEST_MARK_DIR"); dir != "" {
		for !fileExists(filepath.Join(dir, "go")) {
			time.Sleep(time.Millisecond)
		}
		for i := range 200 {
			if _, err := takeMark(dir, fmt.Sprint("step", i)); err == nil {
				fmt.Printf("took step%d\n", i)
			}
		}
		return
	}
	h := newContinueHost(t)
	want := []string{}
	for i := range 200 {
		id := fmt.Sprint("step", i)
		h.mark(id, stepMark{})
		want = append(want, "took "+id)
	}
	var out [2]bytes.Buffer
	var children []*exec.Cmd
	for i := range out {
		cmd := exec.Command(os.Args[0], "-test.run=^TestContinuesOnce$")
		cmd.Env = append(os.Environ(), "GRAFT_TEST_MARK_DIR="+markDir(h.path))
		cmd.Stdout, cmd.Stderr = &out[i], &out[i]
		h.ok(cmd.Start())
		children = append(children, cmd)
	}
	h.ok(os.WriteFile(filepath.Join(markDir(h.path), "go"), nil, 0o644))
	var took []string
	for i, cmd := range children {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child: %v\n%s", err, out[i].String())
		}
		for line := range strings.Lines(out[i].String()) {
			if strings.HasPrefix(line, "took ") {
				took = append(took, strings.TrimSpace(line))
			}
		}
	}
	slices.Sort(took)
	slices.Sort(want)
	if !slices.Equal(took, want) {
		t.Fatalf("two processes took %d marks of %d: %q", len(took), len(want), took)
	}
}

// TestContinuesOnePlaceTwoSteps: two steps that come at once for the one
// free place do not both get it.
func TestContinuesOnePlaceTwoSteps(t *testing.T) {
	h := newContinueHost(t)
	h.limits.Passes = 1
	for range 2 {
		type result struct {
			release func() error
			err     error
		}
		done := make(chan result, 2)
		for _, id := range []string{"a", "b"} {
			h.mark(id, stepMark{})
			now := h.now
			m := measuredMachine(t, &now, h.path)
			m.limits.SwapWindow = time.Millisecond
			// Read between the count of the passes and the record of this
			// one: without the lock both steps count none.
			m.now = func() time.Time { time.Sleep(20 * time.Millisecond); return now }
			m.l.Continue, m.log = h.limits, io.Discard
			ContinueStep("next-"+id, id)(m)
			go func() {
				_, release, err := m.passQueue(t.Context(), nil, h.path)
				done <- result{release, err}
			}()
		}
		passed := 0
		for range 2 {
			if r := <-done; r.err == nil {
				passed++
				defer func() { h.ok(r.release()) }()
			}
		}
		if passed != 1 {
			t.Fatalf("%d of two steps passed, want the one there is place for", passed)
		}
		files, err := filepath.Glob(admittedFilesPattern(h.path))
		h.ok(err)
		for _, file := range files {
			h.ok(os.Remove(file))
		}
	}
}

// TestContinuesLostMark: a step whose mark is of no use, or whose pass cannot
// be recorded, takes the ordinary queue and does not fail.
func TestContinuesLostMark(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark func(h *continueHost)
		want string
	}{
		{"none", func(*continueHost) {}, "left no mark"},
		{"broken", func(h *continueHost) {
			h.mark("a", stepMark{})
			h.ok(os.WriteFile(h.markFile("a"), []byte(`{"boot_id":"synthe`), 0o644))
		}, "reading its mark"},
		{"empty", func(h *continueHost) {
			h.mark("a", stepMark{})
			h.ok(os.WriteFile(h.markFile("a"), []byte(`{}`), 0o644))
		}, "damaged or from another boot"},
		{"other boot", func(h *continueHost) {
			h.mark("a", stepMark{bootStamp: bootStamp{BootID: "earlier", At: time.Duration(h.now.UnixNano())}})
		}, "damaged or from another boot"},
		{"from the future", func(h *continueHost) {
			h.mark("a", stepMark{bootStamp: syntheticStamp(h.now.Add(time.Second))})
		}, "damaged or from another boot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newContinueHost(t)
			tc.mark(h)
			m, _, release := h.admit("b", "a")
			h.ok(release())
			if m.passed || !strings.Contains(h.log.String(), tc.want) {
				t.Fatalf("passed = %v, want the queue and %q:\n%s", m.passed, tc.want, h.log.String())
			}
		})
	}
	t.Run("admission not written", func(t *testing.T) {
		h := newContinueHost(t)
		h.mark("a", stepMark{Work: time.Minute})
		m := h.step("b", "a")
		boot, failed := m.bootNow, 0
		m.bootNow = func() (bootStamp, error) {
			// Only the write of the admission reads the clock under the
			// lock of the passes.
			guard := flock.New(filepath.Join(markDir(h.path), "lock"))
			if free, err := guard.TryLock(); err != nil || !free {
				failed++
				return bootStamp{}, errors.New("synthetic write failure")
			}
			h.ok(guard.Unlock())
			return boot()
		}
		adm, release, err := waitWithMachine(t.Context(), nil, h.path, "", 0, &h.log, "", m)
		if err != nil || m.passed || failed != 1 || !strings.Contains(h.log.String(), "synthetic write failure") {
			t.Fatalf("passed = %v after %d failures, %v:\n%s", m.passed, failed, err, h.log.String())
		}
		h.now = h.now.Add(time.Second)
		h.ok(release())
		h.ok(adm.StepEnd())
		if fileExists(h.markFile("a")) {
			t.Error("the mark of a refused step can still be taken")
		}
		if work := h.work("b"); work != time.Second {
			t.Errorf("work after the queue = %s, want this step's alone", work)
		}
	})
}

// work is what the mark of step id says of its chain.
func (h *continueHost) work(id string) time.Duration {
	h.t.Helper()
	data, err := os.ReadFile(h.markFile(id))
	h.ok(err)
	var mark stepMark
	h.ok(json.Unmarshal(data, &mark))
	return mark.Work
}

// TestContinuesPriorityTicketWaits: while a priority task waits in the queue
// only a priority step passes it.
func TestContinuesPriorityTicketWaits(t *testing.T) {
	h := newContinueHost(t)
	ticket, err := lock.JoinFIFO(t.Context(), h.path, "graft deploy", true)
	h.ok(err)
	h.mark("a", stepMark{})
	if h.passes("b", "a", nil) || !strings.Contains(h.log.String(), "a priority task is queued: graft deploy") {
		t.Fatalf("an ordinary step passed a priority task:\n%s", h.log.String())
	}
	h.mark("a", stepMark{})
	if !h.passes("b", "a", &Priority{For: "projectA merge", Unlimited: true}) {
		t.Fatalf("a priority step queued:\n%s", h.log.String())
	}
	h.ok(ticket.Leave())
	h.mark("a", stepMark{})
	if !h.passes("b", "a", nil) {
		t.Fatalf("a step queued after the priority task left:\n%s", h.log.String())
	}
}

// TestContinuesKeepsOtherLimits: what holds the queue besides the CPU holds a
// pass too.
func TestContinuesKeepsOtherLimits(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		set        func(h *continueHost)
	}{
		{"quiet mode", "quiet", func(h *continueHost) { setQuiet(h.t, time.Now().Add(time.Hour)) }},
		{"disk", "max_io_full", func(h *continueHost) { h.setIO("50.00") }},
		{"swap", "while swapping", func(h *continueHost) {
			writeProc(h.t, filepath.Join("pressure", "memory"), "some avg10=50.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n")
			swapping(h.t, h.setSwap)
		}},
		{"writeback", "max_dirty_mb", func(h *continueHost) {
			writeProc(h.t, "meminfo", "MemAvailable: 60000000 kB\nDirty: 1024 kB\nWriteback: 60000000 kB\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newContinueHost(t)
			tc.set(h)
			h.mark("a", stepMark{})
			if h.passes("b", "a", nil) || !strings.Contains(h.log.String(), tc.want) {
				t.Fatalf("the step passed, or for another reason than %q:\n%s", tc.want, h.log.String())
			}
		})
	}
	t.Run("rush keeps the load limit", func(t *testing.T) {
		h := newContinueHost(t)
		rush := fakeRush(t)
		rush.on()
		h.setRunnable(20)
		h.mark("a", stepMark{})
		m := h.step("b", "a")
		InRush(rush.dir, nil)(m)
		m.rushState = m.rush.fresh()
		if _, _, err := m.passQueue(t.Context(), nil, h.path); err == nil || !m.rushState.eligible() {
			t.Fatalf("a step of the project in rush passed at the load limit:\n%s", h.log.String())
		}
	})
}

// TestContinuesKeepsInterval: a pass does not move the queue's interval, and
// while it is fresh and runs the next head measures its whole window.
func TestContinuesKeepsInterval(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(fmt.Sprintf("pass running %v", running), func(t *testing.T) {
			h := newContinueHost(t)
			r3Seed(t, h.path, "synthetic", h.now, 1)
			h.run("a", "", time.Second)
			h.now = h.now.Add(2 * time.Minute)
			h.mark("a", stepMark{})
			m, adm, release := h.admit("b", "a")
			if !m.passed {
				t.Fatalf("the step queued:\n%s", h.log.String())
			}
			if !running {
				h.ok(release())
			} else {
				defer release()
			}
			other, foreign, done := h.admit("", "")
			defer done()
			settle := userconfig.DefaultLoad.Settle
			if got := foreign.AdmittedAt.Sub(adm.AdmittedAt); running && got < settle || !running && got >= settle {
				t.Errorf("the next head waited %s of the %s window", got, settle)
			}
			if since := field(other.decision.SinceLastS); since < 120 {
				t.Errorf("the queue counts %.0fs since its last admission, want the ordinary one's", since)
			}
			if foreign.StepEnd != nil {
				t.Error("a task no graft sent leaves a mark")
			}
		})
	}
}

// TestContinuesPause: either switch sends every step to the queue.
func TestContinuesPause(t *testing.T) {
	h := newContinueHost(t)
	for _, name := range []string{"continues.pause", "continues.off"} {
		h.mark("a", stepMark{})
		file := filepath.Join(markDir(h.path), name)
		h.ok(os.WriteFile(file, nil, 0o644))
		if h.passes("b", "a", nil) || !strings.Contains(h.log.String(), "stopped by "+name) {
			t.Errorf("%s does not stop the passes:\n%s", name, h.log.String())
		}
		h.ok(os.Remove(file))
		h.mark("a", stepMark{})
		if !h.passes("b", "a", nil) {
			t.Errorf("no pass without %s:\n%s", name, h.log.String())
		}
	}
}

// TestContinuesOffWithoutKey: without load.continue a step neither passes nor
// leaves a mark.
func TestContinuesOffWithoutKey(t *testing.T) {
	h := newContinueHost(t)
	h.mark("a", stepMark{})
	h.limits = nil
	m, adm, release := h.admit("b", "a")
	defer release()
	if m.passed || adm.StepEnd != nil || !fileExists(h.markFile("a")) || strings.Contains(h.log.String(), "previous step") {
		t.Fatalf("passed = %v, end hook set = %v, mark kept = %v, log %q", m.passed, adm.StepEnd != nil, fileExists(h.markFile("a")), h.log.String())
	}
}

// TestContinuesSweepsOldMarks: a new mark removes those past the gap and the
// leftovers of an unfinished write, and nothing else.
func TestContinuesSweepsOldMarks(t *testing.T) {
	h := newContinueHost(t)
	dir := markDir(h.path)
	h.mark("old", stepMark{})
	h.mark("fresh", stepMark{})
	for _, name := range []string{".old.mark.tmp", ".fresh.mark.tmp", "continues.off", "lock"} {
		h.ok(os.WriteFile(filepath.Join(dir, name), nil, 0o644))
	}
	past := time.Now().Add(-h.limits.Gap - time.Second)
	for _, name := range []string{"old.mark", ".old.mark.tmp", "continues.off", "lock"} {
		h.ok(os.Chtimes(filepath.Join(dir, name), past, past))
	}
	h.mark("new", stepMark{})
	entries, err := os.ReadDir(dir)
	h.ok(err)
	var left []string
	for _, entry := range entries {
		left = append(left, entry.Name())
	}
	if want := []string{".fresh.mark.tmp", "continues.off", "fresh.mark", "lock", "new.mark"}; !slices.Equal(left, want) {
		t.Errorf("left %q, want %q", left, want)
	}
	if err := leaveMark(dir, "../escape", h.limits, stepMark{}); err == nil {
		t.Error("a mark was written under an invalid step name")
	}
}

// TestContinuesOrdinaryAdmissionResetsWork: the work adds up over the passes
// and starts anew at the queue.
func TestContinuesOrdinaryAdmissionResetsWork(t *testing.T) {
	h := newContinueHost(t)
	h.run("a", "", 70*time.Second)
	if !h.run("b", "a", 60*time.Second) || h.work("b") < 130*time.Second {
		t.Fatalf("the second step passed with work %s in its mark:\n%s", h.work("b"), h.log.String())
	}
	if h.run("c", "b", 5*time.Second) {
		t.Fatal("the third step passed over the work limit")
	}
	if work := h.work("c"); work != 5*time.Second {
		t.Fatalf("work after an ordinary admission = %s, want this step's 5s", work)
	}
	if !h.run("d", "c", time.Second) {
		t.Fatalf("no pass after the count started anew:\n%s", h.log.String())
	}
}

// TestContinuesCancelledWhileMeasured: a cancelled step is not admitted.
func TestContinuesCancelledWhileMeasured(t *testing.T) {
	h := newContinueHost(t)
	h.mark("a", stepMark{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	m := h.step("b", "a")
	if _, _, err := waitWithMachine(ctx, nil, h.path, "", 0, &h.log, "", m); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled step: %v", err)
	}
	if files, _ := filepath.Glob(admittedFilesPattern(h.path)); len(files) != 0 {
		t.Errorf("admissions left: %q", files)
	}
}
