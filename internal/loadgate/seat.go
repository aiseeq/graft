package loadgate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
)

// seat is a heavy task's place in the settle and load queues while its
// admission waits for the machine. The task keeps its tickets and holds the
// locks only while it reads the machine and decides: it gives them up for
// each pause, so a priority ticket that joins meanwhile heads the queue and
// takes the lock first, and it never holds the settle lock while it waits in
// the load queue. Before its next reading the task takes the load lock back
// with the same ticket, and the settle lock without waiting beside it. A
// crash drops the tickets and the locks with the process, as it drops any of
// them.
type seat struct {
	holder   string
	priority bool
	// waitsOn is set for a deploy's task: it waits for admission without
	// letting another deployment jump it, and for the settle queue's guard
	// beside the load lock no longer than guardWait.
	waitsOn    bool
	guardWaits *lock.GuardWaits
	// rush is the task's rush mode, which moves its tickets among the
	// priority ones and back while it waits; nil is a task without it.
	rush         *rushWatch
	quiet        func() (bool, error)
	log          io.Writer
	settlePath   string
	settleTicket *lock.Ticket
	settleLock   *lock.Lock
	loadPath     string
	loadQueueAt  time.Time
	loadTicket   *lock.Ticket
	loadLock     *lock.Lock
	// loadPlace is the load ticket the seat left to wait for its settle
	// turn: it rejoins the load queue at that place.
	loadPlace *lock.Ticket
}

// held reports whether the seat holds every lock it queues for.
func (s *seat) held() bool {
	return s.loadLock != nil && (s.settleTicket == nil || s.settleLock != nil)
}

