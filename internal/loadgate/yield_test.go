package loadgate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/akit/v2/pressure"
	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/gofrs/flock"
)

// The tests of this file hold an ordinary task in the load queue on a busy
// CPU, runnable 12 at a limit of 11, and check that it gives load.lock up
// while it waits, so a priority task passes it.

const pastLoadReason = "tl 0000aaaa:1"

// busyCPU makes the fake machine's CPU too busy for an ordinary task and
// returns the setter of its runnable count.
func busyCPU(t *testing.T) func(int) {
	t.Helper()
	setRunnable, _, _ := fakeMachine(t)
	setRunnableLimit(t, 11)
	setRunnable(12)
	return setRunnable
}

type waitOutcome struct {
	name    string
	adm     Admission
	release func() error
	err     error
}

// startWait runs Wait in the background.
func startWait(ctx context.Context, name string, p *Priority, path, pastLoad string, log io.Writer) <-chan waitOutcome {
	return startWaitLoad(ctx, name, p, testLoad, path, pastLoad, log)
}

// startWaitLoad is startWait with the load settings l.
func startWaitLoad(ctx context.Context, name string, p *Priority, l userconfig.MachineLoad, path, pastLoad string, log io.Writer) <-chan waitOutcome {
	done := make(chan waitOutcome, 1)
	go func() {
		var out waitOutcome
		out.name = name
		out.adm, out.release, out.err = Wait(ctx, name, "projectA:"+name, p, l, path, log, pastLoad)
		done <- out
	}()
	return done
}

// waitLog signals once the task logs that it waits for the machine.
func waitLog() *signalWriter {
	return &signalWriter{text: ", waiting", seen: make(chan struct{})}
}

