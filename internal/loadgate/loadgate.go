// Package loadgate holds a heavy task back while the machine is busy: the
// laptop is shared, and builds and test runs started at once by several
// sessions drive the load, the disk and the swap past what anyone can work
// with.
package loadgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/gofrs/flock"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

const unlimitedPriorityBudget = time.Duration(1 << 62)

// queueMessageInterval controls how often a task waiting for the queue reports
// progress. A variable for the tests.
var queueMessageInterval = 24 * time.Hour

// waitsOn reports whether p is a deploy's priority, which waits for its
// admission as long as it takes.
func waitsOn(p *Priority) bool { return p != nil && !p.Unlimited }

// acquireQueued waits for ticket's turn and takes the lock. Every task keeps
// its ticket and waits as long as its context lasts; queueMessageInterval is
// only the interval between progress messages.
func acquireQueued(ctx context.Context, ticket *lock.Ticket, log io.Writer, quiet func() (bool, error)) (*lock.Lock, lock.FIFOWait, error) {
	return ticket.Acquire(ctx, queueMessageInterval, log, quiet)
}

// Why a heavy task waited, the keys of Waits.
const (
	// WhyQueue is the wait behind other heavy tasks for the queue's lock.
	WhyQueue = "queue"
	// WhyLoad, WhyIO, WhyWriteback and WhySwap are the waits for the load,
	// the IO pressure, the dirty and writeback memory and the swapping to
	// fall below their limits.
	WhyLoad      = "load"
	WhyIO        = "io"
	WhyWriteback = "writeback"
	WhySwap      = "swap"
	// WhySettle covers the admission interval and filling the runnable window.
	WhySettle = "settle"
	// WhyOutput is the wait out of the queue for the task's own messages to
	// be read.
	WhyOutput = "output"
	// WhyQuiet is the wait for the quiet mode akit's busy --quiet-until
	// sets to end.
	WhyQuiet = "quiet"
)

// Waits is how long a heavy task waited, by why.
type Waits map[string]time.Duration

// Admission is what a heavy task's admission saw: how long it waited, by
// why.
type Admission struct {
	RerunPriority bool
	// Resolve records the final outcome of a wait with DeferVerdict.
	// remote means confirmed host placement. A failure aborts both.
	Resolve   func(remote bool, failure error)
	Waits     Waits
	WaitSpans []stats.WaitSpan
	// QueueAt is the first instant the admission joined the load queue, if it did.
	QueueAt      time.Time
	WaitedBehind string
	AdmittedAt   time.Time
	// StepEnd leaves the mark the next step of the same check continues by.
	// It is called once the command ended, whatever its exit, and is nil for
	// a task that needs none.
	StepEnd func() error
}

// Waited reports whether admission waited for a busy machine or another
// queued task, excluding the time spent checking an available queue.
func (a Admission) Waited() bool {
	if a.WaitedBehind != "" {
		return true
	}
	for why, d := range a.Waits {
		if why != WhyQueue && d > 0 {
			return true
		}
	}
	return false
}

var pressureMeterFactory = func(root string) machineMeter { return pressure.NewMeter(root) }
var loadLockAcquired = func(string) {}
var loadLockBeforeRelease = func() {}
var loadLockRelease = func(lk *lock.Lock) error { return lk.Release() }

// queueJoining runs as a task joins the settle or load queue at path, after
// the check for what is ahead.
var queueJoining = func(string) {}

// Total is the whole wait.
func (w Waits) Total() time.Duration {
	var total time.Duration
	for _, d := range w {
		total += d
	}
	return total
}

// EnvQueueFirst gives the host's outer graft exec a place ahead of ordinary
// tickets for this command only.
const EnvQueueFirst = "GRAFT_QUEUE_FIRST"

// The environment of a deploy's priority is shared with its descendants.
const (
	// EnvPriority names what the heavy tasks run for.
	EnvPriority = "GRAFT_LOAD_PRIORITY"
	// EnvBudget is the base path for the deploy's .state and .lock files.
	EnvBudget = "GRAFT_LOAD_BUDGET"
	// EnvThen named what a task did once the budget was spent. It is read no
	// more: a task waits for its admission whatever the budget. graft still
	// sets it to ThenFail, which older grafts a deploy's script starts
	// require; another value is warned about.
	EnvThen = "GRAFT_LOAD_THEN"
	// ThenFail is the value of EnvThen graft sets.
	ThenFail = "fail"
)

// Priority is what a deploy gives its heavy tasks and those of grafts its
// script starts: they queue ahead of ordinary tickets and share one wait budget for
// the whole deploy, kept in Budget. The budget measures the deploy's wait: a
// task that spends it, or finds it spent, says so once and waits for its
// admission as before, neither refused nor started over the limit.
type Priority struct {
	For    string
	Budget string
	// Tests can refuse a budget lock or write while a task retains its debt.
	takeBudgetLock  *func(context.Context, *flock.Flock) error
	writeBudgetFile *func(string, []byte) error
	// Unlimited gives one admission queue priority without a shared wait
	// budget. Permission to pass CPU limits is separate.
	Unlimited bool
}

// Env is the priority as the variables its grafts read. EnvThen is for older
// grafts, which fail without it; this one ignores it.
func (p Priority) Env() map[string]string {
	return map[string]string{EnvPriority: p.For, EnvBudget: p.Budget, EnvThen: ThenFail}
}

// thenWarning warns once per process of a GRAFT_LOAD_THEN set to a value
// graft does not set itself.
var thenWarning sync.Once

// PriorityFromEnv prefers a deploy's priority and required budget over a
// request for queue ordering alone.
func PriorityFromEnv() (p Priority, ok bool, err error) {
	name := os.Getenv(EnvPriority)
	if name == "" {
		if reason := os.Getenv(EnvQueueFirst); reason != "" {
			return Priority{For: reason, Unlimited: true}, true, nil
		}
		return Priority{}, false, nil
	}
	budget := os.Getenv(EnvBudget)
	if budget == "" {
		return Priority{}, false, fmt.Errorf("%s=%s needs %s, the base path of its budget for waiting", EnvPriority, name, EnvBudget)
	}
	if then, set := os.LookupEnv(EnvThen); set && then != ThenFail {
		thenWarning.Do(func() {
			fmt.Fprintf(os.Stderr, "graft: warning: %s=%q is ignored: a deploy's task waits for its admission past its deploy.load_wait budget, never fails or starts over the limit for it\n", EnvThen, then)
		})
	}
	return Priority{For: name, Budget: budget}, true, nil
}

// NewBudget reserves a unique base path with the lock file and publishes
// the initial state atomically. The deploy removes both files when it ends.
func NewBudget(dir string, d time.Duration) (string, error) {
	if d < 0 {
		return "", fmt.Errorf("the budget for waiting must not be negative")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("the budget for waiting: %w", err)
	}
	f, err := os.CreateTemp(dir, "load-budget-*.lock")
	if err != nil {
		return "", fmt.Errorf("the budget for waiting: %w", err)
	}
	path := strings.TrimSuffix(f.Name(), ".lock")
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("the budget for waiting: %w", err)
	}
	state := budgetState{Total: int64(d), Remaining: int64(d), Intervals: budgetIntervals{}}
	if err := state.write(path, writeAtomic); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return path, nil
}

func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("creating atomic file for %s: %w", path, err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return fmt.Errorf("setting permissions on atomic file for %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("writing atomic file for %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("syncing atomic file for %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing atomic file for %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("renaming atomic file to %s: %w", path, err)
	}
	return nil
}

// The balance and the intervals it already covers must change together.
type budgetState struct {
	Total     int64           `json:"total"`
	Remaining int64           `json:"remaining"`
	Intervals budgetIntervals `json:"intervals"`
}

func (state budgetState) write(base string, write func(string, []byte) error) error {
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encoding budget state %s.state: %w", base, err)
	}
	if err := write(base+".state", data); err != nil {
		return fmt.Errorf("writing budget state %s.state: %w", base, err)
	}
	return nil
}

