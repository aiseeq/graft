package loadgate

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/proc"
)

func TestRushLockStartsRunWithoutPublishingRoot(t *testing.T) {
	fakeMachine(t)
	rush := fakeRush(t)
	rush.on()
	setQuiet(t, time.Now().Add(time.Hour))
	dir := newProject(t, "projectB")
	run := NewProcessRushRun(dir, false, true, io.Discard)
	run.Start()
	if spans, err := run.Wait(t.Context(), dir, "next step", io.Discard, nil); err != nil || len(spans) != 0 {
		t.Fatalf("the lock owner had waits %v, error %v", spans, err)
	}
	if root := os.Getenv(RootEnv); root != "" {
		t.Fatalf("the lock owner published root %q", root)
	}
}

func TestRushAdmissionPublishesRoot(t *testing.T) {
	fakeMachine(t)
	rush := fakeRush(t)
	rush.on()
	dir := newProject(t, "projectB")
	run := NewProcessRushRun(dir, false, true, io.Discard)
	path := filepath.Join(t.TempDir(), "load.lock")
	out := receiveOutcome(t, startIn(t.Context(), dir, "build", path, "", "", io.Discard, InRush(dir, run)), 5*time.Second, "admission")
	releaseOutcome(t, out)
	if out.err != nil {
		t.Fatal(out.err)
	}
	assertProcessRushRoot(t)
}

func TestRushHeldEntryPublishesRootForChildren(t *testing.T) {
	fakeMachine(t)
	rush := fakeRush(t)
	rush.on()
	setQuiet(t, time.Now().Add(time.Hour))
	dir := newProject(t, "projectB")
	run := NewProcessRushRun(dir, false, false, io.Discard)
	log := &signalWriter{text: "quiet mode, waiting", seen: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := run.Wait(t.Context(), dir, "commit", log, nil)
		done <- err
	}()
	awaitSignal(t, log.seen, "a quiet-held entry")
	unquiet(t)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("quiet-off did not release the entry")
	}

	stat, err := proc.ReadProcessStat(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%d:%d", os.Getpid(), stat.StartTime)
	cmd := exec.Command("sh", "-c", "printf '%s' \"$GRAFT_ROOT\"")
	cmd.Env = os.Environ()
	got, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != want {
		t.Fatalf("child GRAFT_ROOT = %q, want %q", got, want)
	}
}

func TestRushHookPublishesRoot(t *testing.T) {
	fakeMachine(t)
	rush := fakeRush(t)
	rush.on()
	NewProcessRushRun(newProject(t, "projectB"), true, true, io.Discard)
	assertProcessRushRoot(t)
}

func assertProcessRushRoot(t *testing.T) {
	t.Helper()
	pid := os.Getpid()
	stat, err := proc.ReadProcessStat(pid)
	if err != nil {
		t.Fatal(err)
	}
	if root, want := os.Getenv(RootEnv), fmt.Sprintf("%d:%d", pid, stat.StartTime); root != want {
		t.Fatalf("root = %q, want %q", root, want)
	}
}

func TestRushZombieRootIsDead(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	pid := cmd.Process.Pid
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		stat, err := proc.ReadProcessStat(pid)
		if err != nil {
			t.Fatal(err)
		}
		if stat.State != "Z" {
			continue
		}
		t.Setenv(RootEnv, fmt.Sprintf("%d:%d", pid, stat.StartTime))
		if live, err := nestedRoot(); live || err != nil {
			t.Fatalf("zombie root: live %t, error %v", live, err)
		}
		return
	}
	t.Fatal("child did not become a zombie before being reaped")
}
