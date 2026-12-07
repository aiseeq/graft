package tasks

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

func TestInstallGateGraphFindsDepsAndNestedTasks(t *testing.T) {
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"plain":  {},
		"leaf":   {Run: []config.Step{{Install: &config.InstallStep{Path: "bin/tool"}}}},
		"middle": {Run: []config.Step{{Task: "leaf"}}},
		"root":   {Deps: []string{"plain", "middle"}},
	}}
	for name, want := range map[string]bool{"root": true, "middle": true, "leaf": true, "plain": false, "unknown": false} {
		if got := hasInstallInGraph(cfg, name); got != want {
			t.Errorf("hasInstallInGraph(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestInstallGateRunsOnceForConcurrentInstallTasks(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "source.txt")
	gittest.Run(t, root, "commit", "-q", "-m", "fixture")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("synthetic gate failure")
	var calls atomic.Int32
	r := NewRunner(root, &config.Config{Tasks: map[string]*config.Task{}}, io.Discard, io.Discard)
	r.Repo = repo
	r.InstallGate = func(context.Context) error { calls.Add(1); return wantErr }
	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Go(func() { ; errs <- r.runInstallGate(context.Background()) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, wantErr) {
			t.Errorf("gate error = %v, want %v", err, wantErr)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("gate callback called %d times, want once", got)
	}
}
