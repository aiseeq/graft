package lock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

// Ticket is a place in the queue of a FIFO lock that outlives one hold of
// the lock: a holder that gives the lock up for a while keeps its place, and
// the priority tickets that joined meanwhile sort ahead of it and take the
// lock first. It is the .lticket file every graft since 2.43 reads, live
// while this process holds it: a crash drops it as it drops any ticket.
type Ticket struct {
	path   string
	holder string
	text   []byte
	place  string
	fl     *flock.Flock
	name   string
	report queueWaitReporter
	once   sync.Once
	err    error
	left   bool
}

// JoinFIFO puts a ticket for the lock at path into its queue: ahead of the
// ordinary tickets when priority is set, in FIFO order within each kind.
func JoinFIFO(ctx context.Context, path, holder string, priority bool) (*Ticket, error) {
	return JoinFIFOWithTimeout(ctx, path, holder, priority, retryDelay, os.Stderr)
}

// JoinFIFOWithTimeout queues a ticket and reports waits for the queue guard
// at timeout intervals to log. timeout controls messages, not the wait.
func JoinFIFOWithTimeout(ctx context.Context, path, holder string, priority bool, timeout time.Duration, log io.Writer) (*Ticket, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating the lock directory: %w", err)
	}
	report := queueWaitReporter{interval: timeout, log: log}
	text := ticketText(holder)
	fl, name, place, err := placeTicket(ctx, path, text, "", priority, report)
	if err != nil {
		return nil, err
	}
	return &Ticket{path: path, holder: holder, text: text, place: place, fl: fl, name: name, report: report}, nil
}

// Rejoin puts a new ticket into the queue at the place of t, which left it:
// ahead of the tickets that joined after t, behind those that joined before
// it and are still queued. A task that steps out of the queue for a while
// takes its turn back with it.
func (t *Ticket) Rejoin(ctx context.Context) (*Ticket, error) {
	fl, name, place, err := placeTicket(ctx, t.path, t.text, t.place, false, t.report)
	if err != nil {
		return nil, err
	}
	return &Ticket{path: t.path, holder: t.holder, text: t.text, place: place, fl: fl, name: name, report: t.report}, nil
}

// Acquire waits until the ticket heads the queue and the lock is free, and
// takes the lock; the ticket stays queued. timeout is the interval between
// progress messages. quiet, when set, is checked at the start of each retry
// interval: true counts the interval as quiet mode. The FIFOWait comes back
// with an error too.
func (t *Ticket) Acquire(ctx context.Context, timeout time.Duration, log io.Writer, quiet func() (bool, error)) (*Lock, FIFOWait, error) {
	return waitFIFO(ctx, t.path, timeout, t.name, t.holder, log, quiet)
}

// TryAcquire takes the lock without waiting when the ticket heads the queue
// and the lock is free; ok is false otherwise. The ticket stays queued.
func (t *Ticket) TryAcquire(ctx context.Context) (lk *Lock, ok bool, err error) {
	return tryAcquireFIFOHead(ctx, t.path, t.name, t.holder, t.report)
}

// Head reports whether the ticket heads the queue, read under the queue
// guard.
func (t *Ticket) Head(ctx context.Context) (bool, error) {
	guard, err := queueGuardWithReport(ctx, t.path, t.report)
	if err != nil {
		return false, fmt.Errorf("checking the queue for %s: %w", t.path, err)
	}
	queue, readErr := readQueue(t.path)
	if err := errors.Join(readErr, guard.Close()); err != nil {
		return false, err
	}
	return headOf(queue, t.name, t.path)
}

// AheadOf returns the holders of the live tickets queued ahead of the
// ticket, head first, read under the queue guard.
func (t *Ticket) AheadOf(ctx context.Context) ([]string, error) {
	guard, err := queueGuardWithReport(ctx, t.path, t.report)
	if err != nil {
		return nil, fmt.Errorf("checking the queue for %s: %w", t.path, err)
	}
	queue, readErr := readQueue(t.path)
	if err := errors.Join(readErr, guard.Close()); err != nil {
		return nil, err
	}
	var ahead []string
	for _, entry := range queue {
		if entry.path == t.name {
			return ahead, nil
		}
		ahead = append(ahead, entry.holder)
	}
	return nil, fmt.Errorf("ticket for lock %s disappeared: %s", filepath.Base(t.path), t.name)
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
	guard, err := queueGuardWithReport(ctx, t.path, t.report)
	if err != nil {
		return false, fmt.Errorf("checking the queue for %s: %w", t.path, err)
	}
	queue, readErr := readQueue(t.path)
	if readErr != nil {
		return false, errors.Join(readErr, guard.Close())
	}
	head, err := headOf(queue, t.name, t.path)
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
	return strings.HasPrefix(t.place, priorityPlace(t.path))
}

// SetPriority moves the ticket to the priority tickets, or back to the
// ordinary ones, at its own number: among those it queues as if it had joined
// there. The ticket's file is renamed under the queue guard, so the ticket is
// never out of the queue nor in it twice, and an error leaves it where it
// was. A ticket that left the queue takes the class for its Rejoin. It is not
// for use beside a wait of the same ticket.
func (t *Ticket) SetPriority(ctx context.Context, priority bool) (retErr error) {
	if t.Priority() == priority {
		return nil
	}
	ordinary, first := filepath.Base(t.path)+".queue.", priorityPlace(t.path)
	from, to := ordinary, first
	if !priority {
		from, to = first, ordinary
	}
	place := to + strings.TrimPrefix(t.place, from)
	if t.left {
		t.place = place
		return nil
	}
	guard, err := queueGuardWithReport(ctx, t.path, t.report)
	if err != nil {
		return fmt.Errorf("moving in the queue for %s: %w", t.path, err)
	}
	defer func() { retErr = errors.Join(retErr, guard.Close()) }()
	name := filepath.Join(filepath.Dir(t.name), to+strings.TrimPrefix(filepath.Base(t.name), from))
	if err := os.Rename(t.name, name); err != nil {
		return fmt.Errorf("moving in the queue for %s: %w", t.path, err)
	}
	t.name, t.place = name, place
	return nil
}

// priorityPlace begins the file names of the priority tickets queued for the
// lock at path: they sort ahead of the digits an ordinary name has there.
func priorityPlace(path string) string { return filepath.Base(path) + ".queue.-" }

// Leave removes the ticket from the queue; later calls return the first
// call's error.
func (t *Ticket) Leave() error {
	t.left = true
	t.once.Do(func() {
		if err := releaseLive(t.fl, t.name); err != nil {
			t.err = fmt.Errorf("removing queue ticket for %s: %w", t.path, err)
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
	priorityTickets := priorityPlace(path)
	holders := make([]string, 0, len(queue))
	for _, entry := range queue {
		if priority && !strings.HasPrefix(filepath.Base(entry.path), priorityTickets) {
			continue
		}
		holders = append(holders, entry.holder)
	}
	return holders, nil
}