func awaitSignal(t *testing.T, seen <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func receiveOutcome(t *testing.T, done <-chan waitOutcome, within time.Duration, what string) waitOutcome {
	t.Helper()
	select {
	case out := <-done:
		return out
	case <-time.After(within):
		t.Fatalf("%s did not return within %s", what, within)
		return waitOutcome{}
	}
}

func releaseOutcome(t *testing.T, out waitOutcome) {
	t.Helper()
	if out.release == nil {
		return
	}
	if err := out.release(); err != nil {
		t.Errorf("releasing %s: %v", out.name, err)
	}
}

// admissionOrder receives both tasks and orders them by when each wrote its
// timestamp, which an admission does under load.lock: the order of admission,
// not of the returns.
func admissionOrder(t *testing.T, a, b <-chan waitOutcome) (first, second waitOutcome) {
	t.Helper()
	first = receiveOutcome(t, a, 10*time.Second, "the first task")
	second = receiveOutcome(t, b, 10*time.Second, "the second task")
	if first.err != nil || second.err != nil {
		releaseOutcome(t, first)
		releaseOutcome(t, second)
		t.Fatalf("admissions: %s %v, %s %v", first.name, first.err, second.name, second.err)
	}
	if second.adm.AdmittedAt.Before(first.adm.AdmittedAt) {
		first, second = second, first
	}
	return first, second
}

// notAdmitted fails when done returns within d.
func notAdmitted(t *testing.T, done <-chan waitOutcome, d time.Duration, what string) {
	t.Helper()
	select {
	case out := <-done:
		releaseOutcome(t, out)
		t.Fatalf("%s returned early: %+v", what, out)
	case <-time.After(d):
	}
}

// cancelWaiting cancels a task that should still wait and checks that it
// stops without an admission.
func cancelWaiting(t *testing.T, cancel context.CancelFunc, done <-chan waitOutcome, what string) waitOutcome {
	t.Helper()
	cancel()
	out := receiveOutcome(t, done, 5*time.Second, what)
	if !errors.Is(out.err, context.Canceled) {
		releaseOutcome(t, out)
		t.Fatalf("%s after cancel = %+v; want context.Canceled", what, out)
	}
	return out
}

// assertQueueEmpty checks that nothing holds the lock at path or waits for it.
func assertQueueEmpty(t *testing.T, path string) {
	t.Helper()
	holders, err := lock.Holders(path)
	if err != nil || len(holders) != 0 {
		t.Errorf("holders of %s = %v, %v; want none", filepath.Base(path), holders, err)
	}
	queued, err := lock.Queue(context.Background(), path)
	if err != nil || len(queued) != 0 {
		t.Errorf("queue of %s = %v, %v; want none", filepath.Base(path), queued, err)
	}
	if left, _ := filepath.Glob(path + ".queue.*.lticket"); len(left) != 0 {
		t.Errorf("tickets left for %s: %v", filepath.Base(path), left)
	}
}

// TestOrdinaryWaitingForLoadYieldsToPastLoad: case 1 of the ticket. The
// ordinary task that took load.lock and waits for the load does not hold
// --past-load back; it keeps waiting itself.
func TestOrdinaryWaitingForLoadYieldsToPastLoad(t *testing.T) {
	busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	ordinaryCtx, cancelOrdinary := context.WithCancel(context.Background())
	defer cancelOrdinary()
	waiting := waitLog()
	ordinary := startWait(ordinaryCtx, "ordinary", nil, path, "", waiting)
	awaitSignal(t, waiting.seen, "the ordinary task to wait for the load")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	adm, release, err := Wait(ctx, "authorized", "projectA:authorized", nil, testLoad, path, io.Discard, pastLoadReason)
	if err != nil {
		t.Fatalf("--past-load behind an ordinary task waiting for the load: %v", err)
	}
	if adm.Waits[WhyLoad] != 0 {
		t.Errorf("--past-load waited for the load: %v", adm.Waits)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	notAdmitted(t, ordinary, 100*time.Millisecond, "the ordinary task on a busy CPU")
	cancelWaiting(t, cancelOrdinary, ordinary, "the ordinary task")
	assertQueueEmpty(t, path)
}

// TestOrdinaryBetweenDeployStepsYieldsToTheNextStep: case 2 of the ticket.
// An ordinary task takes load.lock between two heavy steps of a deploy run
// with --past-load and waits for the load; the next step still passes it.
func TestOrdinaryBetweenDeployStepsYieldsToTheNextStep(t *testing.T) {
	busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
	step := func(name string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, release, err := Wait(ctx, name, "projectA:"+name, p, testLoad, path, io.Discard, pastLoadReason)
		if err != nil {
			t.Fatalf("deploy step %s: %v", name, err)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
	}
	step("security")
	ordinaryCtx, cancelOrdinary := context.WithCancel(context.Background())
	defer cancelOrdinary()
	waiting := waitLog()
	ordinary := startWait(ordinaryCtx, "ordinary", nil, path, "", waiting)
	awaitSignal(t, waiting.seen, "the ordinary task to wait for the load")
	step("test")
	notAdmitted(t, ordinary, 100*time.Millisecond, "the ordinary task on a busy CPU")
	cancelWaiting(t, cancelOrdinary, ordinary, "the ordinary task")
	assertQueueEmpty(t, path)
}

// hookMeter calls onRead with the task's kind and whether the machine's
// rule found it busy on each reading, before the reading returns.
type hookMeter struct {
	inner  machineMeter
	onRead func(kind string, busy bool)
}

func (m *hookMeter) Check(ctx context.Context, l pressure.Limits, kind string, fresh bool) (pressure.Verdict, error) {
	v, err := m.inner.Check(ctx, l, kind, fresh)
	if err == nil {
		m.onRead(kind, v.Busy())
	}
	return v, err
}

// awaitGlob waits for a file matching pattern without failing the test from
// another goroutine.
func awaitGlob(pattern string) error {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if matches, err := filepath.Glob(pattern); err != nil || len(matches) > 0 {
			return err
		}
	}
	return fmt.Errorf("no file matching %s", pattern)
}

// TestPriorityJoiningAtTheAdmissionGoesFirst: a priority ticket that joins
// while the ordinary holder takes its calm reading, before it writes its
// timestamp, goes first, and does not wait for a timestamp of the task it passed.
func TestPriorityJoiningAtTheAdmissionGoesFirst(t *testing.T) {
	setRunnable := busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
	priorityCtx, cancelPriority := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelPriority()
	var once sync.Once
	joined := make(chan struct{})
	var priority <-chan waitOutcome
	var joinErr error
	var calmReads atomic.Int32
	oldFactory := pressureMeterFactory
	pressureMeterFactory = func(root string) machineMeter {
		return &hookMeter{inner: oldFactory(root), onRead: func(kind string, busy bool) {
			if kind != "projectA:ordinary" || busy {
				return
			}
			calmReads.Add(1)
			once.Do(func() {
				priority = startWait(priorityCtx, "priority", p, path, "", io.Discard)
				joinErr = awaitGlob(path + ".queue.-*.lticket")
				close(joined)
			})
		}}
	}
	defer func() { pressureMeterFactory = oldFactory }()

	ordinaryCtx, cancelOrdinary := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelOrdinary()
	waiting := waitLog()
	ordinary := startWait(ordinaryCtx, "ordinary", nil, path, "", waiting)
	awaitSignal(t, waiting.seen, "the ordinary task to wait for the load")
	setRunnable(1)
	awaitSignal(t, joined, "the priority ticket to join at the ordinary task's calm reading")
	if joinErr != nil {
		t.Fatal(joinErr)
	}
	first, second := admissionOrder(t, priority, ordinary)
	defer releaseOutcome(t, first)
	defer releaseOutcome(t, second)
	if first.name != "priority" || first.err != nil {
		t.Fatalf("first admission = %s, %v; want the priority task", first.name, first.err)
	}
	if first.adm.Waits[WhySettle] != 0 {
		t.Errorf("the priority task waited for the interval of the task it passed: %v", first.adm.Waits)
	}
	if second.err != nil || second.adm.Waits[WhyQueue] == 0 {
		t.Errorf("the ordinary task = %v, waits %v; want an admission after a queue wait", second.err, second.adm.Waits)
	}
	// The ordinary task reads the machine again after the priority one, with
	// its timestamp, and is admitted by that reading, leaving the queue.
	if n := calmReads.Load(); n < 2 {
		t.Errorf("the ordinary task took %d calm readings; want one more after the priority task went first", n)
	}
	assertQueueEmpty(t, path)
}

// TestOrdinaryResumesWhenThePriorityAheadLeaves: a priority task that took
// the head and the lock from a waiting ordinary task and is then cancelled
// leaves nothing behind: the ordinary task takes the lock back itself and
// starts once the machine is calm.
func TestOrdinaryResumesWhenThePriorityAheadLeaves(t *testing.T) {
	setRunnable := busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	ordinaryCtx := t.Context()
	waiting := waitLog()
	ordinary := startWait(ordinaryCtx, "ordinary", nil, path, "", waiting)
	awaitSignal(t, waiting.seen, "the ordinary task to wait for the load")

	// A deploy without --past-load waits for the load too, at the head.
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
	priorityCtx, cancelPriority := context.WithCancel(context.Background())
	defer cancelPriority()
	priorityWaiting := waitLog()
	priority := startWait(priorityCtx, "priority", p, path, "", priorityWaiting)
	awaitSignal(t, priorityWaiting.seen, "the priority task to take the lock and wait for the load")
	cancelWaiting(t, cancelPriority, priority, "the priority task")

	setRunnable(1)
	out := receiveOutcome(t, ordinary, 5*time.Second, "the ordinary task")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("the ordinary task after the priority left: %v", out.err)
	}
	if out.adm.Waits[WhyLoad] == 0 {
		t.Errorf("waits = %v; want the load wait", out.adm.Waits)
	}
}

// TestYieldCrashHelper is the process of TestOrdinaryCrashDuringYieldFreesTheQueue
// that dies while it gives the lock up for an hour's pause.
func TestYieldCrashHelper(t *testing.T) {
	path := os.Getenv("GRAFT_TEST_YIELD_LOCK")
	if path == "" {
		t.Skip("a command of TestOrdinaryCrashDuringYieldFreesTheQueue")
	}
	l := testLoad
	l.Poll = time.Hour
	_, _, err := Wait(context.Background(), "crashing", "projectA:crashing", nil, l, path, io.Discard, "")
	t.Fatalf("the helper's wait returned: %v", err)
}

// TestOrdinaryCrashDuringYieldFreesTheQueue: an ordinary task that dies while
// it keeps its ticket without the lock does not stop the queue.
func TestOrdinaryCrashDuringYieldFreesTheQueue(t *testing.T) {
	setRunnable := busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestYieldCrashHelper$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_YIELD_LOCK="+path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := func() error {
		_, err := akitproc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
		return err
	}
	killed := false
	defer func() {
		if !killed {
			_ = kill()
			_ = cmd.Wait()
		}
	}()
	yielding := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		queued, err := lock.Queue(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		holders, err := lock.Holders(path)
		if err != nil {
			t.Fatal(err)
		}
		admitted, err := filepath.Glob(admittedFilesPattern(path))
		if err != nil {
			t.Fatal(err)
		}
		if len(queued) == 1 && strings.Contains(queued[0], "crashing") && len(holders) == 0 && len(admitted) == 0 {
			yielding = true
			break
		}
	}
	if !yielding {
		t.Fatal("the helper did not keep its ticket with the lock given up")
	}
	if err := kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	killed = true

	setRunnable(1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, release, err := Wait(ctx, "next", "projectA:next", nil, testLoad, path, io.Discard, "")
	if err != nil {
		t.Fatalf("the next task after the crash: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	assertQueueEmpty(t, path)
}

// TestRepeatedYieldsCountEachWaitOnce: an ordinary task that several
// priority tasks pass counts each interval of its wait once, by one why, and
// journals one admission; a priority task that gives the lock up at every
// poll spends no more of its budget than the time it waited.
func TestRepeatedYieldsCountEachWaitOnce(t *testing.T) {
	t.Run("ordinary", func(t *testing.T) {
		setRunnable := busyCPU(t)
		noDiskSource(t)
		// Virtual time: a slow machine adds nothing to the waits summed below.
		synctest.Test(t, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "load.lock")
			// Each priority task's first reading of the machine takes a while
			// with the lock held, so the ordinary one comes back from its pause
			// to a queue it waits in.
			var slow atomic.Bool
			var reads atomic.Int32
			oldFactory := pressureMeterFactory
			pressureMeterFactory = func(root string) machineMeter {
				return &hookMeter{inner: oldFactory(root), onRead: func(kind string, _ bool) {
					if kind != "projectA:authorized" {
						return
					}
					reads.Add(1)
					if slow.CompareAndSwap(true, false) {
						time.Sleep(500 * time.Millisecond)
					}
				}}
			}
			defer func() { pressureMeterFactory = oldFactory }()
			started := time.Now()
			ordinaryCtx, cancelOrdinary := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancelOrdinary()
			waiting := waitLog()
			// Pauses of 400ms, shorter than a priority task's reading: the
			// pause lost before a wait behind a priority task shows in the sum
			// well past the tolerance.
			l := testLoad
			l.Poll = 400 * time.Millisecond
			ordinary := startWaitLoad(ordinaryCtx, "ordinary", nil, l, path, "", waiting)
			awaitSignal(t, waiting.seen, "the ordinary task to wait for the load")
			for i := range 3 {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				var log lockedLog
				began := time.Now()
				reads.Store(0)
				slow.Store(true)
				_, release, err := Wait(ctx, fmt.Sprintf("authorized-%d", i), "projectA:authorized", nil, testLoad, path, &log, pastLoadReason)
				cancel()
				if err != nil {
					t.Fatalf("--past-load %d after %s and %d readings: %v; log:\n%s", i, time.Since(began).Round(time.Millisecond), reads.Load(), err, log.String())
				}
				if err := release(); err != nil {
					t.Fatal(err)
				}
			}
			setRunnable(1)
			out := receiveOutcome(t, ordinary, 5*time.Second, "the ordinary task")
			elapsed := time.Since(started)
			defer releaseOutcome(t, out)
			if out.err != nil {
				t.Fatal(out.err)
			}
			if out.adm.Waits[WhyQueue] == 0 || out.adm.Waits[WhyLoad] == 0 {
				t.Errorf("waits = %v; want both the queue behind the priority tasks and the load", out.adm.Waits)
			}
			if total := out.adm.Waits.Total(); total > elapsed {
				t.Errorf("waits total %s over the %s the task took: an interval counted twice (%v)", total, elapsed, out.adm.Waits)
			}
			spans := slicesSortedSpans(out.adm)
			for i := 1; i < len(spans); i++ {
				if spans[i].Start.Before(spans[i-1].End) {
					t.Errorf("wait spans overlap: %+v and %+v", spans[i-1], spans[i])
				}
			}
			var admitted, refused int
			for _, rec := range readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl")) {
				if rec.Kind != "projectA:ordinary" {
					continue
				}
				switch rec.Verdict {
				case "admitted":
					admitted++
					var sum float64
					for _, s := range rec.Waits {
						sum += s
					}
					// Every interval of the wait goes to one why: the sum is the
					// admission's time but for its last reading and its record,
					// slow on a loaded machine; a lost pause takes 400ms.
					if sum > rec.WaitedS+0.001 || sum < rec.WaitedS-0.35 {
						t.Errorf("journaled waits %v sum %.3fs; want the waited_s %.3fs within 350ms", rec.Waits, sum, rec.WaitedS)
					}
				case "refused":
					refused++
				}
			}
			if admitted != 1 || refused != 0 {
				t.Errorf("journal of the ordinary task: %d admitted, %d refused; want one admission", admitted, refused)
			}
		})
	})
	t.Run("priority-budget", func(t *testing.T) {
		setRunnable := busyCPU(t)
		path := filepath.Join(t.TempDir(), "load.lock")
		p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Minute)}
		started := time.Now()
		waiting := waitLog()
		priority := startWait(context.Background(), "priority", p, path, "", waiting)
		awaitSignal(t, waiting.seen, "the priority task to wait for the load")
		time.Sleep(300 * time.Millisecond)
		setRunnable(1)
		out := receiveOutcome(t, priority, 5*time.Second, "the priority task")
		elapsed := time.Since(started)
		defer releaseOutcome(t, out)
		if out.err != nil {
			t.Fatal(out.err)
		}
		left, err := p.spend(context.Background(), time.Time{}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		spent := time.Minute - left
		if spent > elapsed || spent < 250*time.Millisecond {
			t.Errorf("budget spent %s for a wait of at least 300ms within %s", spent, elapsed)
		}
	})
}

