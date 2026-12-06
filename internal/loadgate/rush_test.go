package loadgate

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/lock"
)

// rushProject is projectA in or out of the rush mode, until its ticket
// closes.
type rushProject struct {
	t   *testing.T
	dir string
}

const rushStamp = "20260101-1000"

// fakeRush makes projectA with an open ticket; it is called after
// fakeMachine, whose XDG_STATE_HOME keeps the mode away from other tests'.
func fakeRush(t *testing.T) *rushProject {
	t.Helper()
	if state := os.Getenv("XDG_STATE_HOME"); !inTempDir(state) {
		t.Fatalf("the rush mode of the test would be under %q, the user's", state)
	}
	t.Setenv(RootEnv, "")
	resetRush(t, 10*time.Millisecond)
	oldHoldPoll := rushHoldPoll
	rushHoldPoll = 20 * time.Millisecond
	t.Cleanup(func() { rushHoldPoll = oldHoldPoll })
	r := &rushProject{t: t, dir: newProject(t, "projectA")}
	r.ticket("в работе")
	return r
}

// resetRush forgets the readings of other tests and sets how often a task
// that waits reads the mode.
func resetRush(t *testing.T, poll time.Duration) {
	t.Helper()
	reset := func() {
		rushReads.Lock()
		defer rushReads.Unlock()
		rushReads.last, rushReads.good, rushReads.warned = map[string]rushReading{}, nil, false
	}
	old := rushPoll
	rushPoll = poll
	reset()
	t.Cleanup(func() { rushPoll = old; reset() })
}

