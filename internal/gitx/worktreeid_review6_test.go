package gitx

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Task cache key (ContentID): a committed submodule bump must change the key,
// as it does on main ("160000 <commit>" from HEAD). Runs on main and branch.
func TestR6ContentIDCommittedGitlinkBump(t *testing.T) {
	dir := t.TempDir()
	git := func(d string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = d
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(dir, "init", "-q", "--template=")
	write(filepath.Join(dir, "a.txt"), "a\n")
	nested := filepath.Join(dir, "sub")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	git(nested, "init", "-q", "--template=")
	write(filepath.Join(nested, "lib.txt"), "v1\n")
	git(nested, "add", ".")
	git(nested, "commit", "-q", "-m", "v1")
	git(dir, "add", ".")
	git(dir, "commit", "-q", "-m", "pin v1")
	repo, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	before, err := repo.ContentID(nil)
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(nested, "lib.txt"), "v2\n")
	git(nested, "commit", "-q", "-am", "v2")
	git(dir, "add", "sub")
	git(dir, "commit", "-q", "-m", "bump to v2")
	after, err := repo.ContentID(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("before=%.12s after=%.12s", before, after)
	if before == after {
		t.Errorf("committed submodule bump v1 -> v2 left the task cache tree key unchanged")
	}
}