func readBudgetState(base string) (budgetState, error) {
	path := base + ".state"
	data, err := os.ReadFile(path)
	if err != nil {
		return budgetState{}, fmt.Errorf("reading budget state: %w", err)
	}
	// Missing amounts are invalid, even when the other amount is zero.
	state := budgetState{Total: -1, Remaining: -1}
	if err := json.Unmarshal(data, &state); err != nil {
		return budgetState{}, fmt.Errorf("budget state %s: %w", path, err)
	}
	if state.Remaining < 0 || state.Remaining > state.Total {
		return budgetState{}, fmt.Errorf("budget state %s: invalid total or remaining", path)
	}
	if state.Intervals == nil || len(state.Intervals) == 0 && state.Remaining != state.Total {
		return budgetState{}, fmt.Errorf("budget state %s: missing intervals", path)
	}
	for i, span := range state.Intervals {
		if span.To <= span.From || i > 0 && state.Intervals[i-1].To >= span.From {
			return budgetState{}, fmt.Errorf("budget state %s: invalid or unmerged interval %d", path, i)
		}
	}
	return state, nil
}

type budgetInterval struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

type budgetIntervals []budgetInterval

func (spans budgetIntervals) merge(next budgetInterval) budgetIntervals {
	spans = append(spans, next)
	slices.SortFunc(spans, func(a, b budgetInterval) int {
		if a.From < b.From {
			return -1
		}
		if a.From > b.From {
			return 1
		}
		return 0
	})
	merged := spans[:0]
	for _, span := range spans {
		if len(merged) == 0 {
			merged = append(merged, span)
			continue
		}
		last := &merged[len(merged)-1]
		if span.From <= last.To {
			if span.To > last.To {
				last.To = span.To
			}
		} else {
			merged = append(merged, span)
		}
	}
	return merged
}

const budgetIntervalLimit = 64

func distance(high, low int64) uint64 {
	return uint64(high) - uint64(low)
}

func (spans budgetIntervals) compact() (budgetIntervals, time.Duration) {
	var charged uint64
	for len(spans) > budgetIntervalLimit {
		mergeAt := 0
		minGap := distance(spans[1].From, spans[0].To)
		for i := 1; i+1 < len(spans); i++ {
			gap := distance(spans[i+1].From, spans[i].To)
			if gap < minGap {
				mergeAt, minGap = i, gap
			}
		}
		gap := distance(spans[mergeAt+1].From, spans[mergeAt].To)
		charged += gap
		spans[mergeAt].To = spans[mergeAt+1].To
		spans = append(spans[:mergeAt+1], spans[mergeAt+2:]...)
	}
	return spans, saturatedDuration(charged)
}

func saturatedDuration(n uint64) time.Duration {
	if n > uint64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(n)
}

func (spans budgetIntervals) uncovered(from, to int64) time.Duration {
	var uncovered uint64
	cursor := from
	for _, span := range spans {
		lo := max(span.From, from)
		hi := min(span.To, to)
		if hi <= cursor || hi <= lo {
			continue
		}
		if lo > cursor {
			uncovered += distance(lo, cursor)
		}
		if hi > cursor {
			cursor = hi
		}
	}
	if cursor < to {
		uncovered += distance(to, cursor)
	}
	return saturatedDuration(uncovered)
}

func wallClockMovedBack(spans budgetIntervals, toNS int64, observedAt time.Time) bool {
	if len(spans) == 0 {
		return false
	}
	latest := spans[len(spans)-1].To
	if !atLeastDistance(latest, toNS, uint64(time.Minute)) {
		return false
	}
	// Require the measured end to be close to the current clock so delayed
	// out-of-order writes keep their intervals instead of looking like a jump.
	now := observedAt.UnixNano()
	if now >= toNS {
		return distance(now, toNS) < uint64(time.Minute)
	}
	return distance(toNS, now) < uint64(time.Minute)
}

func atLeastDistance(high, low int64, threshold uint64) bool {
	return high > low && distance(high, low) >= threshold
}

func (state *budgetState) spend(from, to int64) {
	if to <= from {
		return
	}
	spans := state.Intervals
	if wallClockMovedBack(spans, to, time.Now()) {
		spans = nil // The wall clock moved backwards; begin a fresh accounting epoch.
	}
	state.Remaining = max(0, state.Remaining-int64(spans.uncovered(from, to)))
	var compressed time.Duration
	state.Intervals, compressed = spans.merge(budgetInterval{From: from, To: to}).compact()
	state.Remaining = max(0, state.Remaining-int64(compressed))
}

// updateBudget reads the balance and commits all outstanding waits in one
// rename. A failed write leaves them all owed. Once committed, even a failed
// unlock must not put them back.
func (m *machine) updateBudget(ctx context.Context, p *Priority) (left time.Duration, err error) {
	takeLock := lockBudget
	if p.takeBudgetLock != nil {
		takeLock = *p.takeBudgetLock
	}
	fl := flock.New(p.Budget + ".lock")
	if err := takeLock(ctx, fl); err != nil {
		return 0, fmt.Errorf("locking the budget for waiting %s: %w", p.Budget, err)
	}
	defer func() { err = errors.Join(err, fl.Unlock()) }()
	state, err := readBudgetState(p.Budget)
	if err != nil {
		return 0, err
	}
	m.budgetTotal = time.Duration(state.Total)
	before := state.Remaining
	if len(m.owed) == 0 {
		return time.Duration(before), nil
	}
	for _, w := range m.owed {
		state.spend(w[0].UnixNano(), w[1].UnixNano())
	}
	write := writeAtomic
	if p.writeBudgetFile != nil {
		write = *p.writeBudgetFile
	}
	if err := state.write(p.Budget, write); err != nil {
		return 0, err
	}
	m.owed = nil
	if before > 0 && state.Remaining == 0 {
		m.exhaustedBudget = true
	}
	return time.Duration(state.Remaining), nil
}

func lockBudget(ctx context.Context, fl *flock.Flock) error {
	return lockBudgetWithTry(ctx, fl, fl.TryLock)
}

func lockBudgetWithTry(ctx context.Context, fl *flock.Flock, tryLock func() (bool, error)) error {
	return lockBudgetWithTryFor(ctx, fl, guardWait, tryLock)
}

