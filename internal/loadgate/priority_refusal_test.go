package loadgate

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/gofrs/flock"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// spentNote is what a priority task says when its deploy's budget is spent.
const spentNote = "deploy.load_wait: budget exhausted"

func useShortGuardWait(t *testing.T) {
	t.Helper()
	old := guardWait
	guardWait = 20 * time.Millisecond
	t.Cleanup(func() { guardWait = old })
}

func useShortLockRetry(t *testing.T) {
	t.Helper()
	t.Cleanup(lock.SetRetryDelayForTesting(30 * time.Millisecond))
}

// noteLog is a task's log, safe to read while the task writes it, that
// signals once the task says its budget is spent.
type noteLog struct {
	lockedLog
	seen chan struct{}
	once sync.Once
}

func newNoteLog() *noteLog { return &noteLog{seen: make(chan struct{})} }

func (l *noteLog) Write(p []byte) (int, error) {
	n, err := l.lockedLog.Write(p)
	if strings.Contains(string(p), spentNote) {
		l.once.Do(func() { close(l.seen) })
	}
	return n, err
}

// awaitNote waits for the note of a spent budget and returns the log so far.
func (l *noteLog) awaitNote(t *testing.T) string {
	t.Helper()
	select {
	case <-l.seen:
	case <-time.After(5 * time.Second):
		t.Fatalf("no note of a spent budget; log:\n%s", l.String())
	}
	return l.String()
}

// startPriorityWait starts the admission of a priority task with the load
// settings l, into the load queue at path and, when set, the settle queue.
func startPriorityWait(name string, p *Priority, l io.Writer, load userconfig.MachineLoad, path, settlePath string) <-chan waitOutcome {
	done := make(chan waitOutcome, 1)
	go func() {
		out := waitOutcome{name: name}
		if settlePath == "" {
			out.adm, out.release, out.err = Wait(context.Background(), name, "projectA:"+name, p, load, path, l, "")
		} else {
			out.adm, out.release, out.err = WaitWithSettle(context.Background(), name, "projectA:"+name, p, load, path, settlePath, time.Second, 0, l, "")
		}
		done <- out
	}()
	return done
}

// assertSpentNote checks the note in log: once, with the budget, the budget
// on entry, who spent it, what the task waited behind and the machine now.
func assertSpentNote(t *testing.T, log, name string, want ...string) {
	t.Helper()
	if got := strings.Count(log, spentNote); got != 1 {
		t.Errorf("notes of a spent budget = %d; want 1; log:\n%s", got, log)
	}
	want = append(want, "now: load average 1m", name+" waits on for its admission")
	for _, w := range want {
		if !strings.Contains(log, w) {
			t.Errorf("note lacks %q; log:\n%s", w, log)
		}
	}
}

// lastBudgetRecord is the admissions.jsonl record of the note of a spent
// budget.
func lastBudgetRecord(t *testing.T) admissionRecord {
	t.Helper()
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Verdict == "budget_spent" {
			return lines[i]
		}
	}
	t.Fatalf("no budget_spent record in %+v", lines)
	return admissionRecord{}
}

// TestPriorityPastBudgetWaitsBehindFIFOHolder: a deploy's task that spends
// its budget in the load queue says so once, naming the holder, and takes
// the lock when the holder gives it up.
func TestPriorityPastBudgetWaitsBehindFIFOHolder(t *testing.T) {
	useShortLockRetry(t)
	quickReserves(t)
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	holder, err := lock.Acquire(context.Background(), path, time.Second, "ordinary holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	p := &Priority{For: "deploy", Budget: newBudget(t, 20*time.Millisecond)}
	log := newNoteLog()
	done := startPriorityWait("fifo", p, log, testLoad, path, "")
	assertSpentNote(t, log.awaitNote(t), "fifo", "budget exhausted (budget 20ms), spent while this task waited",
		"last wait: queued behind ordinary holder", "budget on entry 20ms")
	if rec := lastBudgetRecord(t); !strings.Contains(rec.Why, "queued behind ordinary holder") || !rec.Priority {
		t.Errorf("budget record = %+v; want the holder named", rec)
	}
	notAdmitted(t, done, 100*time.Millisecond, "the priority task past its budget behind the holder")
	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, done, 5*time.Second, "the priority task after the holder")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission past the budget: %v", out.err)
	}
	if out.adm.Waits[WhyQueue] < 40*time.Millisecond {
		t.Errorf("queue wait = %s; want the wait behind the holder", out.adm.Waits[WhyQueue])
	}
}

