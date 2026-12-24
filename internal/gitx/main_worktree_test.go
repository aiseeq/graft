package gitx

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
)

// linkedOf adds a linked worktree to the repository at dir and opens it.
func linkedOf(t *testing.T, dir string) *Repo {
	t.Helper()
	linked := filepath.Join(t.TempDir(), "linked")
	gittest.Run(t, dir, "worktree", "add", "-q", "--orphan", "-b", "side", linked)
	repo, err := Open(linked)
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestMainWorktreePath(t *testing.T) {
	// separate is a checkout whose git directory is beside it, with
	// core.worktree set to each of values.
	separate := func(t *testing.T, base string, values ...string) (tree, gitDir string) {
		t.Helper()
		tree, gitDir = filepath.Join(base, "tree"), filepath.Join(base, "git-metadata")
		gittest.Run(t, base, "init", "-q", "--separate-git-dir", gitDir, tree)
		for _, value := range values {
			gittest.Run(t, tree, "config", "core.worktree", value)
		}
		return tree, gitDir
	}
	bare := func(t *testing.T, dir string) *Repo {
		t.Helper()
		gittest.Run(t, filepath.Dir(dir), "init", "-q", "--bare", dir)
		return linkedOf(t, dir)
	}
	for _, tc := range []struct {
		name string
		// listed: the answer is the entry git worktree list begins with.
		listed bool
		make   func(t *testing.T, base string) (repo *Repo, want string)
	}{
		{"ordinary", true, func(t *testing.T, base string) (*Repo, string) {
			tree := filepath.Join(base, "tree")
			gittest.Run(t, base, "init", "-q", tree)
			return linkedOf(t, tree), tree
		}},
		{"separate git dir", false, func(t *testing.T, base string) (*Repo, string) {
			tree, _ := separate(t, base, "../tree")
			return linkedOf(t, tree), tree
		}},
		{"separate git dir without core.worktree", true, func(t *testing.T, base string) (*Repo, string) {
			tree, gitDir := separate(t, base)
			return linkedOf(t, tree), gitDir
		}},
		{"separate git dir without core.worktree, in the checkout", false, func(t *testing.T, base string) (*Repo, string) {
			tree, _ := separate(t, base)
			repo, err := Open(tree)
			if err != nil {
				t.Fatal(err)
			}
			return repo, tree
		}},
		{"bare", true, func(t *testing.T, base string) (*Repo, string) {
			dir := filepath.Join(base, "bare-metadata")
			return bare(t, dir), dir
		}},
		{"bare in .git", true, func(t *testing.T, base string) (*Repo, string) {
			return bare(t, filepath.Join(base, ".git")), base
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repo, want := tc.make(t, base)
			got, err := repo.MainWorktreePath()
			if err != nil || got != want {
				t.Fatalf("MainWorktreePath = %q, %v, want %q", got, err, want)
			}
			first, _, _ := strings.Cut(gittest.Run(t, repo.Root, "worktree", "list", "--porcelain"), "\n")
			if listed := first == "worktree "+filepath.ToSlash(got); listed != tc.listed {
				t.Errorf("git worktree list begins with %q, the answer %q", first, got)
			}
		})
	}
}

// TestMainWorktreePathGitFailure: a git that fails is an error, not a
// repository without a main checkout.
func TestMainWorktreePathGitFailure(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	gittest.Run(t, base, "init", "-q", "--separate-git-dir", filepath.Join(base, "git-metadata"), tree)
	repo := linkedOf(t, tree)
	gittest.Run(t, repo.Root, "config", "core.worktree", "~no-such-user-here/tree")
	if got, err := repo.MainWorktreePath(); err == nil || !strings.Contains(err.Error(), "git config --path") {
		t.Errorf("core.worktree git cannot expand: %q, %v, want the failure of git config", got, err)
	}
	gittest.Run(t, repo.Root, "config", "--unset", "core.worktree")

	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = worktree ]; then echo 'no list' >&2; exit 1; fi\nexec '" + git + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if got, err := repo.MainWorktreePath(); err == nil || !strings.Contains(err.Error(), "listing worktrees: git worktree list") {
		t.Errorf("only git worktree list fails: %q, %v, want its failure", got, err)
	}
}
