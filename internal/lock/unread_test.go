package lock

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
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
		lk, err := AcquireFIFO(ctx, path, 10*time.Millisecond, "waiter", w)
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
	awaitEmptyQueue(t, path)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the canceled context", err)
	}
	lk, err := AcquireFIFO(t.Context(), path, time.Second, "next", io.Discard)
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
		_, err := AcquireFIFO(ctx, path, 10*time.Millisecond, "waiter", &cancelAtEnd{w, cancel})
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

// A waiter that gave its turn away and took a free lock when it came back
// still tells whom it had waited behind.
func TestAcquireFIFOUnreadKeepsWhomItWaitedBehind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	held, err := Acquire(t.Context(), path, time.Second, "first holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	type result struct {
		lk  *Lock
		err error
	}
	done := make(chan result, 1)
	go func() {
		lk, err := AcquireFIFOMode(t.Context(), path, Exclusive, 200*time.Millisecond, "waiter", w)
		done <- result{lk, err}
	}()
	first := make([]byte, 1)
	if _, err := r.Read(first); err != nil { // It waits behind the holder; the rest stays unread.
		t.Fatal(err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	awaitEmptyQueue(t, path)
	go func() { _, _ = io.Copy(io.Discard, r) }()
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	defer func() { _ = got.lk.Release() }()
	if !strings.Contains(got.lk.WaitedBehind, "first holder") {
		t.Errorf("waited %s behind %q, want behind the first holder", got.lk.Waited, got.lk.WaitedBehind)
	}
}

// awaitEmptyQueue waits until the only waiter, unread, has left the queue.
func awaitEmptyQueue(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		queue, err := Queue(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		if len(queue) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the unread waiter did not leave the queue")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