// TestPriorityPastBudgetWaitsForItsSettleTurn: the same in the settle queue.
func TestPriorityPastBudgetWaitsForItsSettleTurn(t *testing.T) {
	useShortLockRetry(t)
	quickReserves(t)
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	dir := t.TempDir()
	settlePath := filepath.Join(dir, "settle.lock")
	holder, err := lock.Acquire(context.Background(), settlePath, time.Second, "settling holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	p := &Priority{For: "deploy", Budget: newBudget(t, 20*time.Millisecond)}
	log := newNoteLog()
	done := startPriorityWait("settle", p, log, testLoad, filepath.Join(dir, "load.lock"), settlePath)
	assertSpentNote(t, log.awaitNote(t), "settle", "budget exhausted (budget 20ms)", "last wait: queued behind settling holder", "budget on entry 20ms")
	notAdmitted(t, done, 100*time.Millisecond, "the priority task past its budget behind the settling holder")
	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, done, 5*time.Second, "the priority task after the settling holder")
	defer releaseOutcome(t, out)
	if out.err != nil || out.adm.Waits[WhyQueue] < 40*time.Millisecond {
		t.Fatalf("admission past the budget: %+v, %v; want it after the queue wait", out.adm.Waits, out.err)
	}
}

// switchMeter reads swap pressure until calm is set, the fresh sample of
// the note excepted.
type switchMeter struct {
	calm  atomic.Bool
	calls atomic.Int64
}

func (m *switchMeter) Check(_ context.Context, _ pressure.Limits, _ string, fresh bool) (pressure.Verdict, error) {
	if m.calls.Add(1) > 1 && fresh || m.calm.Load() {
		return pressure.Verdict{Load: pressure.Load{Runnable: 1, Threads: 22}}, nil
	}
	return pressure.Verdict{Measure: pressure.Swap, Value: 20, Limit: 10,
		Load: pressure.Load{Runnable: 1, Threads: 22, SwapKBs: 10, MemSome: 20}}, nil
}

// TestPriorityPastBudgetKeepsTheMeasureThatBlocked: the note names the
// measure the task waits for, in the log and the admission record, and the
// task is admitted when the machine calms down.
func TestPriorityPastBudgetKeepsTheMeasureThatBlocked(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	meter := &switchMeter{}
	oldFactory := pressureMeterFactory
	pressureMeterFactory = func(string) machineMeter { return meter }
	defer func() { pressureMeterFactory = oldFactory }()
	l := testLoad
	l.Poll = time.Millisecond
	p := &Priority{For: "deploy", Budget: newBudget(t, 50*time.Millisecond)}
	log := newNoteLog()
	done := startPriorityWait("swap", p, log, l, filepath.Join(t.TempDir(), "load.lock"), "")
	assertSpentNote(t, log.awaitNote(t), "swap", "last wait: memory pressure")
	if rec := lastBudgetRecord(t); rec.Measure != pressure.Swap || !strings.Contains(rec.Why, "last wait: memory pressure") {
		t.Errorf("budget record measure = %q, record=%+v; want %q", rec.Measure, rec, pressure.Swap)
	}
	notAdmitted(t, done, 50*time.Millisecond, "the priority task past its budget on a swapping machine")
	meter.calm.Store(true)
	out := receiveOutcome(t, done, 5*time.Second, "the priority task on a calm machine")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission past the budget: %v", out.err)
	}
}