// yield gives the load lock up, then the settle lock, keeping both tickets.
func (s *seat) yield() error {
	var err error
	if s.loadLock != nil {
		err = s.loadLock.Release()
		s.loadLock = nil
	}
	if s.settleLock != nil {
		err = errors.Join(err, s.settleLock.Release())
		s.settleLock = nil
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

// resume takes the load lock by the seat's ticket, then the settle lock
// beside it without waiting. When another settle task goes first or is in
// its settling period, the seat gives the load lock up and leaves the load
// queue, waits for its settle turn holding nothing, so the tasks without a
// settling period do not wait for that one, and rejoins the load queue at
// the place it left, ahead of the tasks that joined after it.
func (s *seat) resume(ctx context.Context) (resumed, error) {
	var r resumed
	for {
		s.reclass(ctx, nil)
		if s.awaitsSettleTurn() {
			// Out of the load queue for its settle turn: that comes first.
			r.waited = true
			if err := s.awaitSettleTurn(ctx, &r); err != nil {
				return r, err
			}
		}
		if err := s.takeLoad(ctx, &r); err != nil {
			return r, err
		}
		if s.settleTicket == nil || s.settleLock != nil {
			return r, nil
		}
		took, err := s.settleBeside(ctx)
		if err != nil || took {
			return r, err
		}
		// The load lock is given up: for the settle queue's guard with
		// the ticket kept, or for the settle turn out of the load queue.
		r.waited = true
	}
}

// awaitsSettleTurn reports whether the seat left the load queue, its place
// kept, to wait for its settle turn.
func (s *seat) awaitsSettleTurn() bool {
	return s.loadTicket == nil && s.loadPlace != nil && s.settleTicket != nil && s.settleLock == nil
}

// settleBeside takes the settle lock beside the load lock the seat holds,
// without waiting for it: took is true then. Otherwise the seat gives the
// load lock up: it keeps its ticket when the settle queue's guard stayed
// held, and leaves the load queue, its place kept, when the settle lock is
// not its to take, to wait for its settle turn holding nothing.
func (s *seat) settleBeside(ctx context.Context) (took bool, err error) {
	lk, ok, guardHeld, err := s.trySettle(ctx)
	if err != nil {
		return false, err
	}
	if ok {
		s.settleLock = lk
		return true, nil
	}
	if guardHeld {
		return false, nil
	}
	return false, s.leaveLoad()
}

// trySettle takes the settle lock beside the load lock without waiting for
// it. A deploy's task waits for the settle queue's guard there, with the
// load lock held, no longer than guardWait: past it, it gives the load lock
// up, keeping its tickets, waits for the guard holding nothing, and reports
// guardHeld for the caller to take the load lock back.
func (s *seat) trySettle(ctx context.Context) (lk *lock.Lock, ok, guardHeld bool, err error) {
	if !s.waitsOn {
		lk, ok, err = s.settleTicket.TryAcquire(ctx)
		return lk, ok, false, err
	}
	guardCtx, cancel := context.WithTimeout(ctx, guardWait)
	lk, ok, err = s.settleTicket.TryAcquire(guardCtx)
	cancel()
	if !boundedWaitEnded(ctx, err) {
		return lk, ok, false, err
	}
	if err := s.yield(); err != nil {
		return nil, false, false, err
	}
	// Head takes the guard and gives it up at once: its return is the
	// guard free.
	if _, err := s.settleTicket.Head(ctx); err != nil {
		return nil, false, false, err
	}
	return nil, false, true, nil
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
		t, err = lock.JoinFIFOWithTimeout(ctx, s.loadPath, s.holder, s.first(), queueMessageInterval, s.log)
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

// awaitSettleTurn waits until the settle ticket heads its queue and no
// settling period holds the lock, and gives the lock up again: the seat takes
// it only beside the load lock.
func (s *seat) awaitSettleTurn(ctx context.Context, r *resumed) error {
	lk, w, err := s.acquire(ctx, s.settleTicket, nil)
	r.note(w)
	if err != nil {
		return err
	}
	return lk.Release()
}

// admitHere is the admission's boundary: with the locks held, it checks
// under each queue's guard, the settle queue's taken first and kept, that the
// seat's tickets head their queues, and leaves both queues in that one
// decision. False, with the tickets kept, means a priority ticket joined
// ahead: it goes first. A ticket that joins after this decision finds the
// reserve written when it takes the lock, and a settle ticket the settling
// period it waits for.
func (s *seat) admitHere(ctx context.Context) (bool, error) {
	if s.loadTicket == nil {
		return false, errors.New("the admission has no ticket in the load queue")
	}
	if s.settleTicket == nil {
		left, err := s.loadTicket.LeaveIfHead(ctx)
		if err != nil || !left {
			return false, err
		}
		s.loadTicket = nil
		return true, nil
	}
	loadLeft := false
	left, err := s.settleTicket.LeaveIfHeadAnd(ctx, func() (bool, error) {
		ok, err := s.loadTicket.LeaveIfHead(ctx)
		loadLeft = ok
		return ok, err
	})
	if loadLeft {
		s.loadTicket = nil
	}
	if err != nil || !left {
		return false, err
	}
	s.settleTicket = nil
	return true, nil
}

// close gives up whatever the seat still holds: its locks and its tickets.
func (s *seat) close() error {
	err := s.yield()
	if s.loadTicket != nil {
		err = errors.Join(err, s.loadTicket.Leave())
		s.loadTicket = nil
	}
	if s.settleTicket != nil {
		err = errors.Join(err, s.settleTicket.Leave())
		s.settleTicket = nil
	}
	return err
}

// noteSeatAhead names what the seat's locks it does not hold would wait for,
// a holder or a ticket ahead, the load lock's first, as what the task waited
// behind. It reads the queues within guardWait.
func (m *machine) noteSeatAhead(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, guardWait)
	defer cancel()
	for _, q := range []struct {
		path   string
		ticket *lock.Ticket
		held   bool
	}{{m.seat.loadPath, m.seat.loadTicket, m.seat.loadLock != nil}, {m.seat.settlePath, m.seat.settleTicket, m.seat.settleLock != nil}} {
		if q.ticket == nil || q.held {
			continue
		}
		if m.noteQueueHolder(q.path) {
			return nil
		}
		ahead, err := q.ticket.AheadOf(ctx)
		if err != nil {
			return err
		}
		if len(ahead) > 0 {
			m.waitedBehind = ahead[0]
			m.lastWaitText = "queued behind " + ahead[0]
			return nil
		}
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
	took, waitedBeside, err := m.settleAtEntry(ctx, mark, why)
	if err != nil || took {
		return err
	}
	left, known := m.payBeforeResume(ctx, p, *mark, from)
	r, err := m.resumeBudgeted(ctx, p, from, left, known)
	r.waited = r.waited || waitedBeside
	return m.countResume(p, mark, from, why, r, err)
}

// settleAtEntry takes the settle lock beside the load lock the seat holds
// at its first admission with a settle ticket: took is true then. Otherwise
// it gives the load lock up, before the budget is counted and its wait
// begins, and waited is true. A seat not holding the load lock does nothing.
func (m *machine) settleAtEntry(ctx context.Context, mark *time.Time, why string) (took, waited bool, err error) {
	if m.seat.loadLock == nil {
		return false, false, nil
	}
	took, err = m.seat.settleBeside(ctx)
	if err != nil {
		if why != "" {
			m.addWait(why, *mark, m.now())
		}
		return false, false, err
	}
	return took, !took, nil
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
	// A seat can miss reserve and load readings while it waits to rejoin
	// either FIFO queue, so an exit-hatch streak cannot span this interval.
	m.resetExitHatchSeriesWith("handover", m.inPriority(p), now.Sub(m.exitHatchLast))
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
