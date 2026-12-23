package lock

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/aiseeq/graft/v2/internal/unreadlog"
)

const unreadFIFOWait = time.Second

// AcquireFIFOUnread takes a FIFO turn only after its queue messages have been
// read. If messages remain unread, it leaves and returns to its original place.
func AcquireFIFOUnread(ctx context.Context, path string, timeout time.Duration, holder string, dst io.Writer) (*Lock, error) {
	return AcquireFIFOUnreadMode(ctx, path, Exclusive, timeout, holder, dst)
}

// AcquireFIFOUnreadMode is AcquireFIFOUnread with a shared or exclusive lock.
func AcquireFIFOUnreadMode(ctx context.Context, path string, mode Mode, timeout time.Duration, holder string, dst io.Writer) (*Lock, error) {
	log := unreadlog.New(dst)
	// Whatever the outcome, the caller's next message follows those of the wait.
	defer log.ReadWithin(context.WithoutCancel(ctx), unreadFIFOWait)
	ticket, err := JoinFIFOWithTimeout(ctx, path, holder, false, timeout, log)
	if err != nil {
		return nil, err
	}
	var waited time.Duration
	for {
		lk, _, err := waitFIFO(ctx, path, mode, timeout, ticket.name, holder, log, nil, nil)
		// The lock is held for this second at most: with a reader the messages
		// are gone by now.
		if err == nil && log.ReadWithin(ctx, unreadFIFOWait) {
			if err = ticket.Leave(); err == nil {
				lk.Waited += waited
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
