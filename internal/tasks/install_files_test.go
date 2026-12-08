package tasks

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// TestInstallFilesNameEachFileOnce (L8 of adversary 5): a path a step names
// twice, once by itself and once by a glob, is one file of the set, in the
// order first named: the journal holds one entry for one destination.
func TestInstallFilesNameEachFileOnce(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "bin", name), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{Root: root}
	files, err := r.installFiles(config.Step{Install: &config.InstallStep{Path: "bin/b bin/*"}}, &config.Task{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(root, "bin", "b"), filepath.Join(root, "bin", "a")}
	if !slices.Equal(files, want) {
		t.Errorf("files = %q, want %q", files, want)
	}
}
