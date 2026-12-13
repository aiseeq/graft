package gitx

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestWorkTreeIDAcrossFirstCommitAndChanges(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "--template=")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.com")
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("tracked", "one\n")
	git("add", "tracked")
	repo, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := func() string {
		t.Helper()
		value, err := repo.WorkTreeID()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := id()
	git("-c", "core.hooksPath=/dev/null", "commit", "-qm", "first")
	if got := id(); got != before {
		t.Errorf("first commit changed the content ID: %s -> %s", before, got)
	}
	write("tracked", "two\n")
	changed := id()
	if changed == before {
		t.Error("tracked change did not change the content ID")
	}
	write("new", "new\n")
	if got := id(); got == changed {
		t.Error("untracked file did not change the content ID")
	}
	excluded, err := repo.ContentID(func(path string) bool { return path == "new" })
	if err != nil {
		t.Fatal(err)
	}
	if excluded != changed {
		t.Errorf("excluding the new file: got %s, want %s", excluded, changed)
	}
}

func TestWorkTreeIDRawEntries(t *testing.T) {
	t.Run("gate", func(t *testing.T) {
		checkWorkTreeEntries(t, func(r *Repo) (string, error) { return r.RawWorkTreeID(nil, nil) })
	})
	t.Run("index", func(t *testing.T) { checkWorkTreeEntries(t, (*Repo).WorkTreeID) })
}

func checkWorkTreeEntries(t *testing.T, identify func(*Repo) (string, error)) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--template=", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	repo, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	id := func() string {
		t.Helper()
		got, err := identify(repo)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	write(".gitignore", "/ignored\n")
	empty := id()
	write("ignored", "scratch")
	if id() != empty {
		t.Fatal("ignored untracked file changed the key")
	}
	const name = "tab\tand\nnewline"
	write(name, "ignored")
	file := id()
	if file == empty {
		t.Fatal("untracked path with a newline was lost")
	}
	if _, err := repo.Git("add", "--", name); err != nil {
		t.Fatal(err)
	}
	if id() != file {
		t.Fatal("staging changed the key")
	}
	path := filepath.Join(dir, name)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if id() != file {
		t.Fatal("group read permission changed the key")
	}
	if err := os.Chmod(path, 0o740); err != nil {
		t.Fatal(err)
	}
	if id() == file {
		t.Fatal("executable permission change was lost")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if id() != empty {
		t.Fatal("deleted tracked path remains in key")
	}
	if err := os.Symlink("ignored", path); err != nil {
		t.Fatal(err)
	}
	link := id()
	if link == file || link == empty {
		t.Fatal("symlink must differ from a missing file and a file with the link text")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("./ignored", path); err != nil {
		t.Fatal(err)
	}
	if id() == link {
		t.Fatal("link text change was lost")
	}
}