func lockBudgetWithTryFor(ctx context.Context, fl *flock.Flock, wait time.Duration, tryLock func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, err := tryLock()
		if err != nil {
			return fmt.Errorf("locking the budget for waiting %s: %w", fl.Path(), err)
		}
		if ok {
			return nil
		}
		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Wait admits a heavy task and returns how long it waited and why, and the
// release the task calls when it ends. Tasks queue under lockPath while
// measuring the machine and publishing the time of admission.
// A priority task uses the same FIFO queue and spends its shared wait budget.
//
// kind is the task's kind as the stats profile names it.
func Wait(ctx context.Context, name, kind string, p *Priority, l userconfig.MachineLoad, lockPath string, log io.Writer, pastLoad string, opts ...Option) (Admission, func() error, error) {
	return WaitWithSettle(ctx, name, kind, p, l, lockPath, "", 0, log, pastLoad, opts...)
}

// Option changes how Wait admits a task.
type Option func(*machine)

// ForPlacement associates every poll and terminal decision with its caller.
func ForPlacement(p stats.Placement) Option {
	return func(m *machine) { m.placement = p }
}

// costFactor and costCap turn the forecast of a task's core seconds into how
// much later than it came its ticket queues. The cap is what keeps a dear task
// from starving: none that joins an hour after it goes first.
const (
	costFactor = 10
	costCap    = time.Hour
)

// ByCost queues an ordinary task by its cost: the ticket goes behind those
// that join while its delay lasts. When the machine takes the head is decided
// as ever, by its load.
func ByCost(f stats.CostForecast) Option {
	return func(m *machine) {
		m.forecast = f
		m.delay = min(costCap, time.Duration(f.CoreS*costFactor*float64(time.Second)))
	}
}

// DeferVerdict ties successive waits for the same step to one FIFO place
// and one final verdict. Reuse the option only after the previous wait and
// its release have finished. Call the last Admission.Resolve once.
func DeferVerdict() Option {
	d := &deferredAdmission{tickets: make(map[string]*lock.Ticket)}
	return func(m *machine) { m.deferred = d }
}

// WaitWithSettle admits a heavy task and, when settleLockPath is set,
// serializes tasks that requested their own settling period on that lock.
func WaitWithSettle(ctx context.Context, name, kind string, p *Priority, l userconfig.MachineLoad, lockPath, settleLockPath string, settleDuration time.Duration, log io.Writer, pastLoad string, opts ...Option) (admission Admission, release func() error, retErr error) {
	m := newMachine(l, log, name, kind)
	for _, opt := range opts {
		opt(m)
	}
	return waitWithMachine(ctx, p, lockPath, settleLockPath, settleDuration, log, pastLoad, m)
}

// waitWithMachine admits a task using m. Keeping machine construction outside
// this function lets tests supply a deterministic clock and sleep.
func waitWithMachine(ctx context.Context, p *Priority, lockPath, settleLockPath string, settleDuration time.Duration, log io.Writer, pastLoad string, m *machine) (admission Admission, release func() error, retErr error) {
	if pastLoad != "" {
		m.pastLoad = pastLoad
		if p == nil {
			p = &Priority{For: "graft " + m.name, Unlimited: true}
		}
	}
	apart, together := m.logApart(log)
	defer together()
	log = apart
	m.rushState = m.rush.fresh()
	defer func() {
		if retErr == nil {
			admission.StepEnd = m.stepEnd(lockPath)
		}
		if m.deferred != nil {
			m.deferred.finish(m, &admission, m.inPriority(p), retErr)
			return
		}
		if retErr != nil {
			m.recordRefused(retErr.Error(), admission, m.inPriority(p))
		} else {
			m.recordAdmitted(admission, m.inPriority(p))
		}
	}()
	// A rerun and a settling period have queues of their own to keep.
	if m.l.Continue != nil && m.stepAfter != "" && lockPath != "" && !m.rerun && settleLockPath == "" {
		adm, done, err := m.passQueue(ctx, p, lockPath)
		if err == nil {
			return adm, done, nil
		}
		fmt.Fprintf(m.log, "graft: %s: does not continue the previous step, joins the queue: %v\n", m.name, err)
	}
	wait := func(ctx context.Context, priority *Priority) (Admission, func() error, error) {
		return m.waitForSeat(ctx, priority, lockPath, settleLockPath, settleDuration, log)
	}
	if m.rerun && pastLoad == "" {
		return m.waitRerun(ctx, p, wait)
	}
	return wait(ctx, p)
}

func (m *machine) waitForSeat(ctx context.Context, p *Priority, lockPath, settleLockPath string, settleDuration time.Duration, log io.Writer) (Admission, func() error, error) {
	holder := "graft " + m.name + " (starting a heavy task)"
	if m.rerun {
		holder = "graft " + m.name + " (rerun)"
	}
	priority := waitsOn(p)
	var guardWaits *lock.GuardWaits
	if priority {
		guardWaits = &m.guardWaits
	}
	s := &seat{holder: holder, priority: p != nil, rush: m.rush, waitsOn: priority, guardWaits: guardWaits, log: log, settlePath: settleLockPath, loadPath: lockPath, delay: m.delay}
	m.readEntryBudget(ctx, p)
	behind, start, err := acquireSettle(ctx, m, p, s, settleDuration, holder, log)
	if err != nil {
		payCtx := context.WithoutCancel(ctx)
		_, _, payErr := m.payOwed(payCtx, p, false)
		if payErr != nil {
			m.dropUnpaidOwed(p, payErr)
		}
		return m.admission(), released, err
	}
	if p != nil && behind != "" {
		m.spendWait(ctx, p, start, time.Now())
	}
	return waitQueued(ctx, m, p, s, settleDuration, start, behind, log)
}

// guardWait bounds how long a priority task waits for the guard of a queue
// at its admission boundary, with the locks held: a task holds the guard for
// a directory read and a ticket file's write, milliseconds, so a second is
// far beyond a held guard on a loaded disk. Past it the task gives the locks
// up, keeps its tickets and tries again, as when a ticket went ahead of it.
const guardWait = time.Second

func (m *machine) joinFIFO(ctx context.Context, s *seat, path, holder string, log io.Writer) (*lock.Ticket, error) {
	var waits *lock.GuardWaits
	if s.waitsOn {
		waits = &m.guardWaits
	}
	delay := s.delay
	if path != s.loadPath {
		delay = 0
	}
	return m.joinTicket(ctx, path, holder, s.first(), delay, log, waits)
}

// acquireSettle queues for the settle lock and waits for its turn: its
// ticket heads the queue and no settling period holds the lock. It gives the
// lock up then and the seat keeps the ticket until the admission: the seat
// takes the settle lock only beside the load lock, never while it waits in
// the load queue.
func acquireSettle(ctx context.Context, m *machine, p *Priority, s *seat, settleDuration time.Duration, holder string, log io.Writer) (string, time.Time, error) {
	start := time.Now()
	if s.settlePath == "" || settleDuration <= 0 {
		return "", start, nil
	}
	queueJoining(s.settlePath)
	ticket, err := m.joinFIFO(ctx, s, s.settlePath, holder+" with settle", log)
	if err != nil {
		return "", start, err
	}
	settleLock, w, err := m.waitTurn(ctx, p, s, ticket, s.settlePath, start, nil)
	// The wait counts as the queue whether the turn came or not.
	if behind := w.Behind; behind != "" {
		m.addWait(WhyQueue, start, time.Now())
		m.waitedBehind = behind
		m.lastWaitText = "queued behind " + behind
	}
	if err != nil {
		return w.Behind, start, errors.Join(err, ticket.Leave())
	}
	if err := settleLock.Release(); err != nil {
		return w.Behind, start, errors.Join(err, ticket.Leave())
	}
	s.settleTicket = ticket
	return w.Behind, start, nil
}

// waitTurn waits until ticket heads the queue of the lock at path and the
// lock is free, and takes the lock; the ticket stays queued. A priority task
// waits as long as it takes: when its deploy's budget runs out meanwhile, or
// is out already and the lock is not free, it says so once and waits on with
// the same ticket, its wait counted from start.
func (m *machine) waitTurn(ctx context.Context, p *Priority, s *seat, ticket *lock.Ticket, path string, start time.Time, quiet func() (bool, error)) (*lock.Lock, lock.FIFOWait, error) {
	left, known, err := m.payOwed(ctx, p, len(m.guardWaits) > 0)
	if known && left <= 0 {
		lk, ok, err := ticket.TryAcquire(ctx)
		if err != nil || ok {
			return lk, lock.FIFOWait{}, err
		}
		m.noteTurnWait(ctx, ticket, path, lock.FIFOWait{})
		m.noteSpent(ctx, p)
	}
	waitCtx, cancel := untilSpent(ctx, left, known)
	defer cancel()
	lk, w, err := s.acquire(waitCtx, ticket, quiet)
	if !boundedWaitEnded(ctx, err) {
		return lk, w, err
	}
	m.noteTurnWait(ctx, ticket, path, w)
	m.spendWait(ctx, p, start, time.Now())
	lk, more, err := s.acquire(ctx, ticket, quiet)
	if w.Behind == "" {
		w.Behind = more.Behind
	}
	w.Quiet += more.Quiet
	return lk, w, err
}

// noteTurnWait names what the wait w of ticket for the lock at path was
// behind, as the last wait of the task: quiet mode, the holder of the lock,
// as on main, or the ticket ahead.
func (m *machine) noteTurnWait(ctx context.Context, ticket *lock.Ticket, path string, w lock.FIFOWait) {
	switch {
	case w.Quiet > 0:
		m.lastWaitText = "quiet mode kept this task waiting"
		return
	case m.noteQueueHolder(path):
		return
	case w.Behind != "":
		m.waitedBehind = w.Behind
		m.lastWaitText = "queued behind " + w.Behind
		return
	}
	aheadCtx, cancel := context.WithTimeout(ctx, guardWait)
	defer cancel()
	ahead, err := ticket.AheadOf(aheadCtx)
	switch {
	case err != nil:
		m.lastWaitText = queueUnread(err)
	case len(ahead) > 0:
		m.waitedBehind = ahead[0]
		m.lastWaitText = "queued behind " + ahead[0]
	default:
		m.lastWaitText = "queued in the FIFO lock"
	}
}

// queueUnread names a wait in a FIFO queue the task could not read, with
// why, as its last wait.
func queueUnread(err error) string {
	return fmt.Sprintf("queued in the FIFO lock, its queue not read: %v", err)
}

// boundedWaitEnded reports whether err ended a wait bounded by a deadline of
// its own, the budget left or guardWait, while the task's context, ctx, goes
// on.
func boundedWaitEnded(ctx context.Context, err error) bool {
	return err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
}

// untilSpent bounds ctx by left, the budget left, when it is known and not
// spent: the end of the context tells the wait the budget ran out.
func untilSpent(ctx context.Context, left time.Duration, known bool) (context.Context, context.CancelFunc) {
	if !known || left <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, left)
}