func slicesSortedSpans(adm Admission) []stats.WaitSpan {
	spans := slices.Clone(adm.WaitSpans)
	sort.Slice(spans, func(i, j int) bool { return spans[i].Start.Before(spans[j].Start) })
	return spans
}

func TestPriorityBudgetCountsThePauseBeforeTheQueue(t *testing.T) {
	busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	// A pause as long as the budget: spent when the pause ends, at 1s,
	// where a wait that left the pause unspent would spend it at 2s.
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, time.Second)}
	l := testLoad
	l.Poll = time.Second
	waiting := waitLog()
	notes := newNoteLog()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := time.Now()
	priority := startWaitLoad(ctx, "priority", p, l, path, "", io.MultiWriter(waiting, notes))
	awaitSignal(t, waiting.seen, "the priority task to wait for the load")
	var held *lock.Lock
	for deadline := time.Now().Add(time.Second); held == nil && time.Now().Before(deadline); {
		var err error
		if held, err = lock.TryAcquire(path, "projectA old holder"); err != nil {
			t.Fatal(err)
		}
		if held == nil {
			time.Sleep(time.Millisecond)
		}
	}
	if held == nil {
		t.Fatal("the priority task did not give the lock up for its pause")
	}
	defer func() { _ = held.Release() }()
	notes.awaitNote(t)
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Errorf("budget spent after %s on a budget of 1s: the pause was not spent before the wait for the lock", elapsed)
	}
	notAdmitted(t, priority, 100*time.Millisecond, "the priority task behind a held lock past its budget")
	out := cancelWaiting(t, cancel, priority, "the priority task behind a held lock")
	releaseOutcome(t, out)
}

