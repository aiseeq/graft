package gittest

import (
	"os"
	"os/exec"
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

func TestCommitHasAnAuthorWithoutConfig(t *testing.T) {
	if err := IsolateTestProcess(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	Run(t, root, "init", "-q")
	cmd := exec.Command("git", "-C", root, "commit", "-q", "--allow-empty", "-m", "first")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	if got := Run(t, root, "log", "-1", "--format=%an <%ae>"); got != "Test <test@example.invalid>" {
		t.Fatalf("author %q", got)
	}
}
