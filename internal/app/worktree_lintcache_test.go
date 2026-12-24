package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/lintcache"
)

func TestWorktreeCleanDryRunPrintsAndKeepsGoneLintCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), "projectA-gone")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cache, err := lintcache.Dir(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := (&App{Stdout: &out, Stderr: &out}).cleanLintCaches(nil, false); err != nil {
		t.Fatal(err)
	}
	want := "would remove the lint cache of " + root + ": its work tree is gone"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("dry run did not print %q:\n%s", want, out.String())
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("dry run removed the lint cache: %v", err)
	}
}
