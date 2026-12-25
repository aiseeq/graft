package tasks

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProgramsOnPathAreThoseLookPathTakes(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name, "tool") }
	for name, mode := range map[string]os.FileMode{"here": 0o755, "first": 0o755, "plain": 0o644, "last": 0o755} {
		if err := os.MkdirAll(filepath.Dir(path(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(name), []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Dir(path("first")), filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "here"))
	dirs := []string{"", "../last", filepath.Join(dir, "none"), filepath.Join(dir, "first"), filepath.Join(dir, "alias"), filepath.Join(dir, "plain"), filepath.Join(dir, "last")}
	t.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
	if got, want := programsOnPath("tool"), []string{path("first"), path("last")}; !slices.Equal(got, want) {
		t.Errorf("programs %q, want %q", got, want)
	}
	if execLink(filepath.Join(dir, "alias"), []string{"tool"}) != execLink(filepath.Join(dir, "first"), []string{"tool"}) {
		t.Error("a link to the directory makes another command")
	}
	if execLink(filepath.Join(dir, "last"), []string{"tool"}) == execLink(filepath.Join(dir, "first"), []string{"tool"}) {
		t.Error("another directory is the same command")
	}
}
