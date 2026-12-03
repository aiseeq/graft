package lock

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// queuedNames are the holders queued at path, head first.
func queuedNames(t *testing.T, path string) []string {
	t.Helper()
	queued, err := Queue(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, holder := range queued {
		got = append(got, holderName(holder))
	}
	return got
}

// joinTicket queues a ticket at path that leaves as the test ends.
func joinTicket(t *testing.T, path, holder string, priority bool) *Ticket {
	t.Helper()
	ticket, err := JoinFIFO(context.Background(), path, holder, priority)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ticket.Leave() })
	return ticket
}

// ticketSpan is the class and number a ticket file's name carries, which
// every graft sorts the queue by.
var ticketSpan = regexp.MustCompile(`\.queue\.(-?\d{20})\.\d+\.lticket$`)

func ticketOrder(t *testing.T, name string) string {
	t.Helper()
	m := ticketSpan.FindStringSubmatch(name)
	if m == nil {
		t.Fatalf("ticket %s is not named as a ticket older graft reads", name)
	}
	return m[1]
}

// TestTicketSetPriorityKeepsNumber: a queued ticket that becomes a priority
// one queues among them by its own number, ahead of one that joined later and
// behind one that joined before, and goes back to its ordinary place; its
// file is the only one it has, named as a ticket older graft wrote.
func TestTicketSetPriorityKeepsNumber(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	join := func(holder string, priority bool) *Ticket {
		t.Helper()
		return joinTicket(t, path, holder, priority)
	}
	join("deploy before", true)
	join("before", false)
	moved := join("moved", false)
	join("after", false)
	join("deploy after", true)
	ordinary := ticketOrder(t, moved.name)
	ordinaryQueue := []string{"deploy before", "deploy after", "before", "moved", "after"}
	check := func(when, order string, priority bool, want []string) {
		t.Helper()
		if got := queuedNames(t, path); !slices.Equal(got, want) {
			t.Errorf("%s: queue = %v; want %v", when, got, want)
		}
		if got := ticketOrder(t, moved.name); got != order || moved.Priority() != priority {
			t.Errorf("%s: ticket %s, priority %t; want %s, %t", when, got, moved.Priority(), order, priority)
		}
		if files, _ := filepath.Glob(path + ".queue.*.lticket"); len(files) != 5 {
			t.Errorf("%s: %d ticket files; want 5: %v", when, len(files), files)
		}
		head, err := moved.Head(ctx)
		if err != nil || head {
			t.Errorf("%s: heads the queue = %t, %v", when, head, err)
		}
	}
	check("joined", ordinary, false, ordinaryQueue)
	if err := moved.SetPriority(ctx, true); err != nil {
		t.Fatal(err)
	}
	first := []string{"deploy before", "moved", "deploy after", "before", "after"}
	check("priority", "-"+ordinary, true, first)
	if err := moved.SetPriority(ctx, true); err != nil {
		t.Fatal(err)
	}
	check("priority again", "-"+ordinary, true, first)
	if err := moved.SetPriority(ctx, false); err != nil {
		t.Fatal(err)
	}
	check("ordinary again", ordinary, false, ordinaryQueue)
	if err := moved.SetPriority(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := moved.Leave(); err != nil {
		t.Fatal(err)
	}
	if got, want := queuedNames(t, path), []string{"deploy before", "deploy after", "before", "after"}; !slices.Equal(got, want) {
		t.Errorf("after Leave: queue = %v; want %v", got, want)
	}
}

// TestTicketLeftTakesPriorityForItsRejoin: a ticket out of the queue takes
// the class for its return, and writes no file meanwhile.
func TestTicketLeftTakesPriorityForItsRejoin(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	left, err := JoinFIFO(ctx, path, "left", false)
	if err != nil {
		t.Fatal(err)
	}
	number := ticketOrder(t, left.name)
	if err := left.Leave(); err != nil {
		t.Fatal(err)
	}
	other, err := JoinFIFO(ctx, path, "other", false)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Leave()
	for _, priority := range []bool{true, false} {
		if err := left.SetPriority(ctx, priority); err != nil {
			t.Fatal(err)
		}
		if got := queuedNames(t, path); !slices.Equal(got, []string{"other"}) {
			t.Fatalf("queue of a ticket that left = %v", got)
		}
		back, err := left.Rejoin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := number
		if priority {
			want = "-" + number
		}
		if got := ticketOrder(t, back.name); got != want || back.Priority() != priority {
			t.Errorf("rejoined as %s, priority %t; want %s, %t", got, back.Priority(), want, priority)
		}
		if err := back.Leave(); err != nil {
			t.Fatal(err)
		}
		left = back
	}
}

// TestTicketSetPriorityErrorKeepsTheTurn: a ticket that could not move stays
// queued in its class and still takes the lock.
func TestTicketSetPriorityErrorKeepsTheTurn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "load.lock")
	ticket, err := JoinFIFO(ctx, path, "stays", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	// A directory at the new name stops the rename.
	base := filepath.Base(ticket.name)
	blocked := filepath.Join(dir, strings.Replace(base, ".queue.", ".queue.-", 1))
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ticket.SetPriority(ctx, true); err == nil {
		t.Fatal("the ticket moved over a directory")
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if ticket.Priority() {
		t.Error("the ticket that did not move says it is a priority one")
	}
	lk, ok, err := ticket.TryAcquire(ctx)
	if err != nil || !ok {
		t.Fatalf("the ticket that did not move: acquired %t, %v", ok, err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
}
