package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

func TestCheckTreeFindsUntrackedWhenGitStatusHidesIt(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "tracked.txt")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	gittest.Run(t, root, "config", "status.showUntrackedFiles", "no")
	if err := os.WriteFile(filepath.Join(root, "local-only.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckTree(repo, &config.Deploy{}); err == nil || !strings.Contains(err.Error(), "local-only.txt") {
		t.Fatalf("CheckTree with hidden untracked file = %v", err)
	}
}
