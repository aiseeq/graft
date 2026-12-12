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
	"sync/atomic"
	"time"

	"github.com/aiseeq/akit/pressure"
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
	// WhyReserve is waiting for live expected-core reservations, and for the
	// admitted tasks the load average does not show yet.
	WhyReserve = "reserve"
	// WhyQuiet is the wait for the quiet mode akit's busy --quiet-until
	// sets to end.
	WhyQuiet = "quiet"
)

// Waits is how long a heavy task waited, by why.
type Waits map[string]time.Duration

// Admission is what a heavy task's admission saw: how long it waited, by
// why.
type Admission struct {
	Waits     Waits
	WaitSpans []stats.WaitSpan
	// QueueAt is the first instant the admission joined the load queue, if it did.
	QueueAt          time.Time
	WaitedBehind     string
	ReserveCores     float64
	ReserveSince     time.Time
	ReserveEnd       func() string
	ReserveStoppedAt func() time.Time
	// ReserveStart starts the reserve of an admission made with HoldReserve
	// when the task starts its work (in its heavy scope). Until then the
	// reserve is held whole from its creation: it neither ends at its cap
	// nor by the CPU the process uses, and its admitted cores count in full
	// as load the load average does not show. Older grafts do not know the
	// mark and let these cores decay with the age of the record. It does
	// nothing to a reserve not held; nil without a reserve.
	ReserveStart func()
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

type reserveData struct {
	Cores         float64 `json:"cores"`
	AdmissionID   string  `json:"admission_id,omitempty"`
	Rate          float64 `json:"rate"`
	EMA           float64 `json:"ema"`
	At            string  `json:"at,omitempty"`
	CPUError      string  `json:"cpu_error,omitempty"`
	ObservedCores float64 `json:"observed_cores,omitempty"`
	ObservedAt    string  `json:"observed_at,omitempty"`
	Admitted      string  `json:"admitted"`
	Task          string  `json:"task"`
	Priority      bool    `json:"priority,omitempty"`
	PastLoad      string  `json:"past_load,omitempty"`
	// Waiting marks the record of a task that has not started its work
	// (Admission.ReserveStart): its cores count in full, not decayed by age.
	// The record is written once: a graft that does not know Waiting decays
	// it by its age like any admission, an accepted limit.
	Waiting bool `json:"waiting,omitempty"`
}

type admissionIdentity struct {
	priority bool
	pastLoad string
	// admitted groups measurements for this admission before resume.
	admitted string
	// id ties the records together across resume, when admitted changes.
	id string
}

var reservePollInterval = 250 * time.Millisecond
var reserveWindow = 2 * time.Second
var reserveCPUReader = treeCPU
var reservePollNow = time.Now

// reserveAgeNow is overridden by tests to hold the admitted-core forecast at
// a fixed age; production uses the wall clock.
var reserveAgeNow = time.Now
var admittedRecordStat = os.Stat
var pressureMeterFactory = func(root string) machineMeter { return pressure.NewMeter(root) }
var loadLockAcquired = func(string) {}
var loadLockBeforeRelease = func() {}
var loadLockRelease = func(lk *lock.Lock) error { return lk.Release() }

// queueJoining runs as a task joins the settle or load queue at path, after
// the check for what is ahead.
var queueJoining = func(string) {}

func reserveEstimateChanged(old, next float64) bool {
	delta := math.Abs(next - old)
	scale := max(math.Abs(old), math.Abs(next))
	return delta >= 0.5 || scale > 0 && delta/scale >= 0.25
}

// Total is the whole wait.
func (w Waits) Total() time.Duration {
	var total time.Duration
	for _, d := range w {
		total += d
	}
	return total
}

// The environment of a priority: graft deploy sets it for itself and every
// graft its script starts.
const (
	// EnvPriority names what the heavy tasks run for.
	EnvPriority = "GRAFT_LOAD_PRIORITY"
	// EnvBudget is the file of what is left of the deploy's budget for
	// waiting (NewBudget).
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
	// takeBudgetLock is nil in normal use. Tests can refuse budget-lock
	// attempts deterministically while a queued task retains its owed wait.
	takeBudgetLock *func(context.Context, *flock.Flock) error
	// Unlimited is for a single explicit --past-load admission. It gets
	// queue ordering without spending a deploy's shared wait budget.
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

// PriorityFromEnv reads the priority of this process; ok is false without
// one. A priority without its budget file is an error.
func PriorityFromEnv() (p Priority, ok bool, err error) {
	name := os.Getenv(EnvPriority)
	if name == "" {
		return Priority{}, false, nil
	}
	budget := os.Getenv(EnvBudget)
	if budget == "" {
		return Priority{}, false, fmt.Errorf("%s=%s needs %s, the file of its budget for waiting", EnvPriority, name, EnvBudget)
	}
	if then, set := os.LookupEnv(EnvThen); set && then != ThenFail {
		thenWarning.Do(func() {
			fmt.Fprintf(os.Stderr, "graft: warning: %s=%q is ignored: a deploy's task waits for its admission past its deploy.load_wait budget, never fails or starts over the limit for it\n", EnvThen, then)
		})
	}
	return Priority{For: name, Budget: budget}, true, nil
}

// NewBudget writes a budget of d for waiting into a new file in dir and
// returns its path; the deploy removes it when it ends.
func NewBudget(dir string, d time.Duration) (string, error) {
	if d < 0 {
		return "", fmt.Errorf("the budget for waiting must not be negative")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("the budget for waiting: %w", err)
	}
	f, err := os.CreateTemp(dir, "load-budget-*")
	if err != nil {
		return "", fmt.Errorf("the budget for waiting: %w", err)
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("the budget for waiting: %w", err)
	}
	amount := []byte(strconv.FormatInt(int64(d), 10))
	if err := writeAtomic(path, amount); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("the budget for waiting: %w", err)
	}
	if err := writeAtomic(path+".total", amount); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("the budget total for waiting: %w", err)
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

func parseBudgetState(remainingData, totalData []byte, path string, hasTotal bool) (budgetState, error) {
	remaining, err := strconv.ParseInt(strings.TrimSpace(string(remainingData)), 10, 64)
	if err != nil {
		var oldJSON struct {
			Total     *int64 `json:"total"`
			Remaining *int64 `json:"remaining"`
		}
		if jsonErr := json.Unmarshal(remainingData, &oldJSON); jsonErr != nil || oldJSON.Total == nil || oldJSON.Remaining == nil {
			return budgetState{}, fmt.Errorf("budget file %s: remaining is not a number of nanoseconds", path)
		}
		remaining = *oldJSON.Remaining
		if !hasTotal {
			totalData = []byte(strconv.FormatInt(*oldJSON.Total, 10))
			hasTotal = true
		}
	}
	if remaining < 0 {
		return budgetState{}, fmt.Errorf("budget file %s: remaining budget is negative", path)
	}
	total := remaining
	if hasTotal {
		parsedTotal, err := strconv.ParseInt(strings.TrimSpace(string(totalData)), 10, 64)
		if err != nil || parsedTotal < 0 {
			return budgetState{}, fmt.Errorf("budget total file %s.total: invalid number of nanoseconds", path)
		}
		total = parsedTotal
	}
	if remaining > total {
		return budgetState{}, fmt.Errorf("budget file %s: remaining budget exceeds total", path)
	}
	return budgetState{Total: total, Remaining: remaining}, nil
}

type budgetState struct {
	Total     int64
	Remaining int64
}

func readBudgetState(path string) (budgetState, error) {
	remainingData, err := os.ReadFile(path)
	if err != nil {
		return budgetState{}, fmt.Errorf("reading the budget for waiting %s: %w", path, err)
	}
	totalData, err := os.ReadFile(path + ".total")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return budgetState{}, fmt.Errorf("reading the budget total %s.total: %w", path, err)
	}
	hasTotal := !errors.Is(err, os.ErrNotExist)
	return parseBudgetState(remainingData, totalData, path, hasTotal)
}

func (p *Priority) budgetTotal(ctx context.Context) (total time.Duration, err error) {
	fl := flock.New(p.Budget + ".lock")
	if err := lockBudget(ctx, fl); err != nil {
		return 0, fmt.Errorf("locking the budget for waiting %s: %w", p.Budget, err)
	}
	defer func() { err = errors.Join(err, fl.Unlock()) }()
	state, err := readBudgetState(p.Budget)
	return time.Duration(state.Total), err
}

type budgetInterval struct {
	From      int64 `json:"from"`
	To        int64 `json:"to"`
	OpenStart bool  `json:"open_start,omitempty"`
}

type budgetIntervals []budgetInterval

func (spans budgetIntervals) merge(next budgetInterval) budgetIntervals {
	spans = append(spans, next)
	slices.SortFunc(spans, func(a, b budgetInterval) int {
		if a.OpenStart != b.OpenStart {
			if a.OpenStart {
				return -1
			}
			return 1
		}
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
		if span.To <= span.From && !span.OpenStart {
			continue
		}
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

func subtractBudget(left, spent time.Duration) time.Duration {
	if spent > 0 && left < time.Duration(math.MinInt64)+spent {
		return time.Duration(math.MinInt64)
	}
	return left - spent
}

func (spans budgetIntervals) uncovered(from, to int64) time.Duration {
	var uncovered uint64
	cursor := from
	for _, span := range spans {
		lo := span.From
		if span.OpenStart {
			lo = from
		}
		if lo < from {
			lo = from
		}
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
	// The old watermark rule protected against a wall-clock jump. Require the
	// measured end to be close to the current clock as well, so delayed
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

func parseBudgetIntervals(data []byte, path string) (budgetIntervals, error) {
	if ns, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); err == nil {
		return budgetIntervals{{To: ns, OpenStart: true}}, nil
	}
	var spans budgetIntervals
	if err := json.Unmarshal(data, &spans); err != nil {
		return nil, fmt.Errorf("budget wall-time mark %s: invalid interval set: %w", path, err)
	}
	if len(spans) == 0 {
		return nil, fmt.Errorf("budget wall-time mark %s: interval set is empty", path)
	}
	openStarts := 0
	for i, span := range spans {
		if span.OpenStart {
			openStarts++
			if i != 0 {
				return nil, fmt.Errorf("budget wall-time mark %s: open-start interval must be first", path)
			}
		} else if span.To <= span.From {
			return nil, fmt.Errorf("budget wall-time mark %s: interval %d is empty or reversed", path, i)
		}
		if i > 0 && spans[i-1].To >= span.From {
			return nil, fmt.Errorf("budget wall-time mark %s: intervals %d and %d overlap or are not merged", path, i-1, i)
		}
	}
	if openStarts > 1 {
		return nil, fmt.Errorf("budget wall-time mark %s: multiple open-start intervals", path)
	}
	return spans, nil
}

func readBudgetIntervals(budget string) (budgetIntervals, string, error) {
	intervalsPath := budget + ".intervals"
	path := intervalsPath
	data, err := os.ReadFile(intervalsPath)
	if errors.Is(err, os.ErrNotExist) {
		// Older files have only the scalar watermark; an intermediate format
		// stored ranges there as JSON. Both remain readable during upgrade.
		path = budget + ".until"
		data, err = os.ReadFile(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, path, nil
	}
	if err != nil {
		return nil, path, fmt.Errorf("reading budget intervals %s: %w", path, err)
	}
	spans, err := parseBudgetIntervals(data, path)
	return spans, path, err
}

// countedError is a failure of the budget's write after its remaining part
// was written: the wait is counted, so it is not owed again.
type countedError struct{ err error }

func (e countedError) Error() string { return e.err.Error() }
func (e countedError) Unwrap() error { return e.err }

func budgetCounted(err error) error { return countedError{err: err} }

func writeBudgetSpend(budget string, state budgetState, left time.Duration, spans budgetIntervals) error {
	if len(spans) == 0 {
		return nil
	}
	intervalsPath := budget + ".intervals"
	encoded, err := json.Marshal(spans)
	if err != nil {
		return fmt.Errorf("encoding budget intervals %s: %w", intervalsPath, err)
	}
	state.Remaining = int64(max(left, 0))
	if err := writeAtomic(budget, []byte(strconv.FormatInt(state.Remaining, 10))); err != nil {
		return fmt.Errorf("writing the remaining budget %s: %w", budget, err)
	}
	totalPath := budget + ".total"
	if _, err := os.Stat(totalPath); errors.Is(err, os.ErrNotExist) {
		if err := writeAtomic(totalPath, []byte(strconv.FormatInt(state.Total, 10))); err != nil {
			return budgetCounted(fmt.Errorf("writing the budget total %s: %w", totalPath, err))
		}
	} else if err != nil {
		return budgetCounted(fmt.Errorf("checking the budget total %s: %w", totalPath, err))
	}
	if err := writeAtomic(intervalsPath, encoded); err != nil {
		return budgetCounted(fmt.Errorf("writing budget intervals %s: %w", intervalsPath, err))
	}
	watermark := spans[len(spans)-1].To
	untilPath := budget + ".until"
	if err := writeAtomic(untilPath, []byte(strconv.FormatInt(watermark, 10))); err != nil {
		return budgetCounted(fmt.Errorf("writing budget wall-time mark %s: %w", untilPath, err))
	}
	return nil
}

// spend takes the part of [from, to] not already counted from the shared wall-time budget.
// Empty endpoints read the remaining budget without changing its watermark.
func (p *Priority) spend(ctx context.Context, from, to time.Time) (left time.Duration, err error) {
	takeLock := lockBudget
	if p.takeBudgetLock != nil {
		takeLock = *p.takeBudgetLock
	}
	return p.spendWithBudgetLock(ctx, from, to, takeLock)
}

// spendWithBudgetLock lets tests exercise a refused budget-lock attempt
// without relying on machine load or the full guardWait deadline.
func (p *Priority) spendWithBudgetLock(ctx context.Context, from, to time.Time, takeLock func(context.Context, *flock.Flock) error) (left time.Duration, err error) {
	if p.Unlimited {
		return unlimitedPriorityBudget, nil
	}
	fl := flock.New(p.Budget + ".lock")
	if err := takeLock(ctx, fl); err != nil {
		return 0, fmt.Errorf("locking the budget for waiting %s: %w", p.Budget, err)
	}
	written := false
	defer func() {
		if unlockErr := fl.Unlock(); unlockErr != nil {
			if written {
				// The wait is counted: only the lock's release failed.
				unlockErr = budgetCounted(unlockErr)
			}
			err = errors.Join(err, unlockErr)
		}
	}()
	state, err := readBudgetState(p.Budget)
	if err != nil {
		return 0, err
	}
	left = time.Duration(state.Remaining)
	if from.IsZero() && to.IsZero() {
		return left, nil
	}
	from, to = time.Unix(0, from.UnixNano()), time.Unix(0, to.UnixNano())
	spans, _, err := readBudgetIntervals(p.Budget)
	if err != nil {
		return 0, err
	}
	fromNS, toNS := from.UnixNano(), to.UnixNano()
	if toNS <= fromNS && len(spans) == 0 {
		return left, nil
	}
	if toNS > fromNS && wallClockMovedBack(spans, toNS, time.Now()) {
		spans = nil // The wall clock moved backwards; begin a fresh accounting epoch.
	}
	if toNS > fromNS {
		left = subtractBudget(left, spans.uncovered(fromNS, toNS))
		var compressed time.Duration
		spans, compressed = spans.merge(budgetInterval{From: fromNS, To: toNS}).compact()
		left = subtractBudget(left, compressed)
	}
	if err := writeBudgetSpend(p.Budget, state, left, spans); err != nil {
		return 0, err
	}
	written = true
	return left, nil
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
// measuring the machine and writing their live expected-core reservation.
// A priority task uses the same FIFO queue and spends its shared wait budget.
//
// kind is the task's kind as the stats profile names it.
func Wait(ctx context.Context, name, kind string, p *Priority, l userconfig.MachineLoad, lockPath string, log io.Writer, pastLoad string, opts ...Option) (Admission, func() error, error) {
	return WaitWithSettle(ctx, name, kind, p, l, lockPath, "", 0, 0, log, pastLoad, opts...)
}

// Option changes how Wait admits a task.
type Option func(*machine)

// HoldReserve makes the admission's reserve start held, for a task that has a
// step to take before its work starts (the move into its heavy scope):
// Admission.ReserveStart starts it then.
func HoldReserve() Option { return func(m *machine) { m.holdReserve = true } }

// WaitWithSettle admits a heavy task and, when settleLockPath is set,
// serializes tasks that requested their own settling period on that lock.
// The ordinary queue writes a live reservation before releasing its lock:
// cores when positive, else the profile's estimate.
func WaitWithSettle(ctx context.Context, name, kind string, p *Priority, l userconfig.MachineLoad, lockPath, settleLockPath string, settleDuration time.Duration, cores float64, log io.Writer, pastLoad string, opts ...Option) (admission Admission, release func() error, retErr error) {
	m := newMachine(l, log, name, kind)
	for _, opt := range opts {
		opt(m)
	}
	return waitWithMachine(ctx, name, kind, p, l, lockPath, settleLockPath, settleDuration, cores, log, pastLoad, m)
}

// waitWithMachine admits a task using m. Keeping machine construction outside
// this function lets tests supply a deterministic clock and sleep.
func waitWithMachine(ctx context.Context, name, kind string, p *Priority, l userconfig.MachineLoad, lockPath, settleLockPath string, settleDuration time.Duration, cores float64, log io.Writer, pastLoad string, m *machine) (admission Admission, release func() error, retErr error) {
	if pastLoad != "" {
		m.pastLoad = pastLoad
		if p == nil {
			p = &Priority{For: "graft " + name, Unlimited: true}
		}
	}
	m.rushState = m.rush.fresh()
	defer func() {
		if retErr != nil {
			m.recordRefused(retErr.Error(), admission, m.inPriority(p))
		} else {
			m.recordAdmitted(admission, m.inPriority(p))
		}
	}()
	holder := "graft " + name + " (starting a heavy task)"
	s := &seat{holder: holder, priority: p != nil, rush: m.rush, waitsOn: waitsOn(p), log: log, settlePath: settleLockPath, loadPath: lockPath}
	m.readEntryBudget(ctx, p)
	behind, start, err := acquireSettle(ctx, m, p, s, settleDuration, holder, log)
	if err != nil {
		return m.admission(), released, err
	}
	if p != nil && behind != "" {
		m.spendWait(ctx, p, start, time.Now())
	}
	return waitQueued(ctx, m, p, kind, l, s, cores, settleDuration, start, behind, log)
}

// guardWait bounds how long a priority task waits for the guard of a queue
// at its admission boundary, with the locks held: a task holds the guard for
// a directory read and a ticket file's write, milliseconds, so a second is
// far beyond a held guard on a loaded disk. Past it the task gives the locks
// up, keeps its tickets and tries again, as when a ticket went ahead of it.
const guardWait = time.Second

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
	ticket, err := lock.JoinFIFOWithTimeout(ctx, s.settlePath, holder+" with settle", s.first(), queueMessageInterval, log)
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
	left, known, err := m.budgetLeft(ctx, p)
	m.warnBudget(ctx, err)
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

func queuedFailure(m *machine, behind string, err error, s *seat) (Admission, func() error, error) {
	adm := m.behind(behind)
	adm.QueueAt = s.loadQueueAt
	return adm, released, errors.Join(err, s.close())
}

func reserveQueued(ctx context.Context, m *machine, p *Priority, kind string, l userconfig.MachineLoad, s *seat, cores float64, behind string, log io.Writer) (Admission, func() error, error) {
	cores, err := m.setTrialCandidate(kind, cores, l)
	if err != nil {
		return Admission{}, nil, err
	}
	m.seat = s
	if s.loadTicket != nil {
		if err := s.loadTicket.SetQueueState(ctx, m.queueState("")); err != nil && queueStateWriteWarning.CompareAndSwap(false, true) {
			fmt.Fprintf(os.Stderr, "graft: load queue state not recorded: %v\n", err)
		}
	}
	err = m.admitWithReserves(ctx, p, s.loadPath)
	m.seat = nil
	if err != nil {
		return Admission{}, nil, err
	}
	res, err := startAdmission(s.loadPath, m.name, cores, l.Settle, log, m.holdReserve, admissionIdentity{priority: m.inPriority(p), pastLoad: m.pastLoad})
	if err != nil {
		return Admission{}, nil, err
	}
	adm := m.behind(behind)
	adm.ReserveCores, adm.ReserveSince, adm.ReserveEnd, adm.ReserveStoppedAt = cores, res.since, res.end, res.stoppedAt
	adm.ReserveStart = res.start
	return adm, res.release, nil
}

// setTrialCandidate reads both candidates and the class's active duration
// once and keeps them on the machine: the decision, its LA1 term and the
// admission record all use this one snapshot.
func (m *machine) setTrialCandidate(kind string, explicitCores float64, l userconfig.MachineLoad) (float64, error) {
	tc, err := readTrialCandidates(kind, explicitCores)
	if err != nil {
		return 0, err
	}
	candidate := tc.selected(explicitCores, l)
	m.candidate, m.candidateKnown = candidate, true
	m.trial, m.trialKnown = tc, true
	afterCandidateSnapshot()
	return candidate, nil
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
	ticket, err := lock.JoinFIFOWithTimeout(ctx, lockPath, s.holder, s.first(), queueMessageInterval, log)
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

func waitQueued(ctx context.Context, m *machine, p *Priority, kind string, l userconfig.MachineLoad, s *seat, cores float64, settleDuration time.Duration, start time.Time, behind string, log io.Writer) (Admission, func() error, error) {
	behind, queueWaited, err := acquireLoadQueue(ctx, m, p, s, start, behind, log)
	if err != nil {
		return queuedFailure(m, behind, err, s)
	}
	if p != nil && queueWaited {
		// Counted once the load lock is given up: the budget's own lock is
		// never waited for with the load lock held.
		m.owe(start, time.Now())
	}
	adm, releaseFn, err := reserveQueued(ctx, m, p, kind, l, s, cores, behind, log)
	if err != nil {
		return queuedFailure(m, behind, err, s)
	}
	switch {
	case m.rushPass:
		fmt.Fprintf(log, "graft: %s: passed CPU load limit by rush (%s)\n", m.name, m.rushState.note())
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
		return queuedFailure(m, behind, errors.Join(err, releaseFn(), settleErr), s)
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

// admitWithReserves waits for the machine to be calm and to have room beside
// the reserves at lockPath and the admitted tasks the load average does not
// show yet; a priority task spends its budget as it waits, and waits on past
// it. The time between two readings goes to what the first of
// them found busy, the first reading's own to what it found. With a seat,
// the task gives its queue locks up for each pause and takes them back before
// the next reading, and is admitted only while its tickets head their queues:
// a priority ticket that joined ahead of it goes first.
func (m *machine) admitWithReserves(ctx context.Context, p *Priority, lockPath string) error {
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
		b, err := m.measureOrReserve(ctx, !waited, lockPath)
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
			yielded, err := m.yieldToPriority(ctx, p, &mark)
			if err != nil {
				return err
			}
			if yielded {
				waited = true
				continue
			}
			if waited {
				fmt.Fprintf(m.log, "graft: %s: runnable %.0f, starting after %s\n", m.name, m.runnable, m.now().Sub(start).Round(time.Second))
			}
			return nil
		}
		// The measure or the reserves beside it: either keeps the task waiting.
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
	pause := m.reserveWaitPause(ctx, b)
	if m.seat != nil {
		if err := m.seat.yield(); err != nil {
			return err
		}
	}
	m.payOwedWarned(ctx, p, true)
	if err := m.pause(ctx, pause); err != nil {
		if why != "" {
			m.addWait(why, *mark, m.now())
		}
		return err
	}
	return m.resumeSeat(ctx, p, mark, why)
}

// yieldToPriority is the admission boundary of a task with a seat on a calm
// reading: true when a ticket joined ahead of it, a priority one or one
// that came back to its place, which then took the locks and went first, and
// this task took them back to read again. A priority task waits for a queue
// guard here, with the locks held, no longer than guardWait: past it, it
// gives the locks up keeping its tickets, and takes them back to read again.
func (m *machine) yieldToPriority(ctx context.Context, p *Priority, mark *time.Time) (bool, error) {
	if m.seat == nil {
		return false, nil
	}
	admitCtx, cancel := ctx, context.CancelFunc(func() {})
	if p != nil {
		admitCtx, cancel = context.WithTimeout(ctx, guardWait)
	}
	admitted, err := m.seat.admitHere(admitCtx)
	cancel()
	guardHeld := p != nil && boundedWaitEnded(ctx, err)
	if guardHeld {
		m.lastWaitText = fmt.Sprintf("a queue guard stayed held over %s", guardWait)
		err = nil
	}
	if err != nil || admitted {
		return false, err
	}
	if !guardHeld {
		fmt.Fprintf(m.log, "graft: %s: a task queued ahead of this one, letting it start first\n", m.name)
	}
	if err := m.seat.yield(); err != nil {
		return false, err
	}
	return true, m.resumeSeat(ctx, p, mark, "")
}

func (m *machine) measureOrReserve(ctx context.Context, fresh bool, lockPath string) (busyness, error) {
	// A poll that ends before busy records no decision of an earlier one.
	m.decision = admissionDecision{}
	if err := m.readRushState(ctx, lockPath); err != nil {
		return busyness{}, err
	}
	b, err := m.busy(ctx, fresh)
	if err != nil {
		return m.finishSkippedLoadAvg(b, err)
	}
	if m.rushPass {
		if b.why != "" {
			return m.finishSkippedLoadAvg(b, nil)
		}
		b, err = unmeasuredBusy(lockPath)
		return m.finishSkippedLoadAvg(b, err)
	}
	if m.passesCPU() {
		return m.finishSkippedLoadAvg(b, nil)
	}
	reserve, err := m.reservesBusy(lockPath)
	if err != nil {
		return m.finishSkippedLoadAvg(b, err)
	}
	if b.why != "" {
		if (b.why == WhyLoad || b.why == WhyReserve) && !m.admissionPriority {
			b, err = m.namePriorityWait(lockPath, b)
			return m.finishSkippedLoadAvg(b, err)
		}
		return m.finishSkippedLoadAvg(b, nil)
	}
	if reserve.why == WhyReserve && !m.admissionPriority {
		reserve, err = m.namePriorityWait(lockPath, reserve)
		return m.finishSkippedLoadAvg(reserve, err)
	}
	return m.finishSkippedLoadAvg(reserve, nil)
}

func (m *machine) finishSkippedLoadAvg(b busyness, err error) (busyness, error) {
	if m.skippedLoadAvg {
		m.skipLoadAvg(b.key == reasonLA1Unknown && err == nil)
		m.skippedLoadAvg = false
	}
	return b, err
}

// namePriorityWait adds the live priority admissions behind an ordinary
// candidate's load or reserve wait.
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
	files, err := lock.LiveDataRaw(filepath.Dir(lockPath), admittedPattern(lockPath))
	if err != nil {
		return nil, err
	}
	byAdmission, err := admittedEstimates(files)
	if err != nil {
		return nil, err
	}
	type admissionKey struct {
		task     string
		admitted string
	}
	seenAdmissions := make(map[admissionKey]struct{}, len(byAdmission))
	// A resume writes the new admitted record before it removes the old one,
	// both under one admission id: that admission is named once.
	for key := range byAdmission {
		if !byAdmission[key].priority {
			continue
		}
		seen := admissionKey{task: byAdmission[key].task, admitted: key}
		if id := byAdmission[key].admissionID; id != "" {
			seen = admissionKey{admitted: id}
		}
		if _, ok := seenAdmissions[seen]; ok {
			continue
		}
		seenAdmissions[seen] = struct{}{}
		add(byAdmission[key].task, byAdmission[key].pastLoad)
	}
	reserveFiles, err := lock.LiveData(filepath.Dir(lockPath), filepath.Base(lockPath)+".*.reserve")
	if err != nil {
		return nil, err
	}
	for _, file := range reserveFiles {
		var d reserveData
		if err := json.Unmarshal(file.Data, &d); err != nil {
			return nil, fmt.Errorf("decoding live reserve %s: %w", file.Path, err)
		}
		if d.Priority {
			key := admissionKey{task: d.Task, admitted: d.Admitted}
			if d.AdmissionID != "" {
				key = admissionKey{admitted: d.AdmissionID}
			}
			if _, ok := seenAdmissions[key]; ok {
				continue
			}
			seenAdmissions[key] = struct{}{}
			add(d.Task, d.PastLoad)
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
	left, known, err := m.budgetLeft(ctx, p)
	m.warnBudget(ctx, err)
	if known {
		m.priorityBudget, m.entryBudgetKnown = left, true
	}
}

// budgetLeft reads what is left of a priority task's budget; known is false
// without a priority, and with err when the budget could not be read.
func (m *machine) budgetLeft(ctx context.Context, p *Priority) (left time.Duration, known bool, err error) {
	if p == nil {
		return 0, false, nil
	}
	if left, err = p.spend(ctx, time.Time{}, time.Time{}); err != nil {
		return 0, false, err
	}
	return left, true, nil
}

// payOnRelease has release count to the budget, after it releases, the wait
// the task owes still: its lock is waited for no longer than guardWait, and
// a failure is warned about only.
func (m *machine) payOnRelease(ctx context.Context, p *Priority, release func() error) func() error {
	ctx = context.WithoutCancel(ctx)
	return func() error {
		err := release()
		m.payOwedWarned(ctx, p, false)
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
	tell := len(m.owed) > 0 || m.waitedBehind != "" || m.waits[WhyQueue] > 0 || m.waits[WhyQuiet] > 0
	m.payOwedWarned(ctx, p, tell)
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
	m.warnBudget(ctx, err)
}

// payOwed takes the waits owed from a priority task's budget and returns what
// is left of it; known is false without a priority or when the budget could
// not be counted, with err then. A wait it could not count stays owed for
// the next payment; one whose count was written, and only a later write
// failed, is not owed again. tell says, once, that the budget is spent.
func (m *machine) payOwed(ctx context.Context, p *Priority, tell bool) (left time.Duration, known bool, err error) {
	if p == nil {
		m.owed = nil
		return 0, false, nil
	}
	owed := m.owed
	if len(owed) == 0 {
		// Nothing owed: a read.
		if left, err = p.spend(ctx, time.Time{}, time.Time{}); err != nil {
			return 0, false, err
		}
	}
	for i, w := range owed {
		if left, err = p.spend(ctx, w[0], w[1]); err != nil {
			if counted := (countedError{}); errors.As(err, &counted) {
				i++
			}
			m.owed = owed[i:]
			return 0, false, err
		}
	}
	m.owed = nil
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
	var amount string
	if total, err := p.budgetTotal(ctx); err != nil {
		amount = fmt.Sprintf("unknown: %v", err)
	} else {
		amount = total.String()
	}
	lastWait := m.lastWaitText
	if lastWait == "" {
		lastWait = "this task did not wait"
	}
	entry, by := "unknown", ""
	if m.entryBudgetKnown {
		entry = m.priorityBudget.Round(time.Millisecond).String()
		by = ", spent while this task waited"
		if m.priorityBudget <= 0 {
			by = ", spent by other tasks of this deploy before this task"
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
		amount, by, lastWait, time.Since(m.admissionStart).Round(time.Millisecond), entry, m.priorityNow, m.name, then)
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
	lastView, haveView, decision, exitHatch := m.lastView, m.haveView, m.decision, m.exitHatch
	runnable, runnableLimit, avg1, avg1Known := m.runnable, m.runnableLimit, m.avg1, m.avg1Known
	b, err := m.busy(ctx, true)
	_, err = m.finishSkippedLoadAvg(b, err)
	if m.avg1Known {
		m.priorityNow = fmt.Sprintf("now: load average 1m %.2f, runnable %.0f, limit %.0f", m.avg1, m.runnable, m.runnableLimit)
	} else {
		m.priorityNow = fmt.Sprintf("now: load average 1m unknown, runnable %.0f, limit %.0f", m.runnable, m.runnableLimit)
	}
	m.lastView, m.haveView, m.decision, m.exitHatch = lastView, haveView, decision, exitHatch
	m.runnable, m.runnableLimit, m.avg1, m.avg1Known = runnable, runnableLimit, avg1, avg1Known
	return err
}

// reserveWaitPause is the pause after the busy reading b: a poll, whatever
// is left of a priority task's budget.
func (m *machine) reserveWaitPause(ctx context.Context, b busyness) time.Duration {
	pause := m.pollInterval()
	if !b.retryAt.IsZero() {
		pause = min(pause, max(time.Until(b.retryAt), 0))
	}
	if deadline, ok := ctx.Deadline(); ok {
		pause = min(pause, max(time.Until(deadline), 0))
	}
	return pause
}

func (m *machine) pause(ctx context.Context, d time.Duration) error {
	return m.sleep(ctx, d)
}

// reservesBusy is why the machine m measured last has no room for the
// candidate beside live reserves and the admitted tasks its load average does
// not show yet, empty when it has. The candidate's expected cores are included
// before its reservation is written under the queue lock. Without a runnable limit (no
// /proc/stat to count the threads from, as on Windows, and no runnable in
// pressure.yaml, a measure busy skips and tells) there is nothing to reach.
func (m *machine) reservesBusy(lockPath string) (busyness, error) {
	m.exitHatch = false
	if m.runnableLimit <= 0 {
		m.resetExitHatchSeries("runnable_limit_unknown")
		return busyness{}, nil
	}
	sum, unseen, task, retryAt, err := reserveCounts(lockPath, m)
	if err != nil {
		return busyness{}, err
	}
	candidateCapped := capCandidate(m.candidate, m.runnableLimit)
	m.decision.Unseen, m.decision.LiveReserve = new(unseen), new(sum)
	m.decision.CandidateCapped = new(candidateCapped)
	if task != "" {
		if !m.l.NoFirstMeasureOn() {
			m.resetExitHatchSeries("unmeasured_reserve")
			return waitsForMeasure(task, retryAt), nil
		}
	}
	if sum == 0 {
		return m.exitHatchBusy(candidateCapped, unseen), nil
	}
	m.resetExitHatchSeries("live_reserve")
	return m.reserveForecastBusy(sum, unseen, candidateCapped), nil
}

func reserveCounts(lockPath string, m *machine) (float64, float64, string, time.Time, error) {
	sum, err := liveReserveCores(lockPath)
	if err != nil {
		return 0, 0, "", time.Time{}, err
	}
	unseen, err := unseenAdmittedCores(lockPath, m.unseenShare())
	if err != nil {
		return 0, 0, "", time.Time{}, err
	}
	task, retryAt, pending, err := firstUnmeasuredNow(lockPath)
	if err != nil {
		return 0, 0, "", time.Time{}, err
	}
	if pending {
		return sum, unseen, task, retryAt, nil
	}
	return sum, unseen, "", time.Time{}, nil
}

func firstUnmeasuredNow(lockPath string) (task string, retryAt time.Time, pending bool, err error) {
	return firstUnmeasuredAdmission(lockPath, time.Now(), reserveWindow+reservePollInterval)
}

// unmeasuredBusy is the wait for the first CPU measure of a task admitted
// just now, empty when there is none.
func unmeasuredBusy(lockPath string) (busyness, error) {
	task, retryAt, pending, err := firstUnmeasuredNow(lockPath)
	if err != nil || !pending {
		return busyness{}, err
	}
	return waitsForMeasure(task, retryAt), nil
}

func waitsForMeasure(task string, retryAt time.Time) busyness {
	return busyness{why: WhyReserve, text: fmt.Sprintf("waiting for the first CPU measure of %s", task), key: reasonFirstMeasure + ":" + task, retryAt: retryAt}
}

const exitHatchDelay = 3 * time.Minute

// ExitHatchDelay is the qualifying wait before the starvation exit hatch.
const ExitHatchDelay = exitHatchDelay

// exitHatchBusy judges a candidate when no reserve of ours is live: the load
// average plus the unseen cores of admitted tasks is the load it sees. That
// unseen part never reaches exactly zero while an admitted task runs (its share
// decays as e^-age/τ, a fresh measure adds rate−EMA), so it is counted, not
// required to be zero: a zero test kept the hatch shut beside any long task
// and the queue stood for hours behind a candidate that could never fit.
func (m *machine) exitHatchBusy(candidate, unseen float64) busyness {
	m.exitHatch = true
	if !m.runnableKnown {
		m.resetExitHatchSeries("runnable_unknown")
		return busyness{why: WhyReserve, text: "runnable is unknown", key: reasonRunnableUnknown}
	}
	if !m.avg1Known {
		m.resetExitHatchSeries("la1_unknown")
		return busyness{why: WhyReserve, text: "load average 1m is unknown", key: reasonLA1Unknown}
	}
	if m.avg1+unseen >= m.runnableLimit {
		m.resetExitHatchSeries("la1_unseen")
		if unseen > 0 {
			return busyness{why: WhyReserve, text: fmt.Sprintf("load average 1m %.2f plus %.1f of the admitted tasks is at or above %.0f", m.avg1, unseen, m.runnableLimit), key: reasonLA1ExitHatch}
		}
		return busyness{why: WhyReserve, text: fmt.Sprintf("load average 1m %.2f is at or above %.0f", m.avg1, m.runnableLimit), key: reasonLA1ExitHatch}
	}
	if float64(m.runnable) >= m.runnableLimit {
		// The instant count jumps between polls (2, 21, 2 at a load average
		// of 6–9): a high reading holds this poll, not the series, which
		// high readings lasting longer than the gap between qualifying
		// measures break.
		return busyness{why: WhyReserve, text: fmt.Sprintf("runnable %.0f is at or above %.0f", m.runnable, m.runnableLimit), key: reasonRunnableOver}
	}
	la1Candidate := m.la1Impact(candidate, unseen)
	m.decision.LA1Term = &la1Candidate
	if float64(m.runnable)+candidate < m.runnableLimit && m.avg1+unseen+la1Candidate < m.runnableLimit {
		m.resetExitHatchSeries("fits")
		return busyness{}
	}
	now := m.now()
	if !m.exitHatchSince.IsZero() {
		maxGap := 3*m.pollInterval() + 10*time.Second
		gap := now.Sub(m.exitHatchLast)
		if gap < 0 || gap > maxGap {
			m.resetExitHatchSeriesWith("gap", m.admissionPriority, gap)
		}
	}
	if m.exitHatchSince.IsZero() {
		m.exitHatchSince = now
	}
	m.exitHatchLast = now
	if now.Sub(m.exitHatchSince) >= exitHatchDelay {
		m.exitHatchAfter = true
		return busyness{}
	}
	return busyness{why: WhyReserve, text: fmt.Sprintf("candidate %.1f does not fit without reserves; exit hatch after %s of continuous qualifying measurements", candidate, exitHatchDelay), key: reasonCandidateDoesNotFit}
}

func (m *machine) resetExitHatchSeries(reason string) {
	m.resetExitHatchSeriesWith(reason, m.admissionPriority, 0)
}

func (m *machine) resetExitHatchSeriesWith(reason string, priority bool, gap time.Duration) {
	if !m.exitHatchSince.IsZero() {
		m.recordExitHatchReset(reason, priority, m.exitHatchSince, m.exitHatchLast.Sub(m.exitHatchSince), gap)
	}
	m.exitHatchSince = time.Time{}
	m.exitHatchLast = time.Time{}
	m.exitHatchAfter = false
}

func (m *machine) reserveForecastBusy(sum, unseen, candidate float64) busyness {
	if float64(m.runnable)+sum+candidate >= m.runnableLimit {
		return busyness{why: WhyReserve, text: fmt.Sprintf("runnable %.0f plus %.1f of the live reserves plus %.1f of this task reaches %.0f", m.runnable, sum, candidate, m.runnableLimit), key: reasonRunnableAndReservesOver}
	}
	if !m.avg1Known {
		// Admitted tasks the load average does not show yet cannot be told
		// apart from free room without it, as in the exit hatch.
		return busyness{why: WhyReserve, text: "load average 1m is unknown", key: reasonLA1Unknown}
	}
	la1Candidate := m.la1Impact(candidate, unseen)
	m.decision.LA1Term = &la1Candidate
	if m.avg1+unseen+la1Candidate < m.runnableLimit {
		return busyness{}
	}
	return busyness{why: WhyReserve, text: fmt.Sprintf("load average 1m %.1f plus %.1f of the admitted tasks plus %.1f of this task reaches %.0f", m.avg1, unseen, la1Candidate, m.runnableLimit), key: reasonLA1Forecast}
}

var trialHistoryWarning atomic.Bool

func warnTrialHistory(err error) {
	if trialHistoryWarning.CompareAndSwap(false, true) {
		fmt.Fprintf(os.Stderr, "graft: CPU class history unavailable; using the previous P90 estimate: %v\n", err)
	}
}

// la1ImpactCalm is the share of the runnable limit below which the load
// average and the admitted tasks it does not show yet leave room for the
// scaled LA1 term. Over three days of the trial (08.12–11.12) the scaled term
// let tasks in at a higher load more often than the full one under-counted
// them; below 10 of a limit of 12 it kept a quarter of its early admissions
// with 1 of 565 over 13.2 (ticket admission-queue-saturated-idle-cpu).
const la1ImpactCalm = 10.0 / 12

// la1RuleCalm names the LA1 rule in the admission journal: the candidate's
// term is scaled by its active duration only below la1ImpactCalm.
const la1RuleCalm = "calm-10/12"

// la1Impact is the candidate's LA1 term with la1_impact on: it is scaled by
// the active duration read with the candidate, not by a later history, and
// only while the load average and the unseen admitted cores are below
// la1ImpactCalm of the limit; above it the term is the full candidate.
func (m *machine) la1Impact(candidate, unseen float64) float64 {
	if !m.l.LA1ImpactOn() || m.avg1+unseen >= la1ImpactCalm*m.runnableLimit {
		return candidate
	}
	return m.trial.la1Term(candidate)
}

// capCandidate drops an estimate that could never fit under the limit: such a
// task starts by the plain rule (load and live reserves below the limit), one
// at a time, since the next candidate sees its reserve. Smaller estimates count
// in full.
func capCandidate(candidate, limit float64) float64 {
	if limit > 0 && candidate >= limit {
		return 0
	}
	return candidate
}

// firstUnmeasuredAdmission keeps the queue closed briefly after an admission,
// until its first CPU window should have been sampled. After that grace period
// the expected reserve continues to protect tasks whose CPU cannot be read.
func firstUnmeasuredAdmission(lockPath string, now time.Time, grace time.Duration) (string, time.Time, bool, error) {
	files, err := lock.LiveDataRaw(filepath.Dir(lockPath), admittedPattern(lockPath))
	if err != nil {
		return "", time.Time{}, false, err
	}
	var firstTask string
	var retryAt time.Time
	for _, file := range files {
		d, at, unknownAdmission, err := decodeAdmissionRecord(file)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", time.Time{}, false, err
		}
		_, _, hasEMA, malformedMeasurement := parseAdmissionMeasurements(d)
		if !unknownAdmission && d.CPUError == "" && hasEMA && !malformedMeasurement {
			continue
		}
		if d.Waiting && !unknownAdmission {
			// No CPU of it to wait for yet: it counts in full meanwhile.
			continue
		}
		if unknownAdmission {
			at = notAfter(at, now)
		}
		until := at.Add(grace)
		if now.Before(until) && (retryAt.IsZero() || until.Before(retryAt)) {
			task := d.Task
			if unknownAdmission || task == "" {
				task = "unknown task"
			}
			firstTask, retryAt = task, until
		}
	}
	return firstTask, retryAt, !retryAt.IsZero(), nil
}

// loadAvgTau is the time constant of the kernel's 1-minute load average: a
// load of c that starts now shows in it as c·(1 − e^(−t/τ)).
const loadAvgTau = time.Minute

// admittedPattern names the live record of an admitted task that lives as
// long as the task, past its reserve.
func admittedPattern(lockPath string) string { return filepath.Base(lockPath) + ".*.admitted" }

func liveRecordModTime(path string) (time.Time, error) {
	info, err := admittedRecordStat(path)
	if err != nil {
		return time.Time{}, fmt.Errorf("stat admitted record %s: %w", path, err)
	}
	return info.ModTime(), nil
}

func notAfter(at, now time.Time) time.Time {
	if at.After(now) {
		return time.Time{}
	}
	return at
}

// unseenShare is the share of an admitted task's cores the 1-minute load
// average does not show yet, by the time of its admission.
func (m *machine) unseenShare() func(admitted time.Time) float64 {
	now := reserveAgeNow()
	return func(admitted time.Time) float64 {
		return math.Exp(-max(now.Sub(admitted), 0).Seconds() / loadAvgTau.Seconds())
	}
}

type admittedEstimate struct {
	admissionID    string
	at             time.Time
	expected       float64
	observed       float64
	observedAt     time.Time
	hasObservation bool
	rate           float64
	ema            float64
	rateAt         time.Time
	hasEMA         bool
	cpuError       bool
	waiting        bool
	priority       bool
	task           string
	pastLoad       string
}

// unseenAdmittedCores is how much load from running admitted tasks the load
// average does not show yet. Records without EMA and unreadable records use
// the conservative candidate/observed forecast; measured records use rate minus EMA60.
// A task that waits to start its work counts its expected cores in full.
func unseenAdmittedCores(lockPath string, share func(admitted time.Time) float64) (float64, error) {
	files, err := lock.LiveDataRaw(filepath.Dir(lockPath), admittedPattern(lockPath))
	if err != nil {
		return 0, err
	}
	byAdmission, err := admittedEstimates(files)
	if err != nil {
		return 0, err
	}
	var sum float64
	for _, key := range slices.Sorted(maps.Keys(byAdmission)) {
		estimate := byAdmission[key]
		if estimate.waiting {
			sum += estimate.expected
			continue
		}
		expected := estimate.expected * share(estimate.at)
		observed := estimate.observed * share(estimate.observedAt)
		if estimate.hasEMA && !estimate.cpuError {
			sum += max(0, estimate.rate-estimate.ema) * share(estimate.rateAt)
		} else {
			sum += max(expected, observed)
		}
	}
	return sum, nil
}

// expectedAdmittedCores counts the admitted tasks still running and the cores
// expected of them, what the load average shows of them included.
func expectedAdmittedCores(lockPath string) (records int, cores float64, err error) {
	files, err := lock.LiveDataRaw(filepath.Dir(lockPath), admittedPattern(lockPath))
	if err != nil {
		return 0, 0, err
	}
	byAdmission, err := admittedEstimates(files)
	if err != nil {
		return 0, 0, err
	}
	for _, key := range slices.Sorted(maps.Keys(byAdmission)) {
		cores += byAdmission[key].expected
	}
	return len(byAdmission), cores, nil
}

func admittedEstimates(files []lock.LiveFile) (map[string]admittedEstimate, error) {
	byAdmission := make(map[string]admittedEstimate, len(files))
	for _, file := range files {
		if err := mergeAdmissionEstimate(byAdmission, file); err != nil {
			return nil, err
		}
	}
	return byAdmission, nil
}

func mergeAdmissionEstimate(byAdmission map[string]admittedEstimate, file lock.LiveFile) error {
	d, at, unknownAdmission, err := decodeAdmissionRecord(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	observedAt, rateAt, hasEMA, malformedMeasurement := parseAdmissionMeasurements(d)
	key := d.Admitted
	if key == "" || unknownAdmission {
		key = file.Path
	}
	old, ok := byAdmission[key]
	if !ok {
		old.at = at
	}
	old.expected = max(old.expected, d.Cores)
	if d.AdmissionID != "" {
		old.admissionID = d.AdmissionID
	}
	if unknownAdmission {
		old.expected, old.cpuError = max(old.expected, 4), true
	}
	if d.CPUError != "" || malformedMeasurement {
		old.cpuError = true
	}
	if d.Waiting {
		old.waiting = true
	}
	if d.Priority {
		old.priority = true
		old.task = d.Task
		old.pastLoad = d.PastLoad
	}
	if hasEMA && (!old.hasEMA || rateAt.After(old.rateAt)) {
		old.rate, old.ema, old.rateAt, old.hasEMA = d.Rate, d.EMA, rateAt, true
	}
	if !observedAt.IsZero() && (!old.hasObservation || observedAt.After(old.observedAt)) {
		old.observed, old.observedAt, old.hasObservation = d.ObservedCores, observedAt, true
	}
	byAdmission[key] = old
	return nil
}

func decodeAdmissionRecord(file lock.LiveFile) (reserveData, time.Time, bool, error) {
	var d reserveData
	if err := json.Unmarshal(file.Data, &d); err != nil { //nolint:error-masking // Malformed live records conservatively become unknown reservations.
		mtime, statErr := liveRecordModTime(file.Path)
		if statErr != nil {
			return d, time.Time{}, false, statErr
		}
		mtime = notAfter(mtime, reserveAgeNow())
		d.Cores = 4
		d.CPUError = "invalid admitted JSON"
		d.Admitted = file.Path
		return d, mtime, true, nil
	}
	at, err := time.Parse(time.RFC3339Nano, d.Admitted)
	unknownAdmission := err != nil
	if unknownAdmission {
		at, err = liveRecordModTime(file.Path)
		if err != nil {
			return d, time.Time{}, true, err
		}
		at = notAfter(at, reserveAgeNow())
	}
	return d, at, unknownAdmission, nil
}

func parseAdmissionMeasurements(d reserveData) (observedAt, rateAt time.Time, hasEMA, malformed bool) {
	malformedMeasurement := false
	if d.ObservedAt != "" {
		parsed, err := time.Parse(time.RFC3339Nano, d.ObservedAt)
		if err != nil { //nolint:fallback-return,silent-error-handling // An invalid observation time disables measurement and keeps the candidate fallback.
			malformedMeasurement = true
		} else {
			observedAt = parsed
		}
	}
	if d.At != "" {
		parsed, parseErr := time.Parse(time.RFC3339Nano, d.At)
		if parseErr != nil { //nolint:silent-error-handling // An invalid rate timestamp disables measurement and keeps the candidate fallback.
			malformedMeasurement = true
		} else if !malformedMeasurement {
			rateAt, hasEMA = parsed, true
		}
	}
	if malformedMeasurement {
		return observedAt, time.Time{}, false, true
	}
	return observedAt, rateAt, hasEMA, false
}

func liveReserveCores(lockPath string) (float64, error) {
	dir, pattern := filepath.Dir(lockPath), filepath.Base(lockPath)+".*.reserve"
	files, err := lock.LiveData(dir, pattern)
	if err != nil {
		return 0, err
	}
	var sum float64
	for _, file := range files {
		var d reserveData
		if err := json.Unmarshal(file.Data, &d); err != nil {
			return 0, fmt.Errorf("decoding live reserve %s: %w", file.Path, err)
		}
		sum += d.Cores
	}
	return sum, nil
}

func expectedReserveCoresForLoad(kind string, cores float64, l userconfig.MachineLoad) (float64, error) {
	tc, err := readTrialCandidates(kind, cores)
	if err != nil {
		return 0, err
	}
	return tc.selected(cores, l), nil
}

// trialCandidates are the admission candidates of both rules and the class's
// mean active duration, read once where the admission selects its candidate.
// The candidates are uncapped; the runnable limit of the decision caps them.
type trialCandidates struct {
	old     float64 // the previous P90 estimate, or the explicit cores
	next    float64 // the class-history estimate, or old until it has 20 samples
	activeS float64 // the class's mean active seconds; 0 when unknown
}

// selected is the candidate the admission uses: the class-history one when
// mean_candidate is on and no cores are explicit, else the previous P90 one.
func (tc trialCandidates) selected(explicitCores float64, l userconfig.MachineLoad) float64 {
	if l.MeanCandidateOn() && explicitCores <= 0 {
		return tc.next
	}
	return tc.old
}

// la1Term is the candidate's share of the LA1 forecast after its active
// duration: a short task does not reach its full cores in the 1-minute average.
func (tc trialCandidates) la1Term(candidate float64) float64 {
	if tc.activeS <= 0 {
		return candidate
	}
	return candidate * (1 - math.Exp(-tc.activeS/60))
}

// readTrialCandidates reads both candidates once; only the previous P90
// estimate failing fails the admission.
func readTrialCandidates(kind string, explicitCores float64) (trialCandidates, error) {
	old, err := previousP90Candidate(kind, explicitCores)
	if err != nil {
		return trialCandidates{}, err
	}
	return withClassCandidate(kind, explicitCores, old), nil
}

// withClassCandidate adds the class-history candidate to old. The class
// history is a trial input, not a condition of admission: when it cannot be
// read, the new candidate is the previous P90 estimate with no active
// duration, and the process warns once.
func withClassCandidate(kind string, explicitCores, old float64) trialCandidates {
	next, activeS, err := classCandidate(kind, explicitCores, old)
	if err != nil {
		warnTrialHistory(err)
		next, activeS = old, 0
	}
	return trialCandidates{old: old, next: next, activeS: activeS}
}

// previousP90Candidate is the candidate of the previous rule: explicit cores,
// or the P90 of the profile's last 20 whole-task measures, split or not.
func previousP90Candidate(kind string, explicitCores float64) (float64, error) {
	if explicitCores > 0 {
		return explicitCores, nil
	}
	return stats.ExpectedCores(strings.TrimSuffix(kind, "|split"))
}

// classCandidate reads the class history once: the new candidate, which stays
// old while cores are explicit or the class has fewer than 20 samples, and the
// class's mean active duration.
func classCandidate(kind string, explicitCores, old float64) (next, activeS float64, err error) {
	cores, activeS, count, ok, err := stats.ExpectedClass(kind)
	if err != nil {
		return 0, 0, fmt.Errorf("reading the CPU class history of %s: %w", kind, err)
	}
	if explicitCores <= 0 && ok && count >= 20 {
		return cores, activeS, nil
	}
	return old, activeS, nil
}

// reservation is a live reserve: release gives it back, since is when it
// began, end says how it ended and stoppedAt when; start starts a reserve
// made held (Admission.ReserveStart), and does nothing to one already started.
type reservation struct {
	release   func() error
	since     time.Time
	end       func() string
	stoppedAt func() time.Time
	start     func()
}

// startAdmission writes the live record of an admitted task, which the
// forecast counts until the task's release, and starts its reserve. A held
// admission's task has not started its work: its reserve and record stay
// whole from their creation until start, with no moment the reserve poll
// could end them first.
func startAdmission(lockPath, name string, cores float64, cap time.Duration, log io.Writer, held bool, identity admissionIdentity) (reservation, error) {
	identity.admitted = time.Now().Format(time.RFC3339Nano)
	identity.id = identity.admitted
	a := &admittedRecord{dir: filepath.Dir(lockPath), pattern: admittedPattern(lockPath), name: name, cores: cores, priority: identity.priority, pastLoad: identity.pastLoad, admissionID: identity.id}
	a.admitted = identity.admitted
	rel, err := a.write(a.data(held), "admitted task")
	if err != nil {
		return reservation{release: released, since: time.Now()}, err
	}
	a.baseRel = rel
	loadLockBeforeRelease()
	res, err := startReserve(lockPath, name, cores, cap, a.observed, a.cpuError, log, held, identity)
	if err != nil {
		return reservation{release: released, since: res.since}, errors.Join(err, a.baseRel())
	}
	startPoll, release := res.start, res.release
	var once sync.Once
	res.start = func() {
		once.Do(func() {
			if held {
				a.resume(log)
			}
			startPoll()
		})
	}
	res.release = func() error { return errors.Join(release(), a.release()) }
	return res, nil
}

// admittedRecord is the live record of an admitted task and the measured one
// that stands beside it; its methods hold mu.
type admittedRecord struct {
	mu                   sync.Mutex
	dir, pattern, name   string
	cores                float64
	priority             bool
	pastLoad             string
	admissionID          string
	admitted             string
	baseRel, observedRel func() error
	released             bool
	releaseErr           error
	lastRate, lastEMA    float64
	lastAt               time.Time
}

func (a *admittedRecord) data(waiting bool) reserveData {
	return reserveData{Cores: a.cores, AdmissionID: a.admissionID, Admitted: a.admitted, Task: a.name, Waiting: waiting, Priority: a.priority, PastLoad: a.pastLoad}
}

// write records d as a live file; what names it in the errors.
func (a *admittedRecord) write(d reserveData, what string) (func() error, error) {
	data, err := json.Marshal(d)
	if err != nil {
		return nil, fmt.Errorf("encoding %s: %w", what, err)
	}
	rel, err := lock.Reserve(a.dir, a.pattern, data)
	if err != nil {
		return nil, fmt.Errorf("recording %s: %w", what, err)
	}
	return rel, nil
}

// replaceObserved makes rel the measured record, in place of the last one.
func (a *admittedRecord) replaceObserved(rel func() error) error {
	if a.observedRel != nil {
		if err := a.observedRel(); err != nil {
			return errors.Join(err, rel())
		}
	}
	a.observedRel = rel
	return nil
}

// observed records a CPU measure of the task.
func (a *admittedRecord) observed(rate, ema float64, observedAt time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.released {
		return nil
	}
	d := a.data(false)
	d.Rate, d.EMA, d.At = rate, ema, observedAt.Format(time.RFC3339Nano)
	d.ObservedCores, d.ObservedAt = rate, observedAt.Format(time.RFC3339Nano)
	rel, err := a.write(d,
		"measured admitted cores")
	if err != nil {
		return err
	}
	if err := a.replaceObserved(rel); err != nil {
		return err
	}
	a.lastRate, a.lastEMA, a.lastAt = rate, ema, observedAt
	return nil
}

// cpuError records that the task's CPU could not be read, with its last
// measure.
func (a *admittedRecord) cpuError(readErr error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.released {
		return nil
	}
	d := a.data(false)
	d.CPUError = readErr.Error()
	if !a.lastAt.IsZero() {
		d.Rate, d.EMA = a.lastRate, a.lastEMA
		d.ObservedCores, d.ObservedAt = a.lastRate, a.lastAt.Format(time.RFC3339Nano)
	}
	rel, err := a.write(d, "CPU error for admitted task")
	if err != nil {
		return err
	}
	return a.replaceObserved(rel)
}

// resume starts the record again as at an admission now: the task starts its
// work, and what was measured of its wait no longer stands for it.
func (a *admittedRecord) resume(log io.Writer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.released {
		return
	}
	again := time.Now().Format(time.RFC3339Nano)
	// A record not rewritten stays marked waiting: this graft counts its
	// cores in full, more than the task may use, never less.
	oldAdmitted := a.admitted
	a.admitted = again
	if rel, err := a.write(a.data(false), "admitted task"); err != nil {
		a.admitted = oldAdmitted
		fmt.Fprintf(log, "graft: %s: the reserve starts, but its admitted record stays marked waiting and counts in full: %v\n", a.name, err)
	} else {
		old := a.baseRel
		a.baseRel, a.admitted = rel, again
		if err := old(); err != nil {
			fmt.Fprintf(log, "graft: %s: the reserve starts, but its record marked waiting stays beside the new one and counts in full: %v\n", a.name, err)
		}
	}
	if a.observedRel != nil {
		if err := a.observedRel(); err != nil {
			fmt.Fprintf(log, "graft: %s: restarting the reserve: %v\n", a.name, err)
		}
		a.observedRel = nil
	}
	a.lastAt = time.Time{}
}

// release removes the records once; later calls say how that went.
func (a *admittedRecord) release() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.released {
		return a.releaseErr
	}
	a.released = true
	if a.observedRel != nil {
		a.releaseErr = a.observedRel()
	}
	a.releaseErr = errors.Join(a.releaseErr, a.baseRel())
	return a.releaseErr
}

type reserveSample struct {
	at  time.Time
	cpu float64
}

type reservePollState struct {
	samples          []reserveSample
	reserveDropped   bool
	haveObserved     bool
	observed         float64
	readErrorLogged  bool
	cpuErrorActive   bool
	cpuErrorPending  bool
	writeErrorLogged bool
	lastEMAAt        time.Time
	ema              float64
	lastRate         float64
	haveRate         bool
	// now is reservePollNow as the reserve started: the goroutine outlives
	// the call and must not read the package variable a test may swap.
	now func() time.Time
}

func (state *reservePollState) readError(name string, err error, log io.Writer) {
	if !state.readErrorLogged {
		fmt.Fprintf(log, "graft: %s: reading reserved CPU: %v\n", name, err)
		state.readErrorLogged = true
	}
	state.samples = nil
}

func (state *reservePollState) sampleSpeed(cpu float64, at time.Time, window time.Duration) (float64, bool) {
	state.samples = append(state.samples, reserveSample{at: at, cpu: cpu})
	for len(state.samples) > 1 && at.Sub(state.samples[1].at) >= window {
		state.samples = state.samples[1:]
	}
	if len(state.samples) < 2 || at.Sub(state.samples[0].at) < window {
		return 0, false
	}
	speed := max((cpu-state.samples[0].cpu)/at.Sub(state.samples[0].at).Seconds(), 0)
	return speed, true
}

func (state *reservePollState) updateEMA(speed float64, at time.Time) {
	if state.lastEMAAt.IsZero() {
		state.lastEMAAt = at
	}
	dt := max(at.Sub(state.lastEMAAt), 0).Seconds()
	if !state.haveRate {
		state.ema = speed + (state.ema-speed)*math.Exp(-dt/loadAvgTau.Seconds())
		state.haveRate = true
	} else {
		state.ema = state.lastRate + (state.ema-state.lastRate)*math.Exp(-dt/loadAvgTau.Seconds())
	}
	state.lastEMAAt = at
	state.lastRate = speed
}

func (state *reservePollState) updateObservation(speed float64, at time.Time, onCPU func(float64, float64, time.Time) error, force bool) (bool, error) {
	state.updateEMA(speed, at)
	if !force && state.haveObserved && !reserveEstimateChanged(state.observed, speed) {
		return true, nil
	}
	if onCPU != nil {
		if err := onCPU(speed, state.ema, at); err != nil {
			return false, err
		}
	}
	state.observed, state.haveObserved = speed, true
	return true, nil
}

func (state *reservePollState) logWriteError(name string, err error, log io.Writer) {
	if !state.writeErrorLogged {
		fmt.Fprintf(log, "graft: %s: recording measured reserved CPU: %v\n", name, err)
		state.writeErrorLogged = true
	}
}

func (state *reservePollState) handleTick(name string, cores float64, window time.Duration, readCPU func(int) (float64, error), onCPU func(float64, float64, time.Time) error, onError func(error) error, setEnd func(string), drop func(), log io.Writer) {
	cpu, err := readCPU(os.Getpid())
	if err != nil {
		newEpisode := !state.cpuErrorActive
		state.cpuErrorActive = true
		state.cpuErrorPending = true
		state.readError(name, err, log)
		if newEpisode && onError != nil {
			if recordErr := onError(err); recordErr != nil {
				state.logWriteError(name, recordErr, log)
			}
		}
		return
	}
	state.cpuErrorActive = false
	now := state.now
	if now == nil {
		// A state built in place, as a test does, polls in its own goroutine.
		now = reservePollNow
	}
	at := now()
	speed, ready := state.sampleSpeed(cpu, at, window)
	if !ready {
		return
	}
	if !state.reserveDropped && speed < cores/2 {
		if state.cpuErrorPending {
			_, err := state.updateObservation(speed, at, onCPU, true)
			if err != nil {
				state.logWriteError(name, err, log)
				return
			}
			state.cpuErrorPending = false
			return
		}
		// Track the low-rate phase for EMA, but retain the expected reservation
		// until the existing half-candidate release threshold is reached.
		state.updateEMA(speed, at)
		return
	}
	updated, err := state.updateObservation(speed, at, onCPU, state.cpuErrorPending)
	if err != nil {
		state.logWriteError(name, err, log)
		return
	}
	if !updated {
		return
	}
	state.cpuErrorPending = false
	if state.reserveDropped {
		return
	}
	state.reserveDropped = true
	setEnd("cpu")
	drop()
}

// pollStart starts a held reserve poll as at an admission at at; the poll
// closes ack once it has.
type pollStart struct {
	at  time.Time
	ack chan struct{}
}

func runReservePoll(name string, cores float64, cap, interval, window time.Duration, admitted time.Time, pollNow func() time.Time, readCPU func(int) (float64, error), onCPU func(float64, float64, time.Time) error, onError func(error) error, log io.Writer, done <-chan struct{}, held bool, ctl <-chan pollStart, setEnd func(string), drop func()) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(log, "graft: %s: panic in reserve poll: %v\n", name, r)
			setEnd("panic")
			drop()
		}
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	deadline := time.NewTimer(cap)
	defer deadline.Stop()
	tickC, deadlineC := ticker.C, deadline.C
	if held {
		// A held reserve neither ends at its cap nor by CPU until it starts.
		ticker.Stop()
		deadline.Stop()
		tickC, deadlineC = nil, nil
	}
	state := reservePollState{lastEMAAt: admitted, now: pollNow}
	for {
		select {
		case <-done:
			return
		case <-deadlineC:
			deadlineC = nil
			setEnd("cap")
			drop()
		case <-tickC:
			state.handleTick(name, cores, window, readCPU, onCPU, onError, setEnd, drop, log)
		case c := <-ctl:
			if held {
				held = false
				state = reservePollState{lastEMAAt: c.at, now: pollNow}
				ticker.Reset(interval)
				deadline.Reset(cap)
				tickC, deadlineC = ticker.C, deadline.C
			}
			close(c.ack)
		}
	}
}

func startReserve(lockPath, name string, cores float64, cap time.Duration, onCPU func(float64, float64, time.Time) error, onError func(error) error, log io.Writer, held bool, identity admissionIdentity) (reservation, error) {
	now := time.Now()
	since := now
	if identity.admitted == "" {
		identity.admitted = now.Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(reserveData{Cores: cores, AdmissionID: identity.id, Admitted: identity.admitted, Task: name, Priority: identity.priority, PastLoad: identity.pastLoad})
	if err != nil {
		return reservation{release: released, since: since}, fmt.Errorf("encoding reserve: %w", err)
	}
	rel, err := lock.Reserve(filepath.Dir(lockPath), filepath.Base(lockPath)+".*.reserve", raw)
	if err != nil {
		return reservation{release: released, since: since}, err
	}
	var mu sync.Mutex
	end := ""
	var stoppedAt time.Time
	done := make(chan struct{})
	var once sync.Once
	setEnd := func(value string) {
		mu.Lock()
		if end == "" {
			end = value
		}
		mu.Unlock()
	}
	setStoppedAt := func() {
		mu.Lock()
		if stoppedAt.IsZero() {
			stoppedAt = time.Now()
		}
		mu.Unlock()
	}
	var dropOnce sync.Once
	var dropErr error
	drop := func() {
		dropOnce.Do(func() {
			dropErr = rel()
			if dropErr != nil {
				fmt.Fprintf(log, "graft: %s: releasing reserve: %v\n", name, dropErr)
			}
			setStoppedAt()
		})
	}
	// The goroutine outlives the call: it reads its settings from here, not
	// from the package variables a test may swap meanwhile.
	interval, window, readCPU, pollNow := reservePollInterval, reserveWindow, reserveCPUReader, reservePollNow
	ctl := make(chan pollStart)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		runReservePoll(name, cores, cap, interval, window, now, pollNow, readCPU, onCPU, onError, log, done, held, ctl, setEnd, drop)
	}()
	// start starts a held poll and waits until it has; a poll that has ended
	// takes nothing.
	start := func() {
		c := pollStart{at: time.Now(), ack: make(chan struct{})}
		select {
		case ctl <- c:
			select {
			case <-c.ack:
			case <-exited:
			}
		case <-exited:
		}
	}
	return reservation{
		release: func() error {
			once.Do(func() { setEnd("done"); close(done) })
			drop()
			return dropErr
		},
		since:     since,
		end:       func() string { mu.Lock(); defer mu.Unlock(); return end },
		stoppedAt: func() time.Time { mu.Lock(); defer mu.Unlock(); return stoppedAt },
		start:     start,
	}, nil
}

// quietMode reads only akit's quiet-until state. Queue polling must not run
// the machine meter: it reads procfs, disk state and pressure windows.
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
	// holdReserve makes the admission's reserve start held (HoldReserve).
	holdReserve bool
	l           userconfig.MachineLoad
	limits      pressure.Limits
	limitsErr   error
	log         io.Writer
	name, kind  string
	pastLoad    string
	// rush reads akit's rush mode for the task's work tree; rushState is
	// what it gave for the last reading of the machine. rushPass is set when
	// that reading passed the CPU load limit by it, the machine's threads
	// taking the task beside rushCores of the rushRecords tasks admitted.
	rush        *rushWatch
	rushState   rushState
	rushPass    bool
	rushRecords int
	rushCores   float64
	meter       machineMeter
	lastView    pressure.Verdict
	haveView    bool

	lastLoggedExitHatchSince time.Time
	lastLoggedPriorityNames  string
	loggedWaitKeys           map[waitReasonIdentity]struct{}
	lastLoggedWaitAt         time.Time
	lastLoggedWaitKey        waitReasonIdentity
	admissionPriority        bool
	// admissionStart is when the admission began, the queue included.
	admissionStart time.Time
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
	// runnable is the last count of the tasks ready to run.
	runnable      float64
	runnableLimit float64
	runnableKnown bool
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
	waits          Waits
	waitSpans      []stats.WaitSpan
	candidate      float64
	candidateKnown bool
	trial          trialCandidates
	trialKnown     bool
	decision       admissionDecision
	exitHatch      bool
	exitHatchSince time.Time
	exitHatchLast  time.Time
	exitHatchAfter bool
	lastWaitText   string
	// priorityBudget is the budget a priority task found on entry, when
	// entryBudgetKnown.
	priorityBudget   time.Duration
	entryBudgetKnown bool
	// spentNoted and budgetWarned keep the note of a spent budget and the
	// warning of one not counted to once per task.
	spentNoted   bool
	budgetWarned bool
	// starting is set once the task is admitted: a note of a spent budget
	// then says it starts.
	starting bool
	// owed are the waits counted with the load lock held, for the budget.
	owed         [][2]time.Time
	priorityNow  string
	waitedBehind string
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
	return &machine{l: l, limits: limits, limitsErr: limitsErr, log: log, name: name, kind: kind, now: time.Now, sleep: sleep, meter: pressureMeterFactory(proc), waits: Waits{}, admissionStart: time.Now()}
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

// BusyNow tells whether Wait would wait now, without entering the queue: a
// task holds the queue's lock at lockPath (starting, or settling after its
// start), or the machine measures Wait uses, read once, say busy. A missing
// measure is skipped and reported as it is in Wait. An empty lockPath leaves
// out the queue and its reserves: the machine alone is checked.
func BusyNow(ctx context.Context, name, kind string, l userconfig.MachineLoad, lockPath string, log io.Writer) (bool, error) {
	return BusyNowWithReservesAndCores(ctx, name, kind, l, lockPath, lockPath != "", 0, log)
}

// BusyNowWithReservesAndCores checks the same candidate Wait would reserve;
// cores overrides its estimate when the caller supplies --cores.
func BusyNowWithReservesAndCores(ctx context.Context, name, kind string, l userconfig.MachineLoad, lockPath string, queue bool, cores float64, log io.Writer) (bool, error) {
	return busyNow(ctx, name, kind, l, lockPath, queue, false, cores, log)
}

// BusyNowForPriority is BusyNowWithReserves with the queue for a priority
// task: a holder of the load lock counts, and a priority ticket queued, which
// it would queue behind, not an ordinary ticket, which it would go ahead of.
func BusyNowForPriority(ctx context.Context, name, kind string, l userconfig.MachineLoad, lockPath string, log io.Writer) (bool, error) {
	return busyNow(ctx, name, kind, l, lockPath, lockPath != "", true, 0, log)
}

// BusyNowForPriorityWithCores is BusyNowForPriority with an explicit candidate.
func BusyNowForPriorityWithCores(ctx context.Context, name, kind string, l userconfig.MachineLoad, lockPath string, cores float64, log io.Writer) (bool, error) {
	return busyNow(ctx, name, kind, l, lockPath, lockPath != "", true, cores, log)
}

func busyNow(ctx context.Context, name, kind string, l userconfig.MachineLoad, lockPath string, queue, priority bool, cores float64, log io.Writer) (bool, error) {
	if queue {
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
	if _, err := m.setTrialCandidate(kind, cores, l); err != nil {
		return false, err
	}
	b, err := m.busy(ctx, true)
	if err != nil || b.why != "" || lockPath == "" {
		b, err = m.finishSkippedLoadAvg(b, err)
		return b.why != "", err
	}
	b, err = m.reservesBusy(lockPath)
	b, err = m.finishSkippedLoadAvg(b, err)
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
	reasonFirstMeasure            = "first_measure"
	reasonRunnableUnknown         = "runnable_unknown"
	reasonLA1Unknown              = "la1_unknown"
	reasonLA1ExitHatch            = "la1_unseen_exit_hatch"
	reasonLA1Forecast             = "la1_unseen_forecast"
	reasonRunnableOver            = "runnable_over"
	reasonRunnableAndReservesOver = "runnable_and_reserves_over"
	reasonCandidateDoesNotFit     = "candidate_does_not_fit"
)

// measures are the rule's measures as the waits name them, with what sets
// each limit.
var measures = map[string]struct{ why, setting string }{
	pressure.CPU:       {WhyLoad, "pressure.yaml runnable"},
	pressure.IO:        {WhyIO, "pressure.yaml max_io_full"},
	pressure.Writeback: {WhyWriteback, "pressure.yaml max_dirty_mb, else vm.dirty_background_bytes or _ratio"},
	pressure.Swap:      {WhySwap, "pressure.yaml max_mem_some, max_swap_kbs"},
	pressure.Quiet:     {WhyQuiet, "busy --quiet-off ends it"},
}

// busy says why the machine cannot take a heavy task now, nothing when it
// can, by akit's rule: the tasks ready to run at or above runnable, read
// once, a disk freeze going on or the IO pressure of the last 5 seconds at
// or above its limit, or the memory pressure above its limit while the
// machine swaps. fresh measures the swapping, and without the disk state
// source the IO pressure, over the configured swap window; otherwise since
// the last call. A measure the system lacks is
// skipped and told once.
func (m *machine) busy(ctx context.Context, fresh bool) (busyness, error) {
	m.skippedLoadAvg = false
	m.decision = admissionDecision{}
	m.exitHatch = false
	if m.candidateKnown {
		m.decision.Candidate = new(m.candidate)
	}
	if m.limitsErr != nil {
		return busyness{}, fmt.Errorf("reading pressure limits: %w", m.limitsErr)
	}
	v, err := m.meter.Check(ctx, m.limits, m.kind, fresh)
	if err != nil {
		return busyness{}, fmt.Errorf("measuring the machine: %w", err)
	}
	v = m.withoutCPUPressure(v)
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
	if v.Busy() {
		// A measure graft does not know yet still makes the machine busy.
		ms, known := measures[v.Measure]
		b = busyness{why: v.Measure, text: v.Why(), key: pressureReasonKey(v)}
		if known {
			b.why = ms.why
			if b.text == v.Why() {
				b.text = fmt.Sprintf("%s (%s)", v.Why(), ms.setting)
			}
		}
	}
	return b, nil
}

func pressureReasonKey(v pressure.Verdict) string {
	key := "pressure:" + v.Measure
	switch v.Measure {
	case pressure.CPU:
		cause := "runnable_over"
		if float64(v.Load.Runnable) < v.Limit {
			cause = "la1_over"
		}
		if !v.Load.HalfUntil.IsZero() {
			cause += ":half"
		}
		return key + ":" + cause
	case pressure.IO:
		if v.Load.Disk != nil && v.Load.Disk.Open && !v.Load.Disk.OpenCapped {
			return key + ":freeze"
		}
		return key + ":psi"
	default:
		return key
	}
}

func (m *machine) withoutCPUPressure(v pressure.Verdict) pressure.Verdict {
	m.rushPass = m.rushState.eligible() && m.rushFits(v.Load.Threads)
	if !m.ignoreCPUPressure && !m.passesCPU() {
		return v
	}
	skipped := v.Skipped
	v = pressure.Rule(v.Load, m.limits, append(slices.Clone(skipped), pressure.ErrNoRunnable, pressure.ErrNoLoadAvg))
	v.Skipped = skipped
	return v
}

func (m *machine) recordLoadDecision(v pressure.Verdict) {
	m.runnable = float64(v.Load.Runnable)
	m.runnableKnown = !slices.Contains(v.Skipped, pressure.ErrNoRunnable)
	m.avg1, m.avg1Known = v.Load.Avg1, !slices.Contains(v.Skipped, pressure.ErrNoLoadAvg)
	// The limit the reserves and the admitted tasks the load does not show
	// yet are counted against: the rule's own, half the threads in half mode.
	m.runnableLimit = m.limits.RunnableLimit(v.Load)
	if v.Measure == pressure.CPU {
		m.runnableLimit = v.Limit
	}
	m.decision = admissionDecision{}
	if !slices.Contains(v.Skipped, pressure.ErrNoLoadAvg) {
		m.decision.LA1 = new(v.Load.Avg1)
	}
	if !slices.Contains(v.Skipped, pressure.ErrNoRunnable) {
		m.decision.Runnable = new(float64(v.Load.Runnable))
	}
	if m.runnableLimit > 0 {
		m.decision.Limit = new(m.runnableLimit)
	}
	if m.candidateKnown {
		m.decision.Candidate = new(m.candidate)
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
