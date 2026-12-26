package gitx

import (
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestImmutableQueryKeyOnlyCachesFullObjectReads(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"rev-parse", "--verify", sha + "^1"}, true},
		{[]string{"rev-parse", "--verify", "--quiet", sha + "^{commit}"}, true},
		{[]string{"diff-tree", "--no-commit-id", "-r", sha + "^1", sha}, true},
		{[]string{"diff-tree", "--no-commit-id", "-r", "--root", "-z", sha}, true},
		{[]string{"ls-tree", "-r", sha}, true},
		{[]string{"cat-file", "-t", sha}, true},
		{[]string{"rev-parse", "HEAD"}, false},
		{[]string{"rev-parse", "--verify", "0123456^{commit}"}, false},
		{[]string{"ls-tree", "-r", "HEAD"}, false},
		{[]string{"fetch", "origin"}, false},
	}
	for _, tc := range cases {
		_, got := immutableQueryKey("/repo", tc.args)
		if got != tc.want {
			t.Errorf("immutableQueryKey(%q) = %t, want %t", tc.args, got, tc.want)
		}
	}
}

func TestOpenTellsNoRepositoryFromAFailingGit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", dir)
	if _, err := Open(dir); !errors.Is(err, ErrNotRepo) {
		t.Errorf("outside a repository: %v", err)
	}
	bare := filepath.Join(dir, "bare.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	if _, err := Open(bare); !errors.Is(err, ErrNotRepo) {
		t.Errorf("a bare repository has no work tree: %v", err)
	}
	t.Setenv("PATH", "")
	if _, err := Open(dir); err == nil || errors.Is(err, ErrNotRepo) {
		t.Errorf("no git is not outside a repository: %v", err)
	}
}

func TestProjectPath(t *testing.T) {
	common := filepath.Join(t.TempDir(), "metadata")
	if got := ProjectPath(common); got != common {
		t.Errorf("path of a common directory not named .git = %q, want %q", got, common)
	}
	if got := ProjectPath(filepath.Join(common, ".git")); got != common {
		t.Errorf("path of a .git common directory = %q, want %q", got, common)
	}
}