func queuedFailure(ctx context.Context, m *machine, p *Priority, behind string, err error, s *seat) (Admission, func() error, error) {
	adm := m.behind(behind)
	adm.QueueAt = s.loadQueueAt
	closeErr := s.close()
	_, _, payErr := m.payOwed(context.WithoutCancel(ctx), p, false)
	if payErr != nil {
		m.dropUnpaidOwed(p, payErr)
	}
	return adm, released, errors.Join(err, closeErr)
}

func admitQueued(ctx context.Context, m *machine, p *Priority, s *seat, behind string) (Admission, func() error, error) {
	m.seat = s
	if s.loadTicket != nil {
		if err := s.loadTicket.SetQueueState(ctx, m.queueState("")); err != nil && queueStateWriteWarning.CompareAndSwap(false, true) {
			fmt.Fprintf(m.warnings(), "graft: load queue state not recorded: %v\n", err)
		}
	}
	err := m.admit(ctx, p, s.loadPath)
	m.seat = nil
	if err != nil {
		return Admission{}, nil, err
	}
	adm := m.behind(behind)
	adm.AdmittedAt = m.now()
	m.admissionPriority = m.inPriority(p)
	release, err := m.publishAdmission(s.loadPath, adm.AdmittedAt)
	if err != nil {
		return Admission{}, nil, err
	}
	m.countFromAdmission(ctx, s.loadPath)
	loadLockBeforeRelease()
	return adm, release, nil
}

// acquireLoadQueue queues for the load lock and takes it; the seat keeps the
// ticket until the admission, and the lock once it is taken.
func acquireLoadQueue(ctx context.Context, m *machine, p *Priority, s *seat, start time.Time, behind string, log io.Writer) (string, bool, error) {
	lockPath := s.loadPath
	quiet, err := quietMode()
	if err != nil {
		return behind, false, err
	}
	s.quiet = quiet
	queueJoining(lockPath)
	queueAt := time.Now()
	ticket, err := m.joinFIFO(ctx, s, lockPath, s.holder, log)
	if err == nil && s.loadQueueAt.IsZero() {
		s.loadQueueAt = queueAt
	}
	var lk *lock.Lock
	var w lock.FIFOWait
	if err == nil {
		s.loadTicket = ticket
		lk, w, err = m.waitTurn(ctx, p, s, ticket, lockPath, start, quiet)
	}
	behind, queueWaited := m.loadQueueResult(start, behind, w)
	if lk != nil {
		s.loadLock = lk
		loadLockAcquired(lockPath)
	}
	if lk == nil {
		queueWaited = false
	}
	return behind, queueWaited, err
}

// loadQueueResult counts the wait in the load queue, w, as the queue or quiet
// mode: when the lock came, and when the wait ended without it too.
func (m *machine) loadQueueResult(start time.Time, behind string, w lock.FIFOWait) (string, bool) {
	queueWaited := w.Behind != "" || w.Quiet > 0
	if queueWaited {
		now := time.Now()
		waited := now.Sub(start)
		quietWait := min(w.Quiet, waited)
		queueWait := max(0, waited-m.waits[WhyQuiet]-quietWait-m.waits[WhyQueue])
		from := now.Add(-quietWait - queueWait)
		m.addWait(WhyQueue, from, from.Add(queueWait))
		m.addWait(WhyQuiet, from.Add(queueWait), now)
	}
	if w.Behind != "" {
		behind = w.Behind
	}
	if w.Quiet > 0 {
		m.lastWaitText = "quiet mode kept this task waiting"
	} else if w.Behind != "" {
		m.waitedBehind = w.Behind
		m.lastWaitText = "queued behind " + w.Behind
	}
	return behind, queueWaited
}

func waitQueued(ctx context.Context, m *machine, p *Priority, s *seat, settleDuration time.Duration, start time.Time, behind string, log io.Writer) (Admission, func() error, error) {
	behind, queueWaited, err := acquireLoadQueue(ctx, m, p, s, start, behind, log)
	if err != nil {
		return queuedFailure(ctx, m, p, behind, err, s)
	}
	if p != nil && queueWaited {
		// Counted once the load lock is given up: the budget's own lock is
		// never waited for with the load lock held.
		m.owe(start, time.Now())
	}
	adm, releaseFn, err := admitQueued(ctx, m, p, s, behind)
	if err != nil {
		return queuedFailure(ctx, m, p, behind, err, s)
	}
	switch {
	case m.rushPass:
		fmt.Fprintf(log, "graft: %s: passed CPU load limit by rush (%s)\n", m.name, m.rushState.note())
	case m.rerunPriority && m.passesCPU():
		fmt.Fprintf(log, "graft: %s: passed CPU load limit by rerun priority\n", m.name)
	case m.passesCPU():
		fmt.Fprintf(log, "graft: %s: passed CPU load limit by --past-load (%s)\n", m.name, m.pastLoad)
	}
	// The admission left both queues and holds both locks: the load lock is
	// handed over now, the settle lock after the settling period.
	lk := s.loadLock
	s.loadLock = nil
	settleLock := s.settleLock
	s.settleLock = nil
	if err := loadLockRelease(lk); err != nil {
		var settleErr error
		if settleLock != nil {
			settleErr = settleLock.Release()
		}
		return queuedFailure(ctx, m, p, behind, errors.Join(err, releaseFn(), settleErr), s)
	}
	// The wait the admission ended goes to the budget, now the load lock is
	// given up; a budget that ran out in it is told as the task starts. A
	// task that waited for nothing does not tell a budget spent before it.
	m.starting = true
	m.payAtStart(ctx, p)
	if p != nil && len(m.owed) > 0 {
		// Not counted now, its lock held: the task tries again as it ends,
		// so the wait is not lost.
		releaseFn = m.payOnRelease(ctx, p, releaseFn)
	}
	s.rush.admitted()
	adm.QueueAt = s.loadQueueAt
	if settleLock != nil {
		settleRelease := settle(settleLock, settleDuration)
		return adm, func() error { return errors.Join(releaseFn(), settleRelease()) }, nil
	}
	return adm, releaseFn, nil
}

// admit waits for the machine and the minimum interval between admissions.
// A priority task spends its budget as it waits and waits on past it.
// The time between two readings goes to what the first of
// them found busy, the first reading's own to what it found. With a seat,
// the task gives its queue locks up for each pause and takes them back before
// the next reading, and is admitted only while its tickets head their queues:
// a priority ticket that joined ahead of it goes first.
func (m *machine) admit(ctx context.Context, p *Priority, lockPath string) error {
	m.admissionPriority = m.inPriority(p)
	start, mark := m.now(), m.now()
	spent := start
	var said time.Time
	waited := false
	var why string
	// A seat comes with the load lock only: the settle lock is taken beside it.
	if err := m.resumeSeat(ctx, p, &mark, ""); err != nil {
		return err
	}
	for {
		b, err := m.measure(ctx, !waited, lockPath)
		now := m.now()
		if why == "" {
			why = b.why
		}
		if why != "" {
			m.addWait(why, mark, now)
		}
		mark, why = now, b.why
		if err != nil {
			return err
		}
		if p != nil && waited {
			spent = m.oweSince(spent)
		}
		if b.why == "" && m.rush.fresh().movedFrom(m.rushState) {
			// Judged by a mode that is over, or before one that began.
			waited = true
			continue
		}
		if b.why == "" {
			aside, err := m.stepAside(ctx, p, &mark)
			if err != nil {
				return err
			}
			if aside {
				waited = true
				continue
			}
			yielded, err := m.yieldToPriority(ctx, p, &mark)
			if err != nil {
				return err
			}
			if yielded {
				waited = true
				continue
			}
			if waited {
				fmt.Fprintf(m.log, "graft: %s: runnable %g, starting after %s\n", m.name, m.runnable, m.now().Sub(start).Round(time.Second))
			}
			return nil
		}

		m.recordWait(ctx, b, m.inPriority(p))
		m.lastWaitText = b.text
		waited = true
		if p != nil {
			spent = m.oweSince(spent)
		}
		m.waits[b.why] += 0
		why = b.why
		if m.now().Sub(said) >= time.Minute {
			fmt.Fprintf(m.log, "graft: %s: %s, waiting\n", m.name, b.text)
			said = m.now()
		}
		if err := m.pauseInQueue(ctx, b, p, &mark, why); err != nil {
			return err
		}
	}
}

