package loadgate

import (
	"context"
	"io"
	"time"

	"github.com/aiseeq/graft/v2/internal/unreadlog"
)

// apartLog passes on what a task says while it waits, without waiting for
// anybody to read it: a pipe nobody reads fills up, and a task that heads the
// queue and is stuck in a write holds up every task behind it.
type apartLog = unreadlog.Writer

const maxUnread = unreadlog.MaxPending

// unreadWait is how long the head of the queue waits for its last messages to
// be read before it lets the tasks behind it go first.
const unreadWait = time.Second

// logApart has everything the admission says from now on written to dst apart
// from it. The returned function ends that; the messages still unread then are
// written when they can be.
func (m *machine) logApart(dst io.Writer) (*apartLog, func()) {
	l, own := unreadlog.New(dst), m.log
	m.unread, m.log = l, l
	if m.rush != nil {
		m.rush.log = l
	}
	return l, func() {
		l.ReadWithin(context.Background(), unreadWait)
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
	if m.seat == nil || m.unread == nil || m.unread.ReadWithin(ctx, unreadWait) {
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
	read := m.unread.Read(ctx)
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
