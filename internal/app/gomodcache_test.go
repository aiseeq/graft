package app

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// TestGomodcacheTrimDiskCheckIsNamedGomodcache: the disk check before each
// batch of an applied module cache trim names that trim, not the build cache
// trim, in its messages and pressure readings.
func TestGomodcacheTrimDiskCheckIsNamedGomodcache(t *testing.T) {
	quietConfigHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := t.TempDir()
	cache := filepath.Join(base, "modcache")
	root := filepath.Join(base, "projectA")
	for _, dir := range []string{cache, root} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOMODCACHE", cache)
	t.Setenv("GOFLAGS", "")
	var gotName, gotKind string
	previous := newTrimDiskChecker
	newTrimDiskChecker = func(name, kind string, l userconfig.MachineLoad, log io.Writer) *loadgate.BusyChecker {
		gotName, gotKind = name, kind
		return previous(name, kind, l, log)
	}
	t.Cleanup(func() { newTrimDiskChecker = previous })
	var out bytes.Buffer
	if err := (&App{Stdout: &out, Stderr: &bytes.Buffer{}}).GomodcacheTrim(context.Background(), []string{root}, 14*24*time.Hour, true, "none"); err != nil {
		t.Fatal(err)
	}
	if gotName != "gomodcache trim" || gotKind != "gomodcache-trim" {
		t.Fatalf("disk check named %q, kind %q; want gomodcache trim, gomodcache-trim", gotName, gotKind)
	}
}
