package lock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/graft/v2/internal/testutil"
)

// queueLines are the lines of log about who stands ahead in the queue.
func queueLines(log string) []string {
	var lines []string
	for line := range strings.Lines(log) {
		if strings.HasPrefix(line, "graft: waiting in the ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestQueueIsSaidOnceWhileItMoves: a waiter says how many stand ahead of it and
// who is the first as it comes, and nothing more as they leave one by one.
func TestQueueIsSaidOnceWhileItMoves(t *testing.T) {
	for name, acquire := range map[string]func(context.Context, string, io.Writer) (*Lock, error){
		"ticket": func(ctx context.Context, path string, log io.Writer) (*Lock, error) {
			ticket, err := JoinFIFO(ctx, path, "waiter", false)
			if err != nil {
				return nil, err
			}
			lk, _, err := ticket.Acquire(ctx, time.Hour, log, nil)
			return lk, errors.Join(err, ticket.Leave())
		},
		"lock": func(ctx context.Context, path string, log io.Writer) (*Lock, error) {
			return AcquireFIFO(ctx, path, time.Hour, "waiter", log)
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.lock")
			synctest.Test(t, func(t *testing.T) {
				var ahead []*Ticket
				for i := range 5 {
					ahead = append(ahead, joinTestQueue(t, path, fmt.Sprintf("other %d", i), false))
				}
				log := &testutil.SyncBuffer{}
				results := make(chan fifoResult, 1)
				go func() {
					lk, err := acquire(t.Context(), path, log)
					results <- fifoResult{lock: lk, err: err}
				}()
				for _, ticket := range ahead {
					time.Sleep(2 * queueLook)
					if err := ticket.Leave(); err != nil {
						t.Fatal(err)
					}
				}
				got := <-results
				if got.err != nil {
					t.Fatal(got.err)
				}
				if err := got.lock.Release(); err != nil {
					t.Fatal(err)
				}
				lines := queueLines(log.String())
				if len(lines) != 1 {
					t.Fatalf("%d lines about the queue, want 1:\n%s", len(lines), log.String())
				}
				for _, want := range []string{"graft: waiting in the app.lock queue behind other 0, pid ", " (5 ahead)", "graft queue shows"} {
					if !strings.Contains(lines[0], want) {
						t.Errorf("the line has no %q: %s", want, lines[0])
					}
				}
				if strings.Contains(lines[0], "other 1") {
					t.Errorf("the line names more than the first: %s", lines[0])
				}
				if !strings.HasPrefix(got.lock.WaitedBehind, "other 0, pid ") {
					t.Errorf("waited behind %q, want the first of the queue it met", got.lock.WaitedBehind)
				}
			})
		})
	}
}

// TestQueueIsSaidOnceAcrossTheWaitsOfATicket: a ticket that nobody was ahead of
// says the queue when the first one overtakes it, and then never again, whether
// it waits anew or left the queue and came back.
func TestQueueIsSaidOnceAcrossTheWaitsOfATicket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.lock")
	synctest.Test(t, func(t *testing.T) {
		ticket := joinTestQueue(t, path, "waiter", false)
		log := &testutil.SyncBuffer{}
		lk, _, err := ticket.Acquire(t.Context(), time.Hour, log, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := lk.Release(); err != nil {
			t.Fatal(err)
		}
		if lines := queueLines(log.String()); len(lines) != 0 {
			t.Fatalf("the only ticket said %q", lines)
		}
		joinTestQueue(t, path, "priority", true)
		wait := func(when string) {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 2*queueLook)
			defer cancel()
			if _, _, err := ticket.Acquire(ctx, time.Hour, log, nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s: %v, want the end of the context", when, err)
			}
			if lines := queueLines(log.String()); len(lines) != 1 || !strings.Contains(lines[0], "queue behind priority, pid ") {
				t.Fatalf("%s: lines about the queue = %q, want one that names the priority ticket", when, lines)
			}
		}
		wait("overtaken")
		wait("waiting anew")
		if err := ticket.Leave(); err != nil {
			t.Fatal(err)
		}
		if ticket, err = ticket.Rejoin(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ticket.Leave() }()
		wait("back in the queue")
	})
}

// heldLog is a log whose reader comes when open is closed.
type heldLog struct {
	testutil.SyncBuffer
	open chan struct{}
}

func (l *heldLog) Write(p []byte) (int, error) {
	<-l.open
	return l.SyncBuffer.Write(p)
}

// TestQueueIsSaidOnceByAWaiterThatGaveItsTurnAway: a waiter back in the queue
// after its messages were read does not name again who is ahead.
func TestQueueIsSaidOnceByAWaiterThatGaveItsTurnAway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.lock")
	synctest.Test(t, func(t *testing.T) {
		first := joinTestQueue(t, path, "first", false)
		log := &heldLog{open: make(chan struct{})}
		results := make(chan fifoResult, 1)
		go func() {
			lk, err := AcquireFIFO(t.Context(), path, time.Hour, "waiter", log)
			results <- fifoResult{lock: lk, err: err}
		}()
		time.Sleep(2 * queueLook)
		if err := first.Leave(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * queueLook)
		late := joinTestQueue(t, path, "late", true)
		if queue, err := Queue(t.Context(), path); err != nil || len(queue) != 1 {
			t.Fatalf("queue = %q, %v; want the late ticket only", queue, err)
		}
		close(log.open)
		time.Sleep(2 * queueLook)
		if queue, err := Queue(t.Context(), path); err != nil || len(queue) != 2 {
			t.Fatalf("queue = %q, %v; want the waiter back behind the late ticket", queue, err)
		}
		if err := late.Leave(); err != nil {
			t.Fatal(err)
		}
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		if err := got.lock.Release(); err != nil {
			t.Fatal(err)
		}
		if lines := queueLines(log.String()); len(lines) != 1 || !strings.Contains(lines[0], "queue behind first, pid ") {
			t.Fatalf("lines about the queue = %q, want one that names the first ticket", lines)
		}
	})
}

// A waiter watches the ticket right ahead of it: no other one going can make it
// the head.
func TestTicketAheadIsTheNextOne(t *testing.T) {
	queue := []queueEntry{{path: "a"}, {path: "b"}, {path: "c"}}
	for ticket, want := range map[string]string{"a": "", "b": "a", "c": "b"} {
		if got := ticketAhead(queue, ticket); got != want {
			t.Errorf("ahead of %s = %q, want %q", ticket, got, want)
		}
	}
}
