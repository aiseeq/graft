package app

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gitx"
)

func TestCreateWorktreeArchiveTagRefusesExistingTagWithoutChangingIt(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "Archive Test")
	run("config", "user.email", "archive@example.test")
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "file.txt")
	run("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "base")
	run("tag", "archive/idea", "main")
	run("switch", "-q", "-c", "idea")
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("commit", "-am", "idea", "-q")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	before := run("rev-parse", "refs/tags/archive/idea")
	_, err = createWorktreeArchiveTag(repo, "archive/idea", "replacement", "idea")
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("existing tag was not refused: %v", err)
	}
	if after := run("rev-parse", "refs/tags/archive/idea"); after != before {
		t.Fatalf("existing tag changed: before %s, after %s", before, after)
	}
}

func TestWorktreeArchiveListShowsLightweightTreeTag(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "Archive Test")
	run("config", "user.email", "archive@example.test")
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "file.txt")
	run("commit", "-q", "-m", "base")
	tree := run("rev-parse", "HEAD^{tree}")
	run("tag", "archive/tree", tree)
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := (&App{Stdout: &out}).listWorktreeArchives(repo, ""); err != nil {
		t.Fatalf("listWorktreeArchives: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "archive/tree: tree "+tree+" (no reason recorded)") {
		t.Fatalf("archive list = %q, want lightweight tree type and object", got)
	}
}

func TestWorktreeArchiveListMatchesReason(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "Archive Test")
	run("config", "user.email", "archive@example.test")
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "file.txt")
	run("commit", "-q", "-m", "base")
	run("tag", "-a", "--cleanup=verbatim", "archive/x", "-m", "slow parser", "HEAD")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := (&App{Stdout: &out}).listWorktreeArchives(repo, "parser"); err != nil {
		t.Fatalf("listWorktreeArchives: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "archive/x: slow parser") {
		t.Fatalf("archive list = %q, want reason match", got)
	}
}

func TestWorktreeArchiveListContinuesAfterBrokenTagOnce(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "Archive Test")
	run("config", "user.email", "archive@example.test")
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "file.txt")
	run("commit", "-q", "-m", "base")
	run("tag", "-a", "archive/okay", "-m", "fine", "HEAD")
	run("tag", "-a", "archive/broken", "-m", "broken", "HEAD")
	brokenOID := run("rev-parse", "refs/tags/archive/broken")
	objectPath := filepath.Join(root, ".git", "objects", brokenOID[:2], brokenOID[2:])
	if err := os.Chmod(objectPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("corrupt object data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = (&App{Stdout: &out}).listWorktreeArchives(repo, "")
	if err == nil {
		t.Fatal("listWorktreeArchives succeeded with a broken tag")
	}
	if got := out.String(); !strings.Contains(got, "archive/okay: fine") || strings.Count(got, "archive/broken: error:") != 1 || strings.Count(strings.TrimSpace(got), "\n") != 1 {
		t.Fatalf("archive list = %q, want valid tag and one single-line broken-tag error", got)
	}
	if strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), "archive/broken") || strings.Count(out.String(), "archive/broken: error:") != 1 {
		t.Fatalf("broken-tag error was repeated or multiline: output %q, error %q", out.String(), err)
	}
}
