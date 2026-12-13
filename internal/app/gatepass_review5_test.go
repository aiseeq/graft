package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func r5Exclude(t *testing.T, root, line string) {
	t.Helper()
	path := filepath.Join(root, ".git", "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		t.Fatal(err)
	}
}

// The gate task must declare the file it reads through the ignored link.
func TestR5FalseHitIgnoredSymlinkOutside(t *testing.T) {
	outside := t.TempDir()
	checkGateConfigAfterEdit(t, true, `schema: 1
version: {mode: none}
go_vet: {enabled: false, reason: synthetic}
go_fmt: {enabled: false, reason: synthetic}
gate: [{task: inspect}]
tasks:
  inspect:
    cache: {files: [ext/x.go]}
    run:
      - sh: 'if grep -q BAD ext/x.go; then echo BAD; exit 1; fi'
`,
		func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(outside, "x.go"), []byte("package ext // ok\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, "ext")); err != nil {
				t.Fatal(err)
			}
			r5Exclude(t, root, "ext")
		},
		func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(outside, "x.go"), []byte("package ext // BAD\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		})
}

// A tracked directory replaced by an ignored symlink to an outside copy:
// the tracked file reads the same through the symlink, a new file beside it
// is in no listing.
func TestR5FalseHitTrackedDirBecomesIgnoredSymlink(t *testing.T) {
	outside := t.TempDir()
	checkGateAfterEdit(t, false, `if cat pkg/*.go | grep -q BAD; then echo BAD; exit 1; fi`,
		func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
				t.Fatal(err)
			}
			src := []byte("package pkg // ok\n")
			if err := os.WriteFile(filepath.Join(root, "pkg", "a.go"), src, 0o644); err != nil {
				t.Fatal(err)
			}
			runGateTestGit(t, root, "add", "pkg/a.go")
			runGateTestGit(t, root, "commit", "-q", "-m", "pkg")
			if err := os.WriteFile(filepath.Join(outside, "a.go"), src, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(root, "pkg")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, "pkg")); err != nil {
				t.Fatal(err)
			}
			r5Exclude(t, root, "pkg")
		},
		func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(outside, "b.go"), []byte("package pkg // BAD\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		})
}

// Control: the same symlink, not ignored, is refused.
func TestR5ControlUnignoredSymlinkOutside(t *testing.T) {
	outside := t.TempDir()
	checkGateAfterEdit(t, false, `if grep -q BAD ext/x.go; then echo BAD; exit 1; fi`,
		func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(outside, "x.go"), []byte("package ext // ok\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, "ext")); err != nil {
				t.Fatal(err)
			}
		},
		func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(outside, "x.go"), []byte("package ext // BAD\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		})
}

func TestR5IgnoredDirectoryEntries(t *testing.T) {
	repo, cfg, runner, cb := newGatePassKeyFixture(t)
	r5Exclude(t, repo.Root, "/cache/")
	dir := filepath.Join(repo.Root, "cache")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	key := func() string {
		t.Helper()
		key, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", cb)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	before := key()
	target := filepath.Join(dir, "a")
	Review1Write(t, target, "one")
	Review1Write(t, filepath.Join(dir, "b"), "two")
	link := filepath.Join(dir, "input")
	if err := os.Symlink("a", link); err != nil {
		t.Fatal(err)
	}
	if key() != before {
		t.Fatal("creating ignored files and link changed the key")
	}
	Review1Write(t, target, "different size")
	if err := os.Chtimes(target, time.Unix(10, 0), time.Unix(10, 0)); err != nil {
		t.Fatal(err)
	}
	if key() != before {
		t.Fatal("target bytes or metadata changed the key")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b", link); err != nil {
		t.Fatal(err)
	}
	if key() != before {
		t.Fatal("retargeting an ignored link changed the key")
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "outside")); err != nil {
		t.Fatal(err)
	}
	if key() != before {
		t.Fatal("ignored external symlink changed the key")
	}
	if err := os.Symlink(outside, filepath.Join(dir, "source.go")); err != nil {
		t.Fatal(err)
	}
	if err := gatePassEligible(t.Context(), repo, cfg); !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("ignored Go source link: %v", err)
	}
}

func TestR5SymlinkToGitMetadata(t *testing.T) {
	repo, cfg, _, _ := newGatePassKeyFixture(t)
	if err := os.Symlink(".git/HEAD", filepath.Join(repo.Root, "ref")); err != nil {
		t.Fatal(err)
	}
	if err := gatePassEligible(t.Context(), repo, cfg); !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("symlink into unkeyed Git metadata: %v", err)
	}
}
