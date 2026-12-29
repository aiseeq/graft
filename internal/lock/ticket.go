package lock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Ticket is a place in the queue of a FIFO lock that outlives one hold of
// the lock: a holder that gives the lock up for a while keeps its place, and
// the priority tickets that joined meanwhile sort ahead of it and take the
// lock first. It is the .lticket file every graft since 2.43 reads, live
// while this process holds it: a crash drops it as it drops any ticket.
type Ticket struct {
	path      string
	holder    string
	text      []byte
	place     place
	fl        *os.File
	name      string
	report    queueWaitReporter
	once      sync.Once
	err       error
	left      bool
	stateMu   sync.Mutex
	stateData []byte
	// joined tells when the ticket's delay is over; delayOver is set once it
	// has been closed.
	joined    time.Time
	delayOver bool
}

const queueStateTextInterval = 30 * time.Second

// QueueState is the admission decision last made by the load queue head.
type QueueState struct {
	Profile    string   `json:"profile"`
	Runnable   *float64 `json:"runnable,omitempty"`
	LA1        *float64 `json:"la1,omitempty"`
	SinceLastS *float64 `json:"since_last_s,omitempty"`
	WaitedS    float64  `json:"waited_s,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	ReasonText string   `json:"reason_text,omitempty"`
	// CoreS is what the task is expected to cost, in core seconds; every
	// ticket under load.order: cost has it from the start, the rest is of the
	// queue's head.
	CoreS *float64 `json:"core_s,omitempty"`
}

// QueueItem is a live queue ticket and its optional admission state. State is
// nil for tickets written by versions that predate queue metadata.
type QueueItem struct {
	Holder          string
	State           *QueueState
	StateUnreadable string
}

// SetQueueState atomically updates the state sidecar without touching the
// live ticket inode or taking the queue guard. The ticket owner is its writer.
func (t *Ticket) SetQueueState(ctx context.Context, state QueueState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	statePath := queueStatePath(t.name)
	current, err := os.ReadFile(statePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading queue state: %w", err)
	}
	next, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshaling queue state: %w", err)
	}
	if string(current) == string(next) {
		return nil
	}
	var previous QueueState
	if json.Unmarshal(current, &previous) == nil && previous.ReasonText != state.ReasonText && sameQueueDecision(previous, state) {
		if info, statErr := os.Stat(statePath); statErr == nil && time.Since(info.ModTime()) < queueStateTextInterval {
			return nil
		}
	}
	return writeQueueFile(statePath, next)
}

func sameQueueDecision(a, b QueueState) bool {
	return a.Profile == b.Profile && a.Reason == b.Reason && sameMeasure(a.Runnable, b.Runnable) && sameMeasure(a.LA1, b.LA1) && sameMeasure(a.SinceLastS, b.SinceLastS)
}

func sameMeasure(a, b *float64) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func queueStatePath(ticket string) string { return ticket + ".state" }

func readQueueState(ticket string) (*QueueState, error) {
	data, err := os.ReadFile(queueStatePath(ticket))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading queue state: %w", err)
	}
	var state QueueState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decoding queue state: %w", err)
	}
	return &state, nil
}

// QueueDetails returns live queue tickets with their optional state.
func QueueDetails(ctx context.Context, path string) ([]QueueItem, error) {
	if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	guard, err := queueGuard(ctx, path)
	if err != nil {
		return nil, err
	}
	queue, readErr := readQueue(path)
	if err := errors.Join(readErr, guard.Close()); err != nil {
		return nil, err
	}
	cleanQueueState(path, queue)
	items := make([]QueueItem, 0, len(queue))
	for _, entry := range queue {
		state, stateErr := readQueueState(entry.path)
		item := QueueItem{Holder: entry.holder, State: state}
		if stateErr != nil {
			item.StateUnreadable = stateErr.Error()
		}
		items = append(items, item)
	}
	return items, nil
}

// QueueTicket is a ticket as its file tells it, a dead process's one too.
type QueueTicket struct {
	// PID is of the process that wrote the ticket, 0 when the text names none.
	PID    int
	Holder string
	// Alive tells whether a process still holds the ticket.
	Alive bool
	// Queued is since when it waits, zero when the text does not say.
	Queued time.Time
	// CoreS is the expected cost its state tells, nil without one.
	CoreS *float64
}

// QueueTickets returns every ticket queued for the lock at path, head first.
// Unlike QueueDetails it removes nothing: a ticket nobody holds is returned as
// not alive.
func QueueTickets(ctx context.Context, path string) (tickets []QueueTicket, retErr error) {
	if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	guard, err := queueGuard(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, guard.Close()) }()
	names, err := ticketNames(path)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		data, err := os.ReadFile(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading a queue ticket: %w", err)
		}
		dead, err := probe(name, nil)
		if err != nil {
			return nil, fmt.Errorf("a queue ticket: %w", err)
		}
		holder := strings.TrimSpace(string(data))
		ticket := QueueTicket{PID: ticketPID(holder), Holder: holder, Alive: !dead, Queued: ticketQueued(holder)}
		// The state only explains the ticket: an unreadable one leaves the
		// cost unknown.
		if state, err := readQueueState(name); err == nil && state != nil {
			ticket.CoreS = state.CoreS
		}
		tickets = append(tickets, ticket)
	}
	return tickets, nil
}

// JoinFIFO puts a ticket for the lock at path into its queue: ahead of the
// ordinary tickets when priority is set, in FIFO order within each kind.
func JoinFIFO(ctx context.Context, path, holder string, priority bool) (*Ticket, error) {
	return JoinFIFOWithTimeout(ctx, path, holder, priority, retryDelay, os.Stderr)
}

// JoinFIFOWithTimeout queues a ticket and reports waits for the queue guard
// at timeout intervals to log. timeout controls messages, not the wait.
func JoinFIFOWithTimeout(ctx context.Context, path, holder string, priority bool, timeout time.Duration, log io.Writer) (*Ticket, error) {
	return JoinFIFOWithGuardWaits(ctx, path, holder, priority, timeout, log, nil)
}

// JoinFIFOWithGuardWaits also collects guard waits from joining and later
// ticket operations. The caller drains waits after releasing its locks.
func JoinFIFOWithGuardWaits(ctx context.Context, path, holder string, priority bool, timeout time.Duration, log io.Writer, waits *GuardWaits) (*Ticket, error) {
	return JoinFIFOLater(ctx, path, holder, priority, 0, timeout, log, waits)
}

// JoinFIFOLater queues an ordinary ticket as if it had joined delay later:
// those that join meanwhile with a smaller delay go first, and none that joins
// after it does, whatever the clock or an older graft does to the numbers. A
// priority ticket keeps its turn, and takes the delay when it
// moves back to the ordinary ones.
func JoinFIFOLater(ctx context.Context, path, holder string, priority bool, delay, timeout time.Duration, log io.Writer, waits *GuardWaits) (*Ticket, error) {
	return JoinFIFOLaterWithQueueMessage(ctx, path, holder, priority, delay, timeout, log, waits, new(QueueMessage))
}

// JoinFIFOLaterWithQueueMessage is JoinFIFOLater for a caller that may queue
// again with another ticket: the tickets share message, so one line names who is
// ahead.
func JoinFIFOLaterWithQueueMessage(ctx context.Context, path, holder string, priority bool, delay, timeout time.Duration, log io.Writer, waits *GuardWaits, message *QueueMessage) (*Ticket, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating the lock directory: %w", err)
	}
	report := queueWaitReporter{interval: timeout, log: log, waits: waits, queueMessage: message}
	text := ticketText(holder)
	fl, name, at, err := placeTicket(ctx, path, text, place{delay: delay, priority: priority}, report)
	if err != nil {
		return nil, err
	}
	return &Ticket{path: path, holder: holder, text: text, place: at, fl: fl, name: name, report: report, joined: time.Now()}, nil
}

// Rejoin puts a new ticket into the queue at the place of t, which left it:
// ahead of the tickets that joined after t, behind those that joined before
// it and are still queued. A task that steps out of the queue for a while
// takes its turn back with it.
func (t *Ticket) Rejoin(ctx context.Context) (*Ticket, error) {
	return t.RejoinWithGuardWaits(ctx, t.queueWaits())
}

// HoldsBriefly says that the ticket's process gives the lock up whatever its
// children do, so a child waits for the lock as anyone else. A child of another
// holder is refused: that holder may be waiting for the child.
func (t *Ticket) HoldsBriefly() {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	t.report.brief = true
}

func (t *Ticket) queueWaits() *GuardWaits {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	return t.report.waits
}

// RejoinWithGuardWaits puts a new ticket back at the place of t and reports
// queue guard waits to waits, which belongs to the caller performing this
// rejoin. Tickets can outlive that caller, so their reporter must be rebound.
func (t *Ticket) RejoinWithGuardWaits(ctx context.Context, waits *GuardWaits) (*Ticket, error) {
	t.stateMu.Lock()
	t.report.waits = waits
	at := t.place
	stateData := append([]byte(nil), t.stateData...)
	joined, over := t.joined, t.delayOver
	report := t.report
	t.stateMu.Unlock()
	fl, name, at, err := placeTicket(ctx, t.path, t.text, at, report)
	if err != nil {
		return nil, err
	}
	if len(stateData) != 0 {
		// The state only explains the wait: failing to restore it must not
		// drop the task from the queue.
		if err := rejoinStateWrite(queueStatePath(name), stateData); err != nil {
			fmt.Fprintf(os.Stderr, "graft: restoring optional queue state after rejoining %s: %v\n", t.path, err)
		}
	}
	return &Ticket{path: t.path, holder: t.holder, text: t.text, place: at, fl: fl, name: name, report: report, stateData: stateData, joined: joined, delayOver: over}, nil
}

// Acquire waits until the ticket heads the queue and the lock is free, and
// takes the lock; the ticket stays queued. timeout is the interval between
// progress messages. quiet, when set, is checked at the start of each retry
// interval: true counts the interval as quiet mode. The FIFOWait comes back
// with an error too.
func (t *Ticket) Acquire(ctx context.Context, timeout time.Duration, log io.Writer, quiet func() (bool, error)) (*Lock, FIFOWait, error) {
	t.stateMu.Lock()
	name := t.name
	report := t.report
	t.stateMu.Unlock()
	report.interval, report.log = timeout, log
	return waitFIFO(ctx, t.path, Exclusive, name, t.holder, report, func() (bool, error) {
		if err := t.endDelay(ctx, time.Now()); err != nil {
			return false, err
		}
		if quiet == nil {
			return false, nil
		}
		return quiet()
	})
}

// endDelay sees to it, once the ticket's delay is over, that no later ticket
// joins ahead of it. The numbers follow the clock, so they are past the ticket
// by then, unless the clock was set back or graft before 2.173, which counts
// by one, gave them out.
func (t *Ticket) endDelay(ctx context.Context, now time.Time) error {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	if t.delayOver || t.left || t.priorityLocked() || t.place.delay <= 0 || now.Sub(t.joined) < t.place.delay {
		return nil
	}
	report := t.report
	report.waits = nil // the caller counts its whole wait
	guard, err := queueGuardWithReport(ctx, t.path, report)
	if err != nil {
		return fmt.Errorf("ending the delay in the queue for %s: %w", t.path, err)
	}
	if err := errors.Join(raiseSequence(t.path, t.place.sorted()), guard.Close()); err != nil {
		return err
	}
	t.delayOver = true
	return nil
}

// TryAcquire takes the lock without waiting when the ticket heads the queue
// and the lock is free; ok is false otherwise. The ticket stays queued.
func (t *Ticket) TryAcquire(ctx context.Context) (lk *Lock, ok bool, err error) {
	t.stateMu.Lock()
	name := t.name
	report := t.report
	t.stateMu.Unlock()
	return tryAcquireFIFOHead(ctx, t.path, name, t.holder, Exclusive, report)
}

// Head reports whether the ticket heads the queue, read under the queue
// guard.
func (t *Ticket) Head(ctx context.Context) (bool, error) {
	t.stateMu.Lock()
	name := t.name
	report := t.report
	t.stateMu.Unlock()
	guard, err := queueGuardWithReport(ctx, t.path, report)
	if err != nil {
		return false, fmt.Errorf("checking the queue for %s: %w", t.path, err)
	}
	queue, readErr := readQueue(t.path)
	if err := errors.Join(readErr, guard.Close()); err != nil {
		return false, err
	}
	return headOf(queue, name, t.path)
}

// AheadOf returns the holders of the live tickets queued ahead of the
// ticket, head first, read under the queue guard.
func (t *Ticket) AheadOf(ctx context.Context) ([]string, error) {
	t.stateMu.Lock()
	name := t.name
	report := t.report
	t.stateMu.Unlock()
	guard, err := queueGuardWithReport(ctx, t.path, report)
	if err != nil {
		return nil, fmt.Errorf("checking the queue for %s: %w", t.path, err)
	}
	queue, readErr := readQueue(t.path)
	if err := errors.Join(readErr, guard.Close()); err != nil {
		return nil, err
	}
	var ahead []string
	for _, entry := range queue {
		if entry.path == name {
			return ahead, nil
		}
		ahead = append(ahead, entry.holder)
	}
	return nil, fmt.Errorf("ticket for lock %s disappeared: %s", filepath.Base(t.path), name)
}

// LeaveIfHead removes the ticket from the queue when it heads it, under the
// queue guard; left is false, and the ticket stays, when another ticket
// heads the queue. A ticket that joins the queue takes the same guard, so it
// joined either before this decision and heads the queue here, or after it
// and finds this ticket gone.
func (t *Ticket) LeaveIfHead(ctx context.Context) (left bool, err error) {
	return t.LeaveIfHeadAnd(ctx, nil)
}

// LeaveIfHeadAnd is LeaveIfHead that also asks also, under this queue's
// guard and only when the ticket heads the queue: the ticket leaves only
// when also returns true. It joins the decisions of two queues into one, the
// guard of this queue taken first.
func (t *Ticket) LeaveIfHeadAnd(ctx context.Context, also func() (bool, error)) (left bool, err error) {
	t.stateMu.Lock()
	name := t.name
	report := t.report
	t.stateMu.Unlock()
	guard, err := queueGuardWithReport(ctx, t.path, report)
	if err != nil {
		return false, fmt.Errorf("checking the queue for %s: %w", t.path, err)
	}
	queue, readErr := readQueue(t.path)
	if readErr != nil {
		return false, errors.Join(readErr, guard.Close())
	}
	head, err := headOf(queue, name, t.path)
	if err != nil || !head {
		return false, errors.Join(err, guard.Close())
	}
	if also != nil {
		ok, err := also()
		if err != nil || !ok {
			return false, errors.Join(err, guard.Close())
		}
	}
	return true, errors.Join(t.Leave(), guard.Close())
}

// Priority reports whether the ticket queues among the priority tickets.
func (t *Ticket) Priority() bool {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	return t.priorityLocked()
}

func (t *Ticket) priorityLocked() bool {
	return t.place.priority
}

// SetPriority moves the ticket to the priority tickets, or back to the
// ordinary ones, at its own number: among those it queues as if it had joined
// there, with its delay among the ordinary ones only. The ticket's file is renamed under the queue guard, so the ticket is
// never out of the queue nor in it twice, and an error leaves it where it
// was. A ticket that left the queue takes the class for its Rejoin. It is not
// for use beside a wait of the same ticket.
func (t *Ticket) SetPriority(ctx context.Context, priority bool) (retErr error) {
	return t.setPriority(ctx, priority)
}

// SetPriorityWithGuardWaits uses the current caller's buffer for any queue
// guard wait before the ticket is rejoined.
func (t *Ticket) SetPriorityWithGuardWaits(ctx context.Context, priority bool, waits *GuardWaits) error {
	t.stateMu.Lock()
	t.report.waits = waits
	t.stateMu.Unlock()
	return t.setPriority(ctx, priority)
}

func (t *Ticket) setPriority(ctx context.Context, priority bool) (retErr error) {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	if t.priorityLocked() == priority {
		return nil
	}
	to := t.place
	to.priority = priority
	if t.left {
		t.place = to
		return nil
	}
	guard, err := queueGuardWithReport(ctx, t.path, t.report)
	if err != nil {
		return fmt.Errorf("moving in the queue for %s: %w", t.path, err)
	}
	defer func() { retErr = errors.Join(retErr, guard.Close()) }()
	name := filepath.Join(filepath.Dir(t.name), to.prefix(t.path)+strings.TrimPrefix(filepath.Base(t.name), t.place.prefix(t.path)))
	if err := os.Rename(t.name, name); err != nil {
		return fmt.Errorf("moving in the queue for %s: %w", t.path, err)
	}
	oldState, newState := queueStatePath(t.name), queueStatePath(name)
	if err := os.Rename(oldState, newState); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "graft: moving optional queue state for %s: %v\n", t.path, err)
	}
	t.name, t.place = name, to
	return nil
}

// Leave removes the ticket from the queue; later calls return the first
// call's error.
func (t *Ticket) Leave() error {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	t.left = true
	t.once.Do(func() {
		ticketErr := releaseLive(t.fl, t.name)
		if data, err := os.ReadFile(queueStatePath(t.name)); err == nil {
			t.stateData = data
		} else if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "graft: preserving optional queue state for %s: %v\n", t.path, err)
		}
		if err := os.Remove(queueStatePath(t.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "graft: removing optional queue state for %s: %v\n", t.path, err)
		}
		if ticketErr != nil {
			t.err = fmt.Errorf("removing queue ticket for %s: %w", t.path, ticketErr)
		}
	})
	return t.err
}

func headOf(queue []queueEntry, ticket, path string) (bool, error) {
	if len(queue) > 0 && queue[0].path == ticket {
		return true, nil
	}
	for _, entry := range queue {
		if entry.path == ticket {
			return false, nil
		}
	}
	return false, fmt.Errorf("ticket for lock %s disappeared: %s", filepath.Base(path), ticket)
}

// Queue returns the holders of the live tickets queued for the lock at path,
// head first, dropping the tickets no process holds.
func Queue(ctx context.Context, path string) ([]string, error) {
	return Ahead(ctx, path, false)
}

// Ahead returns the holders of the live tickets, head first, that a ticket
// joining the queue at path now would queue behind: every ticket for an
// ordinary one, the priority tickets for a priority one.
func Ahead(ctx context.Context, path string, priority bool) ([]string, error) {
	if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	guard, err := queueGuard(ctx, path)
	if err != nil {
		return nil, err
	}
	queue, readErr := readQueue(path)
	if err := errors.Join(readErr, guard.Close()); err != nil {
		return nil, err
	}
	priorityTickets := filepath.Base(path) + ".queue.-"
	holders := make([]string, 0, len(queue))
	for _, entry := range queue {
		if priority && !strings.HasPrefix(filepath.Base(entry.path), priorityTickets) {
			continue
		}
		holders = append(holders, entry.holder)
	}
	return holders, nil
}
