// Package lock provides the repository locks graft takes: an exclusive lock
// around commits, and named read/write locks that let parallel agents share a
// work tree (many test runs at once, a restart alone).
//
// Every lock is an OS file lock (flock, LockFileEx): taking it is atomic and it
// disappears with the process that held it, so a crash never leaves a stale
// lock behind.
package lock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/akit/v2/pause"
	"github.com/aiseeq/akit/v2/waitmem"

	"github.com/aiseeq/graft/v2/internal/progress"
	"github.com/aiseeq/graft/v2/internal/unreadlog"
)

// retryDelay is how often a waiting process retries the lock.
const retryDelay = 200 * time.Millisecond

// behindDelay is how often a waiter that is not the head looks at the ticket
// ahead of it. Every look costs an open, a lock and quiet mode's file, tens of
// waiters stand for hours, and only the head may start.
const behindDelay = time.Second

// Mode is how a lock is held.
type Mode int

// Lock modes: any number of shared holders, or one exclusive holder.
const (
	Shared Mode = iota
	Exclusive
)

func (m Mode) String() string {
	if m == Shared {
		return "read"
	}
	return "write"
}

var holderProcessInfo = processInfo
var holderPIDNamespace = pidNamespaceInode

func holderNote(holder string, mode Mode, log io.Writer) []byte {
	if log == nil {
		log = os.Stderr
	}
	start, _, err := holderProcessInfo(os.Getpid())
	if err == nil {
		ns, nsErr := holderPIDNamespace(os.Getpid())
		if nsErr == nil {
			return fmt.Appendf(nil, "%s (%s), pid %d, starttime %d, pidns %d, since %s", holder, mode, os.Getpid(), start, ns, time.Now().Format(time.RFC3339))
		}
		err = fmt.Errorf("reading PID namespace: %w", nsErr)
	} else {
		err = fmt.Errorf("reading process start time: %w", err)
	}
	fmt.Fprintf(log, "graft: warning: cannot record lock-holder ancestry; nested-lock detection may not apply: %v\n", err)
	return plainHolderNote(holder, mode)
}

// plainHolderNote names the holder without what a graft it started knows its
// ancestor by: every graft that reads such a note waits.
func plainHolderNote(holder string, mode Mode) []byte {
	return fmt.Appendf(nil, "%s (%s), pid %d, since %s", holder, mode, os.Getpid(), time.Now().Format(time.RFC3339))
}

// Lock is a held lock.
type Lock struct {
	fl       *os.File
	noteLock *os.File
	note     string
	// beforeUnlock is used by tests to observe the release ordering.
	beforeUnlock func() error
	// Waited is how long taking it waited for other holders; 0 when it
	// was free.
	Waited       time.Duration
	WaitedBehind string
	WaitedQuiet  time.Duration
}

// beforeWaiterRelease lets tests exercise failures after the lock is acquired.
var beforeWaiterRelease = func(string) {}

// Acquire takes the exclusive lock at path. See AcquireMode.
func Acquire(ctx context.Context, path string, timeout time.Duration, holder string, log io.Writer) (*Lock, error) {
	return AcquireMode(ctx, path, Exclusive, timeout, holder, log)
}

// TryAcquire takes the exclusive lock without waiting. A nil lock and nil
// error means another process holds it.
func TryAcquire(path, holder string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating the lock directory: %w", err)
	}
	fl, err := filelock.TryLock(path, filelock.Exclusive)
	if errors.Is(err, filelock.ErrBusy) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
	if err := cleanDeadHolders(path); err != nil {
		filelock.Unlock(fl)
		return nil, err
	}
	text := holderNote(holder, Exclusive, os.Stderr)
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", text)
	if err != nil {
		filelock.Unlock(fl)
		return nil, fmt.Errorf("writing lock holder note: %w", err)
	}
	return &Lock{fl: fl, noteLock: noteLock, note: note}, nil
}

// AcquireFIFO queues a ticket for the lock at path, waits until it heads the
// queue and the lock is free, takes the lock and leaves the queue: one hold of
// a Ticket. It refuses when an ancestor holds the lock. Tickets are shared by
// processes through live files next to the lock, and the tickets no process
// holds are removed while inspecting the queue.
func AcquireFIFO(ctx context.Context, path string, timeout time.Duration, holder string, log io.Writer) (*Lock, error) {
	return AcquireFIFOMode(ctx, path, Exclusive, timeout, holder, log)
}

