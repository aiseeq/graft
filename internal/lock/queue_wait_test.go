package lock

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

// setQueueLook sets how often a waiter behind the head reads the whole queue.
func setQueueLook(t *testing.T, d time.Duration) {
	t.Helper()
	was := queueLook
	queueLook = d
	t.Cleanup(func() { queueLook = was })
}

func joinTestQueue(t *testing.T, path, holder string, priority bool) *Ticket {
	t.Helper()
	ticket, err := JoinFIFO(t.Context(), path, holder, priority)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ticket.Leave() })
	return ticket
}

// acquireInBackground waits for the lock by ticket, saying the queue in log.
func acquireInBackground(ctx context.Context, ticket *Ticket, log io.Writer) chan fifoResult {
	results := make(chan fifoResult, 1)
	go func() {
		lk, _, err := ticket.Acquire(ctx, time.Hour, log, nil)
		results <- fifoResult{lock: lk, err: err}
	}()
	return results
}

func waitForLog(t *testing.T, log *testutil.SyncBuffer, want string) {
	t.Helper()
	for range 500 {
		if strings.Contains(log.String(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the log has no %q: %q", want, log.String())
}

// TestQueuedWaiterLeavesTheQueueAlone: a waiter behind the head does not read
// the queue on every retry. Every reader takes the guard, whose note changes
// the directory, and opens every ticket: the queue of sixty waiters kept four
// cores busy and the load gate shut.
func TestQueuedWaiterLeavesTheQueueAlone(t *testing.T) {
	setQueueLook(t, time.Hour)
	path := filepath.Join(t.TempDir(), "load.lock")
	joinTestQueue(t, path, "first", false)
	second := joinTestQueue(t, path, "second", false)
	ctx, cancel := context.WithCancel(t.Context())
	log := &testutil.SyncBuffer{}
	results := acquireInBackground(ctx, second, log)
	waitForLog(t, log, "behind first")
	before := dirChanged(t, path)
	time.Sleep(4 * retryDelay)
	if after := dirChanged(t, path); !after.Equal(before) {
		t.Errorf("the waiter read the queue again within %s: its directory changed at %s", 4*retryDelay, after)
	}
	cancel()
	if got := <-results; got.err == nil {
		t.Errorf("a cancelled wait took the lock: %+v", got)
	}
}

func dirChanged(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

// TestQueuedWaiterGoesOnWhenTheTicketAheadGoes: the waiter watches the ticket
// ahead of it, whether its holder leaves or dies with the ticket in place.
func TestQueuedWaiterGoesOnWhenTheTicketAheadGoes(t *testing.T) {
	for name, gone := range map[string]func(*Ticket) error{
		"left": (*Ticket).Leave,
		"died": func(ticket *Ticket) error { filelock.Unlock(ticket.fl); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			setQueueLook(t, time.Hour)
			path := filepath.Join(t.TempDir(), "load.lock")
			first := joinTestQueue(t, path, "first", false)
			log := &testutil.SyncBuffer{}
			results := acquireInBackground(t.Context(), joinTestQueue(t, path, "second", false), log)
			waitForLog(t, log, "behind first")
			if err := gone(first); err != nil {
				t.Fatal(err)
			}
			got := receiveLock(t, results)
			if got.err != nil {
				t.Fatal(got.err)
			}
			if err := got.lock.Release(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestQueuedWaiterStaysBehindAPriorityTicket: a priority ticket that joined
// after the waiter last read the queue still goes first.
func TestQueuedWaiterStaysBehindAPriorityTicket(t *testing.T) {
	setQueueLook(t, time.Hour)
	path := filepath.Join(t.TempDir(), "load.lock")
	first := joinTestQueue(t, path, "first", false)
	log := &testutil.SyncBuffer{}
	results := acquireInBackground(t.Context(), joinTestQueue(t, path, "second", false), log)
	waitForLog(t, log, "behind first")
	priority := joinTestQueue(t, path, "priority", true)
	if err := first.Leave(); err != nil {
		t.Fatal(err)
	}
	// The waiter sees within a look that the ticket ahead is gone.
	select {
	case got := <-results:
		t.Fatalf("the waiter took the lock ahead of a priority ticket: %+v", got)
	case <-time.After(2*behindDelay + 3*retryDelay):
	}
	if err := priority.Leave(); err != nil {
		t.Fatal(err)
	}
	got := receiveLock(t, results)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if err := got.lock.Release(); err != nil {
		t.Fatal(err)
	}
}

// TestQueuedWaiterLooksAtTheQueueAgain: a change elsewhere in the queue, the
// waiter's own ticket gone, shows at the next look, the ticket ahead in place.
func TestQueuedWaiterLooksAtTheQueueAgain(t *testing.T) {
	setQueueLook(t, 50*time.Millisecond)
	path := filepath.Join(t.TempDir(), "load.lock")
	joinTestQueue(t, path, "first", false)
	second := joinTestQueue(t, path, "second", false)
	log := &testutil.SyncBuffer{}
	results := acquireInBackground(t.Context(), second, log)
	waitForLog(t, log, "behind first")
	if err := second.Leave(); err != nil {
		t.Fatal(err)
	}
	if got := receiveLock(t, results); got.err == nil || !strings.Contains(got.err.Error(), "disappeared") {
		t.Fatalf("a wait whose ticket is gone = %+v; want disappeared", got)
	}
}

// TestQueueHeadRetriesABusyLock: the head, with no ticket ahead to watch,
// tries the lock at every retry interval.
func TestQueueHeadRetriesABusyLock(t *testing.T) {
	setQueueLook(t, time.Hour)
	path := filepath.Join(t.TempDir(), "load.lock")
	held, err := TryAcquire(path, "holder")
	if err != nil {
		t.Fatal(err)
	}
	log := &testutil.SyncBuffer{}
	results := acquireInBackground(t.Context(), joinTestQueue(t, path, "first", false), log)
	waitForLog(t, log, "waiting for the write lock")
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	got := receiveLock(t, results)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if err := got.lock.Release(); err != nil {
		t.Fatal(err)
	}
}

// TestQueuedWaiterLooksOnceASecond: tens of waiters stand for hours, each look
// at the ticket ahead reads files; the head keeps its short retry.
func TestQueuedWaiterLooksOnceASecond(t *testing.T) {
	// Virtual time: how many looks fit in the wait does not depend on the load
	// of the machine.
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "load.lock")
		first := joinTestQueue(t, path, "first", false)
		for ahead, want := range map[string][2]int{first.name: {4, 4}, "": {1, 1}} {
			looks := 0
			quiet := func() (bool, error) { looks++; return false, nil }
			if _, err := waitBehind(t.Context(), quiet, ahead, time.Now().Add(3*behindDelay+behindDelay/2)); err != nil {
				t.Fatal(err)
			}
			if looks < want[0] || looks > want[1] {
				t.Errorf("ahead %q: %d looks in 3.5s, want %v", ahead, looks, want)
			}
		}
	})
}

// A ticket reports its wait for the queue guard only until it has read the queue
// once: from then on the caller counts the whole wait, and would count that twice.
func TestTicketAcquireReportsGuardWaitsOfTheFirstPollOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.lock")
	first := joinTicket(t, path, "first", false)
	var waits GuardWaits
	ticket, err := JoinFIFOWithGuardWaits(t.Context(), path, "candidate", false, time.Second, io.Discard, &waits)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	waits = nil // the join may have waited too
	var out testutil.SyncBuffer
	said := func(text string, n int) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); strings.Count(out.String(), text) < n; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%q is not said %d times:\n%s", text, n, out.String())
			}
		}
	}
	const guardBusy = "still waiting for the write lock app.lock.queue.lock"
	guard, err := queueGuard(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		lk, _, err := ticket.Acquire(t.Context(), 20*time.Millisecond, &out, nil)
		if err == nil {
			err = lk.Release()
		}
		done <- err
	}()
	said(guardBusy, 1)
	if err := guard.Close(); err != nil {
		t.Fatal(err)
	}
	said("waiting in the app.lock queue behind first", 1)
	if guard, err = queueGuard(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	said(guardBusy, strings.Count(out.String(), guardBusy)+1)
	if err := errors.Join(guard.Close(), first.Leave()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 {
		t.Errorf("%d guard waits reported, want only that of the first poll", len(waits))
	}
}
