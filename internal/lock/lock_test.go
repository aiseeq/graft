package lock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/gofrs/flock"

	"github.com/aiseeq/graft/v2/internal/testutil"
)

func TestAcquireWaitsForHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	release := externalLockHolder(t, path, Exclusive, "first")

	var log testutil.SyncBuffer
	done := make(chan error, 1)
	go func() {
		second, err := Acquire(context.Background(), path, 100*time.Millisecond, "second", &log)
		if err == nil {
			err = second.Release()
		}
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(log.String(), "still waiting") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := log.String(); !strings.Contains(got, "first") || !strings.Contains(got, "held by first") || !strings.Contains(got, "still waiting") {
		t.Fatalf("holder not named in periodic report: %q", got)
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("second acquire after release: %v", err)
	}
}

func TestFileLockWaitsForPlainFlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	release := externalLockHolder(t, path, Exclusive, "plain-flock")
	defer release()

	var log testutil.SyncBuffer
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	_, err := AcquireMode(ctx, path, Exclusive, 20*time.Millisecond, "waiter", &log)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire error = %v; want deadline exceeded", err)
	}
	if got := log.String(); !strings.Contains(got, "waiting for the write lock") || !strings.Contains(got, "still waiting") {
		t.Fatalf("wait messages = %q", got)
	}
}

func TestAcquireWaiterFileLifecycle(t *testing.T) {
	for _, mode := range []Mode{Shared, Exclusive} {
		name := "shared"
		if mode == Exclusive {
			name = "exclusive"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "visible.lock")
			release := externalLockHolder(t, path, Exclusive, "holder")
			defer release()

			assertWaiterOpen := func() {
				t.Helper()
				matches, err := filepath.Glob(path + ".*.lwaiter")
				if err != nil || len(matches) != 1 {
					t.Fatalf("waiter files = %v, err = %v", matches, err)
				}
				fds, err := filepath.Glob("/proc/self/fd/*")
				if err != nil {
					t.Fatal(err)
				}
				for _, fd := range fds {
					link, err := os.Readlink(fd)
					if err == nil && link == matches[0] {
						return
					}
				}
				t.Fatalf("waiter %s is not open in /proc/self/fd", matches[0])
			}
			assertGone := func() {
				t.Helper()
				matches, err := filepath.Glob(path + ".*.lwaiter")
				if err != nil || len(matches) != 0 {
					t.Fatalf("waiter files remain: %v, err = %v", matches, err)
				}
			}

			ctx, cancel := context.WithCancel(t.Context())
			waiting := make(chan error, 1)
			go func() {
				_, err := AcquireMode(ctx, path, mode, time.Second, "waiter", io.Discard)
				waiting <- err
			}()
			deadline := time.Now().Add(time.Second)
			for {
				matches, _ := filepath.Glob(path + ".*.lwaiter")
				if len(matches) == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("waiter file was not created")
				}
				time.Sleep(time.Millisecond)
			}
			assertWaiterOpen()
			cancel()
			if err := <-waiting; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled acquire error = %v", err)
			}
			assertGone()

			// A failure from the wait observer must also release the live file.
			observerErr := errors.New("observer failed")
			ctx = t.Context()
			waiting = make(chan error, 1)
			observerEntered := make(chan struct{})
			continueObserver := make(chan struct{})
			go func() {
				_, err := AcquireObserved(ctx, path, mode, time.Second, "waiter", io.Discard, func() (bool, error) {
					close(observerEntered)
					<-continueObserver
					return false, observerErr
				})
				waiting <- err
			}()
			<-observerEntered
			assertWaiterOpen()
			close(continueObserver)
			if err := <-waiting; !errors.Is(err, observerErr) {
				t.Fatalf("observer error = %v", err)
			}
			assertGone()

			// Releasing the holder lets a live waiter acquire and remove its file.
			acquired := make(chan error, 1)
			go func() {
				lk, err := AcquireMode(t.Context(), path, mode, time.Second, "waiter", io.Discard)
				if err == nil {
					err = lk.Release()
				}
				acquired <- err
			}()
			deadline = time.Now().Add(time.Second)
			for {
				matches, _ := filepath.Glob(path + ".*.lwaiter")
				if len(matches) == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("waiter file was not created for successful acquire")
				}
				time.Sleep(time.Millisecond)
			}
			assertWaiterOpen()
			release()
			if err := <-acquired; err != nil {
				t.Fatalf("acquire after holder release: %v", err)
			}
			assertGone()
		})
	}
}

