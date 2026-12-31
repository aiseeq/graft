package app

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// The runs of a worktree are the project's own, whatever its path holds.
func TestStatsProjectTreesKeepsAPathWithALineBreak(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, linked := filepath.Join(base, "main"), filepath.Join(base, "two\nlines")
	for _, args := range [][]string{
		{"init", "-q", main},
		{"-C", main, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first"},
		{"-C", main, "worktree", "add", "-q", "--detach", linked},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
	}
	roots, name, err := (&App{}).statsProjectTrees(main)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 2 || !roots[main] || !roots[linked] || name != "main" {
		t.Fatalf("roots %v of %q, want %q and %q of main", roots, name, main, linked)
	}
}
