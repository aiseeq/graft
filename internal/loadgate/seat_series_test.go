package loadgate

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/gofrs/flock"
)

func TestSeatLoadPlaceRejoinReportsGuardWaitToCurrentMachine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	oldWaits := lock.GuardWaits{}
	guardWait := &signalWriter{text: "still waiting for the write lock load.lock.queue.lock", seen: make(chan struct{})}
	ticket, err := lock.JoinFIFOWithGuardWaits(context.Background(), path, "candidate", false, 80*time.Millisecond, guardWait, &oldWaits)
	if err != nil {
		t.Fatal(err)
	}
	if err := ticket.Leave(); err != nil {
		t.Fatal(err)
	}
	currentWaits := lock.GuardWaits{}
	seat := &seat{
		loadPath:   path,
		loadPlace:  ticket,
		waitsOn:    true,
		guardWaits: &currentWaits,
		log:        guardWait,
	}
	guard := flock.New(path + ".queue.lock")
	if err := guard.Lock(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := seat.rejoinLoad(context.Background())
		done <- err
	}()
	awaitSignal(t, guardWait.seen, "load-place rejoin guard wait")
	if err := guard.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := receiveError(t, done, 5*time.Second, "load-place rejoin"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seat.close() })
	if len(currentWaits) == 0 {
		t.Fatal("current machine did not receive the load-place guard wait")
	}
	if len(oldWaits) != 0 {
		t.Fatalf("previous machine received load-place guard waits: %v", oldWaits)
	}
}

func receiveError(t *testing.T, done <-chan error, within time.Duration, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(within):
		t.Fatalf("%s did not finish within %s", what, within)
		return context.DeadlineExceeded
	}
}
