package gittest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommitDoesNotRunAutomaticMaintenance(t *testing.T) {
	root := t.TempDir()
	trace := filepath.Join(t.TempDir(), "git-trace.log")
	t.Setenv("GIT_TRACE", trace)
	Run(t, root, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	Run(t, root, "add", "file")
	Run(t, root, "commit", "-q", "-m", "first")

	log, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(log)), "maintenance") {
		t.Fatalf("git trace ran maintenance:\n%s", log)
	}
}