// TestPriorityBudgetRunsOutAsItTakesItsLocksBack: a priority task whose
// budget runs out while it waits to take the load lock back after a pause
// says so once and waits on for the lock, the same seat and ticket, and is
// admitted once the lock is free and the machine calm.
func TestPriorityBudgetRunsOutAsItTakesItsLocksBack(t *testing.T) {
	setRunnable := busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	// The pause spends 1s of the 1.5s budget; the rest runs out behind the
	// lock taken during the pause.
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 1500*time.Millisecond)}
	l := testLoad
	l.Poll = time.Second
	waiting := waitLog()
	notes := newNoteLog()
	started := time.Now()
	priority := startWaitLoad(context.Background(), "priority", p, l, path, "", io.MultiWriter(waiting, notes))
	awaitSignal(t, waiting.seen, "the priority task to wait for the load")
	var held *lock.Lock
	for deadline := time.Now().Add(time.Second); held == nil && time.Now().Before(deadline); {
		var err error
		if held, err = lock.TryAcquire(path, "projectA old holder"); err != nil {
			t.Fatal(err)
		}
		if held == nil {
			time.Sleep(time.Millisecond)
		}
	}
	if held == nil {
		t.Fatal("the priority task did not give the lock up for its pause")
	}
	defer func() { _ = held.Release() }()
	tickets, err := filepath.Glob(path + ".queue.*.lticket")
	if err != nil || len(tickets) != 1 {
		t.Fatalf("tickets during the pause = %v, %v; want the task's one", tickets, err)
	}
	note := notes.awaitNote(t)
	if elapsed := time.Since(started); elapsed < 1400*time.Millisecond {
		t.Errorf("budget spent after %s on a budget of 1.5s", elapsed)
	}
	if !strings.Contains(note, "last wait: queued behind projectA old holder") {
		t.Errorf("note = %q; want the holder named", note)
	}
	notAdmitted(t, priority, 200*time.Millisecond, "the priority task behind the held lock past its budget")
	if now, err := filepath.Glob(path + ".queue.*.lticket"); err != nil || !slices.Equal(now, tickets) {
		t.Errorf("tickets past the budget = %v, %v; want the same %v", now, err, tickets)
	}
	setRunnable(1)
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, priority, 5*time.Second, "the priority task after the holder")
	if out.err != nil {
		t.Fatalf("admission past the budget: %v", out.err)
	}
	releaseOutcome(t, out)
	if got := strings.Count(notes.String(), "budget exhausted"); got != 1 {
		t.Errorf("notes of the spent budget = %d; want 1", got)
	}
}

