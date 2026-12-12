package app

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// Run red and green writers concurrently for the same key and verify red wins.
func TestReview3ConcurrentRedGreen(t *testing.T) {
	repo, cfg, runner, cb := newGatePassKeyFixture(t)
	cb, errRead := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	key, parts, err := gatePassKey(t.Context(), repo, cfg, runner, "base", cb)
	if err != nil {
		t.Fatal(err)
	}
	state := gatePassState{dir: t.TempDir(), key: key, tree: parts["tree"], config: cb}
	a := &App{Stderr: io.Discard}
	start := time.Now().Add(-time.Second)
	a.keepGatePass(t.Context(), repo, cfg, runner, "base", state, start)
	if _, hit, e := lookupGatePass(state.dir, key, state.tree, "base", time.Now()); e != nil || !hit {
		t.Fatalf("green fixture did not store a pass: hit=%v err=%v", hit, e)
	}
	if e := os.Remove(filepath.Join(state.dir, key+".json")); e != nil {
		t.Fatal(e)
	}
	ready := make(chan struct{})
	green := make(chan struct{})
	red := make(chan struct{})
	go func() {
		<-ready
		a.keepGatePass(context.Background(), repo, cfg, runner, "base", state, start)
		close(green)
	}()
	go func() { <-ready; a.markGatePassFailure(state, "base", start); close(red) }()
	close(ready)
	<-green
	<-red
	_, hit, err := lookupGatePass(state.dir, key, state.tree, "base", time.Now())
	if err != nil || hit {
		t.Fatalf("later red lost: hit=%v err=%v", hit, err)
	}
}

func TestReview3MarkerLockScopeAndDifferentKeys(t *testing.T) {
	repo, cfg, runner, cb := newGatePassKeyFixture(t)
	cb, errRead := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	state := gatePassState{dir: t.TempDir(), key: "A", tree: "tree", config: cb}
	a := &App{Stderr: io.Discard}
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	prev := gatePassKeyHook
	defer func() { gatePassKeyHook = prev }()
	gatePassKeyHook = func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error) {
		close(entered)
		<-release
		return "A", map[string]string{"tree": "tree"}, nil
	}
	go func() {
		a.keepGatePass(context.Background(), repo, cfg, runner, "base", state, time.Now())
		close(done)
	}()
	select {
	case <-entered:
	case <-done:
		t.Fatal("green exited before key hook")
	}
	same, err := lock.TryAcquire(gatePassMarkerLockPath(state.dir, "A"), "probe")
	if err != nil {
		t.Fatal(err)
	}
	if same == nil {
		t.Error("key calculation held the marker lock")
	} else {
		same.Release()
	}
	other, err := lock.TryAcquire(gatePassMarkerLockPath(state.dir, "B"), "probe")
	if err != nil || other == nil {
		t.Errorf("different key blocked: lock=%v err=%v", other, err)
	}
	if other != nil {
		other.Release()
	}
	close(release)
	<-done
	t.Log("marker locks are free during key recomputation")
}

func TestReview3HitRechecksAfterLookup(t *testing.T) {
	repo, cfg, runner, cb := newGatePassKeyFixture(t)
	cb, errRead := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	cfg.Checks.IgnoredSources.Extensions = []string{"go"}
	if e := os.WriteFile(filepath.Join(repo.Root, ".gitignore"), []byte("/generated.go\n"), 0600); e != nil {
		t.Fatal(e)
	}
	key, parts, e := gatePassKey(t.Context(), repo, cfg, runner, "base", cb)
	if e != nil {
		t.Fatal(e)
	}
	state := gatePassState{dir: t.TempDir(), key: key, tree: parts["tree"], config: cb}
	if e := storeGatePass(state.dir, key, gatePassEntry{Schema: 2, Kind: "full-gate", Tree: state.tree, Base: "base", Parts: map[string]string{}, Passed: true, Time: time.Now()}); e != nil {
		t.Fatal(e)
	}
	prev := gatePassAfterLookupHook
	defer func() { gatePassAfterLookupHook = prev }()
	gatePassAfterLookupHook = func() {
		if e := os.WriteFile(filepath.Join(repo.Root, "generated.go"), []byte("package generated\n"), 0600); e != nil {
			panic(e)
		}
	}
	ran := false
	a := &App{Stderr: io.Discard}
	e = a.runWithGatePass(t.Context(), repo, cfg, runner, "base", state, func() error { ran = true; return errors.New("run") })
	if !ran || e == nil {
		t.Fatalf("stale eligibility hit: ran=%v err=%v", ran, e)
	}
}

