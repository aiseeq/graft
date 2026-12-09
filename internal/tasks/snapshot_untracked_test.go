package tasks

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

func TestNoCloneReasonFindsUntrackedConfigWhenGitStatusHidesIt(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	gittest.Run(t, root, "rm", "-q", ".graft.yaml")
	gittest.Run(t, root, "commit", "-q", "-m", "remove config")
	writeFile(t, filepath.Join(root, ".graft.yaml"), installConfig)
	gittest.Run(t, root, "config", "status.showUntrackedFiles", "no")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	reason, err := noCloneReason(repo)
	if err != nil || !strings.Contains(reason, ".graft.yaml has uncommitted changes") {
		t.Fatalf("noCloneReason = %q, %v", reason, err)
	}
}

func TestNoCloneReasonExplicitlyShowsUntrackedFiles(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	argsLog := filepath.Join(t.TempDir(), "git-args")
	shim := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %s\nexec %s \"$@\"\n", shellQuote(argsLog), shellQuote(realGit))
	gitShim := filepath.Join(bin, "git")
	if err := os.WriteFile(gitShim, []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noCloneReason(repo); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "status --porcelain --untracked-files=normal -- .graft.yaml") {
		t.Fatalf("git status args = %q", args)
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