// pauseInQueue waits a poll after the busy reading b, with the seat's locks
// given up for the pause and taken back after it. The wait owed to a
// priority task's budget is counted once the locks are given up.
func (m *machine) pauseInQueue(ctx context.Context, b busyness, p *Priority, mark *time.Time, why string) error {
	pause := m.waitPause(ctx, b)
	if m.seat != nil {
		if err := m.seat.yield(); err != nil {
			return err
		}
	}
	m.payOwedWarned(ctx, p, true)
	if err := m.pauseAndSample(ctx, pause); err != nil {
		if why != "" {
			m.addWait(why, *mark, m.now())
		}
		return err
	}
	return m.resumeSeat(ctx, p, mark, why)
}

// yieldToPriority returns true to measure again if another ticket went
// first or the reading expired before we could leave the queues.
// A priority task holds the locks for at most guardWait while waiting
// for a queue guard. After that it gives up the locks, keeps its tickets
// and takes the locks back to read again.
func (m *machine) yieldToPriority(ctx context.Context, p *Priority, mark *time.Time) (bool, error) {
	if m.seat == nil {
		return false, nil
	}
	admitCtx, cancel := ctx, context.CancelFunc(func() {})
	if p != nil {
		admitCtx, cancel = context.WithTimeout(ctx, guardWait)
	}
	// Writing the window and waiting for either guard may take seconds.
	// Check under the last guard, immediately before removing any ticket.
	stale := false
	admitted, err := m.seat.admitHere(admitCtx, func() (bool, error) {
		if len(m.window.Samples) == 0 {
			return true, nil
		}
		now, err := m.bootNow()
		if err != nil {
			return false, err
		}
		stale = !m.window.current(now)
		return !stale, nil
	})
	cancel()
	guardHeld := p != nil && boundedWaitEnded(ctx, err)
	if guardHeld {
		m.lastWaitText = fmt.Sprintf("a queue guard stayed held over %s", guardWait)
		err = nil
	}
	if err != nil || admitted {
		return false, err
	}
	if stale {
		m.lastWaitText = "machine measurements expired before admission"
	} else if !guardHeld {
		fmt.Fprintf(m.log, "graft: %s: a task queued ahead of this one, letting it start first\n", m.name)
	}
	if err := m.seat.yield(); err != nil {
		return false, err
	}
	return true, m.resumeSeat(ctx, p, mark, "")
}

func (m *machine) measure(ctx context.Context, fresh bool, lockPath string) (busyness, error) {
	// A poll that ends before busy records no decision of an earlier one.
	m.decision = admissionDecision{}
	m.readRushState(ctx)
	b, err := m.busy(ctx, fresh)
	if err != nil {
		return m.finishSkippedLoadAvg(b, err)
	}
	return m.checkAdmission(lockPath, b)
}

// checkAdmission is shared by the queue head and the placement probe.
// Only the queue head can publish a new timestamp, under the load lock.
func (m *machine) checkAdmission(lockPath string, b busyness) (busyness, error) {
	var err error
	if lockPath != "" {
		b, err = m.checkInterval(lockPath, b)
		if err == nil && b.why == "" && !m.passesCPU() && m.runnableLimit > 0 {
			switch {
			case !m.runnableKnown:
				b = busyness{why: WhyLoad, text: "runnable is unknown", key: reasonRunnableUnknown}
			case !m.avg1Known:
				b = busyness{why: WhyLoad, text: "load average 1m is unknown", key: reasonLA1Unknown}
			}
		}
		// Priority can lift CPU limits but cannot shorten a sampling window:
		// only the measured load can.
		if err == nil && b.why == "" {
			b = m.checkWindow(lockPath)
		}
		if err == nil && !m.admissionPriority && (b.why == WhyLoad || b.why == WhySettle) {
			b, err = m.namePriorityWait(lockPath, b)
		}
	}
	return m.finishSkippedLoadAvg(b, err)
}

func (m *machine) finishSkippedLoadAvg(b busyness, err error) (busyness, error) {
	if m.skippedLoadAvg {
		m.skipLoadAvg(b.key == reasonLA1Unknown && err == nil)
		m.skippedLoadAvg = false
	}
	return b, err
}

// namePriorityWait adds the live priority admissions behind an ordinary
// task's load or interval wait.
func (m *machine) namePriorityWait(lockPath string, b busyness) (busyness, error) {
	names, err := priorityAdmissionNames(lockPath)
	if err != nil || len(names) == 0 {
		return b, err
	}
	b.text += "; priority admissions running: " + strings.Join(names, ", ")
	return b, nil
}

func priorityAdmissionNames(lockPath string) ([]string, error) {
	type group map[string]int
	byPastLoad := map[string]group{}
	add := func(task, pastLoad string) {
		if task == "" {
			task = "unknown task"
		}
		pastLoad = strings.TrimPrefix(pastLoad, ".graft.yaml past_load: ")
		if byPastLoad[pastLoad] == nil {
			byPastLoad[pastLoad] = group{}
		}
		byPastLoad[pastLoad][task]++
	}
	active, err := liveAdmissions(lockPath)
	if err != nil {
		return nil, err
	}
	for _, a := range active {
		if a.Priority {
			add(a.Task, a.PastLoad)
		}
	}
	pastLoads := slices.Sorted(maps.Keys(byPastLoad))
	names := make([]string, 0, len(pastLoads))
	for _, pastLoad := range pastLoads {
		group := byPastLoad[pastLoad]
		tasks := slices.Sorted(maps.Keys(group))
		labels := make([]string, 0, len(tasks))
		for _, task := range tasks {
			label := task
			if group[task] > 1 {
				label += fmt.Sprintf(" ×%d", group[task])
			}
			labels = append(labels, label)
		}
		label := strings.Join(labels, ", ")
		if pastLoad != "" {
			label += " (past_load: " + pastLoad + ")"
		}
		names = append(names, label)
	}
	return names, nil
}

// readEntryBudget reads the budget a priority task finds as it enters, before
// it spends any: the budget on entry its note of a spent budget names.
func (m *machine) readEntryBudget(ctx context.Context, p *Priority) {
	left, known, err := m.payOwed(ctx, p, false)
	if err != nil {
		// payOwed retains the error so a later payment or final drop can
		// report it without making budget I/O part of admission.
		return
	}
	if known {
		m.priorityBudget, m.entryBudgetKnown = left, true
	}
}

// payOnRelease has release count to the budget, after it releases, the wait
// the task owes still: its lock is waited for no longer than guardWait, and
// a failure is warned about only.
func (m *machine) payOnRelease(ctx context.Context, p *Priority, release func() error) func() error {
	ctx = context.WithoutCancel(ctx)
	return func() error {
		err := release()
		_, _, payErr := m.payOwed(ctx, p, false)
		if payErr != nil {
			m.dropUnpaidOwed(p, payErr)
		}
		return err
	}
}

// spendWait takes the wait [from, to] from a priority task's budget and
// tells, once, when the budget is spent; a wait it could not count stays
// owed. It is called with no lock of the seat held.
func (m *machine) spendWait(ctx context.Context, p *Priority, from, to time.Time) {
	if p == nil {
		return
	}
	m.owe(from, to)
	m.payOwedWarned(ctx, p, true)
}

// payAtStart counts the wait the admission ended and tells when the budget
// is spent if this task actually waited, including a wait already paid before
// the admission boundary.
func (m *machine) payAtStart(ctx context.Context, p *Priority) {
	tell := len(m.guardWaits) > 0 || len(m.owed) > 0 || m.waitedBehind != "" || m.waits[WhyQueue] > 0 || m.waits[WhyQuiet] > 0
	_, _, err := m.payOwed(ctx, p, tell)
	if err != nil && len(m.owed) == 0 {
		// A failed payment can leave no live debt when the wait was recorded
		// in admission spans but its first budget write failed. Keep those
		// intervals through release; the budget's interval union makes a
		// retry safe if any part was already counted.
		for _, span := range m.waitSpans {
			m.owe(span.Start, span.End)
		}
		if len(m.owed) == 0 && (tell || m.waitObserved) {
			m.owe(m.admissionStart, time.Now())
		}
		if len(m.owed) == 0 {
			m.warnBudget(ctx, err)
		}
	}
}

