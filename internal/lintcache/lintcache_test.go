package lintcache

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func cacheForTest(t *testing.T, root string) string {
	t.Helper()
	dir, err := Dir(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "entry"), []byte("cache"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCleanDryRunNamesAndKeepsCacheOfGoneTree(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), "projectA-gone")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cache := cacheForTest(t, root)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	got, err := Clean(false, nil)
	if err != nil || !reflect.DeepEqual(got, []string{root}) {
		t.Fatalf("dry run lint cache results = %q, %v; want %q", got, err, []string{root})
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("dry run removed the lint cache: %v", err)
	}
	got, err = Clean(true, nil)
	if err != nil || !reflect.DeepEqual(got, []string{root}) {
		t.Fatalf("apply lint cache results = %q, %v; want %q", got, err, []string{root})
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("apply left the lint cache on disk: %v", err)
	}
}

func TestCleanDryRunNamesCacheOfTreeThisRunWillRemoveOnce(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := t.TempDir()
	cache := cacheForTest(t, root)
	got, err := Clean(false, []string{root, root})
	if err != nil || !reflect.DeepEqual(got, []string{root}) {
		t.Fatalf("dry run lint cache results = %q, %v; want %q", got, err, []string{root})
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("dry run removed the lint cache: %v", err)
	}
	got, err = Clean(true, []string{root})
	if err != nil || !reflect.DeepEqual(got, []string{root}) {
		t.Fatalf("apply lint cache results = %q, %v; want %q", got, err, []string{root})
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("apply left the lint cache on disk: %v", err)
	}
}
