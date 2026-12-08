package tasks

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestFailedInstallWriteLeavesTheOldSet: a write that fails on a later file
// (a full disk) leaves every destination old, the earlier one too, and no
// temporary file behind.
func TestFailedInstallWriteLeavesTheOldSet(t *testing.T) {
	dir := t.TempDir()
	var candidates []installCandidate
	for _, name := range []string{"a", "b"} {
		dest := filepath.Join(dir, name)
		if err := os.WriteFile(dest, []byte("old "+name), 0o755); err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, installCandidate{name: name, destination: dest, data: []byte("new " + name), mode: 0o755})
	}
	saved := createInstallTemp
	t.Cleanup(func() { createInstallTemp = saved })
	full := errors.New("no space left on device")
	created := 0
	createInstallTemp = func(dir string) (*os.File, error) {
		if created++; created == 2 {
			return nil, full
		}
		return saved(dir)
	}
	r := &Runner{Stderr: io.Discard}
	if err := r.writeInstalls(candidates); !errors.Is(err, full) {
		t.Fatalf("writeInstalls = %v, want the failed write", err)
	}
	for _, c := range candidates {
		if got, err := os.ReadFile(c.destination); err != nil || string(got) != "old "+c.name {
			t.Errorf("%s = %q, %v; want it old", c.destination, got, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"a", "b"}) {
		t.Errorf("directory = %q, want no temporary file left", names)
	}

	createInstallTemp = saved
	if err := r.writeInstalls(candidates); err != nil {
		t.Fatal(err)
	}
	for _, c := range candidates {
		if got, err := os.ReadFile(c.destination); err != nil || string(got) != "new "+c.name {
			t.Errorf("%s = %q, %v; want it new", c.destination, got, err)
		}
	}
}

// TestInstallHostCopyIsOneRsync (p7): every file goes to a host in one
// rsync that renames them only at its end (--delay-updates) and gives up on
// a stalled host (--timeout); a failed copy reports every file not there
// and records none of them.
func TestInstallHostCopyIsOneRsync(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	calls := filepath.Join(dir, "calls")
	exit := filepath.Join(dir, "exit")
	script := "#!/bin/sh\nfor a do printf '%s\\n' \"$a\"; done >> " + calls + "\necho --- >> " + calls + "\n" +
		"if [ -e " + exit + " ]; then echo 'ssh: connect to host pc: Connection timed out' >&2; exit 255; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "rsync"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	candidates := []installCandidate{
		{name: "a", source: "/src/projectA/bin/a", destination: "/opt/tools/a"},
		{name: "b", source: "/src/projectA/bin/b", destination: "/opt/tools/b"},
	}
	var recorded []string
	record := func(c installCandidate) error { recorded = append(recorded, c.name); return nil }
	missed, reason, err := copyInstallToHost(t.Context(), "pc", candidates, record)
	if err != nil || len(missed) != 0 || reason != "" {
		t.Fatalf("copyInstallToHost = %q, %q, %v", missed, reason, err)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	runs := strings.Split(strings.TrimSuffix(string(data), "---\n"), "---\n")
	if len(runs) != 1 {
		t.Fatalf("rsync ran %d times, want once:\n%s", len(runs), data)
	}
	args := strings.Fields(runs[0])
	for _, want := range []string{"--delay-updates", "--timeout=60", "/src/projectA/bin/a", "/src/projectA/bin/b"} {
		if !slices.Contains(args, want) {
			t.Errorf("rsync args lack %s: %q", want, args)
		}
	}
	if last := args[len(args)-1]; last != "pc:/opt/tools/" {
		t.Errorf("rsync destination = %s, want pc:/opt/tools/", last)
	}
	if !slices.Equal(recorded, []string{"a", "b"}) {
		t.Errorf("recorded = %q, want both", recorded)
	}

	if err := os.WriteFile(exit, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	recorded = nil
	missed, reason, err = copyInstallToHost(t.Context(), "pc", candidates, record)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(missed, []string{"a", "b"}) || !strings.Contains(reason, "Connection timed out") || len(recorded) != 0 {
		t.Errorf("missed = %q, reason = %q, recorded = %q; want both not there, none recorded", missed, reason, recorded)
	}
}
