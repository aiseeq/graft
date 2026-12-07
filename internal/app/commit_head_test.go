package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

func TestInstallFreshnessReference(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "one")
	git("tag", "-a", "v1.0.0", "-m", "v1.0.0")
	git("commit", "-q", "--allow-empty", "-m", "two")
	git("tag", "-a", "v1.1.0", "-m", "v1.1.0")
	git("commit", "-q", "--allow-empty", "-m", "three")
	trunk := git("rev-parse", "HEAD")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := installFreshnessReference(repo, &config.Config{})
	if err != nil || got != trunk {
		t.Fatalf("reference = %s, %v; want trunk %s beyond latest tag", got, err, trunk)
	}
}

func TestInstallFreshnessReferenceUsesTrunkFromWorktree(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "trunk")
	trunk := git("rev-parse", "HEAD")
	git("switch", "-q", "-c", "worker")
	git("commit", "-q", "--allow-empty", "-m", "worktree")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := installFreshnessReference(repo, &config.Config{})
	if err != nil || got != trunk {
		t.Fatalf("reference on worker = %s, %v; want trunk %s", got, err, trunk)
	}
}

func TestInstallFreshnessReferenceUsesRemoteTrunk(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "worker")
	write := filepath.Join(root, "main.go")
	if err := os.WriteFile(write, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "main.go")
	git("commit", "-q", "-m", "remote trunk")
	trunk := git("rev-parse", "HEAD")
	git("remote", "add", "origin", filepath.Join(t.TempDir(), "remote.git"))
	git("update-ref", "refs/remotes/origin/main", trunk)
	git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	if err := os.WriteFile(write, []byte("package main\nfunc main() { println(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "main.go")
	git("commit", "-q", "-m", "worker source")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := installFreshnessReference(repo, &config.Config{})
	if err != nil || got != trunk {
		t.Fatalf("remote trunk reference = %s, %v; want remote tip %s", got, err, trunk)
	}
}

func TestInstallFreshnessReferencePrefersLocalTrunkToRemoteTip(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "local trunk")
	local := git("rev-parse", "HEAD")
	git("remote", "add", "origin", filepath.Join(t.TempDir(), "remote.git"))
	git("update-ref", "refs/remotes/origin/main", local)
	git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	git("commit", "-q", "--allow-empty", "-m", "advance local trunk")
	local = git("rev-parse", "HEAD")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := installFreshnessReference(repo, &config.Config{})
	if err != nil || got != local {
		t.Fatalf("local trunk reference = %s, %v; want local tip %s", got, err, local)
	}
}

// TestCurrentHead: the branch and commit HEAD is on, on a branch, detached
// and unborn, as a commit compares them around its gate.
func TestCurrentHead(t *testing.T) {
	work := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, work, args...) }
	git("init", "-q", "-b", "feature/PROJ-1-x")
	repo, err := gitx.Open(work)
	if err != nil {
		t.Fatal(err)
	}

	if got, err := currentHead(repo); err != nil || got != (headState{branch: "feature/PROJ-1-x"}) {
		t.Errorf("unborn: %+v, %v", got, err)
	}
	git("commit", "-q", "--allow-empty", "-m", "first")
	sha, tree := git("rev-parse", "HEAD"), git("rev-parse", "HEAD^{tree}")
	if got, err := currentHead(repo); err != nil || got != (headState{branch: "feature/PROJ-1-x", sha: sha, tree: tree}) {
		t.Errorf("on a branch: %+v, %v", got, err)
	}
	git("checkout", "-q", "--detach")
	if got, err := currentHead(repo); err != nil || got != (headState{sha: sha, tree: tree}) {
		t.Errorf("detached: %+v, %v", got, err)
	}
	git("checkout", "-q", "feature/PROJ-1-x")
	// A branch whose commit is gone counts as having none, as an unborn one.
	ref := filepath.Join(work, ".git", "refs", "heads", "feature", "PROJ-1-x")
	if err := os.WriteFile(ref, []byte(strings.Repeat("a", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := currentHead(repo); err != nil || got != (headState{branch: "feature/PROJ-1-x"}) {
		t.Errorf("a missing commit: %+v, %v", got, err)
	}
}