// AcquireFIFOMode removes the ticket only after acquiring the file lock.
// Consecutive readers can therefore share it, but once a writer heads the
// queue no later reader can take the file lock until the writer releases it.
//
// The messages of the wait do not hold it up. A waiter whose turn has come
// while nobody has read them gives the turn away, and comes back to its place
// once they are read.
func AcquireFIFOMode(ctx context.Context, path string, mode Mode, timeout time.Duration, holder string, out io.Writer) (*Lock, error) {
	log := unreadlog.New(out)
	// Whatever the outcome, the caller's next message follows those of the wait.
	defer log.ReadWithin(context.WithoutCancel(ctx), unreadWait) //nolint:context-background // The messages of a canceled wait are read too, within unreadWait.
	ticket, err := JoinFIFOWithTimeout(ctx, path, holder, false, timeout, log)
	if err != nil {
		return nil, err
	}
	var waited time.Duration
	var behind string // the first one waited behind, whatever a later turn meets
	report := queueWaitReporter{interval: timeout, log: log, queueMessage: new(QueueMessage)}
	for {
		lk, w, err := waitFIFO(ctx, path, mode, ticket.name, holder, report, nil)
		if behind == "" {
			behind = w.Behind
		}
		// The lock is held for this second at most: with a reader the messages
		// are gone by now.
		if err == nil && log.ReadWithin(ctx, unreadWait) {
			if err = ticket.Leave(); err == nil {
				lk.Waited += waited
				lk.WaitedBehind = behind
				return lk, nil
			}
		}
		if lk != nil {
			waited += lk.Waited
			err = errors.Join(err, lk.Release())
		}
		if err = errors.Join(err, ticket.Leave()); err != nil {
			return nil, err
		}
		if !log.Read(ctx) {
			return nil, ctx.Err()
		}
		if ticket, err = ticket.Rejoin(ctx); err != nil {
			return nil, err
		}
	}
}

// unreadWait is how long a waiter with the lock in hand waits for its messages
// to be read.
const unreadWait = time.Second

// FIFOWait is what a wait in a FIFO queue saw, kept also when the wait
// fails: whom it waited behind and how long while quiet mode was on.
type FIFOWait struct {
	Behind string
	Quiet  time.Duration
}

func waitFIFO(waitCtx context.Context, path string, mode Mode, ticket, holder string, report queueWaitReporter, quiet func() (bool, error)) (*Lock, FIFOWait, error) {
	endWait := waitmem.Start()
	defer endWait()
	log := report.log
	var behind string
	var waitedOn string
	var lockWaitStart time.Time
	var waitedQuiet time.Duration
	waitStart := time.Now()
	if report.interval <= 0 {
		report.interval = retryDelay
	}
	nextMessage := time.Now().Add(report.interval)
	seen := func() FIFOWait {
		if behind != "" {
			return FIFOWait{Behind: behind, Quiet: waitedQuiet}
		}
		return FIFOWait{Behind: waitedOn, Quiet: waitedQuiet}
	}
	checkAncestor := ancestorWaitChecker(path, mode, log)
	if err := checkAncestor(); err != nil {
		return nil, seen(), err
	}
	for {
		queue, err := queueForTicket(waitCtx, path, ticket, report)
		if err != nil {
			return nil, seen(), err
		}
		if err := checkAncestor(); err != nil {
			return nil, seen(), err
		}
		if !time.Now().Before(nextMessage) {
			who := describeWait(path)
			if ahead := queueAhead(queue, ticket); ahead > 0 {
				who = fmt.Sprintf("%d ahead in the queue; %s", ahead, who)
			}
			progress.Printf(log, "graft: still waiting for the %s lock %s (%s), waited %s\n", mode, filepath.Base(path), who, time.Since(waitStart).Round(time.Millisecond))
			nextMessage = time.Now().Add(report.interval)
		}
		if queue[0].path == ticket {
			lk, acquired, err := tryAcquireFIFOHead(waitCtx, path, ticket, holder, mode, report)
			if err != nil {
				return nil, seen(), err
			}
			if acquired {
				if !lockWaitStart.IsZero() {
					lk.Waited = time.Since(lockWaitStart)
				}
				w := seen()
				lk.WaitedQuiet, lk.WaitedBehind = w.Quiet, w.Behind
				return lk, w, nil
			}
			if waitedOn == "" {
				lockWaitStart = time.Now()
				waitedOn = Describe(path)
				progress.Printf(log, "graft: waiting for the %s lock %s (%s)\n", mode, filepath.Base(path), describeWait(path))
			}
		}
		if ahead := queueAhead(queue, ticket); ahead > 0 {
			first := queue[0].holder
			if behind == "" {
				behind = first
			}
			report.queueMessage.say(log, filepath.Base(path), first, ahead)
		}
		next := time.Now().Add(queueLook)
		if nextMessage.Before(next) {
			next = nextMessage
		}
		quietWait, err := waitBehind(waitCtx, quiet, ticketAhead(queue, ticket), next)
		waitedQuiet += quietWait
		if err != nil {
			return nil, seen(), err
		}
		// After the first poll the caller counts the entire queue wait.
		report.waits = nil
	}
}

