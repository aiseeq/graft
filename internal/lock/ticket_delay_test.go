package lock

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// joinLater queues a ticket at path as if it had joined delay later.
func joinLater(t *testing.T, path, holder string, priority bool, delay time.Duration) *Ticket {
	t.Helper()
	ticket, err := JoinFIFOLater(context.Background(), path, holder, priority, delay, time.Second, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ticket.Leave() })
	return ticket
}

// TestDelayedTicketLetsLaterOnesPass: an ordinary ticket with a delay goes
// behind those that join after it with a smaller one, and only while the delay
// lasts. A priority ticket has no delay, one that becomes ordinary takes it.
func TestDelayedTicketLetsLaterOnesPass(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	dear := joinLater(t, path, "dear", false, time.Hour)
	joinLater(t, path, "cheap", false, time.Minute)
	joinTicket(t, path, "free", false)
	deploy := joinLater(t, path, "deploy", true, 2*time.Hour)
	check := func(when string, want ...string) {
		t.Helper()
		if got := queuedNames(t, path); !slices.Equal(got, want) {
			t.Errorf("%s: queue = %v; want %v", when, got, want)
		}
	}
	check("joined", "deploy", "free", "cheap", "dear")

	if err := dear.SetPriority(ctx, true); err != nil {
		t.Fatal(err)
	}
	check("the dear one a priority", "dear", "deploy", "free", "cheap")
	if err := deploy.SetPriority(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := dear.SetPriority(ctx, false); err != nil {
		t.Fatal(err)
	}
	check("both ordinary", "free", "cheap", "dear", "deploy")

	if err := dear.Leave(); err != nil {
		t.Fatal(err)
	}
	back, err := dear.Rejoin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer back.Leave()
	check("the dear one back", "free", "cheap", "dear", "deploy")

	// The queue an hour and a half on: nothing that joins then passes it.
	later := uint64(time.Now().Add(90 * time.Minute).UnixMilli())
	if err := os.WriteFile(path+".queue.next", []byte(strconv.FormatUint(later, 10)), 0o644); err != nil {
		t.Fatal(err)
	}
	joinTicket(t, path, "late", false)
	check("an hour and a half later", "free", "cheap", "dear", "late", "deploy")
}

// TestQueueNumberFollowsTheClock: the number is the time in milliseconds, and
// a clock set back does not put a new ticket ahead of the queue.
func TestQueueNumberFollowsTheClock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.UnixMilli(1_800_000_000_000)
	for _, step := range []struct {
		at   time.Time
		want uint64
	}{
		{now, 1_800_000_000_000},
		{now, 1_800_000_000_001},
		{now.Add(-time.Hour), 1_800_000_000_002},
		{now.Add(time.Second), 1_800_000_001_000},
	} {
		if got, err := nextNumber(path, step.at); err != nil || got != step.want {
			t.Errorf("at %s: number %d, %v; want %d", step.at, got, err, step.want)
		}
	}
}

// TestQueueTakesTicketsOfOlderGraft: graft that counts from 1 queued first
// goes first, and one that adds 1 to the number it finds takes its turn beside
// the tickets here.
func TestQueueTakesTicketsOfOlderGraft(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	if err := os.WriteFile(path+".queue.next", []byte("285099"), 0o644); err != nil {
		t.Fatal(err)
	}
	older := func(holder string, number uint64) {
		t.Helper()
		fl, name, err := createLive(filepath.Dir(path), place{number: number}.prefix(path)+"*.lticket", []byte(holder))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = releaseLive(fl, name) })
	}
	older("old", 285099)
	joinLater(t, path, "dear", false, time.Hour)
	joinTicket(t, path, "new", false)
	data, err := os.ReadFile(path + ".queue.next")
	if err != nil {
		t.Fatal(err)
	}
	last, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	older("old after new", last+1)
	if got, want := queuedNames(t, path), []string{"old", "new", "old after new", "dear"}; !slices.Equal(got, want) {
		t.Errorf("queue = %v; want %v", got, want)
	}
}
