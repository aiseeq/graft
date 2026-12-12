package gitx

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
)

func TestChangedFilesV2SkipsStashHeader(t *testing.T) {
	out := "# branch.oid abc\x00# stash 1\x001 .M N... 100644 100644 100644 aa aa docs/tasks/x.md\x00"
	files, links, err := parseChangedFilesV2(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != "docs/tasks/x.md" || len(links) != 0 {
		t.Fatalf("files=%q links=%q", files, links)
	}
}

func TestChangedFilesV2RecognizesWorktreeGitlinkMode(t *testing.T) {
	const path = "docs/tasks/vendorlib"
	out := "u UU N... 100644 100644 100644 160000 " +
		"1111111111111111111111111111111111111111 " +
		"2222222222222222222222222222222222222222 " +
		"3333333333333333333333333333333333333333 " + path + "\x00"
	files, gitlinks, err := parseChangedFilesV2(out)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(files, path) || !slices.Contains(gitlinks, path) {
		t.Fatalf("parseChangedFilesV2() = (%q, %q), want worktree gitlink %q", files, gitlinks, path)
	}
}

func TestChangedFilesIncludingSubmodulesWithShowStash(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, "tracked"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "tracked")
	gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "base")
	gittest.Run(t, root, "config", "status.showStash", "true")
	gittest.Run(t, root, "update-ref", "--create-reflog", "-m", "stash", "refs/stash", "HEAD")
	repo, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ChangedFilesIncludingSubmodules(); err != nil {
		t.Fatalf("ChangedFilesIncludingSubmodules with status.showStash: %v", err)
	}
}
