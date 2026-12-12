package gitx

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Task caching and go test statistics need a tree ID even when a nested
// repository makes the full gate pass ineligible.
func TestR5ContentIDNestedRepoAndGitlink(t *testing.T) {
	for _, kind := range []string{"untracked-nested-repo", "gitlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			git := func(d string, args ...string) string {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = d
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return string(out)
			}
			git(dir, "init", "-q", "--template=")
			git(dir, "config", "user.name", "Test")
			git(dir, "config", "user.email", "test@example.com")
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(dir, "add", "a.txt")
			git(dir, "commit", "-q", "-m", "a")
			nested := filepath.Join(dir, "nested")
			if err := os.Mkdir(nested, 0o755); err != nil {
				t.Fatal(err)
			}
			git(nested, "init", "-q", "--template=")
			git(nested, "config", "user.name", "Test")
			git(nested, "config", "user.email", "test@example.com")
			if err := os.WriteFile(filepath.Join(nested, "n.txt"), []byte("n\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(nested, "add", "n.txt")
			git(nested, "commit", "-q", "-m", "n")
			if kind == "gitlink" {
				git(dir, "add", "nested")
				git(dir, "commit", "-q", "-m", "gitlink")
			}
			repo, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			id, err := repo.ContentID(nil)
			if err != nil || id == "" {
				t.Fatalf("ContentID = %q, err = %v", id, err)
			}
			without, err := repo.ContentID(func(name string) bool { return name == "nested" })
			if err != nil || without == id {
				t.Fatalf("missing nested repo entry: excluded ID = %q, err = %v", without, err)
			}
			if err := os.WriteFile(filepath.Join(nested, "n.txt"), []byte("changed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if after, err := repo.ContentID(nil); err != nil || after != id {
				t.Fatalf("nested contents affected ID: before=%q after=%q err=%v", id, after, err)
			}
		})
	}
}

// Group write bit only: git keys the file as 100644 either way.
func TestR5ContentIDGroupWriteBit(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q", "--template=")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	before, err := repo.ContentID(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o664); err != nil {
		t.Fatal(err)
	}
	after, err := repo.ContentID(nil)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Errorf("0644 -> 0664 changed ContentID from %s to %s", before, after)
	}
}

func TestR5ContentIDRefusesIntermediateSymlink(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--template=", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	repo, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(filepath.Join(pkg, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "sub", "a"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "pkg/sub/a"); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "pkg")
	if err := os.Rename(pkg, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, pkg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("/pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if id, err := repo.ContentID(nil); err == nil {
		t.Fatalf("read tracked child through an intermediate symlink: %s", id)
	}
}