// TestCancelledResumeKeepsItsQuietWait: an ordinary task cancelled while it
// waits to take the lock back behind a priority ticket in quiet mode counts
// that wait as quiet, not as queue.
func TestCancelledResumeKeepsItsQuietWait(t *testing.T) {
	busyCPU(t)
	noDiskSource(t)
	// Virtual time: the waits are seconds of the tasks' clock.
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "load.lock")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		waiting := waitLog()
		behind := &signalWriter{text: "ordinary has not started", seen: make(chan struct{})}
		ordinary := startWait(ctx, "ordinary", nil, path, "", io.MultiWriter(waiting, behind))
		awaitSignal(t, waiting.seen, "the ordinary task to wait for the load")
		ticket, err := lock.JoinFIFO(context.Background(), path, "graft deploy (starting a heavy task)", true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ticket.Leave() }()
		awaitSignal(t, behind.seen, "the ordinary task to wait behind the priority ticket")
		quietFrom := time.Now()
		setQuiet(t, quietFrom.Add(time.Hour))
		// A waiter looks at quiet mode once a second and may just have looked, so
		// the wait must last several looks.
		stop := time.AfterFunc(3*time.Second, cancel)
		defer stop.Stop()
		out := receiveOutcome(t, ordinary, 30*time.Second, "the cancelled ordinary task")
		quietSpan := time.Since(quietFrom)
		releaseOutcome(t, out)
		if out.err == nil {
			t.Fatal("the cancelled ordinary task was admitted")
		}
		if got := out.adm.Waits[WhyQuiet]; got < quietSpan/3 {
			t.Errorf("quiet wait = %s of a %s quiet wait in the queue (waits %v)", got, quietSpan.Round(time.Millisecond), out.adm.Waits)
		}
	})
}

