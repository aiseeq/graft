package progress

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestPrint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "progress")
	t.Setenv("GRAFT_PROGRESS_FILE", path)
	var stderr bytes.Buffer
	Printf(&stderr, "graft: %s\n", "waiting")
	data, err := os.ReadFile(path)
	if err != nil || string(data) != stderr.String() || string(data) != "graft: waiting\n" {
		t.Fatalf("file %q, stderr %q, error %v", data, stderr.String(), err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode: %v %v", info, err)
	}
}

func TestUnavailableAndConcurrent(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{dir, filepath.Join(dir, "missing", "file"), "relative"} {
		t.Setenv("GRAFT_PROGRESS_FILE", path)
		var out bytes.Buffer
		Printf(&out, "line\n")
		if out.String() != "line\n" {
			t.Fatal(out.String())
		}
	}
	path := filepath.Join(dir, "concurrent")
	t.Setenv("GRAFT_PROGRESS_FILE", path)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); Printf(&bytes.Buffer{}, "%s\n", strings.Repeat("x", 1000)) }()
	}
	wg.Wait()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 50 {
		t.Fatalf("got %d lines", len(lines))
	}
	for _, line := range lines {
		if line != strings.Repeat("x", 1000) {
			t.Fatal("torn line")
		}
	}
}

func TestSpecialFilesAndFirstLine(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "absent"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{fifo, dangling, "/dev/null"} {
		t.Setenv("GRAFT_PROGRESS_FILE", path)
		var out bytes.Buffer
		Printf(&out, "waiting\n")
		if out.String() != "waiting\n" {
			t.Fatal(out.String())
		}
	}
	path := filepath.Join(dir, "progress")
	t.Setenv("GRAFT_PROGRESS_FILE", path)
	var out bytes.Buffer
	FirstLine(&out, "waiting\nwarning")
	data, err := os.ReadFile(path)
	if err != nil || out.String() != "waiting\nwarning\n" || string(data) != "waiting\n" {
		t.Fatalf("stderr %q file %q error %v", out.String(), data, err)
	}
}

func TestOutputOnlyDoesNotRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "progress")
	t.Setenv("GRAFT_PROGRESS_FILE", path)
	var stdout bytes.Buffer
	Printf(OutputOnly(&stdout), "waiting\n")
	if stdout.String() != "waiting\n" {
		t.Fatal(stdout.String())
	}
	if data, err := os.ReadFile(path); err == nil {
		t.Fatalf("stdout was recorded: %q", data)
	}
}
