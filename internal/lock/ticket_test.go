package lock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"
)

func TestTicketQueueStateSurvivesRepeatedAcquireAndUpdatesOnlyOnChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := JoinFIFO(context.Background(), path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	runnable := 2.5
	since := 4.5
	state := QueueState{Profile: "projectA:exec", Runnable: &runnable, Reason: "settle", SinceLastS: &since}
	if err := ticket.SetQueueState(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(ticket.name)
	if err != nil {
		t.Fatal(err)
	}
	firstInfo, err := os.Stat(ticket.name)
	if err != nil {
		t.Fatal(err)
	}
	stateInfo, err := os.Stat(queueStatePath(ticket.name))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := ticket.SetQueueState(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(ticket.name)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatal("unchanged queue state rewrote ticket")
	}
	secondInfo, err := os.Stat(ticket.name)
	if err != nil {
		t.Fatal(err)
	}
	if !firstInfo.ModTime().Equal(secondInfo.ModTime()) {
		t.Fatal("unchanged queue state updated ticket modification time")
	}
	stateInfoAfter, err := os.Stat(queueStatePath(ticket.name))
	if err != nil {
		t.Fatal(err)
	}
	if !stateInfo.ModTime().Equal(stateInfoAfter.ModTime()) {
		t.Fatal("unchanged queue state rewrote sidecar")
	}
	items, err := QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 {
		t.Fatalf("QueueDetails = %+v, %v", items, err)
	}
	if items[0].State == nil || items[0].State.Profile != state.Profile || items[0].State.Runnable == nil || *items[0].State.Runnable != runnable || items[0].State.Reason != "settle" || items[0].State.SinceLastS == nil || *items[0].State.SinceLastS != since {
		t.Fatalf("queue state = %+v", items[0].State)
	}
	name := ticket.name
	lk, ok, err := ticket.TryAcquire(context.Background())
	if err != nil || !ok {
		t.Fatalf("TryAcquire = %t, %v", ok, err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if ticket.name != name {
		t.Fatalf("reacquire changed ticket path: %s -> %s", name, ticket.name)
	}
	items, err = QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 || items[0].State == nil || items[0].State.Reason != state.Reason || items[0].State.Runnable == nil || *items[0].State.Runnable != runnable {
		t.Fatalf("queue state after reacquiring holder ticket = %+v, %v", items, err)
	}
}

func TestQueueDetailsReadsLegacyTicketWithoutState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := JoinFIFO(context.Background(), path, "legacy head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	items, err := QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 {
		t.Fatalf("QueueDetails = %+v, %v", items, err)
	}
	if items[0].State != nil || !strings.HasPrefix(items[0].Holder, "legacy head, pid ") {
		t.Fatalf("legacy item = %+v", items[0])
	}
}

func TestQueueStateDoesNotChangeLegacyTicketFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := JoinFIFO(context.Background(), path, "legacy-readable", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	before, err := os.ReadFile(ticket.name)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(ticket.name)
	if err != nil {
		t.Fatal(err)
	}
	runnable := 3.0
	state := QueueState{Profile: "projectA:exec", Runnable: &runnable, Reason: "settle"}
	if err := ticket.SetQueueState(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(ticket.name)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("queue state changed legacy ticket bytes:\nbefore %q\nafter  %q", before, after)
	}
	afterInfo, err := os.Stat(ticket.name)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeInfo, afterInfo) {
		t.Fatal("queue state replaced live ticket inode")
	}
	if _, err := os.Stat(ticket.name + ".state"); err != nil {
		t.Fatalf("queue state sidecar: %v", err)
	}
	items, err := QueueDetails(context.Background(), path)
	if err != nil || len(items) != 1 || items[0].Holder != strings.TrimSpace(string(before)) {
		t.Fatalf("legacy ticket holder after state update = %+v, %v", items, err)
	}
}

func TestQueueStateClearDoesNotWaitForQueueGuard(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := JoinFIFO(ctx, path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	runnable := 2.0
	if err := ticket.SetQueueState(ctx, QueueState{Profile: "projectA:exec", Runnable: &runnable, Reason: "settle"}); err != nil {
		t.Fatal(err)
	}
	guard, err := queueGuard(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	clearErr := ticket.SetQueueState(ctx, QueueState{Profile: "projectA:exec", Runnable: &runnable})
	guardErr := guard.Close()
	if err := errors.Join(clearErr, guardErr); err != nil {
		t.Fatalf("clearing state while queue guard is held: %v", err)
	}
	items, err := QueueDetails(ctx, path)
	if err != nil || len(items) != 1 || items[0].State == nil || items[0].State.Reason != "" {
		t.Fatalf("cleared queue state = %+v, %v", items, err)
	}
}

func TestQueueStateMovesAndLeavesWithTicket(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := JoinFIFO(ctx, path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	runnable := 1.0
	if err := ticket.SetQueueState(ctx, QueueState{Profile: "projectA:exec", Runnable: &runnable, Reason: "load"}); err != nil {
		t.Fatal(err)
	}
	oldState := queueStatePath(ticket.name)
	if err := ticket.SetPriority(ctx, true); err != nil {
		t.Fatal(err)
	}
	newState := queueStatePath(ticket.name)
	if _, err := os.Stat(oldState); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old sidecar remains after priority move: %v", err)
	}
	if _, err := os.Stat(newState); err != nil {
		t.Fatalf("sidecar did not follow priority move: %v", err)
	}
	if err := ticket.Leave(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newState); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sidecar remains after ticket leaves: %v", err)
	}
}

func TestQueueDetailsRemovesOrphanedStateSidecars(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	orphan := path + ".queue.0001.lticket.state"
	if err := os.WriteFile(orphan, []byte(`{"profile":"projectA:exec"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	items, err := QueueDetails(ctx, path)
	if err != nil || len(items) != 0 {
		t.Fatalf("QueueDetails = %+v, %v", items, err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphaned sidecar remains: %v", err)
	}
}

func TestQueueDetailsRemovesDeadOwnerStateTemps(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := JoinFIFO(ctx, path, "gone", false)
	if err != nil {
		t.Fatal(err)
	}
	ticketPath := ticket.name
	if err := ticket.Leave(); err != nil {
		t.Fatal(err)
	}
	temporary := ticketPath + ".state.tmp-abandoned"
	if err := os.WriteFile(temporary, []byte(`{"profile":"projectA:exec"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := QueueDetails(ctx, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(temporary); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dead owner's temporary state remains: %v", err)
	}
}

func TestQueueStateSurvivesLeaveAndRejoin(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := JoinFIFO(ctx, path, "returning head", false)
	if err != nil {
		t.Fatal(err)
	}
	runnable := 2.25
	since := 4.5
	want := QueueState{Profile: "projectA:exec", Runnable: &runnable, Reason: "settle", ReasonText: "runnable blocked", SinceLastS: &since}
	if err := ticket.SetQueueState(ctx, want); err != nil {
		t.Fatal(err)
	}
	if err := ticket.Leave(); err != nil {
		t.Fatal(err)
	}
	rejoined, err := ticket.Rejoin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rejoined.Leave()
	items, err := QueueDetails(ctx, path)
	if err != nil || len(items) != 1 {
		t.Fatalf("QueueDetails after Rejoin = %+v, %v", items, err)
	}
	got := items[0].State
	if got == nil || got.Profile != want.Profile || got.Runnable == nil || *got.Runnable != runnable || got.Reason != want.Reason || got.ReasonText != want.ReasonText || got.SinceLastS == nil || *got.SinceLastS != since {
		t.Fatalf("state after Rejoin = %+v, want %+v", got, want)
	}
}

func TestUnreadableQueueStateDoesNotBreakAcquire(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	head, err := JoinFIFO(ctx, path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer head.Leave()
	next, err := JoinFIFO(ctx, path, "next", false)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Leave()
	for _, ticket := range []*Ticket{head, next} {
		if err := os.Mkdir(queueStatePath(ticket.name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lk, ok, err := head.TryAcquire(ctx)
	if err != nil || !ok {
		t.Errorf("head TryAcquire = (%v, %v), want acquired", ok, err)
	}
	if lk != nil {
		if err := lk.Release(); err != nil {
			t.Fatal(err)
		}
	}
	items, err := QueueDetails(ctx, path)
	if err != nil || len(items) != 2 || items[0].StateUnreadable == "" {
		t.Errorf("QueueDetails with unreadable head state = %+v, %v", items, err)
	}
	if err := head.Leave(); err != nil {
		t.Fatal(err)
	}
	acquired, _, err := next.Acquire(ctx, time.Second, io.Discard, nil)
	if err != nil {
		t.Errorf("next Acquire with unreadable state = %v", err)
		return
	}
	if err := acquired.Release(); err != nil {
		t.Fatal(err)
	}
}

// TestTicketKeepsItsPlaceWithoutTheLock: a ticket whose holder gave the lock
// up keeps the ordinary tickets behind it waiting, a priority ticket that
// joins takes the lock ahead of it, and leaving works only from the head.
func TestTicketKeepsItsPlaceWithoutTheLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	first, err := JoinFIFO(ctx, path, "first", false)
	if err != nil {
		t.Fatal(err)
	}
	lk, _, err := first.Acquire(ctx, time.Second, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	results := make(chan fifoResult, 1)
	go func() {
		lk, err := AcquireFIFO(ctx, path, 10*time.Second, "second", io.Discard)
		results <- fifoResult{lock: lk, err: err}
	}()
	waitForTickets(t, path, 2)
	select {
	case got := <-results:
		t.Fatalf("an ordinary ticket behind a kept one took the free lock: %+v", got)
	case <-time.After(300 * time.Millisecond):
	}

	priority, err := JoinFIFO(ctx, path, "priority", true)
	if err != nil {
		t.Fatal(err)
	}
	if lk, ok, err := first.TryAcquire(ctx); err != nil || ok {
		if lk != nil {
			_ = lk.Release()
		}
		t.Fatalf("TryAcquire behind a priority ticket = %v, %v; want not taken", ok, err)
	}
	if head, err := first.Head(ctx); err != nil || head {
		t.Fatalf("Head behind a priority ticket = %v, %v; want false", head, err)
	}
	if left, err := first.LeaveIfHead(ctx); err != nil || left {
		t.Fatalf("LeaveIfHead behind a priority ticket = %v, %v; want kept", left, err)
	}
	queued, err := Queue(ctx, path)
	if err != nil || len(queued) != 3 || holderName(queued[0]) != "priority" || holderName(queued[1]) != "first" || holderName(queued[2]) != "second" {
		t.Fatalf("queue = %v, %v; want priority, first, second", queued, err)
	}
	priorityLock, _, err := priority.Acquire(ctx, time.Second, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := priority.Leave(); err != nil {
		t.Fatal(err)
	}
	if err := priorityLock.Release(); err != nil {
		t.Fatal(err)
	}

	if left, err := first.LeaveIfHead(ctx); err != nil || !left {
		t.Fatalf("LeaveIfHead at the head = %v, %v; want left", left, err)
	}
	if err := first.Leave(); err != nil {
		t.Fatalf("a second Leave: %v", err)
	}
	got := receiveLock(t, results)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if err := got.lock.Release(); err != nil {
		t.Fatal(err)
	}
	if queued, err := Queue(ctx, path); err != nil || len(queued) != 0 {
		t.Fatalf("queue after all = %v, %v; want empty", queued, err)
	}
}

func TestTicketAcquireWaitsPastMessageInterval(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	head, err := JoinFIFO(ctx, path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer head.Leave()
	next, err := JoinFIFO(ctx, path, "next", false)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Leave()
	var log safeBuffer
	type result struct {
		lk  *Lock
		err error
	}
	done := make(chan result, 1)
	go func() {
		lk, _, err := next.Acquire(ctx, 100*time.Millisecond, &log, nil)
		done <- result{lk, err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for strings.Count(log.String(), "still waiting") < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(log.String(), "still waiting") {
		t.Fatalf("ticket did not report waiting: %q", log.String())
	}
	if err := head.Leave(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if err := got.lk.Release(); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("ticket did not acquire after its turn")
	}
}

func TestTicketKeepsPlaceAfterLegacyPollTakesLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "graft.lock")
	h, err := Acquire(ctx, path, time.Second, "H", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	a, err := JoinFIFO(ctx, path, "A", false)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Leave()
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	legacy, err := Acquire(ctx, path, time.Second, "legacy poll", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	bDone := make(chan fifoResult, 1)
	go func() {
		lk, err := AcquireFIFO(ctx, path, time.Second, "B", io.Discard)
		bDone <- fifoResult{lock: lk, err: err}
	}()
	waitForTickets(t, path, 2)
	if err := legacy.Release(); err != nil {
		t.Fatal(err)
	}
	aLock, _, err := a.Acquire(ctx, time.Second, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Leave(); err != nil {
		t.Fatal(err)
	}
	if err := aLock.Release(); err != nil {
		t.Fatal(err)
	}
	b := receiveLock(t, bDone)
	if b.err != nil {
		t.Fatal(b.err)
	}
	if err := b.lock.Release(); err != nil {
		t.Fatal(err)
	}
}

// holderName is the holder a ticket names, without its pid and queue time.
func holderName(text string) string {
	name, _, _ := strings.Cut(text, ", pid ")
	return name
}

// TestTicketNamesItsHolderPidAndQueueTime: a task queued behind a ticket
// whose holder gave the lock up learns the holder's pid and when it queued,
// as a lock's holder note tells them.
func TestTicketNamesItsHolderPidAndQueueTime(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	head, err := JoinFIFO(ctx, path, "graft head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = head.Leave() }()
	next, err := JoinFIFO(ctx, path, "graft next", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Leave() }()
	var log safeBuffer
	waitCtx, cancel := context.WithCancel(ctx)
	type result struct {
		wait FIFOWait
		err  error
	}
	done := make(chan result, 1)
	go func() { _, w, err := next.Acquire(waitCtx, 100*time.Millisecond, &log, nil); done <- result{w, err} }()
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(log.String(), "behind") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !strings.Contains(log.String(), "behind") {
		cancel()
		t.Fatal("ticket wait did not report queue head")
	}
	cancel()
	var got result
	select {
	case got = <-done:
	case <-time.After(time.Second):
		t.Fatal("ticket acquire did not stop after cancellation")
	}
	w, err := got.wait, got.err
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ticket acquire error = %v, want cancellation", err)
	}
	want := fmt.Sprintf("graft head, pid %d, queued since ", os.Getpid())
	if !strings.HasPrefix(w.Behind, want) || !strings.Contains(log.String(), "behind "+want) {
		t.Errorf("waited behind %q, log %q; want %q with the time", w.Behind, log.String(), want)
	}
}

// TestTicketRejoinsAtItsPlace: a ticket that left the queue and rejoins it
// queues ahead of the tickets that joined after it, behind those still
// queued from before it, and a priority ticket keeps its priority.
func TestTicketRejoinsAtItsPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	join := func(holder string, priority bool) *Ticket {
		t.Helper()
		return joinTicket(t, path, holder, priority)
	}
	join("before", false)
	left := join("left", false)
	leftPriority := join("left priority", true)
	if err := errors.Join(left.Leave(), leftPriority.Leave()); err != nil {
		t.Fatal(err)
	}
	join("after", false)
	join("after priority", true)
	for _, ticket := range []*Ticket{left, leftPriority} {
		back, err := ticket.Rejoin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = back.Leave() })
	}
	queued, err := Queue(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, holder := range queued {
		got = append(got, holderName(holder))
	}
	if want := []string{"left priority", "after priority", "before", "left", "after"}; !slices.Equal(got, want) {
		t.Errorf("queue = %v; want %v", got, want)
	}
}

// TestQueueGuardComesThroughABusyGuard: a guard that another waiter takes
// nine tenths of the time still comes within two seconds: the tries are close
// and at random times, not at a period that can keep meeting the other's.
func TestQueueGuardComesThroughABusyGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	// Virtual time: how many polls fit in the two seconds does not depend on
	// the load of the machine; that all some 180 of them meet the holder is a
	// matter of one run in a hundred million.
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			for {
				select {
				case <-stop:
					done <- nil
					return
				default:
				}
				// The holder does not poll as queueGuard does: what keeps the
				// guard from the waiter is the test's, not the code's.
				guard := flock.New(path + ".queue.lock")
				ok, err := guard.TryLock()
				if err != nil {
					done <- err
					return
				}
				if ok {
					time.Sleep(9 * time.Millisecond)
					if err := guard.Unlock(); err != nil {
						done <- err
						return
					}
				}
				time.Sleep(time.Millisecond)
			}
		}()
		defer func() {
			close(stop)
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		for range 10 {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			guard, err := queueGuard(ctx, path)
			cancel()
			if err != nil {
				t.Fatalf("the guard did not come within two seconds of a busy one: %v", err)
			}
			if err := guard.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

// TestTicketAheadOfNamesTheTicketsBeforeIt: a ticket names the holders
// queued ahead of it, a priority ticket that joined later first.
func TestTicketAheadOfNamesTheTicketsBeforeIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	ctx := context.Background()
	var tickets []*Ticket
	for _, join := range []struct {
		holder   string
		priority bool
	}{{"projectA first", false}, {"projectA second", false}, {"projectA deploy", true}} {
		ticket, err := JoinFIFO(ctx, path, join.holder, join.priority)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ticket.Leave() }()
		tickets = append(tickets, ticket)
	}
	for i, want := range [][]string{{"projectA deploy"}, {"projectA deploy", "projectA first"}, nil} {
		ahead, err := tickets[i].AheadOf(ctx)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(ahead))
		for _, holder := range ahead {
			names = append(names, holderName(holder))
		}
		if !slices.Equal(names, want) && (len(names) != 0 || len(want) != 0) {
			t.Errorf("ahead of ticket %d = %v; want %v", i, names, want)
		}
	}
	if err := tickets[0].Leave(); err != nil {
		t.Fatal(err)
	}
	if _, err := tickets[0].AheadOf(ctx); err == nil {
		t.Error("a ticket that left found its place in the queue")
	}
}

func TestRejoinKeepsTicketWhenStateRestoreFails(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	ticket, err := JoinFIFO(ctx, path, "returning head", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := ticket.SetQueueState(ctx, QueueState{Profile: "projectA:exec", Reason: "settle"}); err != nil {
		t.Fatal(err)
	}
	if err := ticket.Leave(); err != nil {
		t.Fatal(err)
	}
	saved := rejoinStateWrite
	rejoinStateWrite = func(string, []byte) error { return errors.New("disk full") }
	defer func() { rejoinStateWrite = saved }()
	rejoined, err := ticket.Rejoin(ctx)
	if err != nil {
		t.Fatalf("Rejoin with a failing state write = %v, want the ticket back in the queue", err)
	}
	defer rejoined.Leave()
	items, err := QueueDetails(ctx, path)
	if err != nil || len(items) != 1 {
		t.Fatalf("QueueDetails after Rejoin = %+v, %v; want the rejoined ticket", items, err)
	}
}

func TestQueueMessageReceivesThreeTicketsAheadAndRepeatsOnlyOnHalfDrop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	var ahead []*Ticket
	for i := range 3 {
		ticket, err := JoinFIFO(context.Background(), path, fmt.Sprintf("head %d", i), false)
		if err != nil {
			t.Fatal(err)
		}
		ahead = append(ahead, ticket)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var got bytes.Buffer
	waiter, err := JoinFIFOLaterWithQueueMessage(ctx, path, "waiter", false, 0, time.Hour, &got, nil, func(n int) string {
		cancel()
		return fmt.Sprintf("%d tasks ahead", n)
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = waiter.Acquire(ctx, time.Hour, &got, nil)
	if err == nil || !strings.Contains(got.String(), "3 tasks ahead") {
		t.Fatalf("acquire error %v, message %q", err, got.String())
	}
	_ = waiter.Leave()
	for _, ticket := range ahead {
		_ = ticket.Leave()
	}

	state := &queueMessageState{}
	said := 0
	for _, count := range []int{11, 10, 9, 8, 7, 6} {
		if state.shouldSay(count) {
			said++
		}
	}
	if said != 1 {
		t.Fatalf("five queue changes emitted %d messages", said)
	}
}

// TestQueueMessageComesBackWhileTheQueueStands: a ticket behind the same head
// repeats its message by its own interval, not by the caller's.
func TestQueueMessageComesBackWhileTheQueueStands(t *testing.T) {
	old := queueMessageEvery
	queueMessageEvery = 20 * time.Millisecond
	t.Cleanup(func() { queueMessageEvery = old })
	path := filepath.Join(t.TempDir(), "load.lock")
	head, err := JoinFIFO(context.Background(), path, "head", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = head.Leave() }()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	said := 0
	waiter, err := JoinFIFOLaterWithQueueMessage(ctx, path, "waiter", false, 0, 24*time.Hour, io.Discard, nil, func(int) string {
		if said++; said == 3 {
			cancel()
		}
		return "waits"
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = waiter.Leave() }()
	if _, _, err := waiter.Acquire(ctx, 24*time.Hour, io.Discard, nil); err == nil || said != 3 {
		t.Fatalf("messages behind a standing head = %d, error %v; want 3", said, err)
	}
}
