package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// TestHasTicketFolderReadsTheMainCheckoutOnly: docs/tasks beside a git
// directory that is not .git is another folder's.
func TestHasTicketFolderReadsTheMainCheckoutOnly(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "docs", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{".git": true, "git-metadata": false} {
		if got := hasTicketFolder(&gitx.Repo{CommonDir: filepath.Join(base, name)}); got != want {
			t.Errorf("the shared git directory %s: ticket folder %v, want %v", name, got, want)
		}
	}
}

func TestHeavyRepoNameOfGitDirectories(t *testing.T) {
	for _, tc := range []struct{ common, want string }{
		{"/base/projectA/.git", "projectA"},
		{"/base/projectA/.git/", "projectA"},
		{"/base/projectA.git", "projectA"},
		{"/base/projectA.git/.git", "projectA"},
		{"/base/git-metadata", "git-metadata"},
	} {
		if got := heavyRepoName(filepath.FromSlash(tc.common)); got != tc.want {
			t.Errorf("heavyRepoName(%q) = %q, want %q", tc.common, got, tc.want)
		}
	}
}

// TestWorktreeLinksOfASeparateCheckout: glint's temporary worktree links to
// the main checkout, not to its git directory; the checkout itself has no
// links to warn of, and a git that fails is named once.
func TestWorktreeLinksOfASeparateCheckout(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, linked := filepath.Join(base, "projectA"), filepath.Join(base, "projectA-worktree")
	gittest.Run(t, base, "init", "-q", "--separate-git-dir", filepath.Join(base, "git-metadata"), main)
	gittest.Run(t, main, "config", "core.worktree", main)
	for name, body := range map[string]string{
		".graft.yaml":  "schema: 1\nversion: {mode: none}\nworktree:\n  link:\n    - {key: [deps.lock], paths: [deps], setup: deps}\ntasks:\n  deps: {run: [[git, --version]]}\n",
		".gitignore":   "deps\n",
		"deps.lock":    "a 1\n",
		"deps/mod.txt": "main\n",
	} {
		file := filepath.Join(main, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, file, body)
	}
	gittest.Run(t, main, "add", "-A")
	gittest.Run(t, main, "commit", "-q", "-m", "initial")
	gittest.Run(t, main, "worktree", "add", "-q", "--detach", linked)
	open := func(dir string) *gitx.Repo {
		repo, err := gitx.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return repo
	}
	var out bytes.Buffer
	a := &App{Stdout: &out, Stderr: &out}

	glint := filepath.Join(base, "glint")
	gittest.Run(t, main, "worktree", "add", "-q", "--detach", glint)
	if err := (&glintCheck{a: a, repo: open(linked)}).prepare(t.Context(), glint); err != nil {
		t.Fatal(err)
	}
	if to, err := os.Readlink(filepath.Join(glint, "deps")); err != nil || to != filepath.Join(main, "deps") {
		t.Errorf("deps of glint's worktree links to %q (%v), want the main checkout's\n%s", to, err, out.String())
	}

	cfg, err := config.Load(main)
	if err != nil {
		t.Fatal(err)
	}
	// Without its key file the checkout differs from itself.
	if err := os.Remove(filepath.Join(main, "deps.lock")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if a.warnStaleWorktreeLinks(open(main), cfg); out.Len() != 0 {
		t.Errorf("a warning of links in the main checkout: %s", out.String())
	}
	repo := open(linked)
	t.Setenv("PATH", "")
	a.warnStaleWorktreeLinks(repo, cfg)
	if got := out.String(); !strings.Contains(got, "worktree.link: listing worktrees: git worktree list") || strings.Count(got, "\n") != 1 {
		t.Errorf("the warning without git: %q", got)
	}
}
