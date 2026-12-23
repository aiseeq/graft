package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

func gateBaseRepo(t *testing.T) (*gitx.Repo, string) {
	t.Helper()
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = root
		drop, err := gitx.LocalEnvVars()
		if err != nil {
			t.Fatal(err)
		}
		c.Env = gitx.Without(os.Environ(), drop)
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	run("init", "-b", "main")
	run("config", "user.name", "Synthetic")
	run("config", "user.email", "synthetic@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "A")
	base := run("rev-parse", "HEAD")
	r, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return r, base
}

func TestGateBaseVersionTagAndExplicitTree(t *testing.T) {
	repo, commit := gateBaseRepo(t)
	cfg := &config.Config{}
	cfg.Version.TagPrefix = "v"
	if _, err := repo.Git("tag", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	// The only tag is the base even on HEAD.
	if base, note := gateBase(repo, cfg, ""); note != "" || base != commit {
		t.Fatalf("base with the only tag on HEAD = %q, note = %q; want %q", base, note, commit)
	}
	if err := os.WriteFile(filepath.Join(repo.Root, "bad.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "bad.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "B"); err != nil {
		t.Fatal(err)
	}
	base, note := gateBase(repo, cfg, "")
	if note != "" || base != commit {
		t.Fatalf("base = %q, note = %q; want %q", base, note, commit)
	}
	// A tag of HEAD itself is no base.
	if _, err := repo.Git("tag", "v1.1.0"); err != nil {
		t.Fatal(err)
	}
	if base, note := gateBase(repo, cfg, ""); note != "" || base != commit {
		t.Fatalf("base with HEAD tagged = %q, note = %q; want %q", base, note, commit)
	}
	// Nor is a tag of the commit being gated once HEAD has left it.
	tagged := gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	gittest.Run(t, repo.Root, "commit", "--allow-empty", "-m", "C")
	if base, note := gateBaseOf(repo, cfg, tagged); note != "" || base != commit {
		t.Fatalf("base of the tagged commit = %q, note = %q; want %q", base, note, commit)
	}
	tree, err := repo.Git("rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	got, note := gateBase(repo, cfg, strings.TrimSpace(tree))
	if note != "" || got != strings.TrimSpace(tree) {
		t.Fatalf("explicit tree base = %q, note = %q", got, note)
	}
}

func TestGateBaseFeatureUsesMergeBase(t *testing.T) {
	repo, base := gateBaseRepo(t)
	if _, err := repo.Git("checkout", "-b", "feature"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one.txt", "bad.txt"} {
		if err := os.WriteFile(filepath.Join(repo.Root, name), []byte("change\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Git("add", name); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Git("commit", "-m", name); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{}
	got, note := gateBase(repo, cfg, "")
	if note != "" || got != base {
		t.Fatalf("base = %q, note = %q; want %q", got, note, base)
	}
}

func TestGateBaseWithoutHistoryUsesEmptyTree(t *testing.T) {
	repo, _ := gateBaseRepo(t)
	if _, err := repo.Git("checkout", "--orphan", "fresh"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("rm", "-rf", "."); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Root, "bad.txt"), []byte("bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "bad.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "first"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	got, note := gateBase(repo, cfg, "")
	if got == "" || !strings.Contains(note, "no base in history") || !strings.Contains(note, "every file counts as changed") {
		t.Fatalf("base = %q, note = %q", got, note)
	}
}
