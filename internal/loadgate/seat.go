package loadgate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
)

// seat is a heavy task's place in the load queue while its admission waits
// for the machine. It keeps its ticket and holds the lock only while it reads
// the machine and decides. A crash drops the ticket and lock with the process.
type seat struct {
	holder   string
	priority bool
	// waitsOn is set for a deploy's task: it waits for admission without
	// letting another deployment jump it.
	waitsOn    bool
	guardWaits *lock.GuardWaits
	// rush is the task's rush mode, which moves its tickets among the
	// priority ones and back while it waits; nil is a task without it.
	rush     *rushWatch
	quiet    func() (bool, error)
	log      io.Writer
	loadPath string
	// delay is how much later than it came the ticket queues for the load.
	delay       time.Duration
	loadQueueAt time.Time
	loadTicket  *lock.Ticket
	loadLock    *lock.Lock
	// loadPlace is the ticket kept when the seat leaves the load queue; it
	// rejoins at that place.
	loadPlace *lock.Ticket
}

// held reports whether the seat holds its load lock.
func (s *seat) held() bool { return s.loadLock != nil }

// yield gives the load lock up, keeping its ticket.
func (s *seat) yield() error {
	var err error
	if s.loadLock != nil {
		err = s.loadLock.Release()
		s.loadLock = nil
	}
	if err != nil {
		return fmt.Errorf("giving the load queue up for the wait: %w", err)
	}
	return nil
}

// resumed is what taking the locks back waited for.
type resumed struct {
	waited bool
	behind string
	quiet  time.Duration
}

func (r *resumed) note(w lock.FIFOWait) {
	if r.behind == "" {
		r.behind = w.Behind
	}
	r.quiet += w.Quiet
}

// join adds what a later resume, more, waited for.
func (r *resumed) join(more resumed) {
	r.waited = r.waited || more.waited
	r.note(lock.FIFOWait{Behind: more.behind, Quiet: more.quiet})
}

// resume takes the load lock back by the seat's ticket.
func (s *seat) resume(ctx context.Context) (resumed, error) {
	var r resumed
	s.reclass(ctx, nil)
	err := s.takeLoad(ctx, &r)
	return r, err
}

// rejoinLoad returns the seat's ticket in the load queue, put back first
// when the seat left the queue: at its place, or as a new ticket when it had
// none.
func (s *seat) rejoinLoad(ctx context.Context) (*lock.Ticket, error) {
	if s.loadTicket != nil {
		return s.loadTicket, nil
	}
	var t *lock.Ticket
	var err error
	if s.loadPlace != nil {
		t, err = s.loadPlace.RejoinWithGuardWaits(ctx, s.guardWaits)
	} else {
		t, err = lock.JoinFIFOLater(ctx, s.loadPath, s.holder, s.first(), s.delay, queueMessageInterval, s.log, nil)
	}
	if err != nil {
		return nil, err
	}
	s.loadTicket, s.loadPlace = t, nil
	return t, nil
}

// takeLoad takes the load lock by the seat's ticket, rejoining the load
// queue at its place first when the seat left it.
func (s *seat) takeLoad(ctx context.Context, r *resumed) error {
	if s.loadLock != nil {
		return nil
	}
	ticket, err := s.rejoinLoad(ctx)
	if err != nil {
		return err
	}
	lk, ok, err := ticket.TryAcquire(ctx)
	if err != nil {
		return err
	}
	if !ok {
		r.waited = true
		var w lock.FIFOWait
		lk, w, err = s.acquire(ctx, ticket, s.quiet)
		r.note(w)
		if err != nil {
			return err
		}
	}
	s.loadLock = lk
	return nil
}

// leaveLoad gives the load lock up and leaves the load queue, keeping the
// place for its return.
func (s *seat) leaveLoad() error {
	var err error
	if s.loadLock != nil {
		err = s.loadLock.Release()
		s.loadLock = nil
	}
	if s.loadTicket != nil {
		err = errors.Join(err, s.loadTicket.Leave())
		s.loadPlace, s.loadTicket = s.loadTicket, nil
	}
	return err
}

// admitHere is the admission's boundary: with the load queue's guard held,
// it checks that the seat's ticket heads the queue and the measurement is
// still fresh. If either check fails, the ticket stays in place for the next
// reading.
func (s *seat) admitHere(ctx context.Context, fresh func() (bool, error)) (bool, error) {
	if s.loadTicket == nil {
		return false, errors.New("the admission has no ticket in the load queue")
	}
	leaveLoad := func() (bool, error) {
		left, err := s.loadTicket.LeaveIfHeadAnd(ctx, fresh)
		if left {
			s.loadTicket = nil
		}
		return left, err
	}
	return leaveLoad()
}

// close gives up whatever the seat still holds: its locks and its tickets.
func (s *seat) close() error {
	err := s.yield()
	if s.loadTicket != nil {
		err = errors.Join(err, s.loadTicket.Leave())
		s.loadTicket = nil
	}
	return err
}