// queueLook is how often a waiter that is not the head reads the whole queue:
// a ticket in it costs every reader an open and a lock, under the guard they
// all take. Between the looks it watches only the ticket ahead of it, without
// which it cannot become the head. A variable for the tests.
var queueLook = 5 * time.Second

// ticketAhead is the ticket right ahead of ticket, empty for the head.
func ticketAhead(queue []queueEntry, ticket string) string {
	ahead := queueAhead(queue, ticket)
	if ahead <= 0 {
		return ""
	}
	return queue[ahead-1].path
}

// waitBehind waits until the ticket ahead leaves the queue or its process
// dies, or until next. With no ticket ahead it waits one retry interval. It
// returns how long quiet mode was on.
func waitBehind(ctx context.Context, quiet func() (bool, error), ahead string, next time.Time) (time.Duration, error) {
	var waitedQuiet time.Duration
	delay := behindDelay
	if ahead == "" {
		delay = retryDelay
	}
	for {
		quietWait, err := waitRetryObserved(ctx, quiet, min(delay, time.Until(next)))
		waitedQuiet += quietWait
		if err != nil || ahead == "" || !time.Now().Before(next) {
			return waitedQuiet, err
		}
		dead, err := gone(ahead)
		if err != nil {
			return waitedQuiet, fmt.Errorf("the queue ticket ahead: %w", err)
		}
		if dead {
			return waitedQuiet, nil
		}
	}
}

// QueueMessage is the line that names who is ahead in the queue. It is said
// once: whoever waits anew, by the same ticket or by another, passes the same
// message on.
type QueueMessage struct {
	// Detail, when set, is what the line adds after the number of those ahead.
	Detail func() string
	said   bool
}

// say says, unless it is said already, that first heads the ahead tickets
// before the caller's one. Other tools know the line by its beginning, up to
// "behind".
func (m *QueueMessage) say(log io.Writer, lockName, first string, ahead int) {
	if m.said {
		return
	}
	m.said = true
	detail := ""
	if m.Detail != nil {
		detail = m.Detail()
	}
	progress.Printf(log, "graft: waiting in the %s queue behind %s (%d ahead)%s; graft queue shows who holds the lock and what the head of the load queue waits for\n", lockName, first, ahead, detail)
}

// queueAhead is how many tickets stand ahead of ticket in queue, which has it.
func queueAhead(queue []queueEntry, ticket string) int {
	return slices.IndexFunc(queue, func(e queueEntry) bool { return e.path == ticket })
}

// tryAcquireFIFOHead checks the queue and lock together under the queue guard.
// A busy lock leaves the ticket queued so a later priority ticket can move
// ahead before any waiter acquires the lock.
func tryAcquireFIFOHead(ctx context.Context, path, ticket, holder string, mode Mode, report queueWaitReporter) (*Lock, bool, error) {
	guard, err := queueGuardWithReport(ctx, path, report)
	if err != nil {
		return nil, false, fmt.Errorf("checking the queue for %s: %w", path, err)
	}
	queue, readErr := readQueue(path)
	if readErr != nil {
		return nil, false, errors.Join(readErr, guard.Close())
	}
	if len(queue) == 0 || queue[0].path != ticket {
		return nil, false, guard.Close()
	}
	lockMode := filelock.Exclusive
	if mode == Shared {
		lockMode = filelock.Shared
	}
	fl, err := filelock.TryLock(path, lockMode)
	if errors.Is(err, filelock.ErrBusy) {
		return nil, false, guard.Close()
	}
	if err != nil {
		return nil, false, errors.Join(fmt.Errorf("locking %s: %w", path, err), guard.Close())
	}
	log := io.Writer(os.Stderr)
	if report.log != nil {
		log = report.log
	}
	text := plainHolderNote(holder, mode)
	if !report.brief {
		text = holderNote(holder, mode, log)
	}
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", text)
	if err != nil {
		filelock.Unlock(fl)
		return nil, false, errors.Join(fmt.Errorf("writing lock holder note: %w", err), guard.Close())
	}
	if err := guard.Close(); err != nil {
		filelock.Unlock(fl)
		return nil, false, errors.Join(fmt.Errorf("closing the queue guard for %s: %w", path, err), releaseLive(noteLock, note))
	}
	return &Lock{fl: fl, noteLock: noteLock, note: note}, true, nil
}