// TestBusyNowCountsAHeadThatGaveTheLockUp: a queued ticket whose holder gave
// load.lock up for a pause keeps the queue busy on a calm machine.
func TestBusyNowCountsAHeadThatGaveTheLockUp(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := lock.JoinFIFO(context.Background(), path, "graft head (starting a heavy task)", false)
	if err != nil {
		t.Fatal(err)
	}
	busy, err := BusyNow(context.Background(), "next", "projectA:next", testLoad, path, io.Discard)
	if err != nil || !busy {
		t.Errorf("busy with a queued head that holds no lock = %v, %v; want busy", busy, err)
	}
	if err := ticket.Leave(); err != nil {
		t.Fatal(err)
	}
	busy, err = BusyNow(context.Background(), "next", "projectA:next", testLoad, path, io.Discard)
	if err != nil || busy {
		t.Errorf("busy after the head left = %v, %v; want free", busy, err)
	}
}

func TestSpentPriorityWaitsForAPriorityAheadAtItsAdmission(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	left, err := lock.JoinFIFO(context.Background(), path, "projectA other", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := left.Leave(); err != nil {
		t.Fatal(err)
	}
	var other *lock.Ticket
	var joinErr error
	var once sync.Once
	oldFactory := pressureMeterFactory
	pressureMeterFactory = func(root string) machineMeter {
		return &hookMeter{inner: oldFactory(root), onRead: func(kind string, busy bool) {
			if kind == "projectA:spent" && !busy {
				once.Do(func() {
					other, joinErr = left.Rejoin(context.Background())
				})
			}
		}}
	}
	t.Cleanup(func() { pressureMeterFactory = oldFactory })
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 0)}
	log := newNoteLog()
	done := startWait(context.Background(), "spent", p, path, "", log)
	if note := log.awaitNote(t); !strings.Contains(note, "last wait: queued behind projectA other") {
		t.Errorf("note = %q; want the ticket ahead named", note)
	}
	notAdmitted(t, done, 200*time.Millisecond, "a spent priority task with a priority ticket ahead")
	if joinErr != nil || other == nil {
		t.Fatalf("the priority ticket did not rejoin: %v", joinErr)
	}
	holders, err := lock.Holders(path)
	if err != nil || len(holders) != 0 {
		t.Errorf("load lock holders while the task waits behind the ticket = %v, %v; want none", holders, err)
	}
	if queued, err := lock.Queue(context.Background(), path); err != nil || len(queued) != 2 || queued[0] != "projectA other" && !strings.HasPrefix(queued[0], "projectA other,") {
		t.Errorf("queue while the task waits = %v, %v; want the priority ticket ahead of the task's", queued, err)
	}
	if err := other.Leave(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, done, 5*time.Second, "the spent priority task after the ticket ahead")
	if out.err != nil {
		t.Fatalf("a spent priority task after the ticket ahead: %v", out.err)
	}
	releaseOutcome(t, out)
	assertQueueEmpty(t, path)
}

// TestSpentPriorityPassesAPausingOrdinaryHead: a priority task whose budget
// is spent goes ahead of an ordinary head that gave the lock up for its
// pause: only a holder or a priority ticket ahead would make it wait.
func TestSpentPriorityPassesAPausingOrdinaryHead(t *testing.T) {
	setRunnable := busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	l := testLoad
	l.Poll = 3 * time.Second
	ordinaryCtx, cancelOrdinary := context.WithCancel(context.Background())
	defer cancelOrdinary()
	waiting := waitLog()
	ordinary := startWaitLoad(ordinaryCtx, "ordinary", nil, l, path, "", waiting)
	awaitSignal(t, waiting.seen, "the ordinary task to wait for the load")
	awaitFiles(t, path+".queue.*.lticket", 1)
	// It logs the wait before it gives the lock up for the pause.
	awaitNoHolder(t, path)
	setRunnable(1)
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 0)}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, release, err := Wait(ctx, "spent", "projectA:spent", p, testLoad, path, io.Discard, "")
	if err != nil {
		t.Fatalf("a spent priority task behind a pausing ordinary head on a calm machine: %v", err)
	}
	if err := release(); err != nil {
		t.Error(err)
	}
	cancelWaiting(t, cancelOrdinary, ordinary, "the ordinary task")
}