func TestReview3NonGoProject(t *testing.T) {
	repo, cfg, _, _ := newGatePassKeyFixture(t)
	if e := os.Remove(filepath.Join(repo.Root, "go.mod")); e != nil {
		t.Fatal(e)
	}
	e := gatePassEligible(t.Context(), repo, cfg)
	t.Logf("project with no Go source or go.mod: eligibility=%v", e)
	if e != nil {
		t.Fatalf("non-Go project must remain eligible: %v", e)
	}
}

// A hit begins under the primary lock, then a fallback run completes red
// before the hit finishes its eligibility and key rechecks.
func TestReview3FailureDuringHitRecheck(t *testing.T) {
	repo, cfg, runner, cb := newGatePassKeyFixture(t)
	cb, errRead := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	key, parts, e := gatePassKey(t.Context(), repo, cfg, runner, "base", cb)
	if e != nil {
		t.Fatal(e)
	}
	state := gatePassState{dir: t.TempDir(), key: key, tree: parts["tree"], config: cb}
	if e := storeGatePass(state.dir, key, gatePassEntry{Schema: 2, Kind: "full-gate", Tree: state.tree, Base: "base", Parts: map[string]string{}, Passed: true, Time: time.Now().Add(-time.Second)}); e != nil {
		t.Fatal(e)
	}
	a := &App{Stderr: io.Discard}
	prev := gatePassAfterLookupHook
	defer func() { gatePassAfterLookupHook = prev }()
	held, e := lock.Acquire(t.Context(), filepath.Join(state.dir, key+".lock"), 0, "review gate", io.Discard)
	if e != nil {
		t.Fatal(e)
	}
	defer held.Release()
	redDone := make(chan struct{})
	gatePassAfterLookupHook = func() {
		go func() { a.markGatePassFailure(state, "base", time.Now().Add(-time.Second)); close(redDone) }()
		<-redDone
	}
	ran := false
	e = a.runWithGatePass(t.Context(), repo, cfg, runner, "base", state, func() error { ran = true; return errors.New("red") })
	_, hit, readErr := lookupGatePass(state.dir, key, state.tree, "base", time.Now())
	t.Logf("fallback red persisted before hit returned: ran=%v err=%v subsequent_hit=%v readErr=%v", ran, e, hit, readErr)
	if !ran || e == nil || hit || readErr != nil {
		t.Errorf("red marker must prevent hit and run the gate: ran=%v err=%v hit=%v readErr=%v", ran, e, hit, readErr)
	}
}

func TestReview3ExternalModuleRunsFull(t *testing.T) {
	repo, cfg, runner, _ := newGatePassKeyFixture(t)
	if e := os.Remove(filepath.Join(repo.Root, "go.mod")); e != nil {
		t.Fatal(e)
	}
	parent := filepath.Dir(repo.Root)
	if e := os.WriteFile(filepath.Join(parent, "go.mod"), []byte("module example.invalid/parent\n\ngo 1.22\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(repo.Root, "source.go"), []byte("package source\n"), 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("GOWORK", "off")
	ran := 0
	a := &App{Stderr: io.Discard}
	e := a.cachedGate(t.Context(), repo, cfg, runner, "base", func() error { ran++; return nil })
	if e != nil || ran != 1 {
		t.Fatalf("external module must run full gate: runs=%d err=%v", ran, e)
	}
}

func TestReview3KeyChangedAfterLookup(t *testing.T) {
	repo, cfg, runner, cb := newGatePassKeyFixture(t)
	cb, errRead := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	key, parts, e := gatePassKey(t.Context(), repo, cfg, runner, "base", cb)
	if e != nil {
		t.Fatal(e)
	}
	state := gatePassState{dir: t.TempDir(), key: key, tree: parts["tree"], config: cb}
	if e := storeGatePass(state.dir, key, gatePassEntry{Schema: 2, Kind: "full-gate", Tree: state.tree, Base: "base", Parts: map[string]string{}, Passed: true, Time: time.Now()}); e != nil {
		t.Fatal(e)
	}
	prev := gatePassAfterLookupHook
	defer func() { gatePassAfterLookupHook = prev }()
	gatePassAfterLookupHook = func() {
		if e := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte("changed after lookup\n"), 0600); e != nil {
			panic(e)
		}
	}
	a := &App{Stderr: io.Discard}
	e = a.runWithGatePass(t.Context(), repo, cfg, runner, "base", state, func() error { t.Error("should restart before gate"); return nil })
	if !errors.Is(e, errGatePassRestart) {
		t.Fatalf("changed key must restart: %v", e)
	}
}