func waitRetryObserved(ctx context.Context, quiet func() (bool, error), pauseFor time.Duration) (time.Duration, error) {
	start := time.Now()
	quietAtStart := false
	if quiet != nil {
		var err error
		quietAtStart, err = quiet()
		if err != nil {
			return 0, err
		}
	}
	err := pause.For(ctx, pauseFor)
	if quietAtStart {
		return time.Since(start), err
	}
	return 0, err
}

func queueForTicket(ctx context.Context, path, ticket string, report queueWaitReporter) ([]queueEntry, error) {
	guard, err := queueGuardWithReport(ctx, path, report)
	if err != nil {
		return nil, err
	}
	queue, readErr := readQueue(path)
	if err := errors.Join(readErr, guard.Close()); err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(queue, func(e queueEntry) bool { return e.path == ticket }) {
		return nil, fmt.Errorf("ticket for lock %s disappeared: %s", filepath.Base(path), ticket)
	}
	return queue, nil
}

type queueEntry struct {
	path   string
	holder string
}

// guardRetry bounds the pause between two tries of a busy queue guard. The
// pause is short and random: a guard is held for a moment only, and a waiter
// that tried again at the fixed period of another one's polling could keep
// finding the guard held by it.
const guardRetry = 20 * time.Millisecond

// GuardWaits collects intervals spent retrying a busy queue guard. Tickets
// used in sequence by one caller can share the same in-memory buffer.
type GuardWaits [][2]time.Time

type queueWaitReporter struct {
	waits        *GuardWaits
	interval     time.Duration
	log          io.Writer
	queueMessage *QueueMessage // set for every wait in the queue
	brief        bool          // see Ticket.HoldsBriefly
}

type queueGuardLock struct {
	fl       *os.File
	noteLock *os.File
	note     string
}

func (g *queueGuardLock) Close() error {
	return releaseLockNoteBeforeFlock(g.noteLock, g.note, func() error { filelock.Unlock(g.fl); return nil })
}

func queueGuard(ctx context.Context, path string) (*queueGuardLock, error) {
	return queueGuardWithReport(ctx, path, queueWaitReporter{interval: retryDelay, log: os.Stderr})
}

func queueGuardWithReport(ctx context.Context, path string, report queueWaitReporter) (*queueGuardLock, error) {
	if report.interval <= 0 {
		report.interval = retryDelay
	}
	if report.log == nil {
		report.log = os.Stderr
	}
	started := time.Now()
	var waitEnd *time.Time
	var endWait func()
	defer func() {
		if endWait != nil {
			endWait()
		}
	}()
	nextMessage := started.Add(report.interval)
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("locking the queue for %s: %w", path, err)
		}
		guard, err := filelock.TryLock(path+".queue.lock", filelock.Exclusive)
		if errors.Is(err, filelock.ErrBusy) {
			guard = nil
			err = nil
		}
		if err != nil {
			return nil, fmt.Errorf("locking the queue for %s: %w", path, err)
		}
		if guard != nil {
			text := holderNote("FIFO queue guard", Exclusive, report.log)
			noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".queue.lock.*.lholder", text)
			if err != nil {
				filelock.Unlock(guard)
				return nil, fmt.Errorf("writing queue lock holder note: %w", err)
			}
			return &queueGuardLock{fl: guard, noteLock: noteLock, note: note}, nil
		}
		if endWait == nil {
			endWait = waitmem.Start()
		}
		// Every waiter takes the guard for milliseconds on each poll, so a
		// busy guard is the normal case: only a wait past the interval is said.
		if !time.Now().Before(nextMessage) {
			progress.Printf(report.log, "graft: still waiting for the write lock %s (%s), waited %s\n", filepath.Base(path)+".queue.lock", Describe(path+".queue.lock"), time.Since(started).Round(time.Millisecond))
			nextMessage = time.Now().Add(report.interval)
		}
		pauseFor := min(time.Millisecond+rand.N(guardRetry), time.Until(nextMessage))
		pauseErr := pause.For(ctx, pauseFor)
		// One interval per busy guard, updated before each retry. A
		// successful first try never touches the ticket's buffer.
		if waits := report.waits; waits != nil {
			if waitEnd == nil {
				*waits = append(*waits, [2]time.Time{started})
				waitEnd = &(*waits)[len(*waits)-1][1]
			}
			*waitEnd = time.Now()
		}
		if pauseErr != nil {
			return nil, fmt.Errorf("locking the queue for %s: %w", path, pauseErr)
		}
	}
}

// enqueue writes this process's ticket, holding it live until AcquireFIFO
// is done. Tickets are .lticket files: graft before them judged a ticket by
// its pid, which from another PID namespace finds every ticket dead.
func enqueue(ctx context.Context, path, holder string, priority bool) (*os.File, string, error) {
	fl, ticket, _, err := placeTicket(ctx, path, ticketText(holder), place{priority: priority}, queueWaitReporter{interval: retryDelay, log: os.Stderr})
	return fl, ticket, err
}