func TestBusyNowForPriorityPassesOrdinaryTickets(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	check := func(what string, want bool) {
		t.Helper()
		busy, err := BusyNowForPriority(context.Background(), "next", "projectA:next", testLoad, path, io.Discard)
		if err != nil || busy != want {
			t.Errorf("priority busy with %s = %v, %v; want %v", what, busy, err, want)
		}
	}
	holder, err := lock.Acquire(context.Background(), path, time.Second, "projectA holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	check("a holder", true)
	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	check("a free queue", false)
	ordinary, err := lock.JoinFIFO(context.Background(), path, "graft ordinary (starting a heavy task)", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ordinary.Leave() }()
	check("an ordinary ticket queued", false)
	if busy, err := BusyNow(context.Background(), "next", "projectA:next", testLoad, path, io.Discard); err != nil || !busy {
		t.Errorf("ordinary busy with an ordinary ticket queued = %v, %v; want busy", busy, err)
	}
	priority, err := lock.JoinFIFO(context.Background(), path, "graft deploy (starting a heavy task)", true)
	if err != nil {
		t.Fatal(err)
	}
	check("a priority ticket queued", true)
	if err := priority.Leave(); err != nil {
		t.Fatal(err)
	}
	check("the ordinary ticket only", false)
}

func TestPriorityAdmissionGuardWaitIsGuardWait(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 200*time.Millisecond)}
	guard := flock.New(path + ".queue.lock")
	var takeErr error
	var once sync.Once
	var takenAt time.Time
	taken := make(chan struct{})
	t.Cleanup(func() { _ = guard.Unlock() })
	oldFactory := pressureMeterFactory
	pressureMeterFactory = func(root string) machineMeter {
		return &hookMeter{inner: oldFactory(root), onRead: func(kind string, busy bool) {
			if kind == "projectA:guarded" && !busy {
				once.Do(func() {
					var ok bool
					ok, takeErr = guard.TryLock()
					if takeErr == nil && !ok {
						takeErr = errors.New("queue guard was already held")
					}
					takenAt = time.Now()
					close(taken)
				})
			}
		}}
	}
	t.Cleanup(func() { pressureMeterFactory = oldFactory })
	log := newNoteLog()
	done := startWait(context.Background(), "guarded", p, path, "", log)
	awaitSignal(t, taken, "the queue guard to be taken")
	if takeErr != nil {
		t.Fatal(takeErr)
	}
	awaitNoHolder(t, path)
	if took := time.Since(takenAt); took > guardWait+500*time.Millisecond {
		t.Errorf("the load lock was held %s waiting for the guard; want at most %s", took.Round(time.Millisecond), guardWait+500*time.Millisecond)
	}
	if note := log.awaitNote(t); !strings.Contains(note, "last wait: a queue guard stayed held over 1s") {
		t.Errorf("note = %q; want the held guard named", note)
	}
	notAdmitted(t, done, 100*time.Millisecond, "the priority task behind a held guard")
	if err := guard.Unlock(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, done, 5*time.Second, "the priority task after the guard")
	if out.err != nil {
		t.Fatalf("admission after a held guard: %v", out.err)
	}
	releaseOutcome(t, out)
}

func TestPrioritySpendBudgetLockHonorsCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.lock")
	guard := flock.New(path)
	ok, err := guard.TryLock()
	if err != nil || !ok {
		t.Fatalf("take budget lock = %v, %v", ok, err)
	}
	t.Cleanup(func() { _ = guard.Unlock() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempted := make(chan struct{})
	done := make(chan error, 1)
	started := time.Now()
	go func() {
		_, err := lockBudgetWithTry(ctx, path, func(path string) (*os.File, error) {
			select {
			case <-attempted:
			default:
				close(attempted)
			}
			return filelock.TryLock(path, filelock.Exclusive)
		})
		done <- err
	}()
	select {
	case <-attempted:
		cancel()
	case <-time.After(100 * time.Millisecond):
		t.Fatal("budget lock did not attempt acquisition")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled budget-lock wait = %v; want context.Canceled", err)
		}
		if took := time.Since(started); took > 100*time.Millisecond {
			t.Fatalf("budget-lock wait returned after %s; want at most 100ms", took.Round(time.Millisecond))
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("budget-lock wait ignored cancellation for at least 100ms")
	}
	if err := guard.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestPrioritySpendBudgetLockHasDeadlineWithoutCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.lock")
	guard := flock.New(path)
	ok, err := guard.TryLock()
	if err != nil || !ok {
		t.Fatalf("take budget lock = %v, %v", ok, err)
	}
	t.Cleanup(func() { _ = guard.Unlock() })
	attempted := make(chan struct{})
	started := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := lockBudgetWithTry(context.Background(), path, func(path string) (*os.File, error) {
			select {
			case <-attempted:
			default:
				close(attempted)
			}
			return filelock.TryLock(path, filelock.Exclusive)
		})
		done <- err
	}()
	select {
	case <-attempted:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("budget lock did not attempt acquisition")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("budget-lock wait = %v; want context.DeadlineExceeded", err)
		}
		if took := time.Since(started); took > guardWait+500*time.Millisecond {
			t.Fatalf("budget-lock wait returned after %s; want at most %s", took.Round(time.Millisecond), guardWait+500*time.Millisecond)
		}
	case <-time.After(guardWait + 500*time.Millisecond):
		t.Fatal("budget-lock wait exceeded its deadline")
	}
}

