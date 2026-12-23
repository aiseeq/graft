package app

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/lock"
)

func TestWithLockTakesTicketsInOrder(t *testing.T) {
	for iteration := range 20 {
		path := filepath.Join(t.TempDir(), "graft.lock")
		h, err := lock.Acquire(context.Background(), path, time.Second, "H", io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			name string
			err  error
		}
		results := make(chan result, 2)
		entered := make(chan string, 2)
		cfg := &config.Config{Lock: config.Lock{Timeout: 10 * time.Millisecond}}
		start := func(name string) {
			go func() {
				err := (&App{Stderr: io.Discard}).withLock(context.Background(), path, cfg, name, func() error {
					entered <- name
					return nil
				})
				results <- result{name, err}
			}()
		}
		start("A")
		waitForAppTickets(t, path, 1)
		start("B")
		waitForAppTickets(t, path, 2)
		if err := h.Release(); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			select {
			case got := <-results:
				if got.err != nil {
					t.Fatalf("iteration %d: %s: %v", iteration, got.name, got.err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("iteration %d: queued command did not finish", iteration)
			}
		}
		// The goroutine can publish its result after the next holder runs.
		// The critical sections themselves must still start in ticket order.
		for _, expected := range []string{"A", "B"} {
			if got := <-entered; got != expected {
				t.Fatalf("iteration %d: %s acquired the lock, want %s", iteration, got, expected)
			}
		}
	}
}

func TestWithLockCanceledTicketDoesNotBlockNext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	h, err := lock.Acquire(context.Background(), path, time.Second, "H", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{Lock: config.Lock{Timeout: 10 * time.Millisecond}}
	aDone := make(chan error, 1)
	go func() {
		aDone <- (&App{Stderr: io.Discard}).withLock(ctx, path, cfg, "A", func() error { return nil })
	}()
	waitForAppTickets(t, path, 1)
	cancel()
	if err := <-aDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled A error = %v", err)
	}
	bDone := make(chan error, 1)
	go func() {
		bDone <- (&App{Stderr: io.Discard}).withLock(context.Background(), path, cfg, "B", func() error { return nil })
	}()
	waitForAppTickets(t, path, 1)
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-bDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("B stayed behind canceled A")
	}
}

func TestWithLockFIFOStillWaitingNamesQueueAndHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	h, err := lock.Acquire(context.Background(), path, time.Second, "H", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	a, err := lock.JoinFIFO(context.Background(), path, "A", false)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Leave()
	var output safeAppBuffer
	cfg := &config.Config{Lock: config.Lock{Timeout: 20 * time.Millisecond}}
	bDone := make(chan error, 1)
	go func() {
		bDone <- (&App{Stderr: &output}).withLock(context.Background(), path, cfg, "B", func() error { return nil })
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(output.String(), "still waiting") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	line := output.String()
	if !strings.Contains(line, "A") || !strings.Contains(line, "H") || !strings.Contains(line, "still waiting") {
		t.Fatalf("B wait report = %q; want queue head A and lock holder H", line)
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if err := a.Leave(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-bDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("B did not acquire after H and A left")
	}
}

type blockedOutput struct {
	started chan struct{}
	read    chan struct{}
	once    sync.Once
}

func (w *blockedOutput) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.read
	return len(p), nil
}

func TestWithLockUnreadOutputDoesNotHoldQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	h, err := lock.Acquire(context.Background(), path, time.Second, "holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	output := &blockedOutput{started: make(chan struct{}), read: make(chan struct{})}
	cfg := &config.Config{Lock: config.Lock{Timeout: 10 * time.Millisecond}}
	firstHasLock := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- (&App{Stderr: output}).withLock(context.Background(), path, cfg, "first", func() error {
			close(firstHasLock)
			_, err := output.Write([]byte("under lock\n"))
			return err
		})
	}()
	select {
	case <-output.started:
	case <-time.After(30 * time.Second):
		t.Fatal("first did not write its queue message")
	}
	secondHasLock := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- (&App{Stderr: io.Discard}).withLock(context.Background(), path, cfg, "second", func() error {
			close(secondHasLock)
			return nil
		})
	}()
	waitForAppTickets(t, path, 2)
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-secondHasLock:
	case <-time.After(30 * time.Second):
		t.Fatal("second did not take the lock while first output was unread")
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstHasLock:
		t.Fatal("first took the lock before its output was read")
	default:
	}
	close(output.read)
	select {
	case <-firstHasLock:
	case <-time.After(30 * time.Second):
		t.Fatal("first did not return to its place and take the lock")
	}
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func TestWithLockNestedProcessLeavesNoTicket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	h, err := lock.Acquire(context.Background(), path, time.Second, "ancestor holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestWithLockNestedProcessHelper$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_APP_ANCESTOR_LOCK="+path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nested graft: %v\n%s", err, out)
	}
	queued, err := lock.Queue(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 0 {
		t.Fatalf("nested graft left tickets in queue: %v", queued)
	}
}

func TestWithLockNestedProcessHelper(t *testing.T) {
	path := os.Getenv("GRAFT_TEST_APP_ANCESTOR_LOCK")
	if path == "" {
		return
	}
	err := (&App{Stderr: io.Discard}).withLock(context.Background(), path,
		&config.Config{Lock: config.Lock{Timeout: time.Second}}, "nested graft", func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "ancestor") {
		t.Fatalf("nested graft with ancestor holder error = %v; want immediate ancestor refusal", err)
	}
}

func waitForAppTickets(t *testing.T, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		matches, err := filepath.Glob(path + ".queue.*.lticket")
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("did not observe %d tickets for %s", want, path)
}

type safeAppBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *safeAppBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *safeAppBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}