// ticketText is what a ticket says of its holder: who, its pid and since
// when it queued, as a lock holder's note says it of the lock.
func ticketText(holder string) []byte {
	return fmt.Appendf(nil, "%s, pid %d%s%s", holder, os.Getpid(), queuedMark, time.Now().Format(time.RFC3339))
}

const queuedMark = ", queued since "

// ticketQueued is since when a ticket queues by its text, zero when it does
// not say.
func ticketQueued(text string) time.Time {
	i := strings.LastIndex(text, queuedMark)
	if i < 0 {
		return time.Time{}
	}
	if at, err := time.Parse(time.RFC3339, text[i+len(queuedMark):]); err == nil {
		return at
	}
	return time.Time{}
}

// ticketPID is the pid in the text of a ticket, 0 when it has none. The holder
// comes first and may name a pid of its own, so the last one counts.
func ticketPID(text string) int {
	const mark = ", pid "
	i := strings.LastIndex(text, mark)
	if i < 0 {
		return 0
	}
	digits, _, _ := strings.Cut(text[i+len(mark):], ",")
	if pid, err := strconv.ParseUint(digits, 10, 31); err == nil {
		return int(pid)
	}
	return 0
}

// place is where a ticket stands in its queue. The number is the time the
// ticket joined, in milliseconds, so that delay can put an ordinary ticket
// behind those that join up to that much later. A priority ticket has no delay.
type place struct {
	number   uint64
	delay    time.Duration
	priority bool
}

// prefix begins the file name of a ticket at p, all but its random part.
// Priority tickets sort ahead of the digits an ordinary name has there.
func (p place) prefix(path string) string {
	if p.priority {
		return fmt.Sprintf("%s.queue.-%020d.", filepath.Base(path), p.number)
	}
	return fmt.Sprintf("%s.queue.%020d.", filepath.Base(path), p.sorted())
}

// sorted is the number an ordinary ticket at p queues by.
func (p place) sorted() uint64 { return p.number + uint64(max(0, p.delay).Milliseconds()) }

// placeTicket writes a live ticket under the queue guard at p, the place of a
// ticket that left the queue, or, when p has no number, as one that joins now.
// It returns the place it used.
func placeTicket(ctx context.Context, path string, text []byte, p place, report queueWaitReporter) (ticketLock *os.File, ticket string, used place, retErr error) {
	guard, err := queueGuardWithReport(ctx, path, report)
	if err != nil {
		return nil, "", place{}, fmt.Errorf("joining the queue for %s: %w", path, err)
	}
	defer func() {
		if err := guard.Close(); err != nil {
			if ticket != "" {
				err = errors.Join(err, releaseLive(ticketLock, ticket))
				ticketLock, ticket = nil, ""
			}
			retErr = errors.Join(retErr, fmt.Errorf("closing the queue guard for %s: %w", path, err))
		}
	}()
	if p.number == 0 {
		p.number, err = nextNumber(path, time.Now())
		if err != nil {
			return nil, "", place{}, err
		}
	}
	ticketLock, ticket, err = createLive(filepath.Dir(path), p.prefix(path)+"*.lticket", text)
	if err != nil {
		return nil, "", place{}, fmt.Errorf("writing a queue ticket for %s: %w", path, err)
	}
	return ticketLock, ticket, p, nil
}

// nextNumber takes the number of a ticket that joins the queue now, under the
// queue guard: the time in milliseconds, or one more than the last number, so
// that a clock set back never puts a ticket ahead of the queue. Graft before
// 2.173 counted from 1 and adds 1 to whatever it finds here, so its tickets
// keep their turn beside these.
func nextNumber(path string, now time.Time) (uint64, error) {
	sequence, err := lastNumber(path)
	if err != nil {
		return 0, err
	}
	if sequence == ^uint64(0) {
		return 0, fmt.Errorf("queue sequence exhausted for %s", path)
	}
	sequence = max(sequence+1, uint64(max(0, now.UnixMilli())))
	return sequence, writeNumber(path, sequence)
}

// raiseSequence makes the numbers given from now on greater than number, under
// the queue guard.
func raiseSequence(path string, number uint64) error {
	last, err := lastNumber(path)
	if err != nil || last >= number {
		return err
	}
	return writeNumber(path, number)
}

func sequencePath(path string) string { return path + ".queue.next" }

func writeNumber(path string, number uint64) error {
	if err := writeQueueFile(sequencePath(path), []byte(strconv.FormatUint(number, 10))); err != nil {
		return fmt.Errorf("writing the queue sequence for %s: %w", path, err)
	}
	return nil
}