// oweSince owes the wait from since to now to the budget and returns now.
func (m *machine) oweSince(since time.Time) time.Time {
	now := m.now()
	m.owe(since, now)
	return now
}

// owe keeps the wait [from, to] for the budget: a wait counted with the load
// lock held is paid by payOwed once the lock is given up, so the budget's own
// lock is never waited for with the load lock held.
func (m *machine) owe(from, to time.Time) {
	if !to.After(from) {
		return
	}
	m.waitObserved = true
	if n := len(m.owed); n > 0 && !from.After(m.owed[n-1][1]) && !from.Before(m.owed[n-1][0]) {
		// It goes on from the last wait owed: one wait.
		if to.After(m.owed[n-1][1]) {
			m.owed[n-1][1] = to
		}
		return
	}
	m.owed = append(m.owed, [2]time.Time{from, to})
}

// payOwedWarned pays the waits owed to a priority task's budget, as payOwed,
// and warns, once, of a budget it could not count: the task waits for its
// admission all the same.
func (m *machine) payOwedWarned(ctx context.Context, p *Priority, tell bool) {
	_, _, err := m.payOwed(ctx, p, tell)
	if err != nil && len(m.owed) == 0 {
		m.warnBudget(ctx, err)
	}
}

// dropUnpaidOwed reports and drops a debt after its final payment attempt.
// Debt stays in memory between the admission and release attempts only.
func (m *machine) dropUnpaidOwed(p *Priority, cause error) {
	if !waitsOn(p) || len(m.owed) == 0 {
		return
	}
	var unpaid time.Duration
	for _, interval := range m.owed {
		part := uint64(interval[1].Sub(interval[0]))
		total := uint64(max(unpaid, 0))
		if ^uint64(0)-total < part {
			unpaid = time.Duration(1<<63 - 1)
		} else {
			unpaid = saturatedDuration(total + part)
		}
	}
	if !m.budgetWarned {
		m.budgetWarned = true
		fmt.Fprintf(m.log, "graft: %s: warning: deploy.load_wait budget did not count %s of waiting after payment attempts failed; the wait budget debt is being dropped: %v\n", m.name, unpaid, cause)
	}
	m.owed = nil
	m.guardWaits = nil
	m.budgetPaymentErr = nil
}

// payOwed takes the waits owed from a priority task's budget and returns what
// is left of it; known is false without a priority or when the budget could
// not be counted, with err then. A wait it could not count stays owed for
// the next payment. tell says, once, that the budget is spent.
func (m *machine) payOwed(ctx context.Context, p *Priority, tell bool) (left time.Duration, known bool, err error) {
	if !waitsOn(p) {
		m.owed = nil
		return unlimitedPriorityBudget, p != nil, nil
	}
	if len(m.guardWaits) > 0 {
		if m.lastWaitText == "" {
			m.lastWaitText = "a queue guard stayed held"
		}
		for _, w := range m.guardWaits {
			m.owe(w[0], w[1])
		}
		m.guardWaits = nil
	}
	left, err = m.updateBudget(ctx, p)
	if err != nil {
		m.budgetPaymentErr = errors.Join(m.budgetPaymentErr, err)
		return 0, false, err
	}
	if m.starting {
		m.warnDeferredBudgetPayment(ctx)
	}
	if tell && left <= 0 {
		m.noteSpent(ctx, p)
	}
	return left, true, nil
}

// warnBudget warns, once per task, that its budget could not be counted: the
// budget only measures the wait, so the task waits for its admission on.
func (m *machine) warnBudget(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil || m.budgetWarned {
		return
	}
	m.budgetWarned = true
	fmt.Fprintf(m.log, "graft: %s: warning: deploy.load_wait budget not counted: %v; the task waits for its admission all the same\n", m.name, err)
}

func (m *machine) warnDeferredBudgetPayment(ctx context.Context) {
	if m.budgetPaymentErr == nil {
		return
	}
	err := m.budgetPaymentErr
	m.budgetPaymentErr = nil
	m.warnBudget(ctx, err)
}

// noteSpent tells, once per task, that its deploy's budget for waiting is
// spent, and records it: the budget, who spent it, what the task waited for
// last and how long, the budget it found on entry and the machine now. The
// task waits on for its admission: it neither fails nor starts over the
// limit.
func (m *machine) noteSpent(ctx context.Context, p *Priority) {
	if m.spentNoted || p == nil || p.Unlimited {
		return
	}
	m.spentNoted = true
	lastWait := m.lastWaitText
	if lastWait == "" {
		lastWait = "this task did not wait"
	}
	entry, by := "unknown", ""
	if m.entryBudgetKnown {
		entry = m.priorityBudget.Round(time.Millisecond).String()
		switch {
		case m.priorityBudget <= 0:
			by = ", spent by other tasks of this deploy before this task"
		case m.exhaustedBudget:
			by = ", spent while this task waited"
		default:
			by = ", spent by other tasks of this deploy while this task waited"
		}
	}
	// A failed sample still names what it read, and why it failed.
	if err := m.refreshPriorityNow(ctx); err != nil {
		m.priorityNow += fmt.Sprintf(" (sample failed: %v)", err)
	}
	then := "waits on for its admission, neither failing nor starting over the limit"
	if m.starting {
		then = "starts now, admitted under the limit past its budget"
	}
	line := fmt.Sprintf("deploy.load_wait: budget exhausted (budget %s)%s; last wait: %s; waited %s; budget on entry %s; %s; %s %s",
		m.budgetTotal, by, lastWait, time.Since(m.admissionStart).Round(time.Millisecond), entry, m.priorityNow, m.name, then)
	// The record goes first: a reader that sees the line finds the record.
	m.recordBudgetSpent(line)
	fmt.Fprintf(m.log, "graft: %s\n", line)
}

// noteQueueHolder names the holder of the lock at path, when there is one,
// as what the task waited behind.
func (m *machine) noteQueueHolder(path string) bool {
	holders, err := lock.Holders(path)
	if err != nil || len(holders) == 0 {
		return false
	}
	m.waitedBehind = holders[0]
	m.lastWaitText = "queued behind " + holders[0]
	return true
}

func (m *machine) refreshPriorityNow(ctx context.Context) error {
	lastView, haveView, decision := m.lastView, m.haveView, m.decision
	window := m.window
	runnable, runnableLimit, avg1, avg1Known, runnableKnown := m.runnable, m.runnableLimit, m.avg1, m.avg1Known, m.runnableKnown
	b, err := m.busy(ctx, true)
	_, err = m.finishSkippedLoadAvg(b, err)
	la1Stop, _ := la1Limit(m.limits, m.lastView.Load)
	if m.avg1Known {
		m.priorityNow = fmt.Sprintf("now: load average 1m %.2f (stop %g), runnable %.0f (limit %g)", m.avg1, la1Stop, m.runnable, m.runnableLimit)
	} else {
		m.priorityNow = fmt.Sprintf("now: load average 1m unknown (stop %g), runnable %.0f (limit %g)", la1Stop, m.runnable, m.runnableLimit)
	}
	m.lastView, m.haveView, m.decision = lastView, haveView, decision
	m.window = window
	m.runnable, m.runnableLimit, m.avg1, m.avg1Known, m.runnableKnown = runnable, runnableLimit, avg1, avg1Known, runnableKnown
	return err
}

// waitPause is the pause after the busy reading b: a poll, whatever
// is left of a priority task's budget.
func (m *machine) waitPause(ctx context.Context, b busyness) time.Duration {
	pause := m.pollInterval()
	if !b.retryAt.IsZero() {
		pause = min(pause, max(b.retryAt.Sub(m.now()), 0))
	}
	if deadline, ok := ctx.Deadline(); ok {
		pause = min(pause, max(time.Until(deadline), 0))
	}
	return pause
}

func (m *machine) pause(ctx context.Context, d time.Duration) error {
	return m.sleep(ctx, d)
}

func quietMode() (func() (bool, error), error) {
	path, err := pressure.QuietPath()
	if err != nil {
		return nil, fmt.Errorf("reading quiet mode path: %w", err)
	}
	return func() (bool, error) {
		until, err := pressure.ReadQuiet(path)
		if err != nil {
			return false, fmt.Errorf("reading quiet mode: %w", err)
		}
		return time.Now().Before(until), nil
	}, nil
}

