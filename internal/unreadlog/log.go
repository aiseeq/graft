// Package unreadlog writes messages without making their writer wait for a
// reader, and lets callers wait for the messages to pass on.
package unreadlog

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// Writer passes on messages in order without waiting for their reader.
type Writer struct {
	dst io.Writer

	mu       sync.Mutex
	pending  []byte
	inflight int
	dropped  int
	idle     chan struct{}
}

// MaxPending bounds what waits to be written. Repeated messages past it are
// dropped and counted.
const MaxPending = 64 << 10

// New creates a writer that passes messages to dst.
func New(dst io.Writer) *Writer { return &Writer{dst: dst} }

func (l *Writer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pending)+l.inflight+len(p) > MaxPending {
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

func (l *Writer) pass() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.pending) > 0 || l.dropped > 0 {
		out := l.pending
		l.pending = nil
		if l.dropped > 0 {
			out = fmt.Appendf(out, "graft: %d messages of this wait were dropped: nobody read them\n", l.dropped)
			l.dropped = 0
		}
		l.inflight = len(out)
		l.mu.Unlock()
		_, _ = l.dst.Write(out) //nolint:ignored-error // This asynchronous best-effort writer cannot report destination failures to callers.
		l.mu.Lock()
		l.inflight = 0
	}
	close(l.idle)
	l.idle = nil
}

// Read waits until everything said is written and reports whether it is; it
// stops waiting when ctx ends.
func (l *Writer) Read(ctx context.Context) bool {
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

// ReadWithin is Read for no longer than d.
func (l *Writer) ReadWithin(ctx context.Context, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return l.Read(ctx)
}