// lastNumber is the last number given in the queue, 0 before the first.
func lastNumber(path string) (uint64, error) {
	data, err := os.ReadFile(sequencePath(path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("reading the queue sequence for %s: %w", path, err)
	}
	if len(data) == 0 {
		return 0, nil
	}
	number, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("reading the queue sequence for %s: %w", path, err)
	}
	return number, nil
}

// rejoinStateWrite restores a rejoined ticket's state; tests replace it to
// make the write fail.
var rejoinStateWrite = writeQueueFile

func writeQueueFile(path string, data []byte) error {
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("writing queue file: %w", err)
	}
	return nil
}

// ticketNames lists the tickets queued for the lock at path, head first, live
// or not.
func ticketNames(path string) ([]string, error) {
	names, err := filepath.Glob(path + ".queue.*.lticket")
	if err != nil {
		return nil, fmt.Errorf("listing the queue for %s: %w", path, err)
	}
	slices.Sort(names)
	return names, nil
}

func readQueue(path string) ([]queueEntry, error) {
	names, err := ticketNames(path)
	if err != nil {
		return nil, err
	}
	entries := make([]queueEntry, 0, len(names))
	for _, ticket := range names {
		dead, err := gone(ticket)
		if err != nil {
			return nil, fmt.Errorf("a queue ticket: %w", err)
		}
		if dead {
			continue
		}
		data, err := os.ReadFile(ticket)
		if errors.Is(err, os.ErrNotExist) || busy(err) {
			// Gone, or a reader holds it to remove it as dead.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading a queue ticket: %w", err)
		}
		entries = append(entries, queueEntry{path: ticket, holder: strings.TrimSpace(string(data))})
	}
	return entries, nil
}

// cleanQueueState is display-side housekeeping. Queue admission never reads or
// removes sidecars, so their errors cannot affect ordinary lock operations.
func cleanQueueState(path string, queue []queueEntry) {
	live := make(map[string]bool, len(queue))
	for _, entry := range queue {
		live[entry.path] = true
	}
	states, err := filepath.Glob(path + ".queue.*.lticket.state")
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: listing orphaned queue state for %s: %v\n", path, err)
		return
	}
	for _, state := range states {
		if !live[strings.TrimSuffix(state, ".state")] {
			if err := os.Remove(state); err != nil && !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(os.Stderr, "graft: removing orphaned queue state %s: %v\n", state, err)
				continue
			}
		}
	}
	const maxTempAge = time.Hour
	temps, err := filepath.Glob(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".queue.*.lticket.state.tmp-*"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: listing temporary queue state for %s: %v\n", path, err)
		return
	}
	for _, temporary := range temps {
		original, ok := atomicfile.OriginalName(filepath.Base(temporary))
		if !ok || !strings.HasPrefix(original, filepath.Base(path)+".queue.") || !strings.HasSuffix(original, ".lticket.state") {
			continue
		}
		ticket := filepath.Join(filepath.Dir(path), strings.TrimSuffix(original, ".state"))
		if !live[ticket] {
			if err := os.Remove(temporary); err != nil && !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(os.Stderr, "graft: removing orphaned temporary queue state %s: %v\n", temporary, err)
			}
			continue
		}
		info, err := os.Stat(temporary)
		if err != nil {
			fmt.Fprintf(os.Stderr, "graft: inspecting temporary queue state %s: %v\n", temporary, err)
			continue
		}
		if time.Since(info.ModTime()) < maxTempAge {
			continue
		}
		if err := os.Remove(temporary); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "graft: removing temporary queue state %s: %v\n", temporary, err)
			continue
		}
	}
}

// AcquireMode takes the lock at path in mode, waiting until incompatible
// holders release it or ctx is cancelled. timeout is the interval between
// progress messages while waiting. holder describes this process and is shown
// to anyone who has to wait.
func AcquireMode(ctx context.Context, path string, mode Mode, timeout time.Duration, holder string, log io.Writer) (*Lock, error) {
	return AcquireObserved(ctx, path, mode, timeout, holder, log, nil)
}

