package tasks

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// separateLinkRunner is a runner in a linked worktree of a repository whose
// git directory is beside the main checkout, core.worktree naming the
// checkout; deps there is a link to the main one's, and setup installs it.
func separateLinkRunner(t *testing.T) (r *Runner, main, link string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, linked := filepath.Join(base, "projectA"), filepath.Join(base, "projectA-worktree")
	gitTestCommand(t, base, "init", "-q", "--separate-git-dir", filepath.Join(base, "git-metadata"), main)
	gitTestCommand(t, main, "config", "core.worktree", main)
	gitTestCommand(t, main, "worktree", "add", "-q", "--orphan", "-b", "side", linked)
	link = filepath.Join(linked, "deps")
	if err := os.Symlink(filepath.Join(main, "deps"), link); err != nil {
		t.Fatal(err)
	}
	links := []config.WorktreeLink{{Paths: []string{"deps"}, Setup: "setup"}}
	return &Runner{Root: linked, Config: &config.Config{Worktree: config.Worktree{Link: links}}, Stderr: &bytes.Buffer{}}, main, link
}

// TestUnlinkWorktreeLinksOfAGoneCheckout: the setup runs, its dangling link
// removed, when the checkout core.worktree names is gone.
func TestUnlinkWorktreeLinksOfAGoneCheckout(t *testing.T) {
	r, main, link := separateLinkRunner(t)
	if err := os.RemoveAll(main); err != nil {
		t.Fatal(err)
	}
	if err := r.unlinkWorktreeLinks("setup"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("the link to the gone checkout stays: %v", err)
	}
}

// TestMainWorktreeOfAFailingGit: neither the setup nor the refusal of a Go
// binary goes on with a guess when git does not name the main worktree.
func TestMainWorktreeOfAFailingGit(t *testing.T) {
	r, _, link := separateLinkRunner(t)
	repo, err := gitx.Open(r.Root)
	if err != nil {
		t.Fatal(err)
	}
	r.Repo = repo
	t.Setenv("PATH", "")
	if err := r.unlinkWorktreeLinks("setup"); err == nil || !strings.Contains(err.Error(), "worktree.link: the main worktree: listing worktrees: git worktree list") {
		t.Errorf("unlinking without git: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("the link is gone: %v", err)
	}
	if err := refusingLinkedWorktreeBinary(repo, "tool"); err == nil || !strings.HasPrefix(err.Error(), "install tool: listing worktrees: git worktree list") {
		t.Errorf("the refusal without git: %v", err)
	}
}
