package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

func TestGatePassFailureMarkerRace(t *testing.T) {
	t.Setenv("GOWORK", "off")
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	configBytes, err := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := gatePassEligible(t.Context(), repo, cfg); err != nil {
		t.Fatalf("fixture eligibility: %v", err)
	}
	dir := t.TempDir()
	state := gatePassState{dir: dir, key: "marker-race", tree: "tree", config: configBytes}
	app := &App{Stderr: os.Stderr}
	previous := gatePassKeyHook
	t.Cleanup(func() { gatePassKeyHook = previous })
	gatePassKeyHook = func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error) {
		return state.key, map[string]string{"tree": state.tree, "large": strings.Repeat("x", 16<<20)}, nil
	}
	started := time.Now()
	app.keepGatePass(context.Background(), repo, cfg, runner, "base", state, started)
	if _, hit, err := lookupGatePass(dir, state.key, state.tree, "base", time.Now()); err != nil || !hit {
		t.Fatalf("green writer did not create a valid pass before the race: hit=%v err=%v", hit, err)
	}
	if err := os.Remove(filepath.Join(dir, state.key+".json")); err != nil {
		t.Fatal(err)
	}
	startTogether := make(chan struct{})
	greenDone := make(chan struct{})
	redDone := make(chan struct{})
	go func() {
		<-startTogether
		app.keepGatePass(context.Background(), repo, cfg, runner, "base", state, started)
		close(greenDone)
	}()
	go func() {
		<-startTogether
		app.markGatePassFailure(state, "base", started)
		close(redDone)
	}()
	close(startTogether)
	<-greenDone
	<-redDone
	if _, hit, err := lookupGatePass(dir, state.key, state.tree, "base", time.Now()); err != nil || hit {
		t.Fatalf("red marker was overwritten by concurrent green write: hit=%v err=%v", hit, err)
	}
}

func TestGatePassEligibilityChangedAfterPrepare(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	if err := os.WriteFile(filepath.Join(repo.Root, ".gitignore"), []byte("/generated.go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, parts, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	state := gatePassState{key: key, tree: parts["tree"], dir: t.TempDir(), config: configBytes}
	if err := storeGatePass(state.dir, key, gatePassEntry{Schema: 2, Kind: "full-gate", Tree: state.tree, Base: "base", Parts: map[string]string{}, Passed: true, Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := lookupGatePass(state.dir, key, state.tree, "base", time.Now()); err != nil || !hit {
		t.Fatalf("prepared pass lookup: hit=%v err=%v", hit, err)
	}
	if err := os.WriteFile(filepath.Join(repo.Root, "generated.go"), []byte("package generated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gatePassEligible(t.Context(), repo, cfg); !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("new ignored source eligibility = %v", err)
	}
	runErr := errors.New("gate ran after eligibility changed")
	runs := 0
	app := &App{Stderr: os.Stderr}
	err = app.runWithGatePass(t.Context(), repo, cfg, runner, "base", state, func() error {
		runs++
		return runErr
	})
	if !errors.Is(err, runErr) || runs != 1 {
		t.Fatalf("stale pass used after eligibility changed: err=%v runs=%d", err, runs)
	}
}

func TestGatePassExternalModuleIsIneligible(t *testing.T) {
	t.Setenv("GOWORK", "off")
	outer := t.TempDir()
	root := filepath.Join(outer, "repo")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outer, "go.mod"), []byte("module example.invalid/parent\n\ngo 1.22\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte("schema: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "source.go"), []byte("package source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGateTestGit(t, root, "init", "-q")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := gatePassEligible(t.Context(), repo, &config.Config{}); !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("repository inheriting parent go.mod eligibility = %v", err)
	}
}
