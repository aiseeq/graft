package golist

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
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

func TestListWaitsBrieflyForInheritedPipes(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	writeGo(t, filepath.Join(bin, "go"), "#!/bin/sh\nsleep 2 &\necho $! > \""+pidFile+"\"\nwait\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := List(ctx, root, "-json", ".")
	if err == nil {
		t.Fatal("List succeeded after its deadline")
	}
	if elapsed := time.Since(started); elapsed > 1700*time.Millisecond {
		t.Fatalf("List waited %s for a descendant holding output pipes", elapsed)
	}
	pidText, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatal(readErr)
	}
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(pidText)))
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	child, findErr := os.FindProcess(pid)
	if findErr == nil {
		_, _ = akitproc.StopChild(pid, 0, func() error { return child.Kill() })
	}
}

func writeGo(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}