// released is the release of a task that holds nothing.
func released() error { return nil }

// settle keeps the queue's lock for d and returns the release that gives it
// up sooner, when the task ends: its load ends with it. The lock's error
// comes back from the release, whichever of them gave it up.
func settle(lk *lock.Lock, d time.Duration) func() error {
	var once sync.Once
	var err error
	unlock := func() { err = lk.Release() }
	timer := time.AfterFunc(d, func() { once.Do(unlock) })
	return func() error {
		timer.Stop()
		once.Do(unlock)
		return err
	}
}

// ProcEnv, when set, is the directory read instead of /proc to measure the
// machine: for tests.
const ProcEnv = "GRAFT_PROC"

// DirtyWritebackKB reads the memory the machine has queued to write, in kB.
func DirtyWritebackKB() (int64, error) {
	proc := "/proc"
	if dir := os.Getenv(ProcEnv); dir != "" {
		proc = dir
	}
	path := filepath.Join(proc, "meminfo")
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read memory writeback state: %w", err)
	}
	var dirty, writeback int64
	var haveDirty, haveWriteback bool
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		key := strings.TrimSuffix(fields[0], ":")
		if key != "Dirty" && key != "Writeback" {
			continue
		}
		if len(fields) < 2 {
			return 0, fmt.Errorf("read memory writeback state: malformed %s line", key)
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("read memory writeback state: malformed %s value %q", key, fields[1])
		}
		switch key {
		case "Dirty":
			dirty = value
			haveDirty = true
		case "Writeback":
			writeback = value
			haveWriteback = true
		}
	}
	if !haveDirty || !haveWriteback {
		return 0, fmt.Errorf("read memory writeback state: %s is missing Dirty or Writeback", path)
	}
	return dirty + writeback, nil
}

// machineMeter is the machine reading loadgate needs; tests replace it with a
// fixed sequence of decisions.
type machineMeter interface {
	Check(context.Context, pressure.Limits, string, bool) (pressure.Verdict, error)
}

// machine reads what makes the machine busy for one task.
type machine struct {
	placement            stats.Placement
	deferred             *deferredAdmission
	proc                 string
	sampleSleep          func(context.Context, time.Duration) error
	window               runnableWindow
	probePath            string
	l                    userconfig.MachineLoad
	limits               pressure.Limits
	limitsErr            error
	log                  io.Writer
	name, kind           string
	pastLoad             string
	rerun, rerunPriority bool
	rerunPlace           *RerunPlace
	// unread is log while the admission's messages are written apart.
	unread *apartLog
	// forecast and delay are the task's by load.order: cost.
	forecast stats.CostForecast
	delay    time.Duration
	// rush reads akit's rush mode for the task's work tree; rushState is
	// what it gave for the last reading of the machine. rushPass is set when
	// that reading passed the CPU load limit by it.
	rush      *rushWatch
	rushState rushState
	rushPass  bool
	meter     machineMeter
	lastView  pressure.Verdict
	haveView  bool

	lastLoggedPriorityNames string
	loggedWaitKeys          map[waitReasonIdentity]struct{}
	lastLoggedWaitAt        time.Time
	lastLoggedWaitKey       waitReasonIdentity
	admissionPriority       bool
	// admissionStart is when the admission began, the queue included.
	admissionStart time.Time
	now            func() time.Time
	bootNow        func() (bootStamp, error)
	sleep          func(context.Context, time.Duration) error
	// runnable is the mean count of the tasks ready to run.
	runnable      float64
	runnableLimit float64
	runnableKnown bool
	// lastEnded says that the task of the last admission has ended, when
	// decision.SinceLastS is known.
	lastEnded bool
	// lastAdmittedAt is the boot time of the last admission, when
	// decision.SinceLastS is known.
	lastAdmittedAt time.Duration
	// counterTold keeps the note of kernel counters not read to once.
	counterTold bool
	// avg1 is the last 1-minute load average, when avg1Known.
	avg1      float64
	avg1Known bool
	// unchecked holds the measures the system does not have, told once.
	unchecked map[error]bool
	// skippedLoadAvg is reported after the admission decision resolves whether
	// the missing measure actually keeps this task waiting.
	skippedLoadAvg bool
	// ignoreCPUPressure keeps disk-only work from waiting on CPU, including
	// when akit's half mode caps the configured runnable limit.
	ignoreCPUPressure bool
	// waits is how long admit waited, by why.
	waits        Waits
	waitSpans    []stats.WaitSpan
	decision     admissionDecision
	lastWaitText string
	waitObserved bool
	// priorityBudget is the budget a priority task found on entry, when
	// entryBudgetKnown.
	priorityBudget   time.Duration
	entryBudgetKnown bool
	budgetTotal      time.Duration
	// exhaustedBudget means this task took the balance from positive to zero.
	exhaustedBudget bool
	// spentNoted and budgetWarned keep the note of a spent budget and the
	// warning of one not counted to once per task.
	spentNoted   bool
	budgetWarned bool
	// starting is set once the task is admitted: a note of a spent budget
	// then says it starts.
	starting bool
	// The tickets collect guard waits until the next payment outside the locks.
	guardWaits lock.GuardWaits
	// owed includes waits kept for retry after a failed payment.
	owed             [][2]time.Time
	budgetPaymentErr error
	priorityNow      string
	waitedBehind     string
	// stepID and stepAfter are ContinueStep's. passed is set for a step
	// admitted past the queue, and chainWork is then the time the steps
	// before it ran since the last ordinary admission.
	stepID, stepAfter string
	passed            bool
	chainWork         time.Duration
	// seat is the task's place in the queues while it waits for the
	// machine; nil reads the machine alone.
	seat *seat
}

func newMachine(l userconfig.MachineLoad, log io.Writer, name, kind string) *machine {
	proc := "/proc"
	if dir := os.Getenv(ProcEnv); dir != "" {
		proc = dir
	}
	limits, limitsErr := pressure.UserLimits()
	return &machine{proc: proc, bootNow: bootNow, sampleSleep: sleep, l: l, limits: limits, limitsErr: limitsErr, log: log, name: name, kind: kind, now: time.Now, sleep: sleep, meter: pressureMeterFactory(proc), waits: Waits{}, admissionStart: time.Now()}
}

func (m *machine) admission() Admission {
	return Admission{Waits: m.waits, WaitSpans: m.waitSpans, WaitedBehind: m.waitedBehind}
}

func (m *machine) addWait(why string, from, to time.Time) {
	if !to.After(from) {
		return
	}
	m.waits[why] += to.Sub(from)
	// A wait polled again goes on where the last one ended: extend that span
	// rather than add one per poll, so a long wait stays one span.
	if n := len(m.waitSpans); n > 0 {
		last := &m.waitSpans[n-1]
		if last.Why == why && !from.After(last.End) && !from.Before(last.Start) {
			last.End = later(last.End, to)
			return
		}
	}
	m.waitSpans = append(m.waitSpans, stats.NewWaitSpan(from, to, why))
}

// later is the later of a and b.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// behind is the admission of a task that waited in a queue behind holder.
func (m *machine) behind(holder string) Admission {
	adm := m.admission()
	if holder != "" {
		adm.WaitedBehind = holder
	}
	return adm
}

// BusyNow checks the machine and, with a lock path, the queue and interval.
func BusyNow(ctx context.Context, name, kind string, l userconfig.MachineLoad, lockPath string, log io.Writer) (bool, error) {
	return busyNow(ctx, name, kind, l, lockPath, false, log)
}

// BusyNowForPriority counts only tickets that would precede a priority task.
func BusyNowForPriority(ctx context.Context, name, kind string, l userconfig.MachineLoad, lockPath string, log io.Writer) (bool, error) {
	return busyNow(ctx, name, kind, l, lockPath, true, log)
}

func busyNow(ctx context.Context, name, kind string, l userconfig.MachineLoad, lockPath string, priority bool, log io.Writer) (bool, error) {
	if lockPath != "" {
		holders, err := lock.Holders(lockPath)
		if err != nil || len(holders) > 0 {
			return err == nil, err
		}
		queued, err := lock.Ahead(ctx, lockPath, priority)
		if err != nil || len(queued) > 0 {
			return err == nil, err
		}
	}
	m := newMachine(l, log, name, kind)
	m.admissionPriority = priority
	m.probePath = lockPath
	b, err := m.busy(ctx, true)
	if err != nil {
		return false, err
	}
	b, err = m.checkAdmission(lockPath, b)
	return b.why != "", err
}