// TestPriorityPastBudgetQuietQueueNamesQuiet: quiet mode kept the task
// waiting, and the note says so.
func TestPriorityPastBudgetQuietQueueNamesQuiet(t *testing.T) {
	fakeMachine(t)
	setQuiet(t, quietUntil)
	p := &Priority{For: "deploy", Budget: newBudget(t, 80*time.Millisecond)}
	path := filepath.Join(t.TempDir(), "load.lock")
	holder, err := lock.Acquire(context.Background(), path, time.Second, "quiet holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	log := newNoteLog()
	done := startPriorityWait("quiet", p, log, testLoad, path, "")
	assertSpentNote(t, log.awaitNote(t), "quiet", "last wait: quiet mode kept this task waiting")
	setQuiet(t, time.Now().Add(-time.Hour))
	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, done, 5*time.Second, "the priority task after quiet mode")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission past the budget: %v", out.err)
	}
}

// countingMeter counts the readings of the machine.
type countingMeter struct {
	inner machineMeter
	calls *atomic.Int64
}

func (m countingMeter) Check(ctx context.Context, l pressure.Limits, root string, fresh bool) (pressure.Verdict, error) {
	m.calls.Add(1)
	return m.inner.Check(ctx, l, root, fresh)
}

// TestPriorityPastBudgetPollsAsBefore: a deploy's task with a budget of a
// second on a machine busy for over three seconds says once that the budget
// is spent, reads the machine a poll apart all the while, as before the
// budget ran out, and is admitted when the machine calms down.
func TestPriorityPastBudgetPollsAsBefore(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(40)
	var readings atomic.Int64
	oldFactory := pressureMeterFactory
	pressureMeterFactory = func(root string) machineMeter { return countingMeter{inner: oldFactory(root), calls: &readings} }
	defer func() { pressureMeterFactory = oldFactory }()
	l := testLoad
	l.Poll = 2 * time.Millisecond
	p := &Priority{For: "deploy", Budget: newBudget(t, 20*time.Millisecond)}
	log := newNoteLog()
	started := time.Now()
	done := startPriorityWait("busy", p, log, l, filepath.Join(t.TempDir(), "load.lock"), "")
	note := log.awaitNote(t)
	if took := time.Since(started); took < 18*time.Millisecond {
		t.Errorf("budget of 20ms told spent after %s", took.Round(time.Millisecond))
	}
	notAdmitted(t, done, time.Until(started.Add(70*time.Millisecond)), "the priority task on a busy machine")
	busyReadings := readings.Load()
	setRunnable(1)
	out := receiveOutcome(t, done, 5*time.Second, "the priority task on a calm machine")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission past the budget: %v", out.err)
	}
	assertSpentNote(t, log.String(), "busy", "budget exhausted (budget 20ms), spent while this task waited", "budget on entry 20ms")
	if !strings.Contains(note, "last wait: ") {
		t.Errorf("note without the last wait:\n%s", note)
	}
	// 70ms at a poll of 2ms: at least several readings, and the note's own.
	if busyReadings > 50 {
		t.Errorf("%d readings in 70ms at a poll of 2ms; want a poll between them", busyReadings)
	}
	if rec := lastBudgetRecord(t); !strings.Contains(rec.Why, "budget on entry 20ms") {
		t.Errorf("budget record = %+v", rec)
	}
}

// TestPriorityPastBudgetKeepsItsPlace: of two deploy tasks waiting for a busy
// machine, the one that came first goes first though its budget is spent.
func TestPriorityPastBudgetKeepsItsPlace(t *testing.T) {
	useShortLockRetry(t)
	quickReserves(t)
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(40)
	path := filepath.Join(t.TempDir(), "load.lock")
	spent := &Priority{For: "projectA deploy one", Budget: newBudget(t, 0)}
	log := newNoteLog()
	first := startPriorityWait("spent", spent, log, testLoad, path, "")
	log.awaitNote(t)
	waitForLoadHead(t, path, "spent")
	fresh := &Priority{For: "projectA deploy two", Budget: newBudget(t, time.Minute)}
	second := startPriorityWait("fresh", fresh, io.Discard, testLoad, path, "")
	awaitFiles(t, path+".queue.*.lticket", 2)
	notAdmitted(t, first, 100*time.Millisecond, "the spent priority task on a busy machine")
	setRunnable(1)
	a, b := admissionOrder(t, first, second)
	defer releaseOutcome(t, a)
	defer releaseOutcome(t, b)
	if a.name != "spent" {
		t.Errorf("%s was admitted first; want the spent task that came first", a.name)
	}
	assertSpentNote(t, log.String(), "spent", "spent by other tasks of this deploy before this task", "budget on entry 0s")
}

