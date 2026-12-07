package golist

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestListKeepsDiagnosticsOffStdout(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	writeGo(t, filepath.Join(bin, "go"), "#!/bin/sh\nprintf '%s\\n' '{\"ImportPath\":\"example.org/tool\"}'\nprintf diagnostic >&2\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := List(context.Background(), root, "-json", ".")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != `{"ImportPath":"example.org/tool"}` {
		t.Fatalf("stdout = %q", out)
	}
}

func TestListHonorsDeadline(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	writeGo(t, filepath.Join(bin, "go"), "#!/bin/sh\nexec sleep 30\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := List(ctx, root, "-json", "."); err == nil {
		t.Fatal("List succeeded after its deadline")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("List returned after %s", elapsed)
	}
}

func writeGo(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}
