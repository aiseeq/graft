package loadgate

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// apartLog passes on what a task says while it waits, without waiting for
// anybody to read it: a pipe nobody reads fills up, and a task that heads the
// queue and is stuck in a write holds up every task behind it.
type apartLog struct {
	dst io.Writer

	mu      sync.Mutex
	pending []byte
	// writing is how much of what was said is being written now.
	writing int
	dropped int
	// idle is closed once everything said is written; nil while nothing is.
	idle chan struct{}
}

// maxUnread bounds what waits to be written. What is said past it is dropped
// and counted: it repeats what the task waits for.
const maxUnread = 64 << 10

func (l *apartLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.writing+len(l.pending)+len(p) > maxUnread {
		l.dropped++
		return len(p), nil
	}
	l.pending = append(l.pending, p...)
	if l.idle == nil {
		l.idle = make(chan struct{})
		go l.pass()
	}
	return len(p), nil
}

// pass writes what is pending until nothing is. What cannot be written is lost,
// as it is when a task writes by itself; what is said later is tried again.
func (l *apartLog) pass() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.pending) > 0 {
		out := l.pending
		l.pending = nil
		if l.dropped > 0 {
			out = fmt.Appendf(out, "graft: %d messages of this wait were dropped: nobody read them\n", l.dropped)
			l.dropped = 0
		}
		l.writing = len(out)
		l.mu.Unlock()
		_, _ = l.dst.Write(out)
		l.mu.Lock()
		l.writing = 0
	}
	close(l.idle)
	l.idle = nil
}

// read waits until everything said is written and reports whether it is; it
// stops waiting when ctx ends.
func (l *apartLog) read(ctx context.Context) bool {
	l.mu.Lock()
	idle := l.idle
	l.mu.Unlock()
	if idle == nil {
		return true
	}
	select {
	case <-idle:
		return true
	case <-ctx.Done():
		return false
	}
}

// readWithin is read for no longer than d.
func (l *apartLog) readWithin(ctx context.Context, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return l.read(ctx)
}

// unreadWait is how long the head of the queue waits for its last messages to
// be read before it lets the tasks behind it go first.
const unreadWait = time.Second

// logApart has everything the admission says from now on written to dst apart
// from it. The returned function ends that; the messages still unread then are
// written when they can be.
func (m *machine) logApart(dst io.Writer) (*apartLog, func()) {
	l, own := &apartLog{dst: dst}, m.log
	m.unread, m.log = l, l
	if m.rush != nil {
		m.rush.log = l
	}
	return l, func() {
		l.readWithin(context.Background(), unreadWait)
		m.unread, m.log = nil, own
		if m.rush != nil {
			m.rush.log = own
		}
	}
}

// stepAside takes a task whose messages nobody reads out of the queues until
// they are read, and reports whether it did. Its output would block the same
// way once admitted, with the machine's place held. It comes back to the place
// it left.
func (m *machine) stepAside(ctx context.Context, p *Priority, mark *time.Time) (bool, error) {
	if m.seat == nil || m.unread == nil || m.unread.readWithin(ctx, unreadWait) {
		return false, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	settleTicket := m.seat.settleTicket
	err := m.seat.leaveLoad()
	if err == nil && settleTicket != nil {
		if err = m.seat.yield(); err == nil {
			err = settleTicket.Leave()
			m.seat.settleTicket = nil
		}
	}
	if err != nil {
		return false, err
	}
	m.recordWait(ctx, busyness{why: WhyOutput, text: "nobody reads its messages"}, m.inPriority(p))
	read := m.unread.read(ctx)
	m.addWait(WhyOutput, *mark, m.now())
	*mark = m.now()
	if !read {
		return false, ctx.Err()
	}
	if settleTicket != nil {
		if m.seat.settleTicket, err = settleTicket.RejoinWithGuardWaits(ctx, m.seat.guardWaits); err != nil {
			return false, err
		}
	}
	return true, m.resumeSeat(ctx, p, mark, WhyOutput)
}