func newProject(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(filepath.Join(dir, "docs", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "init", "-q")
	return dir
}

func (r *rushProject) ticket(status string) {
	r.t.Helper()
	path := filepath.Join(r.dir, "docs", "tasks", rushStamp+"-HIGH-ARCH-proj-123.md")
	if err := os.WriteFile(path, []byte("# PROJ-123\n\nСтатус: "+status+"\n## Журнал\n"), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rushProject) path() string {
	r.t.Helper()
	path, err := pressure.RushPath()
	if err != nil {
		r.t.Fatal(err)
	}
	return path
}

func (r *rushProject) on() {
	r.t.Helper()
	if err := pressure.SetRush(r.path(), pressure.Rush{Project: r.dir, Ticket: "proj-123", TicketStamp: rushStamp, Since: time.Now()}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rushProject) off() {
	r.t.Helper()
	if err := pressure.ClearRush(r.path()); err != nil {
		r.t.Fatal(err)
	}
}

// broken writes a state that is not JSON.
func (r *rushProject) broken() {
	r.t.Helper()
	if err := os.WriteFile(r.path(), []byte("{not json"), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func unquiet(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(os.Getenv("XDG_STATE_HOME"), "akit", "quiet-until")); err != nil {
		t.Fatal(err)
	}
}

// startIn is startWait for a task of the work tree dir with cores expected.
func startIn(ctx context.Context, dir, name, path, settlePath, pastLoad string, cores float64, log io.Writer, opts ...Option) <-chan waitOutcome {
	done := make(chan waitOutcome, 1)
	go func() {
		out := waitOutcome{name: name}
		settle := time.Duration(0)
		if settlePath != "" {
			settle = time.Hour
		}
		out.adm, out.release, out.err = WaitWithSettle(ctx, name, "projectA:"+name, nil, testLoad, path, settlePath, settle, cores, log, pastLoad, append([]Option{InRush(dir, nil)}, opts...)...)
		done <- out
	}()
	return done
}

// testWriter is a log several goroutines write.
type testWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *testWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *testWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// awaitPriorityTickets waits until n priority tickets stand in the queue.
func awaitPriorityTickets(t *testing.T, path string, n int) {
	t.Helper()
	var got []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		got, _ = filepath.Glob(path + ".queue.-*.lticket")
		if len(got) == n {
			return
		}
	}
	t.Fatalf("priority tickets of %s: %v; want %d", filepath.Base(path), got, n)
}

// queueHolders are the tasks queued at path, head first.
func queueHolders(t *testing.T, path string) []string {
	t.Helper()
	queued, err := lock.Queue(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, holder := range queued {
		names = append(names, strings.Fields(holder)[1])
	}
	return names
}

func holdLock(t *testing.T, path string) *lock.Lock {
	t.Helper()
	lk, err := lock.Acquire(context.Background(), path, time.Second, "holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return lk
}

func releaseLock(t *testing.T, lk *lock.Lock) {
	t.Helper()
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
}

func admissions(t *testing.T) []admissionRecord {
	t.Helper()
	return readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
}

// admittedRecordAt writes the live record of an admitted task, data, as old as
// an hour: past its first measure's grace.
func admittedRecordAt(t *testing.T, path, data string) func() error {
	t.Helper()
	dir := filepath.Dir(path)
	before, _ := filepath.Glob(admittedFilesPattern(path))
	release, err := lock.Reserve(dir, admittedPattern(path), []byte(data))
	if err != nil {
		t.Fatal(err)
	}
	after, _ := filepath.Glob(admittedFilesPattern(path))
	old := time.Now().Add(-time.Hour)
	for _, file := range after {
		if !slices.Contains(before, file) {
			if err := os.Chtimes(file, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() { _ = release() })
	return release
}

func runningRecord(cores float64, extra string) string {
	return fmt.Sprintf(`{"cores":%g,"admitted":%q,"task":"foreign"%s}`, cores, time.Now().Add(-time.Hour).Format(time.RFC3339Nano), extra)
}

// TestRushTurnedOnReordersWaiters: the rush mode turned on while projectB's
// and then projectA's tasks stand in the queue moves projectA's ahead at its
// own number, without a restart, past the CPU load limit that still holds
// projectB's.
func TestRushTurnedOnReordersWaiters(t *testing.T) {
	busyCPU(t)
	r := fakeRush(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	holder := holdLock(t, path)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	foreign := startIn(ctx, newProject(t, "projectB"), "foreign", path, "", "", 2, io.Discard)
	awaitFiles(t, path+".queue.*.lticket", 1)
	own := startIn(t.Context(), r.dir, "own", path, "", "", 2, io.Discard)
	awaitFiles(t, path+".queue.*.lticket", 2)
	if got := queueHolders(t, path); !slices.Equal(got, []string{"foreign", "own"}) {
		t.Fatalf("queue without rush = %v", got)
	}
	r.on()
	awaitPriorityTickets(t, path, 1)
	if got := queueHolders(t, path); !slices.Equal(got, []string{"own", "foreign"}) {
		t.Fatalf("queue in rush = %v", got)
	}
	if files, _ := filepath.Glob(path + ".queue.-00000000000000000002.*.lticket"); len(files) != 1 {
		t.Errorf("projectA's ticket did not keep its number: %v", files)
	}
	releaseLock(t, holder)
	out := receiveOutcome(t, own, 5*time.Second, "projectA's task in rush")
	if out.err != nil {
		t.Fatal(out.err)
	}
	defer releaseOutcome(t, out)
	if out.adm.Waits[WhyLoad] != 0 {
		t.Errorf("projectA's task waited for the load in rush: %v", out.adm.Waits)
	}
	notAdmitted(t, foreign, 100*time.Millisecond, "projectB's task on a busy CPU")
	cancelWaiting(t, cancel, foreign, "projectB's task")
	assertQueueEmpty(t, path)
}

// TestRushTurnedOnAdmitsTaskWaitingForTheLoad: a task of projectA that heads
// the queue and waits for the CPU passes it once the mode is on.
func TestRushTurnedOnAdmitsTaskWaitingForTheLoad(t *testing.T) {
	busyCPU(t)
	r := fakeRush(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	waiting := waitLog()
	own := startIn(t.Context(), r.dir, "own", path, "", "", 2, waiting)
	awaitSignal(t, waiting.seen, "projectA's task to wait for the load")
	notAdmitted(t, own, 100*time.Millisecond, "projectA's task without rush")
	r.on()
	out := receiveOutcome(t, own, 5*time.Second, "projectA's task in rush")
	if out.err != nil {
		t.Fatal(out.err)
	}
	releaseOutcome(t, out)
}

// TestRushMovesSettleTicket: the ticket a task keeps in the settle queue goes
// with its class, on and off.
func TestRushMovesSettleTicket(t *testing.T) {
	busyCPU(t)
	r := fakeRush(t)
	dir := t.TempDir()
	path, settlePath := filepath.Join(dir, "load.lock"), filepath.Join(dir, "settle.lock")
	holder := holdLock(t, settlePath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	foreign := startIn(ctx, newProject(t, "projectB"), "foreign", path, settlePath, "", 2, io.Discard)
	awaitFiles(t, settlePath+".queue.*.lticket", 1)
	own := startIn(t.Context(), r.dir, "own", path, settlePath, "", 2, io.Discard)
	awaitFiles(t, settlePath+".queue.*.lticket", 2)
	r.on()
	awaitPriorityTickets(t, settlePath, 1)
	r.off()
	awaitPriorityTickets(t, settlePath, 0)
	r.on()
	awaitPriorityTickets(t, settlePath, 1)
	releaseLock(t, holder)
	out := receiveOutcome(t, own, 5*time.Second, "projectA's settle task in rush")
	if out.err != nil {
		t.Fatal(out.err)
	}
	releaseOutcome(t, out)
	cancelWaiting(t, cancel, foreign, "projectB's task")
	assertQueueEmpty(t, path)
	assertQueueEmpty(t, settlePath)
}

// TestRushMovesLoadPlace: a seat that left the load queue for its settle turn
// rejoins it, at its number, in the class the mode gives by then.
func TestRushMovesLoadPlace(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	ctx := context.Background()
	ticket, err := lock.JoinFIFO(ctx, path, "own", false)
	if err != nil {
		t.Fatal(err)
	}
	s := &seat{holder: "own", log: io.Discard, loadPath: path, loadTicket: ticket, rush: &rushWatch{dir: r.dir, log: io.Discard}}
	defer func() {
		if err := s.close(); err != nil {
			t.Error(err)
		}
	}()
	for _, c := range []struct {
		set  func()
		want string
	}{{r.on, "-00000000000000000001"}, {r.off, "00000000000000000001"}} {
		if err := s.leaveLoad(); err != nil {
			t.Fatal(err)
		}
		c.set()
		time.Sleep(2 * rushPoll)
		res, err := s.resume(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if res.waited {
			t.Error("the seat waited for a free queue")
		}
		files, _ := filepath.Glob(path + ".queue.*.lticket")
		if len(files) != 1 || !strings.Contains(files[0], ".queue."+c.want+".") {
			t.Errorf("rejoined as %v; want %s", files, c.want)
		}
	}
}

// TestRushTicketThatCannotMoveKeepsItsTurn: a failed move is told once and
// leaves the ticket in its class; it fails nothing, and the next look at the
// queue tries again.
func TestRushTicketThatCannotMoveKeepsItsTurn(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	path := filepath.Join(t.TempDir(), "load.lock")
	ctx := context.Background()
	ticket, err := lock.JoinFIFO(ctx, path, "own", false)
	if err != nil {
		t.Fatal(err)
	}
	log := &testWriter{}
	s := &seat{holder: "own", log: log, loadPath: path, loadTicket: ticket, rush: &rushWatch{dir: r.dir, log: log}}
	defer func() {
		if err := s.close(); err != nil {
			t.Error(err)
		}
	}()
	files, _ := filepath.Glob(path + ".queue.*.lticket")
	// A directory at the new name stops the rename.
	blocked := strings.Replace(files[0], ".queue.", ".queue.-", 1)
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		s.reclass(ctx, nil)
	}
	if n := strings.Count(log.String(), "keeps its turn"); n != 1 || ticket.Priority() {
		t.Errorf("priority %t, told %d times; want an ordinary ticket, told once:\n%s", ticket.Priority(), n, log)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if _, err := s.resume(ctx); err != nil {
		t.Fatal(err)
	}
	if !ticket.Priority() || s.loadLock == nil {
		t.Errorf("priority %t, holds the lock %t; want the ticket moved and its lock taken", ticket.Priority(), s.loadLock != nil)
	}
}

// TestRushLimitCountsAllLiveRuns: a task in rush passes the CPU load limit
// while the cores of every admitted task, another project's, one that waits
// for its scope and an unreadable record included, and its own fit the 22
// threads; past them it waits by the usual rules, and is not refused.
func TestRushLimitCountsAllLiveRuns(t *testing.T) {
	setRunnable := busyCPU(t)
	r := fakeRush(t)
	r.on()
	path := filepath.Join(t.TempDir(), "load.lock")
	admittedRecordAt(t, path, runningRecord(10, ""))
	release := admittedRecordAt(t, path, runningRecord(4, `,"waiting":true`))
	admittedRecordAt(t, path, "not a record")

	fits := receiveOutcome(t, startIn(t.Context(), r.dir, "fits", path, "", "", 4, io.Discard), 5*time.Second, "a task of 4 cores beside 18 of 22")
	if fits.err != nil {
		t.Fatal(fits.err)
	}
	releaseOutcome(t, fits)

	log := &testWriter{}
	over := startIn(t.Context(), r.dir, "over", path, "", "", 5, log)
	notAdmitted(t, over, 200*time.Millisecond, "a task of 5 cores beside 18 of 22")
	if !strings.Contains(log.String(), "runnable 12") {
		t.Errorf("the task over the cap did not wait for the CPU load limit:\n%s", log)
	}
	if files, _ := filepath.Glob(path + ".queue.-*.lticket"); len(files) != 1 {
		t.Errorf("the task over the cap lost its place among the priority ones: %v", files)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	out := receiveOutcome(t, over, 5*time.Second, "the task once the cap has room")
	if out.err != nil {
		t.Fatal(out.err)
	}
	releaseOutcome(t, out)

	// Without room a calm CPU admits it as any task, without the rush pass.
	admittedRecordAt(t, path, runningRecord(4, `,"waiting":true`))
	setRunnable(1)
	setLoadavg(t, 0)
	calm := receiveOutcome(t, startIn(t.Context(), r.dir, "calm", path, "", "", 5, io.Discard), 5*time.Second, "the task over the cap on a calm CPU")
	if calm.err != nil {
		t.Fatal(calm.err)
	}
	releaseOutcome(t, calm)
	recs := admissions(t)
	if last := recs[len(recs)-1]; last.Verdict != "admitted" || last.Rush != "" || !last.Priority {
		t.Errorf("the task admitted by the usual rules = %+v; want priority without a rush pass", last)
	}
}

// TestRushFirstOwnRunPasses: with no admitted task at all the first one
// passes, whatever its expected cores: the cap would never let it start.
func TestRushFirstOwnRunPasses(t *testing.T) {
	busyCPU(t)
	r := fakeRush(t)
	r.on()
	path := filepath.Join(t.TempDir(), "load.lock")
	out := receiveOutcome(t, startIn(t.Context(), r.dir, "own", path, "", "", 30, io.Discard), 5*time.Second, "a task alone")
	if out.err != nil {
		t.Fatal(out.err)
	}
	releaseOutcome(t, out)
}

// TestRushUnmeasuredAdmissionHoldsNextOwn: the next task of the project waits
// for the first CPU measure of the one admitted before it.
func TestRushUnmeasuredAdmissionHoldsNextOwn(t *testing.T) {
	busyCPU(t)
	r := fakeRush(t)
	r.on()
	oldPoll, oldWindow := reservePollInterval, reserveWindow
	reservePollInterval, reserveWindow = 10*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { reservePollInterval, reserveWindow = oldPoll, oldWindow })
	oldReader := reserveCPUReader
	reserveCPUReader = func(int) (float64, error) { return 0, os.ErrPermission }
	t.Cleanup(func() { reserveCPUReader = oldReader })
	path := filepath.Join(t.TempDir(), "load.lock")
	first := receiveOutcome(t, startIn(t.Context(), r.dir, "first", path, "", "", 2, io.Discard), 5*time.Second, "the first task")
	if first.err != nil {
		t.Fatal(first.err)
	}
	defer releaseOutcome(t, first)
	log := &testWriter{}
	second := receiveOutcome(t, startIn(t.Context(), r.dir, "second", path, "", "", 2, log), 5*time.Second, "the second task")
	if second.err != nil {
		t.Fatal(second.err)
	}
	defer releaseOutcome(t, second)
	if second.adm.Waits[WhyReserve] == 0 || !strings.Contains(log.String(), "waiting for the first CPU measure of first") {
		t.Errorf("the second task = waits %v, log %q; want a wait for the first one's measure", second.adm.Waits, log)
	}
}

// TestRushOwnWaitsForIOWritebackSwapFreeze: the mode lifts the CPU alone; a
// task waits for each other measure, and is admitted on the busy CPU once
// that measure is calm.
func TestRushOwnWaitsForIOWritebackSwapFreeze(t *testing.T) {
	for _, tc := range []struct {
		name, why string
		load      pressure.Load
	}{
		{"io", WhyIO, pressure.Load{IOFull: 35, IOWindow: 5 * time.Second}},
		{"writeback", WhyWriteback, pressure.Load{DirtyMB: 200, DirtyLimitMB: 64}},
		{"swap", WhySwap, pressure.Load{MemSome: 30, SwapKBs: 4096}},
		{"freeze", WhyIO, pressure.Load{IOWindow: 5 * time.Second, Disk: &pressure.DiskNow{Open: true, OpenMs: 37}}},
		{"quiet", WhyQuiet, pressure.Load{QuietUntil: time.Now().Add(time.Hour)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeMachine(t)
			r := fakeRush(t)
			r.on()
			m := newMachine(testLoad, io.Discard, "own", "projectA:own")
			InRush(r.dir, nil)(m)
			m.limits = pressure.Limits{Runnable: 11, MaxIOFull: 10, MaxDirtyMB: 64, MaxMemSome: 10, MaxSwapKBs: 1024}
			tc.load.Runnable, tc.load.Threads = 12, 22
			m.meter = &admissionMeter{verdicts: []pressure.Verdict{{Load: tc.load}, {Load: pressure.Load{Runnable: 12, Threads: 22}}}}
			sleeps := 0
			m.sleep = func(context.Context, time.Duration) error { sleeps++; return nil }
			if err := m.admitWithReserves(context.Background(), nil, filepath.Join(t.TempDir(), "load.lock")); err != nil {
				t.Fatal(err)
			}
			if _, waited := m.waits[tc.why]; !waited || sleeps != 1 || len(m.waits) != 1 || !m.rushPass {
				t.Errorf("waits %v after %d pauses, pass %t; want one pause for %s, then the rush pass", m.waits, sleeps, m.rushPass, tc.why)
			}
		})
	}
}

// TestRushQuietBothOrders: quiet mode wins over rush whichever came first: a
// task of the project waits with the ordinary ones, and passes when it ends.
func TestRushQuietBothOrders(t *testing.T) {
	for _, quietFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("quiet first %t", quietFirst), func(t *testing.T) {
			busyCPU(t)
			r := fakeRush(t)
			path := filepath.Join(t.TempDir(), "load.lock")
			quiet := func() { setQuiet(t, time.Now().Add(time.Hour)) }
			holder := holdLock(t, path)
			if quietFirst {
				quiet()
				r.on()
			} else {
				r.on()
			}
			own := startIn(t.Context(), r.dir, "own", path, "", "", 2, io.Discard)
			awaitFiles(t, path+".queue.*.lticket", 1)
			if !quietFirst {
				awaitPriorityTickets(t, path, 1)
				quiet()
			}
			awaitPriorityTickets(t, path, 0)
			releaseLock(t, holder)
			notAdmitted(t, own, 300*time.Millisecond, "projectA's task in quiet mode")
			awaitPriorityTickets(t, path, 0)
			unquiet(t)
			out := receiveOutcome(t, own, 5*time.Second, "projectA's task after quiet mode")
			if out.err != nil {
				t.Fatal(out.err)
			}
			defer releaseOutcome(t, out)
			recs := admissions(t)
			if last := recs[len(recs)-1]; last.Rush != "pass" {
				t.Errorf("admitted after quiet mode = %+v; want a rush pass", last)
			}
		})
	}
}

// TestRushEndsForAWaitingTask: turned off, or its ticket closed, the mode
// ends for a task that waits: its ticket goes back behind the ones that
// joined before it, and the busy CPU holds it.
func TestRushEndsForAWaitingTask(t *testing.T) {
	for name, end := range map[string]func(*rushProject){
		"off":           (*rushProject).off,
		"ticket closed": func(r *rushProject) { r.ticket("готово") },
	} {
		t.Run(name, func(t *testing.T) {
			busyCPU(t)
			r := fakeRush(t)
			r.on()
			path := filepath.Join(t.TempDir(), "load.lock")
			holder := holdLock(t, path)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			foreign := startIn(ctx, newProject(t, "projectB"), "foreign", path, "", "", 2, io.Discard)
			awaitFiles(t, path+".queue.*.lticket", 1)
			own := startIn(ctx, r.dir, "own", path, "", "", 2, io.Discard)
			awaitPriorityTickets(t, path, 1)
			end(r)
			awaitPriorityTickets(t, path, 0)
			if got := queueHolders(t, path); !slices.Equal(got, []string{"foreign", "own"}) {
				t.Errorf("queue after rush = %v", got)
			}
			releaseLock(t, holder)
			notAdmitted(t, own, 200*time.Millisecond, "projectA's task after rush on a busy CPU")
			cancelWaiting(t, cancel, own, "projectA's task")
			cancelWaiting(t, cancel, foreign, "projectB's task")
		})
	}
}

// TestRushChangedAtTheAdmissionReadsAgain: the mode is read once more between
// a reading that lets the task in and its admission: one that ended meanwhile
// does not admit it, though the last poll still says it is on.
func TestRushChangedAtTheAdmissionReadsAgain(t *testing.T) {
	busyCPU(t)
	r := fakeRush(t)
	resetRush(t, time.Hour)
	r.on()
	path := filepath.Join(t.TempDir(), "load.lock")
	oldFactory := pressureMeterFactory
	var once sync.Once
	pressureMeterFactory = func(root string) machineMeter {
		return &hookMeter{inner: oldFactory(root), onRead: func(string, bool) { once.Do(r.off) }}
	}
	defer func() { pressureMeterFactory = oldFactory }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	own := startIn(ctx, r.dir, "own", path, "", "", 2, io.Discard)
	notAdmitted(t, own, 300*time.Millisecond, "a task whose rush ended at its admission")
	cancelWaiting(t, cancel, own, "projectA's task")
}

// TestRushMovedOnAnotherRushOfTheProject: one rush in place of another at
// the admission is a change too, so the record names the one that passed it.
func TestRushMovedOnAnotherRushOfTheProject(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	w := &rushWatch{dir: r.dir, log: io.Discard}
	m := &machine{rush: w, rushState: w.fresh()}
	if w.fresh().movedFrom(m.rushState) {
		t.Fatal("an unchanged rush moved")
	}
	r.off()
	r.on()
	if !w.fresh().movedFrom(m.rushState) {
		t.Error("another rush of the same project was taken for the one the task was judged by")
	}
}

// TestRushReadAgainAtEntry: a task reads the mode as it enters, not what
// another task of the process read before it.
func TestRushReadAgainAtEntry(t *testing.T) {
	busyCPU(t)
	r := fakeRush(t)
	resetRush(t, time.Hour)
	if (&rushWatch{dir: r.dir, log: io.Discard}).now().eligible() {
		t.Fatal("projectA is in rush before it is on")
	}
	r.on()
	path := filepath.Join(t.TempDir(), "load.lock")
	out := receiveOutcome(t, startIn(t.Context(), r.dir, "own", path, "", "", 2, io.Discard), 5*time.Second, "a task that enters in rush")
	if out.err != nil {
		t.Fatal(out.err)
	}
	releaseOutcome(t, out)
}

func TestRushBrokenStateWarnsOnce(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	r.broken()
	log := &testWriter{}
	w := &rushWatch{dir: r.dir, log: log}
	for range 2 {
		if state := w.fresh(); state.decision != pressure.RushInactive {
			t.Fatalf("first read failed, got decision %v", state.decision)
		}
	}
	if n := strings.Count(log.String(), "graft: warning: rush mode: "); n != 1 ||
		!strings.Contains(log.String(), "usual rules apply") {
		t.Fatalf("expected one warning with the rules that apply, got %s", log)
	}
	r.on()
	if !w.fresh().eligible() {
		t.Fatal("the repaired state did not restore priority")
	}
	r.broken()
	if !w.fresh().eligible() {
		t.Fatal("an unreadable state revoked a rush that was read successfully")
	}
}

func TestRushOutsideARepositoryIsForeign(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	dir := t.TempDir()
	w := &rushWatch{dir: dir, log: io.Discard}
	if state := w.fresh(); state.decision != pressure.RushOtherProject {
		t.Errorf("outside Git got rush decision %v, want a foreign project", state.decision)
	}
}

func TestRushOwnProjectEligibleOnReadError(t *testing.T) {
	fakeMachine(t)
	rush := fakeRush(t)
	rush.on()
	dir := newProject(t, "projectB")
	if got := (&rushWatch{dir: dir, log: io.Discard}).fresh(); got.decision != pressure.RushOtherProject {
		t.Fatalf("projectB: decision %v, want foreign", got.decision)
	}
	rush.broken()
	if got := (&rushWatch{dir: rush.dir, log: io.Discard}).fresh(); !got.eligible() {
		t.Fatalf("projectA after read error: decision %v, want eligible", got.decision)
	}
}

func TestRushAdmissionStartsRun(t *testing.T) {
	fakeMachine(t)
	rush := fakeRush(t)
	dir := newProject(t, "projectB")
	var run RushRun
	path := filepath.Join(t.TempDir(), "load.lock")
	out := receiveOutcome(t, startIn(t.Context(), dir, "build", path, "", "", 1, io.Discard, InRush(dir, &run)), 5*time.Second, "admission")
	releaseOutcome(t, out)
	if out.err != nil {
		t.Fatal(out.err)
	}
	rush.on()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if spans, err := run.Wait(ctx, dir, "next step", io.Discard, nil); err != nil || len(spans) != 0 {
		t.Fatalf("after admission the run waited again: waits %v, error %v", spans, err)
	}
}

// TestRushPollRate: the tasks of one process read the mode of their tree once
// a second while they wait, however many there are.
func TestRushPollRate(t *testing.T) {
	fakeMachine(t)
	resetRush(t, time.Second)
	if rushPoll != time.Second {
		t.Fatalf("rushPoll = %s", rushPoll)
	}
	now := time.Unix(1_000_000, 0)
	reads := 0
	oldNow, oldRead := rushNow, readRush
	rushNow = func() time.Time { return now }
	readRush = func(string, time.Time) (pressure.RushDecision, pressure.Rush, error) {
		reads++
		return pressure.RushInactive, pressure.Rush{}, nil
	}
	t.Cleanup(func() { rushNow, readRush = oldNow, oldRead })
	poll := func() {
		var wg sync.WaitGroup
		for range 200 {
			wg.Go(func() { (&rushWatch{dir: "/projectA", log: io.Discard}).now() })
		}
		wg.Wait()
	}
	for _, step := range []struct {
		pass time.Duration
		want int
	}{{0, 1}, {999 * time.Millisecond, 1}, {time.Millisecond, 2}, {500 * time.Millisecond, 2}, {500 * time.Millisecond, 3}} {
		now = now.Add(step.pass)
		poll()
		if reads != step.want {
			t.Fatalf("%d readings by %s; want %d", reads, now.UTC().Format("05.000"), step.want)
		}
	}
	(&rushWatch{dir: "/projectA", log: io.Discard}).fresh()
	if reads != 4 {
		t.Errorf("%d readings after a fresh one; want 4", reads)
	}
}

// TestRushWaitReadsOncePerPoll: a task behind a held lock reads the mode at
// its entry and no more within the poll, though it looks at the queue every
// 200ms.
func TestRushWaitReadsOncePerPoll(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	resetRush(t, time.Hour)
	var mu sync.Mutex
	reads := 0
	oldRead := readRush
	readRush = func(dir string, now time.Time) (pressure.RushDecision, pressure.Rush, error) {
		mu.Lock()
		reads++
		mu.Unlock()
		return oldRead(dir, now)
	}
	t.Cleanup(func() { readRush = oldRead })
	path := filepath.Join(t.TempDir(), "load.lock")
	holder := holdLock(t, path)
	defer releaseLock(t, holder)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	own := startIn(ctx, r.dir, "own", path, "", "", 2, io.Discard)
	notAdmitted(t, own, 900*time.Millisecond, "the task behind a held lock")
	cancelWaiting(t, cancel, own, "the task")
	if reads != 1 {
		t.Errorf("%d readings of the mode; want 1", reads)
	}
}

// TestRushAdmissionsRecord: the admission's record and its line name the rush
// and its ticket, not the project's past_load key, whose field stays the
// key's; the key does not lift the cap, and works as ever without the mode.
func TestRushAdmissionsRecord(t *testing.T) {
	busyCPU(t)
	r := fakeRush(t)
	common, err := pressure.RushCommonDir(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "load.lock")
	log := &testWriter{}
	admit := func(name string) admissionRecord {
		t.Helper()
		out := receiveOutcome(t, startIn(t.Context(), r.dir, name, path, "", pastLoadReason, 2, log), 5*time.Second, name)
		if out.err != nil {
			t.Fatal(out.err)
		}
		releaseOutcome(t, out)
		recs := admissions(t)
		return recs[len(recs)-1]
	}
	if rec := admit("key"); rec.PastLoad != pastLoadReason || rec.Rush != "" || rec.RushProject != "" || rec.RushTicket != "" || !rec.Priority {
		t.Errorf("admitted by the key = %+v", rec)
	}
	r.on()
	if rec := admit("rush"); rec.Verdict != "admitted" || rec.Rush != "pass" || rec.RushProject != common || rec.RushTicket != "proj-123" || rec.PastLoad != "" || !rec.Priority {
		t.Errorf("admitted in rush = %+v", rec)
	}
	for _, want := range []string{
		"graft: key: passed CPU load limit by --past-load (" + pastLoadReason + ")",
		"graft: rush: passed CPU load limit by rush (projectA, ticket proj-123)",
	} {
		if strings.Count(log.String(), want) != 1 {
			t.Errorf("log misses %q once:\n%s", want, log)
		}
	}
	if strings.Contains(log.String(), "graft: rush: passed CPU load limit by --past-load") {
		t.Errorf("the rush pass is also told as --past-load:\n%s", log)
	}
	admittedRecordAt(t, path, runningRecord(21, ""))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	over := startIn(ctx, r.dir, "over", path, "", pastLoadReason, 2, io.Discard)
	notAdmitted(t, over, 200*time.Millisecond, "a task over the cap with the key")
	cancelWaiting(t, cancel, over, "the task over the cap")
	recs := admissions(t)
	if last := recs[len(recs)-1]; last.Verdict != "refused" || last.Rush != "" || last.PastLoad != "" {
		t.Errorf("the task over the cap = %+v", last)
	}
}

func TestRushQueuedAfterEntryAdmittedDuringRush(t *testing.T) {
	fakeMachine(t)
	rush := fakeRush(t)
	dir := newProject(t, "projectB")
	load := filepath.Join(t.TempDir(), "load.lock")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var run RushRun
	if _, err := run.Wait(ctx, dir, "exec", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	reading, finish := blockRushQueueMeasure(t, ctx)
	log := &testWriter{}
	foreign := startIn(ctx, dir, "foreign", load, "", "", 2, log, InRush(dir, &run))
	awaitSignal(t, reading, "projectB measuring after entry")
	rush.on()
	close(finish)
	out := receiveOutcome(t, foreign, 4*time.Second, "projectB admitted during rush")
	defer releaseOutcome(t, out)
	if out.err != nil || out.adm.Waits[WhyRush] > 0 || strings.Contains(log.String(), "waits for the end of rush") {
		t.Fatalf("queued projectB waited for rush: error %v, waits %v, log %q", out.err, out.adm.Waits, log)
	}
	assertQueueEmpty(t, load)
}

func TestRushStartedRunContinuesBehindEarlierTicket(t *testing.T) {
	fakeMachine(t)
	rush := fakeRush(t)
	dir := newProject(t, "projectB")
	queue := t.TempDir()
	load, settle := filepath.Join(queue, "load.lock"), filepath.Join(queue, "load.settle.lock")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()

	// Exercise the admission API directly to make sure it cannot hold a
	// ticket for rush even when the caller has no completed entry check.
	reading, finish := blockRushQueueMeasure(t, ctx)
	var first, started RushRun
	front := startIn(ctx, dir, "foreign", load, settle, "", 2, io.Discard, InRush(dir, &first))
	awaitSignal(t, reading, "first ticket measuring")
	rush.on()
	started.Start()
	behind := startIn(ctx, dir, "started", load, settle, "", 2, io.Discard, InRush(dir, &started))
	awaitFiles(t, settle+".queue.*.lticket", 2)
	close(finish)

	head := receiveOutcome(t, front, 5*time.Second, "head of the queue admitted during rush")
	releaseOutcome(t, head)
	tail := receiveOutcome(t, behind, 5*time.Second, "started run admitted behind the head during rush")
	releaseOutcome(t, tail)
	if head.err != nil || tail.err != nil || head.adm.Waits[WhyRush] > 0 || tail.adm.Waits[WhyRush] > 0 {
		t.Fatalf("rush stalled the queue: first error %v, waits %v; second error %v, waits %v",
			head.err, head.adm.Waits, tail.err, tail.adm.Waits)
	}
	if !first.started.Load() {
		t.Error("queue admission did not mark the run started")
	}
	assertQueueEmpty(t, load)
	assertQueueEmpty(t, settle)
}

func blockRushQueueMeasure(t *testing.T, ctx context.Context) (<-chan struct{}, chan<- struct{}) {
	t.Helper()
	reading, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	factory := pressureMeterFactory
	pressureMeterFactory = func(root string) machineMeter {
		return &hookMeter{inner: factory(root), onRead: func(kind string, _ bool) {
			if kind == "projectA:foreign" {
				once.Do(func() {
					close(reading)
					select {
					case <-finish:
					case <-ctx.Done():
					}
				})
			}
		}}
	}
	t.Cleanup(func() { pressureMeterFactory = factory })
	return reading, finish
}
