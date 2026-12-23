package tasks

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/lock"
)

type blockedStackOutput struct {
	started chan struct{}
	read    chan struct{}
	once    sync.Once
}

func (w *blockedStackOutput) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.read
	return len(p), nil
}

func TestTakeStackUnreadOutputDoesNotHoldQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stack.lock")
	h, err := lock.Acquire(context.Background(), path, time.Second, "holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	output := &blockedStackOutput{started: make(chan struct{}), read: make(chan struct{})}
	firstRunner, firstFrame := stackLockRunner(path, "first", output)
	firstHasLock := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		release, err := firstRunner.takeStack(context.Background(), firstFrame, &stackHold{path: path, mode: lock.Exclusive})
		if err == nil {
			close(firstHasLock)
			_, err = output.Write([]byte("under lock\n"))
			if releaseErr := release(); releaseErr != nil {
				err = errors.Join(err, releaseErr)
			}
		}
		firstDone <- err
	}()
	select {
	case <-output.started:
	case <-time.After(30 * time.Second):
		t.Fatal("first did not write its queue message")
	}
	secondRunner, secondFrame := stackLockRunner(path, "second", io.Discard)
	secondHasLock := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		release, err := secondRunner.takeStack(context.Background(), secondFrame, &stackHold{path: path, mode: lock.Exclusive})
		if err == nil {
			close(secondHasLock)
			err = release()
		}
		secondDone <- err
	}()
	waitForStackTickets(t, path, 2)
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-secondHasLock:
	case <-time.After(30 * time.Second):
		t.Fatal("second did not take the stack lock while first output was unread")
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstHasLock:
		t.Fatal("first took the stack lock before its output was read")
	default:
	}
	close(output.read)
	select {
	case <-firstHasLock:
	case <-time.After(30 * time.Second):
		t.Fatal("first did not return to its place and take the stack lock")
	}
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func stackLockRunner(path, name string, stderr io.Writer) (*Runner, *frame) {
	f := &frame{task: name}
	r := &Runner{
		Config: &config.Config{Tasks: map[string]*config.Task{name: {}}},
		Stderr: stderr,
		frames: []*frame{f},
	}
	return r, f
}

func waitForStackTickets(t *testing.T, path string, want int) {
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
	t.Fatalf("did not observe %d stack tickets for %s", want, path)
}