// noteSeatAhead names what the seat's locks it does not hold would wait for,
// a holder or a ticket ahead, the load lock's first, as what the task waited
// behind. It reads the queues within guardWait.
func (m *machine) noteSeatAhead(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, guardWait)
	defer cancel()
	if m.seat.loadTicket == nil || m.seat.loadLock != nil {
		return nil
	}
	if m.noteQueueHolder(m.seat.loadPath) {
		return nil
	}
	ahead, err := m.seat.loadTicket.AheadOf(ctx)
	if err != nil {
		return err
	}
	if len(ahead) > 0 {
		m.waitedBehind = ahead[0]
		m.lastWaitText = "queued behind " + ahead[0]
	}
	return nil
}

// resumeSeat takes the seat's locks back after a pause or a priority ticket
// that went first. The time taking them waited goes to the queue, or to quiet
// mode while it held the queue, and the wait before it, from mark, to why; a
// resume that did not wait leaves the interval from mark open. A priority
// task spends the pause before from its budget first, and waits for the
// locks as long as it takes: when the budget runs out meanwhile, it says so
// once and waits on with the same tickets.
func (m *machine) resumeSeat(ctx context.Context, p *Priority, mark *time.Time, why string) error {
	if m.seat == nil || m.seat.held() {
		return nil
	}
	from := m.now()
	left, known := m.payBeforeResume(ctx, p, *mark, from)
	r, err := m.resumeBudgeted(ctx, p, from, left, known)

	return m.countResume(p, mark, from, why, r, err)
}

// payBeforeResume counts the pause before, from mark to from, to a priority
// task's budget, with no lock of the seat held, and tells a budget spent as
// the task comes to wait for the locks. It returns the budget left; known is
// false without a priority or when the budget could not be counted.
func (m *machine) payBeforeResume(ctx context.Context, p *Priority, mark, from time.Time) (time.Duration, bool) {
	if p == nil {
		return 0, false
	}
	m.owe(mark, from)
	left, known, err := m.payOwed(ctx, p, false)
	if err != nil && len(m.owed) == 0 {
		m.warnBudget(ctx, err)
	}
	if known && left <= 0 && !m.spentNoted {
		// The task says the budget is spent as it comes to wait for the
		// locks, naming what they would wait for when it waited for
		// nothing else.
		if m.lastWaitText == "" {
			if err := m.noteSeatAhead(ctx); err != nil {
				m.lastWaitText = queueUnread(err)
			}
		}
		m.noteSpent(ctx, p)
	}
	return left, known
}

// resumeBudgeted takes the seat's locks back, bounded by the budget left
// when it is known: when the budget runs out meanwhile, the task says so
// once and waits on with the same tickets, the wait so far owed to the
// budget, counted at once when the load lock is not held.
func (m *machine) resumeBudgeted(ctx context.Context, p *Priority, from time.Time, left time.Duration, known bool) (resumed, error) {
	resumeCtx, cancel := untilSpent(ctx, left, known)
	r, err := m.seat.resume(resumeCtx)
	cancel()
	if !boundedWaitEnded(ctx, err) {
		return r, err
	}
	m.noteResumeWait(ctx, r)
	if m.seat.loadLock == nil {
		m.spendWait(ctx, p, from, m.now())
	} else {
		m.owe(from, m.now())
	}
	more, err := m.seat.resume(ctx)
	r.join(more)
	return r, err
}

// countResume books the resume r that began at from, after the wait from
// mark for why: to the queue and quiet mode when it waited, the wait owed
// to a priority task's budget too; a resume that did not wait leaves the
// interval from mark open unless err ended it.
func (m *machine) countResume(p *Priority, mark *time.Time, from time.Time, why string, r resumed, err error) error {
	now := m.now()
	if p != nil && r.waited {
		// The wait for the locks goes to the budget too, once they are
		// given up; the budget counts a time it already counted once.
		m.owe(from, now)
	}
	if !r.waited && err == nil {
		// Taken back at once: the interval from mark goes on.
		return nil
	}
	if !r.waited {
		// The wait ended before the locks were asked for again: the
		// interval from mark ends with it.
		if why != "" {
			m.addWait(why, *mark, now)
		}
		return err
	}
	if why != "" {
		m.addWait(why, *mark, from)
	}
	quiet := min(r.quiet, now.Sub(from))
	m.addWait(WhyQueue, from, now.Add(-quiet))
	m.addWait(WhyQuiet, now.Add(-quiet), now)
	*mark = now
	if r.behind != "" {
		m.lastWaitText = "queued behind " + r.behind
		if m.waitedBehind == "" {
			m.waitedBehind = r.behind
		}
	}
	return err
}

// noteResumeWait names what taking the seat's locks back waited for, as the
// last wait of the task: quiet mode, the holder or the ticket ahead of the
// seat's tickets, or what the wait r saw.
func (m *machine) noteResumeWait(ctx context.Context, r resumed) {
	if r.quiet > 0 {
		m.lastWaitText = "quiet mode kept this task waiting"
		return
	}
	before := m.lastWaitText
	m.lastWaitText = ""
	// Without a name the note still tells the budget is spent.
	err := m.noteSeatAhead(ctx)
	if err == nil && m.lastWaitText != "" {
		return
	}
	m.lastWaitText = before
	switch {
	case r.behind != "":
		m.waitedBehind = r.behind
		m.lastWaitText = "queued behind " + r.behind
	case err != nil && before == "":
		m.lastWaitText = queueUnread(err)
	}
}