// TestPriorityPastBudgetWaitsOutAHeldGuard: a deploy's task with its budget
// spent whose queue guard stays held past guardWait at its admission gives
// the load lock up and tries again with the same ticket, and is admitted
// once the guard is free.
func TestPriorityPastBudgetWaitsOutAHeldGuard(t *testing.T) {
	useShortGuardWait(t)
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	guard := flock.New(path + ".queue.lock")
	held := make(chan []string, 1)
	var once sync.Once
	oldAcquired := loadLockAcquired
	loadLockAcquired = func(string) {
		once.Do(func() {
			// The task holds the load lock: the guard its admission takes
			// next stays held well past guardWait.
			if err := guard.Lock(); err != nil {
				t.Error(err)
			}
			tickets, _ := filepath.Glob(path + ".queue.*.lticket")
			held <- tickets
		})
	}
	defer func() { loadLockAcquired = oldAcquired }()
	defer guard.Close()
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 0)}
	log := newNoteLog()
	done := startPriorityWait("guarded", p, log, testLoad, path, "")
	var tickets []string
	select {
	case tickets = <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the task did not take the load lock")
	}
	if len(tickets) != 1 {
		t.Fatalf("tickets at the admission = %v; want the task's one", tickets)
	}
	// Past guardWait the task waits for the guard again, without the lock.
	time.Sleep(guardWait + guardWait/2)
	holders, err := lock.Holders(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(holders) != 0 {
		t.Errorf("load.lock holders while the task waits for the guard = %v; want none", holders)
	}
	if now, _ := filepath.Glob(path + ".queue.*.lticket"); len(now) != 1 || now[0] != tickets[0] {
		t.Errorf("tickets while the task waits for the guard = %v; want the same %v", now, tickets)
	}
	notAdmitted(t, done, 10*time.Millisecond, "the task behind a held guard")
	if err := guard.Unlock(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, done, 5*time.Second, "the task after the guard")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission after a held guard: %v", out.err)
	}
	assertSpentNote(t, log.awaitNote(t), "guarded", fmt.Sprintf("last wait: a queue guard stayed held over %s", guardWait), "spent by other tasks of this deploy before this task")
}

// TestPriorityBudgetLockFailureWarns: a budget whose lock stays held past
// its wait is not counted: the task warns once and is admitted.
func TestPriorityBudgetLockFailureWarns(t *testing.T) {
	useShortGuardWait(t)
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	budgetLock := flock.New(p.Budget + ".lock")
	if err := budgetLock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer budgetLock.Close()
	log := newNoteLog()
	out := receiveOutcome(t, startPriorityWait("unbudgeted", p, log, testLoad, filepath.Join(t.TempDir(), "load.lock"), ""), 10*time.Second, "the task with a held budget lock")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission with a held budget lock: %v", out.err)
	}
	if got := strings.Count(log.String(), "warning: deploy.load_wait budget not counted"); got != 1 {
		t.Errorf("warnings = %d; want 1; log:\n%s", got, log.String())
	}
}

