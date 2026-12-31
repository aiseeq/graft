package loadgate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/akit/v2/pressure"
	"github.com/gofrs/flock"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/testutil"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// fakeMachine points the measures at a directory of a calm machine with 22
// threads, swapping nothing, with a disk state source of a calm disk, and
// returns setters of the tasks ready to run, the IO pressure of the last 5
// seconds and the swap count.
func fakeMachine(t *testing.T) (setRunnable func(int), setIO func(string), setSwap func(int64)) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pressure"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		// A rename: the measure never reads a half-written file.
		tmp := filepath.Join(dir, "tmp")
		if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(ProcEnv, dir)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	limitsPath := filepath.Join(configHome, "akit", "pressure.yaml")
	if err := os.MkdirAll(filepath.Dir(limitsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(limitsPath, []byte("runnable: 22\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setRunnable = func(n int) {
		var stat strings.Builder
		stat.WriteString("cpu  1 1 1 1\n")
		for i := range 22 {
			fmt.Fprintf(&stat, "cpu%d 1 1 1 1\n", i)
		}
		// procs_running counts the reader too.
		fmt.Fprintf(&stat, "procs_running %d\n", n+1)
		write("stat", stat.String())
	}
	write("loadavg", "0.00 0.00 0.00 1/100 1\n")
	write(filepath.Join("pressure", "memory"), "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n")
	write(filepath.Join("pressure", "io"), "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n")
	write("meminfo", "Dirty:              1024 kB\nWriteback:             0 kB\n")
	if err := os.MkdirAll(filepath.Join(dir, "sys", "vm"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join("sys", "vm", "dirty_background_bytes"), "67108864\n")
	disk := fakeDisk(t)
	setIO = func(full string) {
		pct, err := strconv.ParseFloat(full, 64)
		if err != nil {
			t.Fatal(err)
		}
		disk.set(pct*50, "")
	}
	setSwap = func(pages int64) { write("vmstat", fmt.Sprintf("nr_free_pages 1\npswpin %d\npswpout 0\n", pages)) }
	setRunnable(1)
	setIO("0.00")
	setSwap(7)
	return setRunnable, setIO, setSwap
}

func TestHighRunnableBlocks(t *testing.T) {
	fakeMachine(t)
	d := os.Getenv(ProcEnv)
	b := fmt.Sprintf("cpu 1 1 1 1\nprocs_running %d\n", 25)
	_ = os.WriteFile(filepath.Join(d, "stat"), []byte(b), 0o644)
	// The wait is cut when it says it waits, not after a fixed time: a busy
	// machine under -race may not even measure within one.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	observed := make(chan struct{}, 1)
	go func() {
		<-observed
		cancel()
	}()
	adm, _, err := Wait(ctx, "next", "projectA:next", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), waitLogWriter{observed: observed}, "")
	if err == nil || adm.Waits[WhyLoad] == 0 {
		t.Fatalf("high runnable admitted: %+v %v", adm, err)
	}
}

func TestPriorityCannotPassHolderOfLoadLock(t *testing.T) {
	fakeMachine(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	holder, err := lock.Acquire(context.Background(), path, time.Second, "ordinary waiter", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, release, err := Wait(ctx, "priority", "projectA:priority", p, testLoad, path, io.Discard, ""); err == nil {
		_ = release()
		t.Fatal("priority passed the ordinary holder of load.lock")
	}
	if files, err := filepath.Glob(admittedFilesPattern(path)); err != nil || len(files) != 0 {
		t.Fatalf("priority wrote admission while queued: %v, %v", files, err)
	}
}

func TestPriorityQueuePassesFiveOrdinaryLoadWaiters(t *testing.T) {
	fakeMachine(t)
	setLoadavg(t, 23)
	path := filepath.Join(t.TempDir(), "load.lock")
	holder, err := lock.Acquire(context.Background(), path, time.Second, "current holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	type result struct {
		name string
		rel  func() error
		err  error
	}
	got := make(chan result, 6)
	var cancels []context.CancelFunc
	start := func(name string, p *Priority) {
		ctx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		go func() {
			_, release, err := Wait(ctx, name, "projectA:"+name, p, testLoad, path, io.Discard, "")
			got <- result{name, release, err}
		}()
	}
	t.Cleanup(func() {
		for _, cancel := range cancels {
			cancel()
		}
	})
	for i := range 5 {
		start(fmt.Sprintf("ordinary-%d", i+1), nil)
		awaitFiles(t, path+".queue.*.lticket", i+1)
	}
	start("priority", &Priority{For: "deploy", Budget: newBudget(t, 3*time.Minute)})
	awaitFiles(t, path+".queue.*.lticket", 6)
	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	waitForLoadHead(t, path, "priority")
	setLoadavg(t, 0)
	first := <-got
	if first.err != nil {
		t.Fatalf("first admission %s: %v", first.name, first.err)
	}
	if first.name != "priority" {
		t.Fatalf("first admitted %q, want priority", first.name)
	}
	if err := first.rel(); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		next := <-got
		if next.err != nil {
			t.Errorf("admission %s: %v", next.name, next.err)
			continue
		}
		if err := next.rel(); err != nil {
			t.Errorf("release %s: %v", next.name, err)
		}
	}
}

// waitForLoadHead waits until the task named holds load.lock, or heads its
// queue while no one holds it: a head waiting for the machine gives the lock
// up between its readings.
func waitForLoadHead(t *testing.T, path, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var holders, queued []string
	for time.Now().Before(deadline) {
		var err error
		holders, err = lock.Holders(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, holder := range holders {
			if strings.Contains(holder, name) {
				return
			}
		}
		queued, err = lock.Queue(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		if len(holders) == 0 && len(queued) > 0 && strings.Contains(queued[0], name) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("load lock holders = %v, queue = %v; want %q to hold it or head the queue", holders, queued, name)
}

// TestPriorityExhaustedBudgetWaitsBehindLoadLockHolder: a deploy's task that
// finds its budget spent and the load lock held says so before it waits, and
// takes the lock when the holder gives it up.
func TestPriorityExhaustedBudgetWaitsBehindLoadLockHolder(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	holder, err := lock.Acquire(context.Background(), path, time.Second, "ordinary waiter", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	p := &Priority{For: "graft deploy prod", Budget: newBudget(t, 0)}
	log := newNoteLog()
	done := startPriorityWait("deploy-step", p, log, testLoad, path)
	assertSpentNote(t, log.awaitNote(t), "deploy-step", "spent by other tasks of this deploy before this task", "last wait: queued behind ordinary waiter", "budget on entry 0s")
	notAdmitted(t, done, 100*time.Millisecond, "the deploy step behind the holder")
	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, done, 5*time.Second, "the deploy step after the holder")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission past the budget: %v", out.err)
	}
}

func TestQueuedBehindKeepsTheFirst(t *testing.T) {
	m := &machine{}
	m.queuedBehind("first holder")
	m.queuedBehind("second holder")
	if m.waitedBehind != "first holder" || m.lastWaitText != "queued behind second holder" {
		t.Errorf("waited behind %q, last wait %q; want the first holder and the last wait behind the second", m.waitedBehind, m.lastWaitText)
	}
}

func TestDirtyWritebackKBReadsProcEnv(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "meminfo"), []byte("MemTotal: 10 kB\nDirty: 123 kB\nWriteback: 456 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ProcEnv, dir)
	got, err := DirtyWritebackKB()
	if err != nil || got != 579 {
		t.Fatalf("DirtyWritebackKB() = %d, %v; want 579, nil", got, err)
	}
}

func TestPressureUserLimitsControlSwapAdmission(t *testing.T) {
	_, _, setSwap := fakeMachine(t)
	proc := os.Getenv(ProcEnv)
	if err := os.WriteFile(filepath.Join(proc, "pressure", "memory"), []byte("some avg10=25.00 avg60=0.00 avg300=0.00 total=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configHome := os.Getenv("XDG_CONFIG_HOME")
	path := filepath.Join(configHome, "akit", "pressure.yaml")
	if err := os.WriteFile(path, []byte("runnable: 22\nmax_io_full: 10\nmax_mem_some: 10\nmax_swap_kbs: 1e20\nswap_window: 10ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	swapping(t, setSwap)
	busy, err := BusyNow(context.Background(), "build", "projectA:build", testLoad, "", io.Discard)
	if err != nil || busy {
		t.Fatalf("BusyNow = %v, %v with pressure.yaml max_swap_kbs 1e20; want admitted", busy, err)
	}
}

func TestBrokenPressureLimitsFailBusyCheck(t *testing.T) {
	fakeMachine(t)
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "akit", "pressure.yaml")
	if err := os.WriteFile(path, []byte("max_swap_kbs: not-a-number\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := BusyNow(context.Background(), "build", "projectA:build", testLoad, "", io.Discard)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("BusyNow error = %v; want pressure limits error naming %s", err, path)
	}
}

func TestWaitingMachineRereadsPressureLimits(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(14)
	setLoadavg(t, 14)
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "akit", "pressure.yaml")
	if err := os.WriteFile(path, []byte("runnable: 12\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newMachine(testLoad, io.Discard, "build", "projectA:build")
	if m.limits.Runnable != 12 {
		t.Fatalf("initial runnable limit = %g; want 12", m.limits.Runnable)
	}
	if b, err := m.busy(context.Background(), false); err != nil || b.why != WhyLoad {
		t.Fatalf("runnable 14 at limit 12 = %+v, %v; want pressure wait", b, err)
	}
	if err := os.WriteFile(path, []byte("runnable: 16\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := m.busy(context.Background(), false); err != nil || b.why != "" {
		t.Fatalf("runnable 14 at updated limit 16 = %+v, %v; want admitted", b, err)
	}
	if m.limits.Runnable != 16 {
		t.Fatalf("runnable limit after waiting measurement = %g; want 16", m.limits.Runnable)
	}
	if m.decision.Limit == nil || *m.decision.Limit != 16 {
		t.Fatalf("recorded limit after waiting measurement = %v; want 16", m.decision.Limit)
	}
	if err := os.WriteFile(path, []byte("runnable: 8\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := m.busy(context.Background(), false); err != nil || b.why != WhyLoad {
		t.Fatalf("runnable 14 at lowered limit 8 = %+v, %v; want pressure wait", b, err)
	}
	if m.limits.Runnable != 8 {
		t.Fatalf("lowered runnable limit = %g; want 8", m.limits.Runnable)
	}
}

func TestWaitingMachineKeepsLimitsOnErrorAndUsesDefaultsWhenRemoved(t *testing.T) {
	fakeMachine(t)
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "akit", "pressure.yaml")
	var log bytes.Buffer
	m := newMachine(testLoad, &log, "build", "projectA:build")
	if err := os.WriteFile(path, []byte("runnable: invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := m.busy(context.Background(), false); err != nil {
			t.Fatalf("busy with a broken replacement: %v", err)
		}
	}
	if m.limits.Runnable != 22 || strings.Count(log.String(), "pressure limits not read") != 1 {
		t.Fatalf("after broken replacement: runnable=%g, log=%q; want old limit and one warning", m.limits.Runnable, log.String())
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := m.busy(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if m.limits != pressure.DefaultLimits {
		t.Fatalf("limits after file removal = %+v; want defaults %+v", m.limits, pressure.DefaultLimits)
	}
}

// wait is Wait for a task of projectA, with only its waits.
func wait(ctx context.Context, name string, p *Priority, l userconfig.MachineLoad, lockPath string, log io.Writer) (Waits, func() error, error) {
	adm, release, err := Wait(ctx, name, "projectA:"+name, p, l, lockPath, log, "")
	return adm.Waits, release, err
}

// A graft started by a task in the queue finds nothing in the note of the load
// lock that makes it refuse to wait for its parent: the lock is given up with
// the admission, whatever that graft does.
func TestLoadLockNoteLetsNestedGraftWait(t *testing.T) {
	fakeMachine(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	old := loadLockAcquired
	t.Cleanup(func() { loadLockAcquired = old })
	var notes []string
	loadLockAcquired = func(lockPath string) {
		holders, err := lock.Holders(lockPath)
		if err != nil {
			t.Error(err)
		}
		notes = append(notes, holders...)
	}
	_, release, err := wait(t.Context(), "outer", nil, testLoad, path, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "graft outer") || strings.Contains(notes[0], " starttime ") {
		t.Errorf("notes of the load lock %q, want one that names outer and no ancestry", notes)
	}
}

// signalWriter closes seen once a write contains text.
type signalWriter struct {
	text string
	seen chan struct{}
	once sync.Once
}

func (w *signalWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.text) {
		w.once.Do(func() { close(w.seen) })
	}
	return len(p), nil
}

func awaitFiles(t *testing.T, pattern string, count int) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) >= count {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %d files matching %s; found %d", count, pattern, len(matches))
		}
	}
}

func kernelLoad(old int64, n int) int64 {
	newFixed := old*1884 + int64(n)*2048*(2048-1884)
	if int64(n)*2048 >= old {
		newFixed += 2047
	}
	return newFixed >> 11
}

func visibleLoad(fixed int64) float64 {
	return math.Round(float64(fixed)/2048*100) / 100
}

func TestPriorityWaitUsesLA1InsteadOfKernelSampleMean(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 23)
	fixed := int64(26 * 2048) // A prior stage has left an avg1 tail above the limit.
	for range 6 {
		fixed = kernelLoad(fixed, 32) // Background 12 plus this stage's 20, for 30 seconds.
	}
	avg := visibleLoad(fixed)
	if avg <= 23 {
		t.Fatalf("stage-end avg1 %.2f; want the prior tail still above 23", avg)
	}
	setLoadavg(t, avg)
	m := newMachine(testLoad, io.Discard, "sample-cycle", "projectA:sample-cycle")
	m.l.Poll = 5 * time.Second
	start := time.Unix(1000, 0)
	now := start
	m.now = func() time.Time { return now }
	nextKernelTick := start.Add(5 * time.Second)
	m.sleep = func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		now = now.Add(d)
		for !nextKernelTick.After(now) {
			fixed = kernelLoad(fixed, 12)
			avg = visibleLoad(fixed)
			setLoadavg(t, avg)
			nextKernelTick = nextKernelTick.Add(5 * time.Second)
		}
		return nil
	}
	budget, err := NewBudget(t.TempDir(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	p := &Priority{For: "projectA deploy", Budget: budget}
	if err := m.admit(context.Background(), p, filepath.Join(t.TempDir(), "load.lock")); err != nil {
		t.Fatalf("priority admission: %v", err)
	}
	if elapsed := now.Sub(start); elapsed < 20*time.Second || m.avg1 >= 22 {
		t.Fatalf("admitted after %s at avg1 %.2f; want to wait until LA1 falls below 22", elapsed, m.avg1)
	}
}

func TestPriorityForeignLoadWaits(t *testing.T) {
	fakeMachine(t)
	setRunnableLimit(t, 23)
	setLoadavg(t, 29)
	m := newMachine(testLoad, io.Discard, "sample-check", "projectA:sample-check")
	b, err := m.busy(context.Background(), true)
	if err != nil || b.why != WhyLoad || !strings.Contains(b.text, "load average 1m 29.00") {
		t.Fatalf("foreign load verdict = %+v, %v; want LA1 reason", b, err)
	}
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Nanosecond)}
	log := newNoteLog()
	m.log = log
	done := make(chan error, 1)
	go func() { done <- m.admit(context.Background(), p, filepath.Join(t.TempDir(), "load.lock")) }()
	if note := log.awaitNote(t); !strings.Contains(note, "load average 1m 29.00") {
		t.Fatalf("budget note = %q; want LA1 reason", note)
	}
	select {
	case err := <-done:
		t.Fatalf("a priority task past its budget on a foreign load = %v; want it waiting", err)
	case <-time.After(100 * time.Millisecond):
	}
	setLoadavg(t, 0)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("admission once the foreign load fell: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not admitted once the foreign load fell")
	}
	if _, readErr := os.ReadFile(p.Budget + ".state"); readErr != nil {
		t.Fatalf("read remaining wait budget: %v", readErr)
	} else if state, parseErr := readBudgetState(p.Budget); parseErr != nil || state.Remaining != 0 {
		t.Fatalf("remaining wait budget = %+v, %v; want spent budget 0", state, parseErr)
	}
}

func TestPriorityWithoutSamplesUsesAvg1(t *testing.T) {
	fakeMachine(t)
	setRunnableLimit(t, 23)
	setLoadavg(t, 21)
	m := newMachine(testLoad, io.Discard, "sample-check", "projectA:sample-check")
	b, err := m.busy(context.Background(), true)
	if err != nil || b.why != "" {
		t.Fatalf("avg1 21 without samples: %+v, %v; want admitted", b, err)
	}
	setLoadavg(t, 25)
	b, err = m.busy(context.Background(), false)
	if err != nil || b.why != WhyLoad {
		t.Fatalf("avg1 25 before two samples: %+v, %v; want wait on avg1", b, err)
	}
	setLoadavg(t, 25)
	withSamples := newMachine(testLoad, io.Discard, "stable-check", "projectA:stable-check")
	if b, err := withSamples.busy(context.Background(), true); err != nil || b.why != WhyLoad {
		t.Fatalf("priority decision with samples 12, 12 and avg1 25: %+v, %v; want LA1 wait", b, err)
	}
}

func TestPriorityRunnableStillBlocks(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(23)
	setRunnableLimit(t, 23)
	setLoadavg(t, 10)
	m := newMachine(testLoad, io.Discard, "sample-check", "projectA:sample-check")
	b, err := m.busy(context.Background(), true)
	if err != nil || b.why != WhyLoad || !strings.Contains(b.text, "runnable") {
		t.Fatalf("runnable threshold verdict = %+v, %v; want immediate runnable wait", b, err)
	}
	setRunnable(1)
	setLoadavg(t, 25)
	withSamples := newMachine(testLoad, io.Discard, "sample-check", "projectA:sample-check")
	if b, err := withSamples.busy(context.Background(), true); err != nil || b.why != WhyLoad {
		t.Fatalf("samples 10, 10 with avg1 25 after runnable clears: %+v, %v; want LA1 wait", b, err)
	}
}

func setRunnableLimit(t *testing.T, n int) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "akit", "pressure.yaml")
	if err := os.WriteFile(path, fmt.Appendf(nil, "runnable: %d\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n", n), 0o644); err != nil {
		t.Fatal(err)
	}
}

type waitLogWriter struct{ observed chan struct{} }

func (w waitLogWriter) Write(p []byte) (int, error) {
	select {
	case w.observed <- struct{}{}:
	default:
	}
	return len(p), nil
}

var testLoad = userconfig.MachineLoad{Settle: time.Millisecond, Interval: time.Millisecond, Poll: 10 * time.Millisecond}

func TestWaitNamesWhoHeldTheQueue(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	l := testLoad

	setRunnable(22)
	type result struct {
		adm Admission
		rel func() error
		err error
	}
	got := make(chan result, 2)
	go func() {
		adm, rel, err := Wait(context.Background(), "head", "projectA:head", nil, l, path, io.Discard, "")
		got <- result{adm, rel, err}
	}()
	// The head keeps its ticket while it waits for the machine.
	awaitFiles(t, path+".queue.*.lticket", 1)
	observed := make(chan struct{}, 1)
	go func() {
		adm, rel, err := Wait(context.Background(), "follower", "projectA:follower", nil, l, path, waitLogWriter{observed: observed}, "")
		got <- result{adm, rel, err}
	}()
	awaitFiles(t, path+".queue.*.lticket", 2)
	// A ticket can exist before the follower observes the queue head. Wait for
	// that observation before admitting the head, or this test races the first poll.
	select {
	case <-observed:
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not observe the queue head")
	}
	setRunnable(1)
	head, follower := <-got, <-got
	if head.err != nil || follower.err != nil {
		t.Fatalf("head/follower errors: %v / %v", head.err, follower.err)
	}
	if !strings.Contains(follower.adm.WaitedBehind, "graft head") {
		t.Fatalf("WaitedBehind = %q", follower.adm.WaitedBehind)
	}
	if err := head.rel(); err != nil {
		t.Fatal(err)
	}
	if err := follower.rel(); err != nil {
		t.Fatal(err)
	}
}

func TestWaitBehindQuietIsQuiet(t *testing.T) {
	fakeMachine(t)
	noDiskSource(t)
	// Virtual time: the waits are seconds of the tasks' clock.
	synctest.Test(t, func(t *testing.T) {
		setQuiet(t, time.Now().Add(5*time.Second))
		path := filepath.Join(t.TempDir(), "load.lock")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		first := make(chan struct{})
		go func() {
			_, _, _ = Wait(ctx, "head", "projectA:head", nil, testLoad, path, io.Discard, "")
			close(first)
		}()
		// The head waiting for quiet mode keeps its ticket, and gives the lock
		// up between its readings.
		awaitFiles(t, path+".queue.*.lticket", 1)
		followerCtx, stop := context.WithTimeout(context.Background(), 3500*time.Millisecond)
		defer stop()
		type waitResult struct {
			adm Admission
			err error
		}
		got := make(chan waitResult, 1)
		go func() {
			adm, _, err := Wait(followerCtx, "follower", "projectA:follower", nil, testLoad, path, io.Discard, "")
			got <- waitResult{adm: adm, err: err}
		}()
		awaitFiles(t, path+".queue.*.lticket", 2)
		var result waitResult
		select {
		case result = <-got:
		case <-time.After(4 * time.Second):
			t.Fatal("follower did not leave the queue")
		}
		if result.err == nil {
			t.Fatal("quiet machine admitted a task")
		}
		<-first
		if result.adm.Waits[WhyQuiet] <= 0 || result.adm.Waits[WhyQueue] >= result.adm.Waits[WhyQuiet] {
			t.Fatalf("waits = %v, want quiet queue attribution", result.adm.Waits)
		}
	})
}

// quietUntil is the end of the quiet mode the tests set: well ahead.
var quietUntil = time.Now().Add(time.Hour)

// quietUntilText is quietUntil as akit says it: the time of day, the date
// too when it is not today.
func quietUntilText() string {
	if now := time.Now(); quietUntil.YearDay() != now.YearDay() || quietUntil.Year() != now.Year() {
		return quietUntil.Format("2006-01-02 15:04")
	}
	return quietUntil.Format("15:04")
}

// setQuiet sets the quiet mode akit's busy --quiet-until sets, until the time.
func setQuiet(t *testing.T, until time.Time) {
	t.Helper()
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "akit")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "quiet-until"), []byte(until.Format(time.RFC3339)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOrdinaryAdmissionWaitsForCPUInHalfMode(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(12) // Above half of 22 threads, below the normal threshold.
	setLoadavg(t, 0)
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "akit")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "half-until"), []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		setRunnable(1)
	}()

	adm, release, err := Wait(context.Background(), "half admission", "projectA:half-admission", nil,
		testLoad, filepath.Join(t.TempDir(), "load.lock"), io.Discard, "")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if adm.Waits[WhyLoad] < 30*time.Millisecond {
		t.Fatalf("load wait = %s; ordinary admission should wait above the half-mode CPU threshold", adm.Waits[WhyLoad])
	}
}

// TestQuietModeOverHoldsNoTask: a quiet mode whose time has passed holds
// nothing.
func TestQuietModeOverHoldsNoTask(t *testing.T) {
	fakeMachine(t)
	setQuiet(t, time.Now().Add(-time.Minute))
	var log strings.Builder
	waits, release, err := wait(context.Background(), "build", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), &log)
	if err != nil || waits[WhyQuiet] > 0 {
		t.Fatalf("waits %v, %v:\n%s", waits, err, log.String())
	}
	if err := release(); err != nil {
		t.Error(err)
	}
}

// TestBusyDiskAndSwapHoldTasks: IO pressure, write-out or swapping above its limit, or
// the quiet mode, holds a task as the load does, and it says why.
func TestBusyDiskAndSwapHoldTasks(t *testing.T) {
	for _, c := range []struct {
		name, want string
		busy       func(t *testing.T, setIO func(string), setSwap func(int64))
	}{
		{"io", "IO pressure 35.0% of the last 5s is at or above 10% (pressure.yaml max_io_full)",
			func(_ *testing.T, setIO func(string), _ func(int64)) { setIO("35.00") }},
		{"writeback", "dirty and writeback memory 200 MiB is at or above 64 MiB (pressure.yaml max_dirty_mb, else vm.dirty_background_bytes or _ratio)",
			func(t *testing.T, _ func(string), _ func(int64)) {
				if err := os.WriteFile(filepath.Join(os.Getenv(ProcEnv), "meminfo"), []byte("Dirty:            153600 kB\nWriteback:         51200 kB\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}},
		{"swap", "memory pressure 25.0% is above 10% while swapping",
			func(t *testing.T, _ func(string), setSwap func(int64)) {
				dir := os.Getenv(ProcEnv)
				if err := os.WriteFile(filepath.Join(dir, "pressure", "memory"), []byte("some avg10=25.00 avg60=0.00 avg300=0.00 total=1\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				swapping(t, setSwap)
			}},
		{"quiet", "quiet mode until " + quietUntilText() + " (busy --quiet-off ends it)",
			func(t *testing.T, _ func(string), _ func(int64)) { setQuiet(t, quietUntil) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, setIO, setSwap := fakeMachine(t)
			c.busy(t, setIO, setSwap)
			ctx := untilWaitRecorded(t, "")
			l := testLoad
			if c.name == "swap" {
				// A look after the first measures the swapping since the
				// one before, a poll ago: the fake's writer, stalled for
				// longer under -race, must not leave a look with none.
				l.Poll = 100 * time.Millisecond
			}
			var log strings.Builder
			p := &Priority{For: "graft deploy prod", Budget: newBudget(t, time.Hour)}
			waits, _, err := wait(ctx, "build", p, l, filepath.Join(t.TempDir(), "load.lock"), &log)
			if err == nil {
				t.Errorf("started on a busy machine:\n%s", log.String())
			}
			if waits[c.name] <= 0 || len(waits) != 1 {
				t.Errorf("waits %v, want all of it for %s", waits, c.name)
			}
			if !strings.Contains(log.String(), c.want) {
				t.Errorf("log lacks %q:\n%s", c.want, log.String())
			}
		})
	}
}

// swapping adds a million pages to the swapped ones every few milliseconds,
// far above 1024 KB/s, until the test ends.
func swapping(t *testing.T, setSwap func(int64)) {
	t.Helper()
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for pages := int64(1e6); ; pages += 1e6 {
			select {
			case <-done:
				return
			case <-time.After(2 * time.Millisecond):
				setSwap(pages)
			}
		}
	}()
	t.Cleanup(func() { close(done); <-stopped })
}

// TestSwappingAloneStarts: swapping without memory pressure, pages going out
// to make room for the cache, does not hold a task.
func TestSwappingAloneStarts(t *testing.T) {
	_, _, setSwap := fakeMachine(t)
	swapping(t, setSwap)
	var log strings.Builder
	waits, release, err := wait(context.Background(), "build", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), &log)
	if err != nil || waits[WhySwap] != 0 || log.Len() != 0 {
		t.Fatalf("waits %v, %v:\n%s", waits, err, log.String())
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

// spend pays one wait as a separate task. Empty endpoints only read the balance.
func (p *Priority) spend(ctx context.Context, from, to time.Time) (time.Duration, error) {
	m := &machine{now: time.Now}
	m.owe(from, to)
	left, _, err := m.payOwed(ctx, p, false)
	return left, err
}

func TestBudgetSpendsWallTimeOfParallelWaits(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 3*time.Minute)}
	base := time.Unix(1_800_000_000, 0)
	intervals := []struct {
		from, to time.Time
	}{
		{base, base.Add(2 * time.Second)},
		{base.Add(2 * time.Second), base.Add(4 * time.Second)}, // B then A at this tick.
		{base.Add(2 * time.Second), base.Add(4 * time.Second)},
		{base.Add(4 * time.Second), base.Add(6 * time.Second)}, // A then B.
		{base.Add(4 * time.Second), base.Add(6 * time.Second)},
		{base.Add(6 * time.Second), base.Add(8 * time.Second)}, // B then A.
		{base.Add(6 * time.Second), base.Add(8 * time.Second)},
		{base.Add(8 * time.Second), base.Add(10 * time.Second)},
	}
	for i, interval := range intervals {
		if _, err := p.spend(context.Background(), interval.from, interval.to); err != nil {
			t.Fatalf("spend interval %d [%s, %s]: %v", i, interval.from, interval.to, err)
		}
	}
	left, err := p.spend(context.Background(), time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	spent := 3*time.Minute - left
	if spent < 8*time.Second || spent > 12*time.Second {
		t.Fatalf("parallel intervals spent %s; want 10s ± one 2s poll", spent)
	}
}

func TestBudgetSequentialWaitsAddUp(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
	base := time.Unix(1_800_000_000, 0)
	for _, interval := range [][2]time.Time{
		{base, base.Add(5 * time.Second)},
		{base.Add(20 * time.Second), base.Add(25 * time.Second)},
	} {
		if _, err := p.spend(context.Background(), interval[0], interval[1]); err != nil {
			t.Fatal(err)
		}
	}
	left, err := p.spend(context.Background(), time.Time{}, time.Time{})
	if err != nil || left != time.Minute-10*time.Second {
		t.Fatalf("remaining budget = %s, %v; want 50s", left, err)
	}
}

func TestBudgetIntervalWriteFailureDoesNotChargeTwice(t *testing.T) {
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	from := time.Now().Add(-time.Hour)
	m := &machine{now: time.Now}
	m.owe(from, from.Add(5*time.Second))
	m.owe(from.Add(10*time.Second), from.Add(15*time.Second))
	// Simulate a failed rename. Neither the remaining time nor any part
	// of the interval set should have changed for another process.
	writer := func(path string, data []byte) error {
		return errors.New("injected write failure")
	}
	p.writeBudgetFile = &writer
	if _, _, err := m.payOwed(t.Context(), p, false); err == nil || len(m.owed) != 2 {
		t.Fatalf("failed payment: %v, owed %v; want both waits retained", err, m.owed)
	}
	other := &Priority{For: "deploy", Budget: p.Budget}
	if left, err := other.spend(t.Context(), time.Time{}, time.Time{}); err != nil || left != time.Minute {
		t.Fatalf("after failed payment: left %s, %v; want 1m", left, err)
	}
	if left, err := other.spend(t.Context(), from, from.Add(5*time.Second)); err != nil || left != 55*time.Second {
		t.Fatalf("another task paid the first wait: left %s, %v; want 55s", left, err)
	}
	writes := 0
	writer = func(path string, data []byte) error {
		writes++
		if writes > 1 {
			return errors.New("partial payment: a second write was needed")
		}
		return writeAtomic(path, data)
	}
	if left, known, err := m.payOwed(t.Context(), p, false); err != nil || !known || left != 50*time.Second || len(m.owed) != 0 {
		t.Fatalf("retry: left %s, known %v, err %v, owed %v; want 50s and no debt", left, known, err, m.owed)
	}
	if left, err := other.spend(t.Context(), from.Add(10*time.Second), from.Add(15*time.Second)); err != nil || left != 50*time.Second {
		t.Fatalf("another task replayed the second wait: left %s, %v; want 50s", left, err)
	}
}

func TestBudgetCommittedPairNeedsNoMirror(t *testing.T) {
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	from := time.Now().Add(-time.Hour)
	m := &machine{now: time.Now}
	m.owe(from, from.Add(5*time.Second))
	writes := 0
	writer := func(path string, data []byte) error {
		writes++
		if path != p.Budget+".state" || writes != 1 {
			return fmt.Errorf("unexpected budget write %d to %s", writes, path)
		}
		return writeAtomic(path, data)
	}
	p.writeBudgetFile = &writer
	if left, known, err := m.payOwed(t.Context(), p, false); err != nil || !known || left != 55*time.Second || len(m.owed) != 0 || writes != 1 {
		t.Fatalf("payment: left %s, known %v, err %v, owed %v, writes %d; want one atomic write", left, known, err, m.owed, writes)
	}
	state, err := readBudgetState(p.Budget)
	if err != nil || time.Duration(state.Remaining) != 55*time.Second {
		t.Fatalf("persisted state = %+v, %v; want 55s", state, err)
	}
}

// TestBudgetSeesTheMachinesClockMoveBack: whether the clock moved back is told
// by the clock the waits were read on. The waits before the move are dropped,
// so one after it that ends within them is spent whole.
func TestBudgetSeesTheMachinesClockMoveBack(t *testing.T) {
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	now := time.Date(2001, 1, 1, 12, 0, 0, 0, time.UTC)
	m := &machine{now: func() time.Time { return now }}
	pay := func(want time.Duration) {
		t.Helper()
		m.owe(now.Add(-10*time.Second), now)
		if left, _, err := m.payOwed(t.Context(), p, false); err != nil || left != want {
			t.Fatalf("left %s, %v; want %s", left, err, want)
		}
	}
	pay(50 * time.Second)
	now = now.Add(-2 * time.Minute)
	pay(40 * time.Second)
	now = now.Add(2 * time.Minute)
	pay(30 * time.Second)
}

func TestSpentBudgetAttributionUsesThisTasksCharge(t *testing.T) {
	fakeMachine(t)
	budget := newBudget(t, time.Minute)
	p := &Priority{For: "deploy", Budget: budget}
	from := time.Now().Add(-time.Hour)
	to := from.Add(time.Minute)
	// Task A enters while the budget is intact and waits for this interval.
	var log bytes.Buffer
	m := newMachine(testLoad, &log, "deploy-step", "projectA:deploy-step")
	m.readEntryBudget(t.Context(), p)
	m.admissionStart = from
	m.lastWaitText = "queued behind task B"
	m.owe(from, to)
	// Task B accounts the shared interval first, exhausting the budget while
	// A is still waiting; A's later payment is covered by B's interval.
	if left, err := p.spend(context.Background(), from, to); err != nil || left != 0 {
		t.Fatalf("task B remaining budget = %s, %v; want 0", left, err)
	}
	if _, known, err := m.payOwed(context.Background(), p, true); err != nil || !known {
		t.Fatalf("task A payOwed known %v: %v", known, err)
	}
	if !strings.Contains(log.String(), "spent by other tasks of this deploy while this task waited") || strings.Contains(log.String(), "before this task") {
		t.Fatalf("spent note = %q; want other tasks attribution", log.String())
	}
}

func TestNewBudgetKeepsConfiguredTotalWhenSpending(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 20*time.Second)}
	base := time.Now().Add(time.Hour)
	if _, err := p.spend(context.Background(), base, base.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	state, err := readBudgetState(p.Budget)
	if err != nil || state.Total != int64(20*time.Second) || state.Remaining != int64(15*time.Second) {
		t.Fatalf("budget state = %+v, %v; want total 20s and remaining 15s", state, err)
	}
}

func TestBudgetIgnoresLegacyRemainingValue(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 20*time.Second)}
	legacy := []string{"", ".total", ".intervals", ".until"}
	for _, suffix := range legacy {
		if err := os.WriteFile(p.Budget+suffix, []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().Add(time.Hour)
	if _, err := p.spend(t.Context(), base, base.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	state, err := readBudgetState(p.Budget)
	if err != nil || state.Total != int64(20*time.Second) || state.Remaining != int64(15*time.Second) {
		t.Fatalf("state with legacy files = %+v, %v; want total 20s and remaining 15s", state, err)
	}
	for _, suffix := range legacy {
		if data, err := os.ReadFile(p.Budget + suffix); err != nil || string(data) != "1" {
			t.Fatalf("legacy file %q changed: %q, %v", suffix, data, err)
		}
	}
	if err := os.Remove(p.Budget + ".state"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.spend(t.Context(), base, base.Add(time.Second)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing state: %v; want no fallback to legacy balance", err)
	}
}

func TestNewBudgetFilesContainOnlyAtomicStateAndLock(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 20*time.Second)}
	base := time.Now().Add(time.Hour).Truncate(time.Second)
	if _, err := p.spend(t.Context(), base, base.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(p.Budget + "*")
	if err != nil || len(files) != 2 || files[0] != p.Budget+".lock" || files[1] != p.Budget+".state" {
		t.Fatalf("budget files = %v, %v; want just .lock and .state", files, err)
	}
	state, err := readBudgetState(p.Budget)
	want := budgetInterval{From: base.UnixNano(), To: base.Add(5 * time.Second).UnixNano()}
	if err != nil || state.Total != int64(20*time.Second) || state.Remaining != int64(15*time.Second) || len(state.Intervals) != 1 || state.Intervals[0] != want {
		t.Fatalf("state = %+v, %v; want 15s of 20s with interval %+v", state, err, want)
	}
}

func TestParseBudgetStateRejectsInvalidValues(t *testing.T) {
	for name, data := range map[string]string{
		"missing total":         `{"remaining":0,"intervals":[]}`,
		"missing remaining":     `{"total":0,"intervals":[]}`,
		"remaining above total": `{"remaining":11,"total":10,"intervals":[{"from":1,"to":2}]}`,
		"negative remaining":    `{"remaining":-1,"total":10,"intervals":[{"from":1,"to":2}]}`,
		"negative total":        `{"remaining":1,"total":-1,"intervals":[{"from":1,"to":2}]}`,
		"missing intervals":     `{"remaining":1,"total":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "budget")
			if err := os.WriteFile(path+".state", []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := readBudgetState(path); err == nil || !strings.Contains(err.Error(), path+".state") {
				t.Fatalf("read invalid state = %v; want error containing %s.state", err, path)
			}
		})
	}
}

func TestBudgetOverlappingWaitsInAnyOrder(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	tests := []struct {
		name      string
		intervals [][2]time.Duration
		wantSpent time.Duration
	}{
		{name: "nested then covering", intervals: [][2]time.Duration{{2 * time.Second, 4 * time.Second}, {0, 10 * time.Second}}, wantSpent: 10 * time.Second},
		{name: "covering then nested", intervals: [][2]time.Duration{{0, 10 * time.Second}, {2 * time.Second, 4 * time.Second}}, wantSpent: 10 * time.Second},
		{name: "disjoint", intervals: [][2]time.Duration{{0, 3 * time.Second}, {5 * time.Second, 8 * time.Second}}, wantSpent: 6 * time.Second},
		{name: "partial overlap", intervals: [][2]time.Duration{{0, 5 * time.Second}, {3 * time.Second, 8 * time.Second}}, wantSpent: 8 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Priority{For: "projectA deploy", Budget: newBudget(t, 10*time.Second)}
			for _, interval := range tt.intervals {
				if _, err := p.spend(context.Background(), base.Add(interval[0]), base.Add(interval[1])); err != nil {
					t.Fatal(err)
				}
			}
			left, err := p.spend(context.Background(), time.Time{}, time.Time{})
			if err != nil || left != 10*time.Second-tt.wantSpent {
				t.Fatalf("remaining budget = %s, %v; want %s", left, err, 10*time.Second-tt.wantSpent)
			}
		})
	}
}

func TestBudgetOutOfOrderDoesNotResetClockEpoch(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 300*time.Second)}
	base := time.Now().Add(time.Hour).Truncate(time.Second)
	for _, interval := range [][2]time.Duration{
		{120 * time.Second, 130 * time.Second},
		{0, 10 * time.Second},
		{120 * time.Second, 130 * time.Second},
	} {
		if _, err := p.spend(context.Background(), base.Add(interval[0]), base.Add(interval[1])); err != nil {
			t.Fatal(err)
		}
	}
	left, err := p.spend(context.Background(), time.Time{}, time.Time{})
	if err != nil || left != 280*time.Second {
		t.Fatalf("remaining budget = %s, %v; want 280s", left, err)
	}
}

func TestBudgetUnionsEveryPermutation(t *testing.T) {
	base := time.Now().Add(time.Hour).Truncate(time.Second)
	intervals := [][2]time.Duration{{0, 5 * time.Second}, {3 * time.Second, 8 * time.Second}, {10 * time.Second, 12 * time.Second}, {2 * time.Second, 4 * time.Second}}
	var visit func([]int, []bool)
	permutations := 0
	visit = func(order []int, used []bool) {
		if len(order) == len(intervals) {
			permutations++
			p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
			for _, index := range order {
				span := intervals[index]
				if _, err := p.spend(context.Background(), base.Add(span[0]), base.Add(span[1])); err != nil {
					t.Fatalf("permutation %v spend %d: %v", order, index, err)
				}
			}
			left, err := p.spend(context.Background(), time.Time{}, time.Time{})
			if err != nil || left != time.Minute-10*time.Second {
				t.Fatalf("permutation %v remaining = %s, %v; want 50s", order, left, err)
			}
			return
		}
		for i := range intervals {
			if !used[i] {
				used[i] = true
				visit(append(order, i), used)
				used[i] = false
			}
		}
	}
	visit(nil, make([]bool, len(intervals)))
	if permutations != 24 {
		t.Fatalf("tested %d permutations; want 24", permutations)
	}
}

func TestBudgetProcessHelper(t *testing.T) {
	if os.Getenv("GRAFT_TEST_BUDGET_CHILD") != "1" {
		return
	}
	from, err := strconv.ParseInt(os.Getenv("GRAFT_TEST_BUDGET_FROM"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	to, err := strconv.ParseInt(os.Getenv("GRAFT_TEST_BUDGET_TO"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	p := &Priority{For: "projectA deploy", Budget: os.Getenv("GRAFT_TEST_BUDGET_PATH")}
	if _, err := p.spend(context.Background(), time.Unix(0, from), time.Unix(0, to)); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetUnionsAcrossProcesses(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
	base := time.Now().Add(time.Hour).Truncate(time.Second)
	intervals := [][2]time.Time{{base.Add(2 * time.Second), base.Add(4 * time.Second)}, {base, base.Add(10 * time.Second)}}
	commands := make([]*exec.Cmd, 0, len(intervals))
	for _, interval := range intervals {
		cmd := exec.Command(os.Args[0], "-test.run=^TestBudgetProcessHelper$")
		cmd.Env = append(os.Environ(), "GRAFT_TEST_BUDGET_CHILD=1", "GRAFT_TEST_BUDGET_PATH="+p.Budget,
			"GRAFT_TEST_BUDGET_FROM="+strconv.FormatInt(interval[0].UnixNano(), 10),
			"GRAFT_TEST_BUDGET_TO="+strconv.FormatInt(interval[1].UnixNano(), 10))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		commands = append(commands, cmd)
	}
	for _, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("budget child failed: %v", err)
		}
	}
	left, err := p.spend(context.Background(), time.Time{}, time.Time{})
	if err != nil || left != time.Minute-10*time.Second {
		t.Fatalf("remaining budget after process spends = %s, %v; want 50s", left, err)
	}
}

func TestBudgetIgnoresLegacyWatermarkAndKeepsUnspentGap(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
	mark := time.Unix(1_800_000_000, 0)
	if err := os.WriteFile(p.Budget+".until", []byte(strconv.FormatInt(mark.Add(20*time.Second).UnixNano(), 10)), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, interval := range [][2]time.Time{
		{mark.Add(10 * time.Second), mark.Add(20 * time.Second)},
		{mark, mark.Add(10 * time.Second)},
	} {
		if _, err := p.spend(context.Background(), interval[0], interval[1]); err != nil {
			t.Fatal(err)
		}
	}
	left, err := p.spend(context.Background(), time.Time{}, time.Time{})
	if err != nil || left != 40*time.Second {
		t.Fatalf("remaining budget after legacy gap = %s, %v; want 40s", left, err)
	}
}

func TestBudgetClockBackwards(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 61*time.Second)}
	to := time.Now().Add(-2 * time.Second)
	from := to.Add(-10 * time.Second)
	future := to.Add(2 * time.Minute)
	if _, err := p.spend(t.Context(), future.Add(-time.Second), future); err != nil {
		t.Fatal(err)
	}
	left, err := p.spend(context.Background(), from, to)
	if err != nil || left != time.Minute-10*time.Second {
		t.Fatalf("remaining budget after clock reversal = %s, %v; want 50s", left, err)
	}
	state, err := readBudgetState(p.Budget)
	if err != nil || len(state.Intervals) != 1 || state.Intervals[0] != (budgetInterval{From: from.UnixNano(), To: to.UnixNano()}) {
		t.Fatalf("intervals after clock reversal = %v, %v; want [%d,%d]", state.Intervals, err, from.UnixNano(), to.UnixNano())
	}
}

func TestWallClockMovedBackNeedsCurrentMeasurement(t *testing.T) {
	to := time.Now()
	if !wallClockMovedBack(budgetIntervals{{From: to.UnixNano(), To: to.Add(2 * time.Minute).UnixNano()}}, to.UnixNano(), to.Add(-2*time.Second)) {
		t.Fatal("a current measurement after a clock rollback was not detected")
	}
	base := to.Add(-10 * time.Minute)
	spans := budgetIntervals{{From: base.Add(120 * time.Second).UnixNano(), To: base.Add(130 * time.Second).UnixNano()}}
	if wallClockMovedBack(spans, base.Add(10*time.Second).UnixNano(), base.Add(130*time.Second)) {
		t.Fatal("a delayed out-of-order measurement was mistaken for a clock rollback")
	}
}

func TestBudgetRejectsMalformedIntervalSets(t *testing.T) {
	base := int64(1_800_000_000_000_000_000)
	tests := []struct {
		name string
		data string
	}{
		{name: "null", data: "null"},
		{name: "empty", data: "[]"},
		{name: "empty record", data: "[{}]"},
		{name: "overlap", data: fmt.Sprintf("[{\"from\":%d,\"to\":%d},{\"from\":%d,\"to\":%d}]", base, base+5, base+4, base+8)},
		{name: "multiple open starts", data: fmt.Sprintf("[{\"to\":%d,\"open_start\":true},{\"to\":%d,\"open_start\":true}]", base, base+5)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
			data := `{"total":10,"remaining":5,"intervals":` + tt.data + `}`
			if err := os.WriteFile(p.Budget+".state", []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := p.spend(context.Background(), time.Unix(0, base), time.Unix(0, base+time.Second.Nanoseconds()))
			if err == nil || !strings.Contains(err.Error(), p.Budget+".state") {
				t.Fatalf("spend with invalid interval set = %v; want error containing interval file path", err)
			}
		})
	}
}

func TestBudgetIntervalSetIsBoundedConservatively(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Hour)}
	base := time.Unix(1_800_000_000, 0)
	for i := range budgetIntervalLimit + 1 {
		from := base.Add(time.Duration(i*2) * time.Second)
		if _, err := p.spend(context.Background(), from, from.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	lateFrom, lateTo := base.Add(time.Second), base.Add(2*time.Second)
	if _, err := p.spend(context.Background(), lateFrom, lateTo); err != nil {
		t.Fatal(err)
	}
	state, err := readBudgetState(p.Budget)
	if err != nil || len(state.Intervals) > budgetIntervalLimit {
		t.Fatalf("stored intervals count = %d, %v; want at most %d", len(state.Intervals), err, budgetIntervalLimit)
	}
	left, err := p.spend(context.Background(), time.Time{}, time.Time{})
	if err != nil || left > time.Hour-(budgetIntervalLimit+2)*time.Second {
		t.Fatalf("remaining budget = %s, %v; compression failed to charge its gap conservatively", left, err)
	}
}

func TestBudgetIntervalArithmeticSaturates(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 10*time.Second)}
	fromNS, toNS := int64(-5_000_000_000_000_000_000), int64(5_000_000_000_000_000_000)
	left, err := p.spend(context.Background(), time.Unix(0, fromNS), time.Unix(0, toNS))
	if err != nil || left > 0 {
		t.Fatalf("remaining budget after enormous interval = %s, %v; want exhausted", left, err)
	}
}

func TestBudgetLockWaitsForPlainFlock(t *testing.T) {
	budget := newBudget(t, time.Minute)
	path := budget + ".lock"
	plain := flock.New(path)
	if ok, err := plain.TryLock(); err != nil || !ok {
		t.Fatalf("plain flock lock = %v, %v", ok, err)
	}
	defer plain.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err := lockBudgetWithTryFor(ctx, path, time.Second, func(path string) (*os.File, error) { return filelock.TryLock(path, filelock.Exclusive) })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("budget lock error = %v; want deadline exceeded", err)
	}
}

func TestBudgetParallelExhaustion(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 3*time.Minute)}
	base := time.Unix(1_800_000_000, 0)
	for _, interval := range [][2]time.Time{
		{base, base.Add(2 * time.Minute)},
		{base, base.Add(2 * time.Minute)},
	} {
		left, err := p.spend(context.Background(), interval[0], interval[1])
		if err != nil || left <= 0 {
			t.Fatalf("parallel spend [%s, %s] left %s, %v; neither task should exhaust a 3m budget", interval[0], interval[1], left, err)
		}
	}
	left, err := p.spend(context.Background(), time.Time{}, time.Time{})
	if err != nil || left != time.Minute {
		t.Fatalf("remaining budget = %s, %v; want 1m", left, err)
	}
}

// TestBudgetConcurrentSpendsKeepEveryWait: tasks of one deploy spending the
// budget at the same moment do not lose each other's waits. Every task
// waited from the same start to its own end, so whatever order they come in
// the budget loses exactly the longest wait; a spend that read the budget
// before another wrote it would leave more.
func TestBudgetConcurrentSpendsKeepEveryWait(t *testing.T) {
	const tasks = 32
	base := time.Unix(1_800_000_000, 0)
	for round := range 10 {
		p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Hour)}
		start := make(chan struct{})
		errs := make(chan error, tasks)
		var wg sync.WaitGroup
		var attempts atomic.Int32
		var retries atomic.Int32
		takeBudgetLock := func(ctx context.Context, path string) (*os.File, error) {
			// Every fourth spend waits out a short, synthetic lock deadline.
			// Other spends take the real file lock.
			if attempts.Add(1)%4 == 0 {
				return lockBudgetWithTryFor(ctx, path, time.Millisecond, func(string) (*os.File, error) {
					return nil, filelock.ErrBusy
				})
			}
			return lockBudget(ctx, path)
		}
		p.takeBudgetLock = &takeBudgetLock
		for i := 1; i <= tasks; i++ {
			wg.Go(func() {
				<-start
				for {
					_, err := p.spend(context.Background(), base, base.Add(time.Duration(i)*time.Second))
					if !errors.Is(err, context.DeadlineExceeded) {
						errs <- err
						return
					}
					retries.Add(1)
				}
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		p.takeBudgetLock = nil
		if retries.Load() == 0 {
			t.Fatal("no spend was refused by the synthetic budget-lock deadline")
		}
		left, err := p.spend(context.Background(), time.Time{}, time.Time{})
		if err != nil || time.Hour-left != tasks*time.Second {
			t.Fatalf("round %d: spent %s, %v; want %ds, the longest wait", round, time.Hour-left, err, tasks)
		}
	}
}

func TestBudgetInvalidStateIsError(t *testing.T) {
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
	if err := os.WriteFile(p.Budget+".state", []byte("invalid"), 0o644); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_800_000_000, 0)
	if _, err := p.spend(context.Background(), base, base.Add(time.Second)); err == nil || !strings.Contains(err.Error(), ".state") {
		t.Fatalf("spend with malformed state error = %v; want an explicit .state error", err)
	}
}

func newBudget(t *testing.T, d time.Duration) string {
	t.Helper()
	path, err := NewBudget(t.TempDir(), d)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// TestPriorityBudget: a priority task spends the shared deploy budget as it
// waits, says once when it is spent and waits on until the machine calms
// down; a task that finds the machine calm spends nothing; a task without a
// priority keeps waiting.
func TestPriorityBudget(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	lockPath := filepath.Join(t.TempDir(), "load.lock")
	var log strings.Builder
	const budget = 10 * time.Second
	load := testLoad
	load.Poll = budget / 4
	now := time.Now()
	// calmAt is when the machine calms down on the tasks' clock.
	var calmAt time.Time
	waitWithClock := func(ctx context.Context, name string, p *Priority) (Waits, func() error, error) {
		m := newMachine(load, &log, name, "projectA:"+name)
		m.now = func() time.Time { return now }
		idle := 0
		m.sleep = func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			if idle = idle + 1; d > 0 {
				idle = 0
			}
			if idle > 100 {
				// Pauses of nothing in a row: a busy loop.
				return fmt.Errorf("%d pauses of nothing in a row", idle)
			}
			now = now.Add(d)
			if !calmAt.IsZero() && !now.Before(calmAt) {
				setRunnable(1)
			}
			if !calmAt.IsZero() && now.Sub(calmAt) > time.Hour {
				// Calm for an hour and not admitted: stop the loop.
				return context.Canceled
			}
			return nil
		}
		adm, release, err := waitWithMachine(ctx, p, lockPath, &log, "", m)
		return adm.Waits, release, err
	}
	p := &Priority{For: "graft deploy prod", Budget: newBudget(t, budget)}
	// A task that finds the machine calm spends nothing, however long the
	// deploy has run.
	setRunnable(1)
	if waited, release, err := waitWithClock(context.Background(), "lint", p); err != nil || waited.Total() != 0 {
		t.Fatalf("on a calm machine: waited %s, %v", waited, err)
	} else {
		_ = release()
	}
	if left, err := p.spend(context.Background(), time.Time{}, time.Time{}); err != nil || left != budget {
		t.Fatalf("budget left after a calm start: %s, %v", left, err)
	}
	// Busy for three budgets: the task spends the budget, says so once and
	// waits on for the machine.
	setRunnable(30)
	calmAt = now.Add(3 * budget)
	waited, release, err := waitWithClock(context.Background(), "build", p)
	if err != nil || waited.Total() < 3*budget || waited[WhyLoad] != waited.Total() {
		t.Fatalf("waited %v, %v; want the whole busy wait, past the budget", waited, err)
	}
	_ = release()
	if got := strings.Count(log.String(), "deploy.load_wait: budget exhausted (budget 10s), spent while this task waited"); got != 1 {
		t.Errorf("notes of the spent budget = %d; want 1; log:\n%s", got, log.String())
	}
	if left, err := p.spend(context.Background(), time.Time{}, time.Time{}); err != nil || left != 0 {
		t.Errorf("budget left after the wait: %s, %v; want 0", left, err)
	}
	// The next task of the deploy finds the budget spent, says so and waits
	// on as well.
	setRunnable(30)
	calmAt = now.Add(budget)
	nextWait, release, err := waitWithClock(context.Background(), "test", p)
	if err != nil || nextWait.Total() < budget {
		t.Errorf("a task after the budget was spent waited %s, %v; want the busy wait", nextWait, err)
	} else {
		_ = release()
	}
	if got := strings.Count(log.String(), "spent by other tasks of this deploy before this task"); got != 1 {
		t.Errorf("notes of a budget spent by others = %d; want 1; log:\n%s", got, log.String())
	}
	setRunnable(30)
	m := newMachine(load, &log, "build", "projectA:build")
	sleepCalled := false
	m.sleep = func(context.Context, time.Duration) error {
		sleepCalled = true
		return context.Canceled
	}
	if _, _, err := waitWithMachine(context.Background(), nil, lockPath, &log, "", m); !errors.Is(err, context.Canceled) || !sleepCalled {
		t.Errorf("task without priority at load 30: err = %v, sleep called = %v; want context.Canceled from sleep", err, sleepCalled)
	}
}

func TestPriorityZeroBudgetDoesNotStartOverLA1(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setRunnableLimit(t, 11)
	setLoadavg(t, 22)
	p := &Priority{For: "graft deploy prod", Budget: newBudget(t, 10*time.Second)}
	base := time.Now().Add(time.Hour)
	if _, err := p.spend(context.Background(), base, base.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	progressFile := filepath.Join(t.TempDir(), "progress")
	t.Setenv("GRAFT_PROGRESS_FILE", progressFile)
	log := newNoteLog()
	done := startPriorityWait("deploy-step", p, log, testLoad, filepath.Join(t.TempDir(), "load.lock"))
	note := log.awaitNote(t)
	// The note can carry why a measurement failed, so it is no progress.
	if data, err := os.ReadFile(progressFile); err != nil && !errors.Is(err, os.ErrNotExist) || strings.Contains(string(data), "budget exhausted") {
		t.Errorf("progress file: %q, %v", data, err)
	}
	assertSpentNote(t, note, "deploy-step", "budget exhausted (budget 10s), spent by other tasks of this deploy before this task", "last wait: ", "budget on entry 0s; now: load average 1m 22.00", "limit 11")
	if strings.Contains(note, "last wait: this task did not wait") {
		t.Errorf("note without what the task waited for:\n%s", note)
	}
	notAdmitted(t, done, 100*time.Millisecond, "the deploy step over the load average")
	setLoadavg(t, 0)
	out := receiveOutcome(t, done, 5*time.Second, "the deploy step under the load average")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission past the budget: %v", out.err)
	}
}

// TestPriorityFromEnv: a priority needs its budget; graft sets
// GRAFT_LOAD_THEN=fail for older grafts and takes it silently, warns of any
// other value, and none changes what the task does.
func TestPriorityFromEnv(t *testing.T) {
	t.Setenv(EnvQueueFirst, "rush PROJ-123")
	want := Priority{For: "graft deploy prod", Budget: "/tmp/budget"}
	if then := want.Env()[EnvThen]; then != ThenFail {
		t.Errorf("the priority's %s = %q; want %q for older grafts", EnvThen, then, ThenFail)
	}
	for k, v := range want.Env() {
		t.Setenv(k, v)
	}
	// readWarned reads the priority, with what it warns.
	readWarned := func() (Priority, bool, error, string) {
		t.Helper()
		thenWarning = sync.Once{}
		r, w, pipeErr := os.Pipe()
		if pipeErr != nil {
			t.Fatal(pipeErr)
		}
		oldStderr := os.Stderr
		os.Stderr = w
		got, ok, err := PriorityFromEnv()
		_ = w.Close()
		os.Stderr = oldStderr
		warning, readErr := io.ReadAll(r)
		_ = r.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		return got, ok, err, string(warning)
	}
	// The value graft sets itself is taken without a word.
	if got, ok, err, warning := readWarned(); err != nil || !ok || got != want || warning != "" {
		t.Errorf("then fail = %+v, %v, warning %q; want the priority, silently", got, err, warning)
	}
	for _, then := range []string{"start", "maybe", ""} {
		t.Setenv(EnvThen, then)
		got, ok, err, warning := readWarned()
		if err != nil || !ok || got != want || !strings.Contains(warning, EnvThen+"="+strconv.Quote(then)+" is ignored") {
			t.Errorf("then %q: %+v, %v, warning %q; want the priority and a warning", then, got, err, warning)
		}
	}
	t.Setenv(EnvBudget, "")
	if _, _, err := PriorityFromEnv(); err == nil {
		t.Error("a priority without a budget accepted")
	}
	t.Setenv(EnvPriority, "")
	t.Setenv(EnvQueueFirst, "")
	if p, ok, err := PriorityFromEnv(); ok || err != nil {
		t.Errorf("no priority: %+v, %v", p, err)
	}
}

func TestQueueFirstRushMarkerRoundTrip(t *testing.T) {
	for _, ticket := range []string{"PROJ-123", "projectA hotfix"} {
		value := queueFirstOf(ticket)
		if got := rushTicketOf(value); got != ticket {
			t.Errorf("rush marker %q parsed as %q", value, got)
		}
	}
	for _, value := range []string{"graft deploy prod", "rush", "rush "} {
		if ticket := rushTicketOf(value); ticket != "" {
			t.Errorf("non-rush marker %q parsed as %q", value, ticket)
		}
	}
}

func TestQueueFirstRushPassesLoad(t *testing.T) {
	fakeMachine(t)
	setLoadavg(t, 30)
	t.Setenv(EnvPriority, "")
	t.Setenv("GRAFT_QUEUE_FIRST", "rush PROJ-123")
	p, ok, err := PriorityFromEnv()
	if err != nil || !ok || p != (Priority{For: "rush PROJ-123", Unlimited: true, RushTicket: "PROJ-123"}) {
		t.Fatalf("queue priority = %+v, %t, %v", p, ok, err)
	}
	path := filepath.Join(t.TempDir(), "load.lock")
	var log testutil.SyncBuffer
	out := receiveOutcome(t, startWait(t.Context(), "rush-step", &p, path, "", &log), 5*time.Second, "rush ticket over CPU threshold")
	if out.err != nil {
		t.Fatal(out.err)
	}
	defer releaseOutcome(t, out)
	if out.adm.Waits[WhyLoad] != 0 || !strings.Contains(log.String(), "passed CPU load limit by rush (ticket PROJ-123)") {
		t.Errorf("rush admission waits %v, log %q; want immediate rush pass", out.adm.Waits, log.String())
	}
	m := newMachine(testLoad, io.Discard, "rush-step", "projectA:rush-step")
	m.hostRushTicket = "PROJ-123"
	m.rushPass = true
	rec := m.admissionRecord(true)
	if rec.Rush != "pass" || rec.RushTicket != "PROJ-123" || rec.RushProject != "" {
		t.Errorf("host rush admission fields = %+v; want pass and ticket only", rec)
	}
}

func TestQueueFirstDeployStillWaitsForLoad(t *testing.T) {
	fakeMachine(t)
	setLoadavg(t, 30)
	t.Setenv(EnvPriority, "")
	t.Setenv(EnvQueueFirst, "graft deploy prod")
	p, ok, err := PriorityFromEnv()
	if err != nil || !ok || p.RushTicket != "" {
		t.Fatalf("deploy queue marker = %+v, %t, %v; want no CPU bypass", p, ok, err)
	}
	path := filepath.Join(t.TempDir(), "load.lock")
	waiting := &signalWriter{text: "load average 1m 30.00", seen: make(chan struct{})}
	done := startWait(t.Context(), "deploy-step", &p, path, "", waiting)
	awaitSignal(t, waiting.seen, "deploy task to wait for LA1")
	setLoadavg(t, 0)
	out := receiveOutcome(t, done, 5*time.Second, "deploy under CPU threshold")
	if out.err != nil {
		t.Fatal(out.err)
	}
	defer releaseOutcome(t, out)
	if out.adm.Waits[WhyLoad] <= 0 {
		t.Errorf("deploy admission waits %v; want CPU wait", out.adm.Waits)
	}
}

func TestQueueFirstRushIntervalAndOrdinaryWait(t *testing.T) {
	aboveCalm(t)
	setLoadavg(t, 30)
	l := testLoad
	l.Interval = 40 * time.Millisecond
	p := Priority{For: "rush PROJ-123", Unlimited: true, RushTicket: "PROJ-123"}
	path := filepath.Join(t.TempDir(), "load.lock")
	outs := make([]waitOutcome, 0, 3)
	for i := range 3 {
		out := receiveOutcome(t, startWaitLoad(t.Context(), fmt.Sprintf("rush-%d", i), &p, l, path, "", io.Discard), 5*time.Second, "rush admission")
		if out.err != nil {
			t.Fatal(out.err)
		}
		outs = append(outs, out)
	}
	defer func() {
		for _, out := range outs {
			releaseOutcome(t, out)
		}
	}()
	for i := 1; i < len(outs); i++ {
		gap := outs[i].adm.AdmittedAt.Sub(outs[i-1].adm.AdmittedAt)
		if gap < l.Interval {
			t.Errorf("rush admission gap %s; want at least load.interval %s", gap, l.Interval)
		}
	}
	waiting := &signalWriter{text: "load average 1m 30.00", seen: make(chan struct{})}
	ordinary := startWaitLoad(t.Context(), "ordinary", nil, l, path, "", waiting)
	awaitSignal(t, waiting.seen, "ordinary task to wait for CPU after rush tickets")
	setLoadavg(t, 0)
	out := receiveOutcome(t, ordinary, 5*time.Second, "ordinary admission after CPU load falls")
	if out.err != nil {
		t.Fatal(out.err)
	}
	defer releaseOutcome(t, out)
	if out.adm.Waits[WhyLoad] <= 0 {
		t.Errorf("ordinary waits %v; want CPU wait", out.adm.Waits)
	}
}

// TestLoadAverageHoldsACalmMoment: a 1-minute load average at or above
// the thread count makes the machine busy even when few tasks are ready to run this
// moment.
func TestLoadAverageHoldsACalmMoment(t *testing.T) {
	fakeMachine(t)
	if err := os.WriteFile(filepath.Join(os.Getenv(ProcEnv), "loadavg"), []byte("30.00 10.00 5.00 1/100 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	busy, err := BusyNow(context.Background(), "build", "projectA:build", testLoad, "", io.Discard)
	if err != nil || !busy {
		t.Fatalf("BusyNow = %v, %v with load average 30 over runnable 22; want busy", busy, err)
	}
}

// lateTimer is a context whose deadline has passed while its own timer has
// not set its error yet, as when a dial cut by that deadline returns first.
type lateTimer struct{ context.Context }

func (lateTimer) Deadline() (time.Time, bool) { return time.Now().Add(-time.Millisecond), true }
func (lateTimer) Err() error                  { return nil }

// TestLookPastTheDeadlineIsNoMeasure: a look that ended after the wait's
// deadline, its disk source cut by it, does not find the machine calm: the
// wait ends instead of starting the task.
func TestLookPastTheDeadlineIsNoMeasure(t *testing.T) {
	fakeMachine(t)
	m := newMachine(testLoad, io.Discard, "build", "projectA:build")
	if _, err := m.busy(lateTimer{context.Background()}, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("busy past the deadline: %v, want %v", err, context.DeadlineExceeded)
	}
	if _, err := m.busy(context.Background(), true); err != nil {
		t.Fatalf("busy without a deadline: %v", err)
	}
}

func TestLA1StopIsShownAndRecordedAsDecisionLimit(t *testing.T) {
	for _, c := range []struct {
		name          string
		half          bool
		load          float64
		limit         float64
		runnableLimit float64
	}{
		{name: "normal", load: 22, limit: 22, runnableLimit: 24},
		{name: "half", half: true, load: 11, limit: 11, runnableLimit: 12},
	} {
		t.Run(c.name, func(t *testing.T) {
			setRunnable, _, _ := fakeMachine(t)
			setRunnableLimit(t, 24)
			setRunnable(1)
			setLoadavg(t, c.load)
			if c.half {
				dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "akit")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "half-until"), []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			m := newMachine(testLoad, io.Discard, "build", "projectA:build")
			b, err := m.busy(t.Context(), true)
			if err != nil || b.why != WhyLoad || m.decision.Limit == nil || *m.decision.Limit != c.limit {
				t.Fatalf("LA1 wait: %+v, decision %+v, error %v; want limit %g", b, m.decision, err, c.limit)
			}
			if err := m.refreshPriorityNow(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("now: load average 1m %.2f (stop %g), runnable 1 (limit %g)", c.load, c.limit, c.runnableLimit)
			if m.priorityNow != want {
				t.Fatalf("priorityNow = %q, want %q", m.priorityNow, want)
			}
		})
	}
}

// A wait by another measure records the runnable limit, a count of tasks,
// not that measure's threshold in its own unit.
func TestIOWaitRecordsTheRunnableLimit(t *testing.T) {
	setRunnable, setIO, _ := fakeMachine(t)
	setRunnableLimit(t, 24)
	setRunnable(1)
	setLoadavg(t, 1)
	setIO("35.00")
	m := newMachine(testLoad, io.Discard, "build", "projectA:build")
	b, err := m.busy(t.Context(), true)
	if err != nil || b.why != "io" || m.decision.Limit == nil || *m.decision.Limit != 24 {
		limit := -1.0
		if m.decision.Limit != nil {
			limit = *m.decision.Limit
		}
		t.Fatalf("IO wait: %+v, limit %g, error %v; want the runnable limit 24", b, limit, err)
	}
}

func TestHalfModeQueueDoesNotAdmitABurst(t *testing.T) {
	load := testLoad
	load.Settle = 10 * time.Second
	load.Interval = 5 * time.Second
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setLoadavg(t, 8)
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "akit")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "half-until"), []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "load.lock")
	seedCalmWindow(t, path, load.Settle, 1)
	admitted := 0
	for range 20 {
		// The first task is admitted however slow the machine is.
		limit := 60 * time.Millisecond
		if admitted == 0 {
			limit = 30 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		_, release, err := Wait(ctx, "burst", "projectA:burst", nil, load, path, io.Discard, "")
		cancel()
		if err != nil {
			break
		}
		admitted++
		t.Cleanup(func() { _ = release() })
	}
	if admitted != 1 {
		t.Fatalf("admitted %d tasks back to back at load average 8 in half mode (limit 11); want 1", admitted)
	}
}
