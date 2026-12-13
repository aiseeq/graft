package tasks

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
)

func TestReviewTaskAdmission(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	if _, err := unix.FcntlInt(writer.Fd(), unix.F_SETPIPE_SZ, 4096); err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(t.TempDir(), "ended")
	cfg := &config.Config{Tasks: map[string]*config.Task{"probe": {
		Heavy: true,
		Run:   []config.Step{{Argv: []string{"sh", "-c", "head -c 16384 /dev/zero; printf ended > \"$1\"", "sh", marker}, Source: "probe"}},
	}}}
	r := NewRunner(m.cache, cfg, writer, io.Discard)
	r.noRepoName = true
	r.Load = m.runner(io.Discard).Load
	released := make(chan struct{})
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { close(released); return nil }, nil
	}
	done := make(chan error, 1)
	go func() { done <- r.Run(context.Background(), "probe", nil) }()

	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("task returned before output was drained: %v", err)
		case <-ticker.C:
		case <-deadline:
			t.Fatal("command did not finish while output was blocked")
		}
	}
	select {
	case <-released:
		t.Fatal("task admission released before the task finished")
	default:
	}
	if _, err := io.CopyN(io.Discard, reader, 16384); err != nil {
		t.Fatalf("draining command output: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("task did not finish after output was drained")
	}
	select {
	case <-released:
	case <-time.After(3 * time.Second):
		t.Fatal("task admission was not released after the task finished")
	}
}