// TestTasksWaitPastQueueMessageInterval keeps each task's ticket until it can
// take the lock, regardless of priority.
func TestTasksWaitPastQueueMessageInterval(t *testing.T) {
	old := queueMessageInterval
	queueMessageInterval = 100 * time.Millisecond
	t.Cleanup(func() { queueMessageInterval = old })
	for _, budget := range []time.Duration{0, time.Minute} {
		t.Run(fmt.Sprintf("budget %s", budget), func(t *testing.T) {
			setRunnable, _, _ := fakeMachine(t)
			setRunnable(1)
			dir := t.TempDir()
			path := filepath.Join(dir, "load.lock")
			holder, err := lock.Acquire(context.Background(), path, time.Second, "ordinary holder", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			p := &Priority{For: "deploy", Budget: newBudget(t, budget)}
			done := startPriorityWait("patient", p, io.Discard, testLoad, path, "")
			awaitFiles(t, path+".queue.-*.lticket", 1)
			tickets, err := filepath.Glob(path + ".queue.*.lticket")
			if err != nil || len(tickets) != 1 {
				t.Fatalf("tickets = %v, %v; want the task's one", tickets, err)
			}
			notAdmitted(t, done, 5*queueMessageInterval, "the priority task past its message interval")
			if now, err := filepath.Glob(path + ".queue.*.lticket"); err != nil || !slices.Equal(now, tickets) {
				t.Errorf("tickets past message interval = %v, %v; want the same %v", now, err, tickets)
			}
			if err := holder.Release(); err != nil {
				t.Fatal(err)
			}
			out := receiveOutcome(t, done, 5*time.Second, "the priority task after the holder")
			defer releaseOutcome(t, out)
			if out.err != nil {
				t.Fatalf("admission after holder release: %v", out.err)
			}
		})
	}
	t.Run("ordinary", func(t *testing.T) {
		setRunnable, _, _ := fakeMachine(t)
		setRunnable(1)
		path := filepath.Join(t.TempDir(), "load.lock")
		holder, err := lock.Acquire(context.Background(), path, time.Second, "ordinary holder", io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Release() }()
		log := newNoteLog()
		done := startPriorityWait("ordinary", nil, log, testLoad, path, "")
		awaitFiles(t, path+".queue.*.lticket", 1)
		tickets, err := filepath.Glob(path + ".queue.*.lticket")
		if err != nil || len(tickets) != 1 {
			t.Fatalf("tickets = %v, %v; want the task's one", tickets, err)
		}
		notAdmitted(t, done, 3*queueMessageInterval, "the ordinary task past its message interval")
		if now, err := filepath.Glob(path + ".queue.*.lticket"); err != nil || !slices.Equal(now, tickets) {
			t.Fatalf("ordinary task tickets = %v, %v; want the same %v", now, err, tickets)
		}
		if !strings.Contains(log.String(), "still waiting for the write lock load.lock") {
			t.Errorf("ordinary task did not report waiting past its message interval: %s", log.String())
		}
		if err := holder.Release(); err != nil {
			t.Fatal(err)
		}
		out := receiveOutcome(t, done, 5*time.Second, "ordinary task after the holder")
		releaseOutcome(t, out)
		if out.err != nil {
			t.Fatalf("ordinary task after holder release: %v", out.err)
		}
	})
}

// TestPriorityBudgetOwedPastALockFailure: the waits a deploy's task could not
// count while its budget's lock was held stay owed, and are counted once the
// lock is free.
func TestPriorityBudgetOwedPastALockFailure(t *testing.T) {
	useShortLockRetry(t)
	quickReserves(t)
	useShortGuardWait(t)
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(40)
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	budgetLock := flock.New(p.Budget + ".lock")
	if err := budgetLock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer budgetLock.Close()
	l := testLoad
	l.Poll = 100 * time.Millisecond
	log := newNoteLog()
	waiting := waitLog()
	done := startPriorityWait("owing", p, io.MultiWriter(log, waiting), l, filepath.Join(t.TempDir(), "load.lock"), "")
	awaitSignal(t, waiting.seen, "the task to wait for the machine")
	started := time.Now()
	// Busy, with the budget's lock held: nothing is counted, each count
	// failing for up to guardWait.
	notAdmitted(t, done, 3*guardWait, "the task on a busy machine")
	heldFor := time.Since(started)
	if err := budgetLock.Unlock(); err != nil {
		t.Fatal(err)
	}
	notAdmitted(t, done, 2*guardWait, "the task on a busy machine")
	setRunnable(1)
	out := receiveOutcome(t, done, 10*time.Second, "the task once the machine is calm")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission: %v", out.err)
	}
	left, err := p.spend(context.Background(), time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if spent := time.Minute - left; spent < heldFor {
		t.Errorf("budget spent %s; want the wait with the lock held, %s, counted", spent, heldFor.Round(time.Millisecond))
	}
	if got := strings.Count(log.String(), "warning: deploy.load_wait budget not counted"); got != 1 {
		t.Errorf("warnings = %d; want 1; log:\n%s", got, log.String())
	}
}

// TestPriorityTellsABudgetSpentAsItStarts: a budget other tasks of the
// deploy spend while a task waits in its queue is told once as the task
// starts.
func TestPriorityTellsABudgetSpentAsItStarts(t *testing.T) {
	useShortLockRetry(t)
	quickReserves(t)
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	holder, err := lock.Acquire(context.Background(), path, time.Second, "ordinary holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	log := newNoteLog()
	done := startPriorityWait("late", p, log, testLoad, path, "")
	awaitFiles(t, path+".queue.-*.lticket", 1)
	// Another task of the deploy spends the budget meanwhile.
	now := time.Now()
	if _, err := p.spend(context.Background(), now.Add(-2*time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, done, 5*time.Second, "the task after the holder")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission: %v", out.err)
	}
	if got := log.String(); strings.Count(got, "deploy.load_wait: budget exhausted") != 1 || !strings.Contains(got, "starts now, admitted under the limit past its budget") {
		t.Errorf("log = %q; want the budget told spent once as the task starts", got)
	}
}

// TestPriorityTellsBudgetSpentByAnotherTaskAtStart fixes the admission
// boundary when another task spends the budget after this task reads it, but
// before its first lock attempt. The queue does not observe a wait in this
// order, so neither owed nor waitedBehind can prompt a spent-budget note.
func TestPriorityTellsBudgetSpentByAnotherTaskAtStart(t *testing.T) {
	useShortGuardWait(t)
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	now := time.Now()
	// The task records a positive budget on entry; another task then spends it
	// before this task can make its first acquisition attempt.
	log := newNoteLog()
	m := newMachine(testLoad, log, "late", "projectA:late")
	m.entryBudgetKnown = true
	m.priorityBudget = time.Minute
	if _, err := p.spend(context.Background(), now.Add(-2*time.Minute), now); err != nil {
		t.Fatal(err)
	}

	m.starting = true
	m.lastWaitText = "queued behind ordinary holder"
	if m.waitedBehind != "" {
		t.Fatalf("waitedBehind = %q; want no observed lock wait", m.waitedBehind)
	}
	if len(m.owed) != 0 {
		t.Fatalf("owed waits = %d; want none at admission boundary", len(m.owed))
	}

	// This is the start-boundary payment performed by waitQueued.
	m.payAtStart(context.Background(), p)
	got := log.String()
	if strings.Count(got, spentNote) != 1 || !strings.Contains(got, "starts now, admitted under the limit past its budget") {
		t.Errorf("log = %q; want the externally spent budget told as the task starts", got)
	}
}

// TestPriorityBudgetOwedPastItsStart: the wait a deploy's task could not
// count up to its start, the budget's lock held, is counted as the task
// releases its admission.
func TestPriorityBudgetOwedPastItsStart(t *testing.T) {
	useShortLockRetry(t)
	quickReserves(t)
	useShortGuardWait(t)
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(40)
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	budgetLock := flock.New(p.Budget + ".lock")
	if err := budgetLock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer budgetLock.Close()
	l := testLoad
	l.Poll = 100 * time.Millisecond
	waiting := waitLog()
	done := startPriorityWait("owing", p, waiting, l, filepath.Join(t.TempDir(), "load.lock"), "")
	awaitSignal(t, waiting.seen, "the task to wait for the machine")
	started := time.Now()
	notAdmitted(t, done, 3*guardWait, "the task on a busy machine")
	busyFor := time.Since(started)
	setRunnable(1)
	out := receiveOutcome(t, done, 10*time.Second, "the task once the machine is calm")
	if out.err != nil {
		t.Fatalf("admission: %v", out.err)
	}
	if left, err := p.spend(context.Background(), time.Time{}, time.Time{}); err == nil {
		t.Fatalf("the budget read with its lock held: %s left", left)
	}
	if err := budgetLock.Unlock(); err != nil {
		t.Fatal(err)
	}
	releaseOutcome(t, out)
	left, err := p.spend(context.Background(), time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if spent := time.Minute - left; spent < busyFor {
		t.Errorf("budget spent %s; want the wait up to the start, over %s, counted as the task ends", spent, busyFor.Round(time.Millisecond))
	}
}