// AcquireObserved takes the lock and counts time spent waiting while quiet
// mode is active. quiet is checked once at the start of each retry interval.
func AcquireObserved(ctx context.Context, path string, mode Mode, timeout time.Duration, holder string, log io.Writer, quiet func() (bool, error)) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating the lock directory: %w", err)
	}
	lockMode := filelock.Exclusive
	if mode == Shared {
		lockMode = filelock.Shared
	}
	fl, err := filelock.TryLock(path, lockMode)
	if errors.Is(err, filelock.ErrBusy) {
		fl = nil
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
	var waited time.Duration
	var waitedBehind string
	var waitedQuiet time.Duration
	if fl == nil {
		fl, waited, waitedQuiet, waitedBehind, err = waitForAcquire(ctx, path, mode, timeout, holder, log, quiet)
		if err != nil {
			return nil, err
		}
	}
	if err := cleanDeadHolders(path); err != nil {
		filelock.Unlock(fl)
		return nil, err
	}
	// Holder notes live next to the lock, one per holder: on Windows the
	// locked file itself cannot be read by the processes waiting for it.
	// They are .lholder live files (createLive), not .holder ones named by a
	// pid, which sandboxes in their own PID namespace share.
	text := holderNote(holder, mode, log)
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", text)
	if err != nil {
		filelock.Unlock(fl)
		return nil, fmt.Errorf("writing lock holder note: %w", err)
	}
	return &Lock{fl: fl, noteLock: noteLock, note: note, Waited: waited, WaitedBehind: waitedBehind, WaitedQuiet: waitedQuiet}, nil
}

func waitForAcquire(ctx context.Context, path string, mode Mode, timeout time.Duration, holder string, log io.Writer, quiet func() (bool, error)) (file *os.File, waited time.Duration, quietWaited time.Duration, waitedBehind string, retErr error) {
	endWait := waitmem.Start()
	defer endWait()
	waitedBehind = Describe(path)
	checkAncestor := ancestorWaitChecker(path, mode, log)
	if err := checkAncestor(); err != nil {
		return nil, 0, 0, waitedBehind, err
	}
	warningLog := log
	if warningLog == nil {
		warningLog = os.Stderr
	}
	dir, pattern := filepath.Dir(path), filepath.Base(path)+".*.lwaiter"
	if _, err := LiveDataRaw(dir, pattern); err != nil {
		fmt.Fprintf(warningLog, "graft: warning: cleaning stale lock waiter notes: %v\n", err)
	}
	waiterLock, waiter, err := createLive(dir, pattern, fmt.Appendf(nil, "%s (%s)", holder, mode))
	if err != nil {
		fmt.Fprintf(warningLog, "graft: warning: writing lock waiter note: %v\n", err)
	} else {
		defer func() {
			beforeWaiterRelease(waiter)
			if err := releaseLive(waiterLock, waiter); err != nil {
				fmt.Fprintf(warningLog, "graft: warning: removing lock waiter note %s: %v\n", filepath.Base(waiter), err)
			}
		}()
	}
	start := time.Now()
	interval := timeout
	if interval <= 0 {
		interval = retryDelay
	}
	nextMessage := start.Add(interval)
	progress.Printf(log, "graft: waiting for the %s lock %s (%s)\n", mode, filepath.Base(path), describeWait(path))
	quietWaited = 0
	for {
		lockMode := filelock.Exclusive
		if mode == Shared {
			lockMode = filelock.Shared
		}
		file, err := filelock.TryLock(path, lockMode)
		if errors.Is(err, filelock.ErrBusy) {
			file, err = nil, nil
		}
		if err != nil {
			return nil, 0, quietWaited, waitedBehind, fmt.Errorf("locking %s: %w", path, err)
		}
		if file != nil {
			return file, time.Since(start), quietWaited, waitedBehind, nil
		}
		if err := checkAncestor(); err != nil {
			return nil, 0, quietWaited, waitedBehind, err
		}
		if !time.Now().Before(nextMessage) {
			progress.Printf(log, "graft: still waiting for the %s lock %s (%s), waited %s\n", mode, filepath.Base(path), describeWait(path), time.Since(start).Round(time.Millisecond))
			nextMessage = time.Now().Add(interval)
		}
		intervalStart := time.Now()
		quietAtStart := false
		if quiet != nil {
			quietAtStart, err = quiet()
			if err != nil {
				return nil, 0, quietWaited, waitedBehind, err
			}
		}
		pauseFor := min(retryDelay, time.Until(nextMessage))
		err = pause.For(ctx, pauseFor)
		if quietAtStart {
			quietWaited += time.Since(intervalStart)
		}
		if err != nil {
			return nil, 0, quietWaited, waitedBehind, fmt.Errorf("locking %s: %w", path, err)
		}
	}
}

func warnAncestryOnce(log io.Writer) func(error) {
	warned := false
	return func(err error) {
		if warned {
			return
		}
		warned = true
		fmt.Fprintf(log, "graft: warning: cannot verify lock-holder ancestry; waiting normally: %v\n", err)
	}
}

func ancestorWaitChecker(path string, mode Mode, log io.Writer) func() error {
	warn := warnAncestryOnce(log)
	return func() error {
		return refuseAncestorHolderUsing(path, mode, nil, func(path string) (ancestorIdentity, bool, error) {
			holder, err := ancestorHolderWithWarning(path, os.Getpid(), processInfo, pidNamespaceInode, warn)
			return holder, holder.pid != 0, err
		})
	}
}

