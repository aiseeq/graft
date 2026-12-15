package lock

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stackEventLog struct {
	task   string
	events chan<- string
}

func (l *stackEventLog) Write(p []byte) (int, error) {
	// A waiter can move from behind a ticket to behind a live holder.
	// Only the first wait marks its arrival.
	if l.events != nil && strings.HasPrefix(string(p), "graft: waiting") {
		l.events <- l.task + " waiting"
		l.events = nil
	}
	return len(p), nil
}

func TestStackFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projectA.lock")
	ctx := t.Context()
	acquire := func(task string, mode Mode, log io.Writer) *Lock {
		lk, err := AcquireFIFOMode(ctx, path, mode, time.Minute, task, log)
		if err != nil {
			t.Fatal(err)
		}
		return lk
	}
	first := acquire("e2e", Shared, io.Discard)
	defer func() {
		if first != nil {
			_ = first.Release()
		}
	}()
	// Observe queue transitions instead of relying on scheduler timing.
	events := make(chan string, 8)
	acquired := make(chan *Lock, 3)
	start := func(task string, mode Mode) {
		go func() {
			lk, err := AcquireFIFOMode(ctx, path, mode, time.Minute, task, &stackEventLog{task, events})
			if err != nil {
				events <- err.Error()
				return
			}
			acquired <- lk
			events <- task + " acquired"
		}()
	}
	expect := func(want string) {
		t.Helper()
		if got := <-events; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	release := func(lk *Lock) {
		if err := lk.Release(); err != nil {
			t.Fatal(err)
		}
	}
	start("early", Shared)
	expect("early acquired")
	early := <-acquired
	start("stack-up", Exclusive)
	expect("stack-up waiting")
	start("late", Shared)
	expect("late waiting")
	release(first)
	first = nil
	release(early)
	expect("stack-up acquired")
	release(<-acquired)
	expect("late acquired")
	release(<-acquired)
}
