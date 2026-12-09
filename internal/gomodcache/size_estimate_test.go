package gomodcache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An unreadable directory inside an old entry leaves only itself out of the
// size estimate: the large file after it in walk order is still counted.
func TestTrimCountsVCSSizePastUnreadableDirectory(t *testing.T) {
	skipAsRoot(t)
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	vcs := filepath.Join(fx.cache, "cache", "vcs", strings.Repeat("e", 40))
	noSearch := filepath.Join(vcs, "a")
	if err := os.MkdirAll(noSearch, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vcs, "FETCH_HEAD"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noSearch, "f"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vcs, "z"), make([]byte, 10000), 0o644); err != nil {
		t.Fatal(err)
	}
	oldCacheArtifacts(t, fx.cache)
	old := time.Now().Add(-30 * 24 * time.Hour)
	_ = os.Chtimes(vcs, old, old)
	if err := os.Chmod(noSearch, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(noSearch, 0o755) })
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if r.RemovedBytes < 10000 {
		t.Fatalf("RemovedBytes = %d, want >= 10000 past the unreadable directory", r.RemovedBytes)
	}
}

func TestTrimCountsModuleSizePastUnreadableDirectory(t *testing.T) {
	skipAsRoot(t)
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSyntheticVersion(t, fx.cache, "example.com/old", "v1.0.0")
	modDir := filepath.Join(fx.cache, "example.com", "old@v1.0.0")
	noSearch := filepath.Join(modDir, "a")
	if err := os.MkdirAll(noSearch, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noSearch, "f"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "z"), make([]byte, 10000), 0o644); err != nil {
		t.Fatal(err)
	}
	oldCacheArtifacts(t, fx.cache)
	if err := os.Chmod(noSearch, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(noSearch, 0o755) })
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if r.RemovedBytes < 10000 {
		t.Fatalf("RemovedBytes = %d, want >= 10000 past the unreadable directory", r.RemovedBytes)
	}
}

// A directory that cannot be listed at all is left out of the estimate and
// the walk goes on to the entries after it.
func TestTreeBytesForEstimateSkipsUnlistableDirectory(t *testing.T) {
	skipAsRoot(t)
	dir := t.TempDir()
	locked := filepath.Join(dir, "a")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "z"), make([]byte, 10000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if got := treeBytesForEstimate(dir); got != 10000 {
		t.Fatalf("treeBytesForEstimate = %d, want 10000: the file after the unlistable directory", got)
	}
}