func TestWaiterReleaseFailureDoesNotLeakLock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Join(t.TempDir(), "locks")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	path := filepath.Join(dir, "release-error.lock")
	holder := flock.New(path)
	if err := holder.Lock(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var log testutil.SyncBuffer
	go func() {
		lk, err := AcquireMode(t.Context(), path, Exclusive, time.Second, "waiter", &log)
		if lk != nil {
			err = lk.Release()
		}
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for len(waiterFiles(t, path)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("waiter file was not created")
		}
		time.Sleep(time.Millisecond)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := holder.Unlock(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("AcquireMode error = %v, want permission error from holder-note creation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AcquireMode did not return after waiter-file removal failed")
	}
	probe := flock.New(path)
	ok, err := probe.TryLock()
	if err != nil || !ok {
		t.Fatalf("lock after failed acquire: ok=%v err=%v", ok, err)
	}
	if err := probe.Unlock(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "removing lock waiter note") {
		t.Fatalf("missing waiter cleanup warning: %s", log.String())
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lk, err := AcquireMode(t.Context(), path, Exclusive, time.Second, "retry", io.Discard)
	if err != nil {
		t.Fatalf("retry acquire: %v", err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableForeignWaiterDoesNotBlockWaiting(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-zero files")
	}
	path := filepath.Join(t.TempDir(), "foreign.lock")
	holder := flock.New(path)
	if err := holder.Lock(); err != nil {
		t.Fatal(err)
	}
	defer holder.Unlock()
	foreign := path + ".123.lwaiter"
	if err := os.WriteFile(foreign, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(foreign, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	var log testutil.SyncBuffer
	_, err := AcquireMode(ctx, path, Exclusive, time.Second, "waiter", &log)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting error = %v, want context deadline", err)
	}
	if !strings.Contains(log.String(), "cleaning stale lock waiter notes") {
		t.Fatalf("missing cleanup warning: %s", log.String())
	}
}

func TestWaiterAncestryWarningIsEmittedOnce(t *testing.T) {
	oldProcessInfo, oldPIDNamespace := holderProcessInfo, holderPIDNamespace
	holderProcessInfo = func(int) (uint64, int, error) { return 0, 0, os.ErrPermission }
	holderPIDNamespace = func(int) (uint64, error) { return 0, os.ErrPermission }
	t.Cleanup(func() { holderProcessInfo, holderPIDNamespace = oldProcessInfo, oldPIDNamespace })
	path := filepath.Join(t.TempDir(), "ancestry-warning.lock")
	holder := flock.New(path)
	if err := holder.Lock(); err != nil {
		t.Fatal(err)
	}
	var log testutil.SyncBuffer
	done := make(chan error, 1)
	go func() {
		lk, err := Acquire(t.Context(), path, time.Second, "waiter", &log)
		if err == nil {
			err = lk.Release()
		}
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for len(waiterFiles(t, path)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("waiter file was not created")
		}
		time.Sleep(time.Millisecond)
	}
	if err := holder.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(log.String(), "cannot record lock-holder ancestry"); got != 1 {
		t.Fatalf("ancestry warning count = %d, want 1: %s", got, log.String())
	}
}

func TestWaiterFileCleanupProcess(t *testing.T) {
	path := os.Getenv("GRAFT_TEST_WAITER_CLEANUP_PATH")
	if path == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := AcquireMode(ctx, path, Exclusive, time.Second, "subprocess waiter", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
}

func TestNextWaiterRemovesKilledWaiterFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "killed-waiter.lock")
	holder := flock.New(path)
	if err := holder.Lock(); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^TestWaiterFileCleanupProcess$")
	child.Env = append(os.Environ(), "GRAFT_TEST_WAITER_CLEANUP_PATH="+path)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = akitproc.StopChild(child.Process.Pid, 0, func() error { return child.Process.Kill() })
		_ = child.Wait()
		_ = holder.Unlock()
	})
	deadline := time.Now().Add(5 * time.Second)
	var dead string
	for time.Now().Before(deadline) {
		files := waiterFiles(t, path)
		if len(files) == 1 {
			dead = files[0]
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if dead == "" {
		t.Fatal("child waiter file was not created")
	}
	if _, err := akitproc.StopChild(child.Process.Pid, 0, func() error { return child.Process.Kill() }); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("SIGKILLed waiter exited successfully")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := AcquireMode(ctx, path, Shared, time.Second, "next waiter", io.Discard)
		done <- err
	}()
	deadline = time.Now().Add(time.Second)
	for {
		files := waiterFiles(t, path)
		if len(files) == 1 && files[0] != dead {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("next waiter did not replace killed waiter's file: %v", files)
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := os.Stat(dead); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("killed waiter file still exists: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("next waiter cancellation error = %v", err)
	}
	if files := waiterFiles(t, path); len(files) != 0 {
		t.Fatalf("waiter files remain after cancellation: %v", files)
	}
}

func waiterFiles(t *testing.T, path string) []string {
	t.Helper()
	files, err := filepath.Glob(path + ".*.lwaiter")
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestWaiterReleaseFailureStillReturnsLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "release-warning.lock")
	holder := flock.New(path)
	if err := holder.Lock(); err != nil {
		t.Fatal(err)
	}
	entered := make(chan string, 1)
	continueRelease := make(chan struct{})
	oldBeforeRelease := beforeWaiterRelease
	beforeWaiterRelease = func(name string) {
		entered <- name
		<-continueRelease
	}
	t.Cleanup(func() { beforeWaiterRelease = oldBeforeRelease })
	var log testutil.SyncBuffer
	type result struct {
		lk  *Lock
		err error
	}
	done := make(chan result, 1)
	go func() {
		lk, err := AcquireMode(t.Context(), path, Exclusive, time.Second, "waiter", &log)
		done <- result{lk: lk, err: err}
	}()
	deadline := time.Now().Add(time.Second)
	for len(waiterFiles(t, path)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("waiter file was not created")
		}
		time.Sleep(time.Millisecond)
	}
	if err := holder.Unlock(); err != nil {
		t.Fatal(err)
	}
	var waiter string
	select {
	case waiter = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not acquire the lock")
	}
	if err := os.Remove(waiter); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(waiter, 0o700); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(waiter, "keep")
	if err := os.WriteFile(child, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	close(continueRelease)
	var got result
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("acquire did not return after waiter cleanup failed")
	}
	if got.err != nil || got.lk == nil {
		t.Fatalf("acquire result = lock %v, error %v; want a held Lock", got.lk, got.err)
	}
	if !strings.Contains(log.String(), "removing lock waiter note") {
		t.Fatalf("missing cleanup warning: %s", log.String())
	}
	probe := flock.New(path)
	ok, err := probe.TryLock()
	if err != nil || ok {
		t.Fatalf("lock returned to caller was not held: ok=%v err=%v", ok, err)
	}
	if err := got.lk.Release(); err != nil {
		t.Fatal(err)
	}
	ok, err = probe.TryLock()
	if err != nil || !ok {
		t.Fatalf("lock after release: ok=%v err=%v", ok, err)
	}
	if err := probe.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(child); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(waiter); err != nil {
		t.Fatal(err)
	}
}

func TestAcquireModeReportsSameProcessHolderByName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "same-process-mode.lock")
	holderReady := make(chan struct{})
	holderRelease := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		lk, err := AcquireMode(context.Background(), path, Exclusive, time.Second, "runner goroutine", io.Discard)
		if err != nil {
			holderDone <- err
			return
		}
		close(holderReady)
		<-holderRelease
		holderDone <- lk.Release()
	}()
	select {
	case <-holderReady:
	case err := <-holderDone:
		t.Fatalf("same-process holder acquire: %v", err)
	case <-time.After(time.Second):
		t.Fatal("same-process holder did not acquire lock")
	}
	defer func() {
		close(holderRelease)
		if err := <-holderDone; err != nil {
			t.Errorf("release same-process holder: %v", err)
		}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var log testutil.SyncBuffer
	waiter := make(chan error, 1)
	go func() {
		_, err := AcquireMode(ctx, path, Exclusive, 25*time.Millisecond, "waiting goroutine", &log)
		waiter <- err
	}()
	const still = "still waiting for the write lock same-process-mode.lock (held by this process, runner goroutine (write), pid "
	deadline := time.Now().Add(time.Minute)
	for !strings.Contains(log.String(), "still waiting") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-waiter; !errors.Is(err, context.Canceled) {
		t.Fatalf("same-process AcquireMode wait error = %v", err)
	}
	got := log.String()
	if !strings.Contains(got, "graft: waiting for the write lock same-process-mode.lock (held by this process, runner goroutine (write), pid ") || !strings.Contains(got, still) {
		t.Fatalf("same-process holder not named in initial and progress messages: %s", got)
	}
}

// TestExternalLockHolderProcess is the subprocess used by tests that need a
// lock holder unrelated to the waiter process.
func TestExternalLockHolderProcess(t *testing.T) {
	path := os.Getenv("GRAFT_TEST_LOCK_HOLDER_PATH")
	if path == "" {
		return
	}
	mode := Shared
	if os.Getenv("GRAFT_TEST_LOCK_HOLDER_MODE") == "write" {
		mode = Exclusive
	}
	lk, err := AcquireMode(context.Background(), path, mode, time.Second, os.Getenv("GRAFT_TEST_LOCK_HOLDER_NAME"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Release()
	releasePath := os.Getenv("GRAFT_TEST_LOCK_HOLDER_RELEASE")
	for {
		if _, err := os.Stat(releasePath); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestExternalLiveLockNoteProcess(t *testing.T) {
	dir := os.Getenv("GRAFT_TEST_LIVE_NOTE_DIR")
	if dir == "" {
		return
	}
	releasePath := os.Getenv("GRAFT_TEST_LIVE_NOTE_RELEASE")
	readyPath := os.Getenv("GRAFT_TEST_LIVE_NOTE_READY")
	release, err := Reserve(dir, "graft.lock.*.lholder", []byte("live test note"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := os.WriteFile(readyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(releasePath); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTryAcquireCleansDeadNotesAndPreservesLiveAndQueueNotes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	dead := path + ".dead.lholder"
	if err := os.WriteFile(dead, []byte("dead holder"), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Dir(path)
	releasePath := filepath.Join(t.TempDir(), "release")
	readyPath := filepath.Join(t.TempDir(), "ready")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestExternalLiveLockNoteProcess$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_LIVE_NOTE_DIR="+dir,
		"GRAFT_TEST_LIVE_NOTE_RELEASE="+releasePath, "GRAFT_TEST_LIVE_NOTE_READY="+readyPath)
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = os.WriteFile(releasePath, nil, 0o600)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("live note process: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("live note process did not stop")
		}
	})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("live note process exited before reserving its note: %v", err)
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(readyPath); err != nil {
		t.Fatal("live note process did not become ready")
	}

	queue := path + ".queue.dead.lticket"
	if err := os.WriteFile(queue, []byte("queue ticket"), 0o600); err != nil {
		t.Fatal(err)
	}
	lk, err := TryAcquire(path, "try acquire")
	if err != nil || lk == nil {
		t.Fatalf("TryAcquire = %v, %v", lk, err)
	}
	defer lk.Release()
	if _, err := os.Stat(dead); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dead holder note still exists: %v", err)
	}
	liveNotes, err := filepath.Glob(path + ".*.lholder")
	if err != nil || len(liveNotes) != 2 {
		t.Errorf("holder notes = %v, %v; want live external note and TryAcquire note", liveNotes, err)
	}
	if data, err := os.ReadFile(queue); err != nil || string(data) != "queue ticket" {
		t.Errorf("queue ticket = %q, %v", data, err)
	}
}

func TestAcquireCleansDeadNotesWithoutWaiting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graft.lock")
	dead := path + ".dead.lholder"
	if err := os.WriteFile(dead, []byte("dead holder"), 0o600); err != nil {
		t.Fatal(err)
	}
	lk, err := Acquire(context.Background(), path, time.Second, "acquire", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Release()
	if _, err := os.Stat(dead); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dead holder note still exists after immediate Acquire: %v", err)
	}
}

// TestExternalFIFOWaiterProcess is a separate FIFO waiter for tests that need
// an earlier ticket held by a different process.
func TestExternalFIFOWaiterProcess(t *testing.T) {
	path := os.Getenv("GRAFT_TEST_FIFO_WAITER_PATH")
	if path == "" {
		return
	}
	releasePath := os.Getenv("GRAFT_TEST_FIFO_WAITER_RELEASE")
	ticket, err := JoinFIFO(context.Background(), path, "early", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	lk, _, err := ticket.Acquire(context.Background(), time.Second, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Release()
	for {
		if _, err := os.Stat(releasePath); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFIFOWaitAfterQueueGuardAncestor(t *testing.T) {
	path := os.Getenv("GRAFT_TEST_FIFO_GUARD_ANCESTOR_PATH")
	if path == "" {
		return
	}
	joined := os.Getenv("GRAFT_TEST_FIFO_GUARD_ANCESTOR_JOINED")
	proceed := os.Getenv("GRAFT_TEST_FIFO_GUARD_ANCESTOR_PROCEED")
	ticket, err := JoinFIFO(context.Background(), path, "nested waiter", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	if err := os.WriteFile(joined, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(proceed); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	_, _, err = ticket.Acquire(ctx, 40*time.Millisecond, io.Discard, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FIFO wait with only an ancestor holding the queue guard: %v", err)
	}
}

func externalLockHolder(t *testing.T, path string, mode Mode, name string) func() {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	releasePath := filepath.Join(t.TempDir(), "release")
	cmd := exec.Command(exe, "-test.run=^TestExternalLockHolderProcess$")
	modeName := "read"
	if mode == Exclusive {
		modeName = "write"
	}
	cmd.Env = append(os.Environ(), "GRAFT_TEST_LOCK_HOLDER_PATH="+path,
		"GRAFT_TEST_LOCK_HOLDER_MODE="+modeName, "GRAFT_TEST_LOCK_HOLDER_NAME="+name,
		"GRAFT_TEST_LOCK_HOLDER_RELEASE="+releasePath)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		holders, err := Holders(path)
		if err == nil && slices.ContainsFunc(holders, func(holder string) bool { return strings.Contains(holder, name+" (") }) {
			var once sync.Once
			return func() {
				once.Do(func() {
					_ = os.WriteFile(releasePath, nil, 0o600)
					select {
					case err := <-done:
						if err != nil {
							t.Errorf("holder process: %v", err)
						}
					case <-time.After(3 * time.Second):
						t.Error("holder process did not stop")
					}
				})
			}
		}
		select {
		case err := <-done:
			t.Fatalf("holder process exited before locking: %v", err)
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = os.WriteFile(releasePath, nil, 0o600)
	<-done
	t.Fatal("holder process did not acquire lock")
	return func() {}
}

func TestReserveConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	const n = 16
	releases := make([]func() error, n)
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rel, err := Reserve(dir, "load.lock.*.reserve", fmt.Appendf(nil, `{"cores":%d}`, i))
			if err == nil {
				releases[i] = rel
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	data, err := LiveData(dir, "load.lock.*.reserve")
	if err != nil || len(data) != n {
		t.Fatalf("LiveData = %d, %v; want %d", len(data), err, n)
	}
	for _, rel := range releases {
		if err := rel(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReserveCorruptIsAnError(t *testing.T) {
	dir := t.TempDir()
	release, err := Reserve(dir, "load.lock.*.reserve", []byte("{broken"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	files, err := filepath.Glob(filepath.Join(dir, "load.lock.*.reserve"))
	if err != nil || len(files) != 1 {
		t.Fatalf("reserve files = %v, %v; want one", files, err)
	}
	_, err = LiveData(dir, "load.lock.*.reserve")
	if err == nil || !strings.Contains(err.Error(), files[0]) {
		t.Fatalf("LiveData error = %v; want exact path %s", err, files[0])
	}
}

func TestReserveDeadOwnerIsNotCounted(t *testing.T) {
	if dir := os.Getenv("GRAFT_TEST_RESERVE_OWNER"); dir != "" {
		_, err := Reserve(dir, "load.lock.*.reserve", []byte(`{"cores":3}`))
		if err != nil {
			t.Fatal(err)
		}
		return
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestReserveDeadOwnerIsNotCounted$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_RESERVE_OWNER="+dir)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("reserve owner subprocess: %v\n%s", err, output)
	}
	files, err := filepath.Glob(filepath.Join(dir, "load.lock.*.reserve"))
	if err != nil || len(files) != 1 {
		t.Fatalf("reserve files = %v, %v; want one file from dead owner", files, err)
	}
	data, err := LiveData(dir, "load.lock.*.reserve")
	if err != nil || len(data) != 0 {
		t.Fatalf("LiveData = %v, %v; want no dead reservation", data, err)
	}
	if _, err := os.Stat(files[0]); !os.IsNotExist(err) {
		t.Fatalf("dead reserve remains: %v", err)
	}
}

func TestAcquireObservedCountsElapsedQuietTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "observed.lock")
	releaseHolder := externalLockHolder(t, path, Exclusive, "holder")
	result := make(chan fifoResult, 1)
	observed := make(chan struct{}, 4)
	go func() {
		lk, err := AcquireObserved(context.Background(), path, Exclusive, 3*time.Second, "waiter", &bytes.Buffer{}, func() (bool, error) {
			select {
			case observed <- struct{}{}:
			default:
			}
			return true, nil
		})
		result <- fifoResult{lock: lk, err: err}
	}()
	for range 3 {
		select {
		case <-observed:
		case <-time.After(2 * time.Second):
			t.Fatal("lock waiter did not retry three times")
		}
	}
	releaseHolder()
	got := receiveLock(t, result)
	if got.err != nil {
		t.Fatal(got.err)
	}
	defer got.lock.Release()
	if got.lock.WaitedQuiet < 300*time.Millisecond || got.lock.WaitedQuiet > got.lock.Waited {
		t.Errorf("quiet wait = %s, total lock wait = %s", got.lock.WaitedQuiet, got.lock.Waited)
	}
}
func TestAcquireFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	releaseHolder := externalLockHolder(t, path, Exclusive, "occupant")
	releaseFirst := filepath.Join(t.TempDir(), "release-early")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestExternalFIFOWaiterProcess$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_FIFO_WAITER_PATH="+path, "GRAFT_TEST_FIFO_WAITER_RELEASE="+releaseFirst)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan error, 1)
	go func() { firstDone <- cmd.Wait() }()
	waitForTickets(t, path, 1)
	results := make(chan fifoResult, 1)
	var secondLog testutil.SyncBuffer
	go func() {
		lk, err := AcquireFIFO(context.Background(), path, 5*time.Second, "late", &secondLog)
		results <- fifoResult{lk, err}
	}()
	waitForTickets(t, path, 2)
	releaseHolder()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		holders, err := Holders(path)
		if err == nil && slices.ContainsFunc(holders, func(holder string) bool { return strings.Contains(holder, "early (") }) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case second := <-results:
		if second.lock != nil {
			_ = second.lock.Release()
		}
		t.Fatalf("late ticket acquired before early ticket released: %v", second.err)
	case <-time.After(250 * time.Millisecond):
	}
	if !strings.Contains(secondLog.String(), "behind early") {
		t.Errorf("wait message does not name the earlier ticket: %q", secondLog.String())
	}
	if err := os.WriteFile(releaseFirst, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	second := receiveLock(t, results)
	if second.err != nil {
		t.Fatal(second.err)
	}
	if err := second.lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("early FIFO process: %v", err)
	}
}

func TestAcquireFIFOWaitReportsTicketAheadAtShortIntervals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo.lock")
	first, err := JoinFIFO(context.Background(), path, "first queued ticket", false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Leave()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var log testutil.SyncBuffer
	done := make(chan error, 1)
	go func() {
		_, err := AcquireFIFO(ctx, path, 20*time.Millisecond, "later ticket", &log)
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for strings.Count(log.String(), "still waiting") < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	got := log.String()
	if strings.Count(got, "still waiting") < 2 || strings.Count(got, "lock fifo.lock (1 ahead in the queue; ") < 2 {
		t.Fatalf("FIFO wait report did not tell how many are ahead: %q", got)
	}
	if elapsed, ok := reportedWait(got, "still waiting"); !ok || elapsed < 20*time.Millisecond {
		t.Fatalf("FIFO reported wait = %s, parsed=%v; want at least 20ms: %q", elapsed, ok, got)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("FIFO cancellation error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("FIFO wait did not stop on cancellation")
	}
}

func TestFIFOReportsSameProcessHolderByName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "same-process.lock")
	holder, err := Acquire(context.Background(), path, time.Second, "runner goroutine", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	ticket, err := JoinFIFO(context.Background(), path, "waiting goroutine", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Millisecond)
	defer cancel()
	var log testutil.SyncBuffer
	_, _, err = ticket.Acquire(ctx, 25*time.Millisecond, &log, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same-process FIFO wait error = %v", err)
	}
	if !strings.Contains(log.String(), "held by this process") {
		t.Fatalf("same-process holder not named in progress message: %s", log.String())
	}
}

func TestHoldersExcludeQueueGuardAndAncestorCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guard-ancestor.lock")
	releaseMain := externalLockHolder(t, path, Exclusive, "unrelated holder")
	defer releaseMain()
	joined := filepath.Join(t.TempDir(), "joined")
	proceed := filepath.Join(t.TempDir(), "proceed")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestFIFOWaitAfterQueueGuardAncestor$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_FIFO_GUARD_ANCESTOR_PATH="+path, "GRAFT_TEST_FIFO_GUARD_ANCESTOR_JOINED="+joined, "GRAFT_TEST_FIFO_GUARD_ANCESTOR_PROCEED="+proceed)
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(joined); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("FIFO child did not join the queue")
		}
		time.Sleep(time.Millisecond)
	}
	guardPath := path + ".queue.lock"
	guard := flock.New(guardPath)
	if err := guard.Lock(); err != nil {
		t.Fatal(err)
	}
	guardText := holderNote("queue guard ancestor", Exclusive, io.Discard)
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".queue.lock.*.lholder", guardText)
	if err != nil {
		_ = guard.Unlock()
		t.Fatal(err)
	}
	defer releaseLive(noteLock, note)
	defer guard.Unlock()
	if err := os.WriteFile(proceed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("FIFO child refused ancestor queue guard: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("FIFO child did not finish its bounded wait")
	}
	guardHolders, err := Holders(guardPath)
	if err != nil || len(guardHolders) != 1 || !strings.Contains(guardHolders[0], "queue guard ancestor") {
		t.Fatalf("queue guard Holders = %v, %v", guardHolders, err)
	}
	mainHolders, err := Holders(path)
	if err != nil || slices.ContainsFunc(mainHolders, func(h string) bool { return strings.Contains(h, "queue guard ancestor") }) {
		t.Fatalf("main lock Holders included guard note: %v, %v", mainHolders, err)
	}
}

func TestAcquireFIFOHeadBusyDoesNotLogEmptyQueueBehind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	releaseHolder := externalLockHolder(t, path, Exclusive, "current holder")
	defer releaseHolder()
	firstResult := make(chan fifoResult, 1)
	go func() {
		lk, err := AcquireFIFO(context.Background(), path, 5*time.Second, "first", io.Discard)
		firstResult <- fifoResult{lock: lk, err: err}
	}()
	waitForTickets(t, path, 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines := make(chan string, 8)
	secondResult := make(chan fifoResult, 1)
	go func() {
		lk, err := AcquireFIFO(ctx, path, 5*time.Second, "second", logLines(lines))
		secondResult <- fifoResult{lock: lk, err: err}
	}()
	waitForTickets(t, path, 2)
	deadline := time.After(3 * time.Second)
	sawAhead := false
	for !sawAhead {
		select {
		case line := <-lines:
			sawAhead = strings.Contains(line, "queue behind first")
		case <-deadline:
			t.Fatal("second waiter did not report the first ticket")
		}
	}

	releaseHolder()
	first := receiveLock(t, firstResult)
	if first.err != nil {
		t.Fatal(first.err)
	}
	defer first.lock.Release()
	lockWaitDeadline := time.After(3 * time.Second)
	sawLockWait := false
	for !sawLockWait {
		select {
		case line := <-lines:
			sawLockWait = strings.Contains(line, "waiting for the write lock")
		case <-lockWaitDeadline:
			t.Fatal("second waiter did not report the held lock")
		}
	}
	quiet := time.NewTimer(250 * time.Millisecond)
	defer quiet.Stop()
	for {
		select {
		case line := <-lines:
			if strings.HasSuffix(strings.TrimRight(line, "\n"), "queue behind ") {
				t.Fatalf("empty queue head log: %q", line)
			}
		case <-quiet.C:
			cancel()
			result := receiveLock(t, secondResult)
			if result.lock != nil {
				_ = result.lock.Release()
			}
			if result.err == nil {
				t.Fatal("second waiter succeeded after cancellation")
			}
			return
		}
	}
}

type logLines chan string

func (lines logLines) Write(p []byte) (int, error) {
	lines <- string(p)
	return len(p), nil
}

func TestPriorityTicketsSortBeforeOrdinaryTickets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	type ticket struct {
		owner  *flock.Flock
		path   string
		holder string
	}
	var tickets []ticket
	for _, item := range []struct {
		holder   string
		priority bool
	}{
		{"O1", false}, {"P1", true}, {"O2", false}, {"P2", true},
	} {
		owner, name, err := enqueue(context.Background(), path, item.holder, item.priority)
		if err != nil {
			t.Fatal(err)
		}
		tickets = append(tickets, ticket{owner, name, item.holder})
	}
	defer func() {
		for _, ticket := range tickets {
			_ = releaseLive(ticket.owner, ticket.path)
		}
	}()

	queue, err := readQueue(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range queue {
		got = append(got, holderName(entry.holder))
	}
	want := []string{"P1", "P2", "O1", "O2"}
	if !slices.Equal(got, want) {
		t.Fatalf("queue order = %v, want %v", got, want)
	}

	legacyOwner, legacyPath, err := createLive(filepath.Dir(path), filepath.Base(path)+".queue.09999999999999999999.legacy.*.lticket", []byte("legacy"))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLive(legacyOwner, legacyPath)
	queue, err = readQueue(path)
	if err != nil {
		t.Fatal(err)
	}
	if queue[len(queue)-1].path != legacyPath || queue[len(queue)-1].holder != "legacy" {
		t.Fatalf("legacy ticket did not remain an ordinary tail entry: %+v", queue)
	}
}

// TestAcquireFIFODropsDeadTicket: a ticket no process holds goes, one its
// owner holds stays whatever pid it was written with: a graft in a sandbox
// of its own PID namespace sees no host pid alive.
func TestAcquireFIFODropsDeadTicket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	stale := fmt.Sprintf("%s.queue.%020d.x.lticket", path, 1)
	if err := os.WriteFile(path+".queue.next", []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("ghost"), 0o644); err != nil {
		t.Fatal(err)
	}
	owner, held, err := createLive(filepath.Dir(path), filepath.Base(path)+fmt.Sprintf(".queue.%020d.*.lticket", 2), []byte("pid 2 of another namespace"))
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan fifoResult, 1)
	var log testutil.SyncBuffer
	go func() {
		lk, err := AcquireFIFO(context.Background(), path, 5*time.Second, "live", &log)
		results <- fifoResult{lock: lk, err: err}
	}()
	for deadline := time.Now().Add(3 * time.Second); !strings.Contains(log.String(), "behind") && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("dead ticket kept")
	}
	if _, err := os.Stat(held); err != nil {
		t.Errorf("held ticket removed: %v", err)
	}
	if !strings.Contains(log.String(), "behind pid 2 of another namespace") {
		t.Errorf("not queued behind the held ticket: %q", log.String())
	}
	if err := releaseLive(owner, held); err != nil {
		t.Fatal(err)
	}
	got := receiveLock(t, results)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if err := got.lock.Release(); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(path + ".queue.*.lticket"); len(left) != 0 {
		t.Errorf("tickets left: %v", left)
	}
}

func waitForTickets(t *testing.T, path string, want int) {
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
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("did not see %d queue tickets", want)
}

type fifoResult struct {
	lock *Lock
	err  error
}

func receiveLock(t *testing.T, results <-chan fifoResult) fifoResult {
	t.Helper()
	select {
	case got := <-results:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for queued lock")
		return fifoResult{}
	}
}

func TestSharedAndExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locks", "app.lock")
	ctx := context.Background()
	release1 := externalLockHolder(t, path, Shared, "test one")
	release2 := externalLockHolder(t, path, Shared, "test two")
	holders, err := Holders(path)
	if err != nil || len(holders) != 2 {
		t.Errorf("holders = %v, %v", holders, err)
	}
	writerDone := make(chan error, 1)
	go func() {
		writer, err := AcquireMode(ctx, path, Exclusive, time.Second, "writer", io.Discard)
		if err == nil {
			err = writer.Release()
		}
		writerDone <- err
	}()
	select {
	case err := <-writerDone:
		t.Fatalf("writer passed active readers: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release1()
	select {
	case err := <-writerDone:
		t.Fatalf("writer passed the remaining reader: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release2()
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	releaseWriter := externalLockHolder(t, path, Exclusive, "restart")
	readerDone := make(chan error, 1)
	go func() {
		reader, err := AcquireMode(ctx, path, Shared, time.Second, "reader", io.Discard)
		if err == nil {
			err = reader.Release()
		}
		readerDone <- err
	}()
	select {
	case err := <-readerDone:
		t.Fatalf("reader passed active writer: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseWriter()
	if err := <-readerDone; err != nil {
		t.Fatal(err)
	}
}

func TestAcquireWaitsPastMessageIntervalAndReportsHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.lock")
	releaseHolder := externalLockHolder(t, path, Exclusive, "holder command")
	defer releaseHolder()
	var log testutil.SyncBuffer
	done := make(chan error, 1)
	go func() {
		lk, err := Acquire(context.Background(), path, 200*time.Millisecond, "waiter", &log)
		if err == nil {
			err = lk.Release()
		}
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for strings.Count(log.String(), "still waiting") < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := log.String(); strings.Count(got, "still waiting") < 2 || !strings.Contains(got, "holder command") || !strings.Contains(got, "pid ") || !strings.Contains(got, "since ") {
		t.Fatalf("missing periodic holder report: %q", got)
	}
	if elapsed, ok := reportedWait(log.String(), "still waiting"); !ok || elapsed < 200*time.Millisecond {
		t.Fatalf("reported wait = %s, parsed=%v; want at least 200ms: %q", elapsed, ok, log.String())
	}
	releaseHolder()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("acquire after release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("acquire did not finish after lock release")
	}
}

func reportedWait(output, marker string) (time.Duration, bool) {
	for line := range strings.SplitSeq(output, "\n") {
		if !strings.Contains(line, marker) {
			continue
		}
		_, value, ok := strings.Cut(line, "waited ")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			continue
		}
		d, err := time.ParseDuration(fields[0])
		return d, err == nil
	}
	return 0, false
}

func TestAcquireWaitHonorsContextCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.lock")
	releaseHolder := externalLockHolder(t, path, Exclusive, "holder")
	defer releaseHolder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var log testutil.SyncBuffer
	done := make(chan error, 1)
	go func() {
		_, err := Acquire(ctx, path, time.Second, "waiter", &log)
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(log.String(), "waiting for the write lock") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wait cancellation error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("acquire did not stop on cancellation")
	}
}

func TestAcquireRefusesAncestorHolder(t *testing.T) {
	if path := os.Getenv("GRAFT_TEST_ANCESTOR_LOCK"); path != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := Acquire(ctx, path, 5*time.Second, "nested graft", io.Discard)
		if err == nil || !strings.Contains(err.Error(), "app.lock is held by the parent process parent graft, pid ") || !strings.Contains(err.Error(), "the nested process would wait for it forever") {
			t.Fatalf("ancestor lock error = %v", err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "app.lock")
	held := make(chan *Lock, 1)
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holder, err := Acquire(context.Background(), path, time.Second, "sibling task", io.Discard)
		if err != nil {
			holderDone <- err
			return
		}
		held <- holder
		<-release
		holderDone <- holder.Release()
	}()
	select {
	case <-held:
	case err := <-holderDone:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("same-process holder did not acquire lock")
	}
	var waitLog testutil.SyncBuffer
	result := make(chan error, 1)
	go func() {
		lk, err := Acquire(context.Background(), path, 25*time.Millisecond, "parallel task", &waitLog)
		if err == nil {
			err = lk.Release()
		}
		result <- err
	}()
	deadline := time.Now().Add(time.Second)
	for strings.Count(waitLog.String(), "still waiting for the write lock") < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if count := strings.Count(waitLog.String(), "still waiting for the write lock"); count < 2 {
		close(release)
		t.Fatalf("same-process wait reported %d intervals, want at least 2: %s", count, waitLog.String())
	}
	close(release)
	if err := <-holderDone; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("same-process acquisition: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("same-process acquisition did not finish after release")
	}
	parentHolder, err := Acquire(context.Background(), path, time.Second, "parent graft", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer parentHolder.Release()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestAcquireRefusesAncestorHolder$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_ANCESTOR_LOCK="+path)
	started := time.Now()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child acquisition: %v\n%s", err, out)
	}
	if time.Since(started) >= 5*time.Second {
		t.Fatalf("child waited for parent lock %s: %s", time.Since(started), out)
	}
}

func TestWriteAcquireFindsAncestorAmongSameProcessReaders(t *testing.T) {
	if path := os.Getenv("GRAFT_TEST_ANCESTOR_SHARED_LOCK"); path != "" {
		order := os.Getenv("GRAFT_TEST_ANCESTOR_NOTE_ORDER")
		release := make(chan struct{})
		held := make(chan *Lock, 1)
		ready := make(chan error, 1)
		go func() {
			lk, err := AcquireMode(context.Background(), path, Shared, time.Second, "current process reader", io.Discard)
			if err != nil {
				ready <- err
				return
			}
			held <- lk
			<-release
			ready <- lk.Release()
		}()
		var reader *Lock
		select {
		case reader = <-held:
		case err := <-ready:
			t.Fatal(err)
		case <-time.After(time.Second):
			t.Fatal("current-process reader did not acquire lock")
		}
		readerNote := filepath.Join(filepath.Dir(path), filepath.Base(path)+"."+order+"-current.lholder")
		if err := os.Rename(reader.note, readerNote); err != nil {
			close(release)
			_ = <-ready
			t.Fatal(err)
		}
		reader.note = readerNote
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := AcquireMode(ctx, path, Exclusive, 10*time.Millisecond, "nested graft", io.Discard)
		close(release)
		if releaseErr := <-ready; releaseErr != nil {
			t.Fatal(releaseErr)
		}
		if err == nil || !strings.Contains(err.Error(), "the parent process parent reader, pid ") || !strings.Contains(err.Error(), "the nested process would wait for it forever") {
			t.Fatalf("nested write lock error = %v", err)
		}
		return
	}

	for _, order := range []struct {
		parent, current string
	}{
		{parent: "a-parent", current: "z"},
		{parent: "z-parent", current: "a"},
	} {
		t.Run(order.parent+"-first", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "shared.lock")
			parentReader, err := AcquireMode(context.Background(), path, Shared, time.Second, "parent reader", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			defer parentReader.Release()
			parentNote := filepath.Join(filepath.Dir(path), filepath.Base(path)+"."+order.parent+".lholder")
			if err := os.Rename(parentReader.note, parentNote); err != nil {
				t.Fatal(err)
			}
			parentReader.note = parentNote
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestWriteAcquireFindsAncestorAmongSameProcessReaders$")
			cmd.Env = append(os.Environ(), "GRAFT_TEST_ANCESTOR_SHARED_LOCK="+path, "GRAFT_TEST_ANCESTOR_NOTE_ORDER="+order.current)
			done := make(chan error, 1)
			go func() { done <- cmd.Run() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("child write acquisition: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("child did not refuse nested write acquisition promptly")
			}
		})
	}
}

func TestDescribeWaitRequiresFullCurrentIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "different-identity.lock")
	start, err := currentProcessStartTime()
	if err != nil {
		t.Fatal(err)
	}
	ns, err := currentPIDNamespaceInode()
	if err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf("other identity (write), pid %d, starttime %d, pidns %d, since %s", os.Getpid(), start, ns+1, time.Now().Format(time.RFC3339))
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLive(noteLock, note)
	got := describeWait(path)
	if !strings.Contains(got, "other identity") || strings.Contains(got, "this process") {
		t.Fatalf("describeWait = %q, want the holder name", got)
	}
}

func TestTicketAcquireRefusesAncestorHolder(t *testing.T) {
	if path := os.Getenv("GRAFT_TEST_ANCESTOR_TICKET_LOCK"); path != "" {
		ticket, err := JoinFIFO(context.Background(), path, "nested graft", false)
		if err != nil {
			t.Fatal(err)
		}
		defer ticket.Leave()
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, _, err = ticket.Acquire(ctx, 5*time.Second, io.Discard, nil)
		if err == nil || !strings.Contains(err.Error(), "app.lock is held by the parent process parent graft, pid ") || !strings.Contains(err.Error(), "the nested process would wait for it forever") {
			t.Fatalf("ancestor ticket error = %v", err)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, take := range map[string]func(path string) (*Lock, error){
		"a lock": func(path string) (*Lock, error) {
			return Acquire(t.Context(), path, time.Second, "parent graft", io.Discard)
		},
		"a lock through its queue": func(path string) (*Lock, error) {
			lk, _, err := joinTicket(t, path, "parent graft", false).Acquire(t.Context(), time.Second, io.Discard, nil)
			return lk, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.lock")
			holder, err := take(path)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Release()
			cmd := exec.Command(exe, "-test.run=^TestTicketAcquireRefusesAncestorHolder$")
			cmd.Env = append(os.Environ(), "GRAFT_TEST_ANCESTOR_TICKET_LOCK="+path)
			started := time.Now()
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("child ticket acquisition: %v\n%s", err, out)
			}
			if elapsed := time.Since(started); elapsed > 4*time.Second {
				t.Fatalf("ticket waited for parent lock %s: %s", elapsed, out)
			}
		})
	}
}

// A parent that gives the lock up without its children, HoldsBriefly, is waited
// for: also after it left the queue and came back, and by both ways to the lock.
func TestTicketAcquireWaitsForAncestorThatHoldsBriefly(t *testing.T) {
	if path := os.Getenv("GRAFT_TEST_BRIEF_ANCESTOR_LOCK"); path != "" {
		ticket, err := JoinFIFO(context.Background(), path, "nested graft", false)
		if err != nil {
			t.Fatal(err)
		}
		defer ticket.Leave()
		lk, _, err := ticket.Acquire(context.Background(), 20*time.Millisecond, os.Stderr, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := lk.Release(); err != nil {
			t.Fatal(err)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, take := range map[string]func(*Ticket) (*Lock, error){
		"Acquire": func(ticket *Ticket) (*Lock, error) {
			lk, _, err := ticket.Acquire(t.Context(), time.Second, io.Discard, nil)
			return lk, err
		},
		"TryAcquire": func(ticket *Ticket) (*Lock, error) {
			lk, _, err := ticket.TryAcquire(t.Context())
			return lk, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.lock")
			ticket := joinTicket(t, path, "parent graft", false)
			ticket.HoldsBriefly()
			if err := ticket.Leave(); err != nil {
				t.Fatal(err)
			}
			ticket, err := ticket.Rejoin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			holder, err := take(ticket)
			if err != nil || holder == nil {
				t.Fatalf("parent: %v, %v", holder, err)
			}
			if who := Describe(path); !strings.Contains(who, "parent graft (write), pid ") {
				t.Errorf("holder = %q, want the parent named", who)
			}
			cmd := exec.Command(exe, "-test.run=^TestTicketAcquireWaitsForAncestorThatHoldsBriefly$")
			cmd.Env = append(os.Environ(), "GRAFT_TEST_BRIEF_ANCESTOR_LOCK="+path)
			var out testutil.SyncBuffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			for deadline := time.Now().Add(3 * time.Second); !strings.Contains(out.String(), "still waiting") && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			if err := errors.Join(holder.Release(), ticket.Leave()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil || !strings.Contains(out.String(), "still waiting") {
				t.Fatalf("the nested process did not wait for the lock: %v\n%s", err, out.String())
			}
		})
	}
}

func TestTicketAcquireRechecksAncestorHolder(t *testing.T) {
	if path := os.Getenv("GRAFT_TEST_LATE_FIFO_ANCESTOR_PATH"); path != "" {
		ticket, err := JoinFIFO(context.Background(), path, "nested graft", false)
		if err != nil {
			t.Fatal(err)
		}
		defer ticket.Leave()
		_, _, err = ticket.Acquire(context.Background(), 50*time.Millisecond, os.Stderr, nil)
		if err == nil || !strings.Contains(err.Error(), "the nested process would wait for it forever") {
			t.Fatalf("late FIFO ancestor error = %v", err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "late-fifo-ancestor.lock")
	fl := flock.New(path)
	if err := fl.Lock(); err != nil {
		t.Fatal(err)
	}
	defer fl.Unlock()
	start, err := currentProcessStartTime()
	if err != nil {
		t.Fatal(err)
	}
	ns, err := currentPIDNamespaceInode()
	if err != nil {
		t.Fatal(err)
	}
	noteText := fmt.Sprintf("late fifo parent (write), pid %d, starttime %d, pidns %d, since %s", os.Getpid(), start, ns, time.Now().Format(time.RFC3339))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestTicketAcquireRechecksAncestorHolder$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_LATE_FIFO_ANCESTOR_PATH="+path)
	var output testutil.SyncBuffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(output.String(), "waiting for the write lock") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !strings.Contains(output.String(), "waiting for the write lock") {
		t.Fatalf("FIFO child did not begin waiting: %s", output.String())
	}
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", []byte(noteText))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLive(noteLock, note)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("FIFO child failed to detect late ancestor: %v\n%s", err, output.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("FIFO child did not recheck ancestor during wait: %s", output.String())
	}
}

func TestAcquireDoesNotRefuseReusedAncestorPID(t *testing.T) {
	if path := os.Getenv("GRAFT_TEST_REUSED_PID_LOCK"); path != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := Acquire(ctx, path, time.Second, "nested graft", io.Discard)
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(fmt.Sprint(err), "is held by the parent process") {
			t.Fatalf("reused PID must wait until cancellation, got %v", err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "reuse.lock")
	helper, err := Acquire(context.Background(), path, time.Second, "parent graft", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer helper.Release()
	start, err := currentProcessStartTime()
	if err != nil {
		t.Fatal(err)
	}
	ns, err := currentPIDNamespaceInode()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{
		fmt.Sprintf("parent graft (write), pid %d, since %s", os.Getpid(), time.Now().Format(time.RFC3339)),
		fmt.Sprintf("parent graft (write), pid %d, starttime %d, pidns %d, since %s", os.Getpid(), start+1, ns, time.Now().Format(time.RFC3339)),
		fmt.Sprintf("parent graft (write), pid %d, starttime %d, pidns %d, since %s", os.Getpid(), start, ns+1, time.Now().Format(time.RFC3339)),
	} {
		if err := os.WriteFile(helper.note, []byte(note), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestAcquireDoesNotRefuseReusedAncestorPID$")
		cmd.Env = append(os.Environ(), "GRAFT_TEST_REUSED_PID_LOCK="+path)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child lock wait: %v\n%s", err, out)
		}
	}
}

func TestAcquireRechecksAncestorHolder(t *testing.T) {
	if path := os.Getenv("GRAFT_TEST_LATE_ANCESTOR_LOCK"); path != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := Acquire(ctx, path, 5*time.Second, "nested graft", os.Stderr)
		if err == nil || !strings.Contains(err.Error(), "the nested process would wait for it forever") {
			t.Fatalf("late ancestor holder error = %v", err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "late.lock")
	fl := flock.New(path)
	if err := fl.Lock(); err != nil {
		t.Fatal(err)
	}
	defer fl.Unlock()
	start, err := currentProcessStartTime()
	if err != nil {
		t.Fatal(err)
	}
	ns, err := currentPIDNamespaceInode()
	if err != nil {
		t.Fatal(err)
	}
	noteText := fmt.Sprintf("parent graft (write), pid %d, starttime %d, pidns %d, since %s", os.Getpid(), start, ns, time.Now().Format(time.RFC3339))
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", []byte(noteText))
	if err != nil {
		t.Fatal(err)
	}
	if err := releaseLive(noteLock, note); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestAcquireRechecksAncestorHolder$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_LATE_ANCESTOR_LOCK="+path)
	done := make(chan error, 1)
	var output testutil.SyncBuffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(output.String(), "waiting for the write lock") {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !strings.Contains(output.String(), "waiting for the write lock") {
		t.Fatalf("child did not begin waiting: %s", output.String())
	}
	noteLock, note, err = createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", []byte(noteText))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLive(noteLock, note)
	if ancestor, err := heldByAncestor(path); err != nil || ancestor != "" {
		t.Fatalf("heldByAncestor included the current process, want actual ancestors only: %q, %v", ancestor, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("child did not detect late ancestor: %v\n%s", err, output.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("child did not detect ancestor holder added during wait: %s", output.String())
	}
}

func TestHeldByAncestorIncludesPID1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pid-one.lock")
	fl := flock.New(path)
	if err := fl.Lock(); err != nil {
		t.Fatal(err)
	}
	defer fl.Unlock()
	const start, ns = uint64(101), uint64(202)
	text := fmt.Sprintf("init (write), pid 1, starttime %d, pidns %d, since %s", start, ns, time.Now().Format(time.RFC3339))
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLive(noteLock, note)
	processInfo := func(pid int) (uint64, int, error) {
		switch pid {
		case 2:
			return 303, 1, nil
		case 1:
			return start, 0, nil
		default:
			return 0, 0, fmt.Errorf("unexpected PID %d", pid)
		}
	}
	pidNamespaceInode := func(int) (uint64, error) { return ns, nil }
	got, err := heldByAncestorWith(path, 2, processInfo, pidNamespaceInode)
	if err != nil || got != "init, pid 1" {
		t.Fatalf("PID 1 ancestor = %q, %v", got, err)
	}
}

func TestAncestorStatReadErrorWaitsAndWarnsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unreadable-ancestor.lock")
	var log testutil.SyncBuffer
	warn := warnAncestryOnce(&log)
	lookup := func(path string) (ancestorIdentity, bool, error) {
		holder, err := ancestorHolderWithWarning(path, os.Getpid(), func(pid int) (uint64, int, error) {
			return 0, 0, os.ErrPermission
		}, func(int) (uint64, error) { return 1, nil }, warn)
		return holder, holder.pid != 0, err
	}
	for range 2 {
		if err := refuseAncestorHolderUsing(path, Exclusive, nil, lookup); err != nil {
			t.Fatalf("unproven ancestry refused the lock: %v", err)
		}
	}
	if got := strings.Count(log.String(), "cannot verify lock-holder ancestry"); got != 1 {
		t.Fatalf("warnings = %d, want one: %s", got, log.String())
	}
}

func TestAcquireRecordsHolderWhenProcSelfIsUnreadable(t *testing.T) {
	oldProcessInfo, oldPIDNamespace := holderProcessInfo, holderPIDNamespace
	holderProcessInfo = func(int) (uint64, int, error) { return 0, 0, os.ErrPermission }
	holderPIDNamespace = func(int) (uint64, error) { return 0, os.ErrPermission }
	t.Cleanup(func() {
		holderProcessInfo, holderPIDNamespace = oldProcessInfo, oldPIDNamespace
	})
	path := filepath.Join(t.TempDir(), "unreadable-self.lock")
	var log testutil.SyncBuffer
	lk, err := Acquire(context.Background(), path, time.Second, "unreadable self", &log)
	if err != nil {
		t.Fatalf("acquire with unreadable /proc/self: %v", err)
	}
	defer lk.Release()
	if got := strings.Count(log.String(), "cannot record lock-holder ancestry"); got != 1 {
		t.Fatalf("/proc warning count = %d, want one: %s", got, log.String())
	}
	holders, err := Holders(path)
	if err != nil || len(holders) != 1 || strings.Contains(holders[0], "starttime") || strings.Contains(holders[0], "pidns") {
		t.Fatalf("fallback holder note = %v, %v", holders, err)
	}
}

func TestQueueGuardReportsWhoHoldsAndHowLong(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	guardPath := path + ".queue.lock"
	fl := flock.New(guardPath)
	if err := fl.Lock(); err != nil {
		t.Fatal(err)
	}
	defer fl.Unlock()
	text := fmt.Sprintf("queue guard holder (write), pid %d, since %s", os.Getpid(), time.Now().Format(time.RFC3339))
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".queue.lock.*.lholder", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLive(noteLock, note)

	ctx, cancel := context.WithTimeout(context.Background(), 95*time.Millisecond)
	defer cancel()
	var log testutil.SyncBuffer
	_, err = JoinFIFOWithTimeout(ctx, path, "queue joiner", false, 25*time.Millisecond, &log)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queue guard wait error = %v", err)
	}
	if !strings.Contains(log.String(), "held by queue guard holder") {
		t.Fatalf("queue guard wait did not name its holder: %s", log.String())
	}
	intervals := 0
	for line := range strings.SplitSeq(log.String(), "\n") {
		if strings.Contains(line, "still waiting for the write lock load.lock.queue.lock") {
			intervals++
		}
	}
	if intervals < 2 {
		t.Fatalf("queue guard messages = %d, want periodic reports: %s", intervals, log.String())
	}
}

func TestTicketHeadUsesTicketQueueGuardReporter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "head-reporter.lock")
	var log testutil.SyncBuffer
	ticket, err := JoinFIFOWithTimeout(context.Background(), path, "head caller", false, 20*time.Millisecond, &log)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()
	guardPath := path + ".queue.lock"
	fl := flock.New(guardPath)
	if err := fl.Lock(); err != nil {
		t.Fatal(err)
	}
	defer fl.Unlock()
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".queue.lock.*.lholder", []byte("head guard (write), pid 424242, since now"))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLive(noteLock, note)

	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer cancel()
	_, err = ticket.Head(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Head queue guard wait error = %v", err)
	}
	if !strings.Contains(log.String(), "still waiting for the write lock head-reporter.lock.queue.lock") {
		t.Fatalf("Head did not report to the ticket journal: %s", log.String())
	}
}

func TestReleaseRemovesHolderNoteBeforeUnlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "release-order.lock")
	lk, err := Acquire(context.Background(), path, time.Second, "release order", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	checkedBeforeUnlock := false
	lk.beforeUnlock = func() error {
		checkedBeforeUnlock = true
		if _, err := os.Stat(lk.note); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("holder note still exists before unlock: %v", err)
		}
		probe := flock.New(path)
		ok, err := probe.TryLock()
		if err != nil {
			return err
		}
		if ok {
			_ = probe.Unlock()
			return errors.New("flock was released before its holder note")
		}
		return nil
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if !checkedBeforeUnlock {
		t.Fatal("Release did not check ordering before unlocking")
	}
}

func TestRefuseAncestorHolderRechecksAfterProbe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replacement.lock")
	fl := flock.New(path)
	if err := fl.Lock(); err != nil {
		t.Fatal(err)
	}
	defer fl.Unlock()
	start, err := currentProcessStartTime()
	if err != nil {
		t.Fatal(err)
	}
	ns, err := currentPIDNamespaceInode()
	if err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf("parent graft (write), pid %d, starttime %d, pidns %d, since %s", os.Getpid(), start, ns, time.Now().Format(time.RFC3339))
	noteLock, note, err := createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = releaseLive(noteLock, note) }()
	replacementText := fmt.Sprintf("other runner (write), pid %d, starttime %d, pidns %d, since %s", os.Getpid(), start+1, ns, time.Now().Format(time.RFC3339))
	var replacementLock *flock.Flock
	var replacement string
	err = refuseAncestorHolderWith(path, Exclusive, func() error {
		if err := releaseLive(noteLock, note); err != nil {
			return err
		}
		replacementLock, replacement, err = createLive(filepath.Dir(path), filepath.Base(path)+".*.lholder", []byte(replacementText))
		return err
	})
	if err != nil {
		t.Fatalf("changed holder record caused ancestor refusal: %v", err)
	}
	if replacementLock != nil {
		defer releaseLive(replacementLock, replacement)
	}
}

func TestStaleNotesAreDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.lock")
	// No process holds it: its owner died.
	stale := path + ".x.lholder"
	if err := os.WriteFile(stale, []byte("ghost"), 0o644); err != nil {
		t.Fatal(err)
	}
	holders, err := Holders(path)
	if err != nil || len(holders) != 0 {
		t.Errorf("holders = %v, %v", holders, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale note kept")
	}
}

// TestCreateLiveRetriesRemoved: a reader that takes a new live file for dead
// before its owner locks it costs the owner another name, not its lock.
func TestCreateLiveRetriesRemoved(t *testing.T) {
	dir := t.TempDir()
	reaped := 0
	beforeLock = func(name string) {
		if reaped < 2 {
			reaped++
			if dead, err := gone(name); !dead || err != nil {
				t.Errorf("gone(%s) = %v, %v", name, dead, err)
			}
		}
	}
	t.Cleanup(func() { beforeLock = func(string) {} })
	fl, name, err := createLive(dir, "app.lock.*.lholder", []byte("note"))
	if err != nil {
		t.Fatal(err)
	}
	if dead, err := gone(name); dead || err != nil {
		t.Errorf("the live file taken for dead: %v, %v", dead, err)
	}
	if err := releaseLive(fl, name); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
		t.Errorf("files left: %v", left)
	}
}

// Every waiter takes the queue guard for milliseconds on each poll: a guard
// busy for less than the interval must not put a line in the caller's log
// (a commit gate printed 294 lines in 10 minutes, 02.12).
func TestQueueGuardBriefContentionIsSilent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "brief.lock")
	other := flock.New(path + ".queue.lock")
	if ok, err := other.TryLock(); err != nil || !ok {
		t.Fatalf("holding the guard: %v %v", ok, err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = other.Unlock()
	}()
	var log testutil.SyncBuffer
	g, err := queueGuardWithReport(t.Context(), path, queueWaitReporter{interval: time.Minute, log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if got := log.String(); got != "" {
		t.Fatalf("a guard busy for 50ms printed %q", got)
	}
}