func refuseAncestorHolderWith(path string, mode Mode, beforeProbe func() error) error {
	return refuseAncestorHolderUsing(path, mode, beforeProbe, ancestorHolder)
}

func refuseAncestorHolderUsing(path string, mode Mode, beforeProbe func() error, lookup func(string) (ancestorIdentity, bool, error)) error {
	ancestor, found, err := lookup(path)
	if err != nil {
		var unavailable ancestryUnavailableError
		if errors.As(err, &unavailable) {
			return nil
		}
		return fmt.Errorf("checking lock holders for %s: %w", path, err)
	}
	if !found {
		return nil
	}
	if beforeProbe != nil {
		if err := beforeProbe(); err != nil {
			return err
		}
	}
	lockMode := filelock.Exclusive
	if mode == Shared {
		lockMode = filelock.Shared
	}
	probe, err := filelock.TryLock(path, lockMode)
	acquired := err == nil
	if errors.Is(err, filelock.ErrBusy) {
		err = nil
	}
	if err != nil {
		return fmt.Errorf("checking whether lock %s is held: %w", path, err)
	}
	if acquired {
		filelock.Unlock(probe)
		return nil
	}
	current, stillAncestor, err := lookup(path)
	if err != nil {
		var unavailable ancestryUnavailableError
		if errors.As(err, &unavailable) {
			return nil // as on the first lookup: ancestry unproven, keep waiting
		}
		return fmt.Errorf("rechecking lock holders for %s: %w", path, err)
	}
	if stillAncestor && ancestor.sameProcess(current) {
		return fmt.Errorf("%s is held by the parent process %s: the nested process would wait for it forever", filepath.Base(path), current.label())
	}
	return nil
}

// Release gives the lock up.
func (l *Lock) Release() error {
	return releaseLockNoteBeforeFlock(l.noteLock, l.note, func() error {
		var observeErr error
		if l.beforeUnlock != nil {
			observeErr = l.beforeUnlock()
		}
		filelock.Unlock(l.fl)
		return observeErr
	})
}

func cleanDeadHolders(path string) error {
	if _, err := Holders(path); err != nil {
		return fmt.Errorf("cleaning stale lock holder notes: %w", err)
	}
	return nil
}

func releaseLockNoteBeforeFlock(noteLock *os.File, note string, unlock func() error) error {
	return errors.Join(releaseLive(noteLock, note), unlock())
}

// Holders returns the notes of the processes holding the lock at path,
// deleting notes no process holds.
func Holders(path string) ([]string, error) {
	matches, err := filepath.Glob(path + ".*.lholder")
	if err != nil {
		return nil, fmt.Errorf("listing lock holders: %w", err)
	}
	guardMatches, err := filepath.Glob(path + ".queue.lock.*.lholder")
	if err != nil {
		return nil, fmt.Errorf("listing queue guard holders: %w", err)
	}
	guards := make(map[string]struct{}, len(guardMatches))
	for _, match := range guardMatches {
		guards[match] = struct{}{}
	}
	sort.Strings(matches)
	holders := []string{}
	for _, m := range matches {
		if _, guard := guards[m]; guard {
			continue
		}
		dead, err := gone(m)
		if err != nil {
			return nil, fmt.Errorf("a lock holder: %w", err)
		}
		if dead {
			continue
		}
		data, err := os.ReadFile(m)
		if errors.Is(err, os.ErrNotExist) || busy(err) {
			continue // released meanwhile, or being removed as dead
		}
		if err != nil {
			return nil, fmt.Errorf("reading a lock holder: %w", err)
		}
		holders = append(holders, strings.TrimSpace(string(data)))
	}
	return holders, nil
}

func describeWait(path string) string {
	holders, err := Holders(path)
	if err != nil {
		return "holders unknown: " + err.Error()
	}
	for i, holder := range holders {
		identity, ok, err := holderIdentity(holder)
		same := false
		if err == nil && ok {
			same, err = sameAsCurrentProcess(identity, processInfo, pidNamespaceInode)
		}
		switch {
		case err != nil:
			holders[i] = holder + " (identity unknown: " + err.Error() + ")"
		case same:
			holders[i] = "this process, " + holder
		}
	}
	if len(holders) == 0 {
		return "holder unknown"
	}
	return "held by " + strings.Join(holders, "; ")
}

// Describe summarises who holds the lock, for messages.
func Describe(path string) string {
	holders, err := Holders(path)
	switch {
	case err != nil:
		return "holders unknown: " + err.Error()
	case len(holders) == 0:
		return "holder unknown"
	default:
		return "held by " + strings.Join(holders, "; ")
	}
}
