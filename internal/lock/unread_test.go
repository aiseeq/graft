package lock

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"
)

// A wait whose messages nobody reads ends with its context, and leaves neither
// the lock taken nor a ticket in the queue.
func TestAcquireFIFOUnreadEndsWithItsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	h, err := Acquire(t.Context(), path, time.Second, "holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		lk, err := AcquireFIFOUnread(ctx, path, 10*time.Millisecond, "waiter", w)
		if lk != nil {
			err = errors.Join(err, errors.New("took the lock"), lk.Release())
		}
		done <- err
	}()
	first := make([]byte, 1)
	if _, err := r.Read(first); err != nil { // The wait has begun; the rest stays unread.
		t.Fatal(err)
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if queue, err := Queue(t.Context(), path); err != nil {
			t.Fatal(err)
		} else if len(queue) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the unread waiter did not leave the queue")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the canceled context", err)
	}
	lk, err := AcquireFIFOUnread(t.Context(), path, time.Second, "next", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
}

// A place in the queue that cannot be taken again is an error of the wait.
func TestAcquireFIFOUnreadReportsAFailedReturn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	h, err := Acquire(t.Context(), path, time.Second, "holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := AcquireFIFOUnread(ctx, path, 10*time.Millisecond, "waiter", &cancelAtEnd{w, cancel})
		done <- err
	}()
	first := make([]byte, 1)
	if _, err := r.Read(first); err != nil {
		t.Fatal(err)
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	for {
		if queue, err := Queue(t.Context(), path); err != nil {
			t.Fatal(err)
		} else if len(queue) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the canceled context", err)
	}
}

// cancelAtEnd cancels the wait as its messages are let go.
type cancelAtEnd struct {
	io.Writer
	cancel func()
}

func (c *cancelAtEnd) Write(p []byte) (int, error) {
	n, err := c.Writer.Write(p)
	c.cancel()
	return n, err
}
