package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

func TestGatePassEntryExpiryAndAtomicStore(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	now := time.Now()
	p := gatePassEntry{Schema: 1, Kind: "full-gate", Head: "synthetic-head", Tree: "synthetic-tree", Base: "synthetic-base", Parts: map[string]string{"tree": "synthetic"}, Time: now}
	if err := storeGatePass(dir, "synthetic-key", p); err != nil {
		t.Fatal(err)
	}
	got, ok, err := lookupGatePass(dir, "synthetic-key", p.Tree, p.Base, now)
	if err != nil || !ok || got.Head != p.Head {
		t.Fatalf("lookup = %+v, %v, %v", got, ok, err)
	}
	if _, ok, err := lookupGatePass(dir, "synthetic-key", p.Tree, p.Base, now.Add(13*time.Hour)); err != nil || ok {
		t.Fatalf("expired pass valid: %v, %v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := lookupGatePass(dir, "bad", p.Tree, p.Base, now); err != nil || ok {
		t.Fatalf("broken JSON accepted: %v, %v", ok, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "synthetic-key.json"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded gatePassEntry
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Schema != 1 {
		t.Fatalf("stored entry = %s; err=%v", data, err)
	}
}

func TestGatePassHitSkipsRun(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	repo, _ := gateBaseRepo(t)
	if err := os.WriteFile(filepath.Join(repo.Root, ".graft.yaml"), []byte("schema: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", ".graft.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "config"); err != nil {
		t.Fatal(err)
	}
	base, _ := gateBase(repo, &config.Config{}, "")
	base = strings.TrimSpace(base)
	tree, err := repo.Git("rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	previous := gatePassKeyHook
	gatePassKeyHook = func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error) {
		return "synthetic-key", map[string]string{"tree": "tree-part", "base": "base-part"}, nil
	}
	t.Cleanup(func() { gatePassKeyHook = previous })
	cfg := &config.Config{}
	var stderr strings.Builder
	a := &App{Stderr: &stderr}
	runner := &tasks.Runner{GraftVersion: "synthetic"}
	runs := 0
	run := func() error { runs++; return nil }
	if err := a.cachedGate(context.Background(), repo, cfg, runner, base, run); err != nil {
		t.Fatal(err)
	}
	if err := a.cachedGate(context.Background(), repo, cfg, runner, base, run); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || !strings.Contains(stderr.String(), "skipped (cache; --no-cache runs it)") {
		t.Fatalf("runs = %d, stderr = %q", runs, stderr.String())
	}
	if _, ok, err := lookupGatePass(mustPassDir(t), "synthetic-key", strings.TrimSpace(tree), base, time.Now()); err != nil || !ok {
		t.Fatalf("stored pass valid = %v, err = %v", ok, err)
	}
}

func mustPassDir(t *testing.T) string {
	t.Helper()
	dir, err := passDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