// awaitNoHolder waits until nothing holds the lock at path.
func awaitNoHolder(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		holders, err := lock.Holders(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(holders) == 0 {
			return
		}
	}
	t.Fatalf("%s still held", filepath.Base(path))
}

// TestExhaustedPriorityWaitsBehindAYieldedPriority: a spent priority task
// queues behind a priority head that yielded the load lock to wait for the
// machine, names it, and is admitted after it.
func TestExhaustedPriorityWaitsBehindAYieldedPriority(t *testing.T) {
	setRunnable := busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	first := &Priority{For: "projectA deploy one", Budget: newBudget(t, time.Minute)}
	waiting := waitLog()
	one := startWait(t.Context(), "one", first, path, "", waiting)
	awaitSignal(t, waiting.seen, "the first priority task to wait for the load")
	awaitFiles(t, path+".queue.-*.lticket", 1)

	spent := &Priority{For: "projectA deploy two", Budget: newBudget(t, 0)}
	log := newNoteLog()
	two := startWait(context.Background(), "two", spent, path, "", log)
	note := log.awaitNote(t)
	if !strings.Contains(note, "graft one") || !strings.Contains(note, "spent by other tasks of this deploy before this task") {
		t.Errorf("note of the spent task = %q; want the head named", note)
	}
	notAdmitted(t, two, 100*time.Millisecond, "the spent priority task behind a priority head")
	setRunnable(1)
	a, b := admissionOrder(t, one, two)
	defer releaseOutcome(t, a)
	defer releaseOutcome(t, b)
	if a.name != "one" {
		t.Errorf("%s was admitted first; want the head, one", a.name)
	}
}

// TestCancelledFirstQueueWaitCounts: a task cancelled while first waiting
// for a held load lock counts the wait and names the holder.
func TestCancelledFirstQueueWaitCounts(t *testing.T) {
	busyCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	holder, err := lock.Acquire(context.Background(), path, time.Second, "projectA holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Release() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := time.Now()
	stop := time.AfterFunc(400*time.Millisecond, cancel)
	defer stop.Stop()
	out := receiveOutcome(t, startWait(ctx, "ordinary", nil, path, "", io.Discard), 5*time.Second, "the cancelled task")
	span := time.Since(started)
	releaseOutcome(t, out)
	if out.err == nil {
		t.Fatal("the task was admitted past a held lock")
	}
	if got := out.adm.Waits[WhyQueue]; got < span/2 || got > span {
		t.Errorf("queue wait = %s of a %s wait for the held lock (waits %v)", got, span.Round(time.Millisecond), out.adm.Waits)
	}
	if !strings.Contains(out.adm.WaitedBehind, "projectA holder") {
		t.Errorf("waited behind %q; want the holder", out.adm.WaitedBehind)
	}
}

// TestSpentPriorityWaitsForATicketJoiningAsItJoins: a priority ticket that
// joins just before a spent priority task goes first is named, and the task
// waits until that ticket leaves.
func TestSpentPriorityWaitsForATicketJoiningAsItJoins(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	path := filepath.Join(t.TempDir(), "load.lock")
	var other *lock.Ticket
	var joinErr error
	var once atomic.Bool
	oldJoining := queueJoining
	queueJoining = func(at string) {
		if at == path && once.CompareAndSwap(false, true) {
			other, joinErr = lock.JoinFIFO(context.Background(), path, "projectA other", true)
		}
	}
	t.Cleanup(func() { queueJoining = oldJoining })

	p := &Priority{For: "projectA deploy", Budget: newBudget(t, 0)}
	log := newNoteLog()
	done := startWait(context.Background(), "spent", p, path, "", log)
	if note := log.awaitNote(t); !strings.Contains(note, "projectA other") {
		t.Errorf("note = %q; want the ticket ahead named", note)
	}
	notAdmitted(t, done, 200*time.Millisecond, "a spent priority task behind a priority ticket that joined ahead of it")
	if joinErr != nil || other == nil {
		t.Fatalf("the racing ticket did not join: %v", joinErr)
	}
	queued, err := lock.Queue(context.Background(), path)
	if err != nil || len(queued) != 2 || queued[0] != "projectA other" && !strings.HasPrefix(queued[0], "projectA other,") {
		t.Errorf("queue while the task waits = %v, %v; want the racing ticket ahead of the task's", queued, err)
	}
	if err := other.Leave(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, done, 5*time.Second, "the spent priority task after the racing ticket")
	if out.err != nil {
		t.Fatalf("a spent priority task after the racing ticket: %v", out.err)
	}
	releaseOutcome(t, out)
}