// BusyChecker keeps the pressure meter across readings, so repeated checks
// measure since the previous reading without waiting for another swap window.
type BusyChecker struct{ machine *machine }

// ioWindowFloor is the shortest IO window a look without aguard's disk state
// source measures over.
var ioWindowFloor = 5 * time.Second

// pollInterval is load.poll, but at least ioWindowFloor while the last look
// had no disk state source and measured IO pressure: akit measures it since
// the previous look then, so a shorter poll would shorten that window. A
// retry or a deadline may still wake the caller earlier.
func (m *machine) pollInterval() time.Duration {
	if m.haveView && m.lastView.Load.Disk == nil && !slices.Contains(m.lastView.Skipped, pressure.ErrNoIOPressure) {
		return max(m.l.Poll, ioWindowFloor)
	}
	return m.l.Poll
}

// Poll is the pause before the next Why, by the same rule as the admission
// queue's poll.
func (c *BusyChecker) Poll() time.Duration { return c.machine.pollInterval() }

// NewDiskBusyChecker checks disk, writeback, swap and quiet mode before the
// next batch of an already-running process. The batch mainly adds disk load,
// so CPU runnable and load-average limits do not apply to it.
func NewDiskBusyChecker(name, kind string, l userconfig.MachineLoad, log io.Writer) *BusyChecker {
	checker := &BusyChecker{machine: newMachine(l, log, name, kind)}
	checker.machine.ignoreCPUPressure = true
	return checker
}

// Why reports the current load rule that prevents work, or an empty string.
func (c *BusyChecker) Why(ctx context.Context) (string, error) {
	b, err := c.machine.busy(ctx, false)
	b, err = c.machine.finishSkippedLoadAvg(b, err)
	return b.why, err
}

// busyness is why the machine cannot take a heavy task, one of the Why
// constants, and the words that say it; a calm machine has neither.
type busyness struct {
	why, text, key string
	retryAt        time.Time
}

const (
	reasonRunnableUnknown = "runnable_unknown"
	reasonLA1Unknown      = "la1_unknown"
)

// measures are the rule's measures as the waits name them, with what sets
// each limit.
var measures = map[string]struct{ why, setting string }{

	pressure.IO:        {WhyIO, "pressure.yaml max_io_full"},
	pressure.Writeback: {WhyWriteback, "pressure.yaml max_dirty_mb, else vm.dirty_background_bytes or _ratio"},
	pressure.Swap:      {WhySwap, "pressure.yaml max_mem_some, max_swap_kbs"},
	pressure.Quiet:     {WhyQuiet, "busy --quiet-off ends it"},
}

// busy says why the machine cannot take a heavy task now, nothing when it
// can: smoothed runnable at its limit, LA1 at la1Limit, a disk
// freeze going on or the IO pressure of the last 5 seconds at
// or above its limit, or the memory pressure above its limit while the
// machine swaps. fresh measures the swapping, and without the disk state
// source the IO pressure, over the configured swap window; otherwise since
// the last call. A measure the system lacks is
// skipped and told once.
func (m *machine) busy(ctx context.Context, fresh bool) (busyness, error) {
	m.skippedLoadAvg = false
	m.decision = admissionDecision{}
	if m.limitsErr != nil {
		return busyness{}, fmt.Errorf("reading pressure limits: %w", m.limitsErr)
	}
	if m.seat == nil && fresh {
		if err := m.probeRunnable(ctx); err != nil {
			return busyness{}, err
		}
	}
	v, err := m.meter.Check(ctx, m.limits, m.kind, fresh)
	if err != nil {
		return busyness{}, fmt.Errorf("measuring the machine: %w", err)
	}
	if m.seat != nil {
		// Meter.Check can take a full swap window. Sample at the decision.
		if err := m.sampleForAdmission(ctx); err != nil {
			return busyness{}, err
		}
	} else if !m.ignoreCPUPressure && !slices.Contains(v.Skipped, pressure.ErrNoRunnable) {
		at, err := m.bootNow()
		if err != nil {
			return busyness{}, err
		}
		m.window.add(at, v.Load.Runnable, m.l.Settle)
	}
	v = m.applyCPU(v)
	// A look that the wait's end cut short is no measure: its disk source
	// failed for the deadline, not for the machine.
	if err := ended(ctx); err != nil {
		return busyness{}, err
	}
	noPSI := slices.Contains(v.Skipped, pressure.ErrNoIOPressure)
	for _, none := range v.Skipped {
		if errors.Is(none, pressure.ErrNoLoadAvg) {
			m.skippedLoadAvg = true
			continue
		}
		m.skip(none, v.Load.DiskFault, noPSI)
	}
	m.recordLoadDecision(v)
	m.lastView, m.haveView = v, true
	var b busyness
	if v.Measure == pressure.CPU {
		return m.cpuWait(v), nil
	}
	if v.Busy() {
		// A measure graft does not know yet still makes the machine busy.
		ms, known := measures[v.Measure]
		b = busyness{why: v.Measure, text: v.Why(), key: pressureReasonKey(v)}
		if known {
			b.why = ms.why
			b.text = fmt.Sprintf("%s (%s)", b.text, ms.setting)
		}
	}
	return b, nil
}

func pressureReasonKey(v pressure.Verdict) string {
	key := "pressure:" + v.Measure
	switch v.Measure {
	case pressure.IO:
		if v.Load.Disk != nil && v.Load.Disk.Open && !v.Load.Disk.OpenCapped {
			return key + ":freeze"
		}
		return key + ":psi"
	default:
		return key
	}
}

func (m *machine) recordLoadDecision(v pressure.Verdict) {
	m.runnableKnown = len(m.window.Samples) > 0 && !slices.Contains(v.Skipped, pressure.ErrNoRunnable)
	m.avg1, m.avg1Known = v.Load.Avg1, !slices.Contains(v.Skipped, pressure.ErrNoLoadAvg)
	m.runnableLimit = m.limits.RunnableLimit(v.Load)
	m.decision = admissionDecision{}
	if m.avg1Known {
		m.decision.LA1 = new(v.Load.Avg1)
	}
	if m.runnableKnown {
		m.decision.Runnable = new(m.runnable)
	}
	// The limit is a count of tasks, as runnable and LA1 are: a CPU wait
	// records the stop it hit, by runnable or by LA1, and any other decision
	// the runnable limit, not a threshold of its own measure in its own unit.
	limit := m.runnableLimit
	if v.Measure == pressure.CPU && v.Limit > 0 {
		limit = v.Limit
	}
	if limit > 0 {
		m.decision.Limit = new(limit)
	}
}

// skip says the first time that the system lacks a measure. Without the disk
// state source, which fault tells why, the disk is still measured by the IO
// pressure's total, unless the system lacks that too (noPSI).
func (m *machine) skip(none, fault error, noPSI bool) {
	if m.unchecked[none] {
		return
	}
	if m.unchecked == nil {
		m.unchecked = map[error]bool{}
	}
	m.unchecked[none] = true
	fallback := "PSI total used"
	if noPSI {
		fallback = "and no IO pressure either: the disk is not checked"
	}
	switch {
	case errors.Is(none, pressure.ErrNoIOSource):
		fmt.Fprintf(m.log, "graft: %s: %v, %s\n", m.name, none, fallback)
	case errors.Is(none, pressure.ErrIOSourceFailed):
		fmt.Fprintf(m.log, "graft: %s: %v, %s\n", m.name, fault, fallback)
	default:
		fmt.Fprintf(m.log, "graft: %s: %v, not checked\n", m.name, none)
	}
}

func (m *machine) skipLoadAvg(admissionWaits bool) {
	if m.unchecked[pressure.ErrNoLoadAvg] {
		return
	}
	if m.unchecked == nil {
		m.unchecked = map[error]bool{}
	}
	m.unchecked[pressure.ErrNoLoadAvg] = true
	reason := "load average unavailable"
	if admissionWaits {
		reason = "admission waits for this measure"
	}
	fmt.Fprintf(m.log, "graft: %s: %v; %s\n", m.name, pressure.ErrNoLoadAvg, reason)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ended is the context's error, or DeadlineExceeded once its deadline has
// passed: a dial cut by that deadline returns before the context's own timer
// sets its error.
func ended(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}
