package tasks

import (
	"errors"
	"io"
	"os"
	"os/exec"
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

// TestFailedTemporaryWriteLeavesNoFile: a write into the temporary file
// that fails (here the file is open read-only, as a full disk fails a write
// into a created file) removes that file and the earlier one, and leaves
// every destination old.
func TestFailedTemporaryWriteLeavesNoFile(t *testing.T) {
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
	created := 0
	createInstallTemp = func(dir string) (*os.File, error) {
		tmp, err := saved(dir)
		if created++; err != nil || created != 2 {
			return tmp, err
		}
		if err := tmp.Close(); err != nil {
			return nil, err
		}
		return os.Open(tmp.Name())
	}
	r := &Runner{Stderr: io.Discard}
	err := r.writeInstalls(candidates)
	if err == nil || !strings.Contains(err.Error(), "writing temporary file") {
		t.Fatalf("writeInstalls = %v, want the failed write", err)
	}
	if created != 2 {
		t.Fatalf("created %d temporary files, want 2", created)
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
}

// localSSH is a stand-in ssh for a host that is this machine: like ssh it
// runs its arguments past the options and the host as one shell command.
const localSSH = "#!/bin/sh\n" +
	"while [ $# -gt 0 ]; do case \"$1\" in -o) shift 2;; -*) shift;; *) break;; esac; done\n" +
	"shift\n" +
	"exec sh -c \"$*\"\n"

// hostCommands puts a stand-in rsync and ssh on PATH: each logs its
// arguments, one per line, then "---", to its own file, and exits with the
// number in its exit file, 0 without one; ssh runs its command here first.
func hostCommands(t *testing.T) (dir string) {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	for _, name := range []string{"rsync", "ssh"} {
		log, exit := filepath.Join(dir, name), filepath.Join(dir, name+".exit")
		script := "#!/bin/sh\nfor a do printf '%s\\n' \"$a\"; done >> " + log + "\necho --- >> " + log + "\n" +
			"if [ -e " + exit + " ]; then echo 'ssh: connect to host pc: Connection timed out' >&2; exit $(cat " + exit + "); fi\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// runsOf reads the runs a stand-in logged and empties its log.
func runsOf(t *testing.T, dir, name string) [][]string {
	t.Helper()
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var runs [][]string
	for run := range strings.SplitSeq(strings.TrimSuffix(string(data), "---\n"), "---\n") {
		runs = append(runs, strings.Split(strings.TrimSuffix(run, "\n"), "\n"))
	}
	return runs
}

func exitWith(t *testing.T, dir, name, code string) {
	t.Helper()
	path := filepath.Join(dir, name+".exit")
	if code == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestInstallHostCopyIsOneRsyncThenOneRename (p7): every file goes to a
// host in one rsync into a new directory beside the destinations, bounded
// (--timeout, batch ssh); one ssh then renames them into place. A failed
// rsync renames nothing: it reports every file not there, records none, and
// removes the directory unless ssh itself failed; a failed rename reports
// every file too.
func TestInstallHostCopyIsOneRsyncThenOneRename(t *testing.T) {
	dir := hostCommands(t)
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
	rsyncs, sshs := runsOf(t, dir, "rsync"), runsOf(t, dir, "ssh")
	if len(rsyncs) != 1 || len(sshs) != 1 {
		t.Fatalf("rsync ran %d times, ssh %d; want once each", len(rsyncs), len(sshs))
	}
	args := rsyncs[0]
	for _, want := range []string{"--timeout=60", "ssh -o BatchMode=yes -o ConnectTimeout=10", "/src/projectA/bin/a", "/src/projectA/bin/b"} {
		if !slices.Contains(args, want) {
			t.Errorf("rsync args lack %s: %q", want, args)
		}
	}
	stage := strings.TrimPrefix(args[len(args)-1], "pc:")
	if !strings.HasPrefix(stage, "/opt/tools/.graft-install-") || !strings.HasSuffix(stage, "/") || stage == args[len(args)-1] {
		t.Fatalf("rsync destination = %s, want a new directory beside the destinations on pc", args[len(args)-1])
	}
	staging := strings.TrimSuffix(strings.TrimPrefix(stage, "/opt/tools/"), "/")
	want := "cd -- /opt/tools && mv -f -- " + staging + "/a a && mv -f -- " + staging + "/b b && rmdir -- " + staging
	if ssh := sshs[0]; !slices.Contains(ssh, "BatchMode=yes") || !slices.Contains(ssh, "ConnectTimeout=10") || len(ssh) < 2 || ssh[len(ssh)-2] != "pc" || ssh[len(ssh)-1] != want {
		t.Errorf("ssh args = %q, want batch ssh to pc running %q", ssh, want)
	}
	if !slices.Equal(recorded, []string{"a", "b"}) {
		t.Errorf("recorded = %q, want both", recorded)
	}

	for _, c := range []struct {
		rsync, ssh string
		cleanup    bool
	}{
		{rsync: "255"},
		{rsync: "23", cleanup: true},
		{rsync: "12", ssh: "255", cleanup: true},
		{ssh: "1"},
	} {
		exitWith(t, dir, "rsync", c.rsync)
		exitWith(t, dir, "ssh", c.ssh)
		recorded = nil
		missed, reason, err = copyInstallToHost(t.Context(), "pc", candidates, record)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(missed, []string{"a", "b"}) || !strings.Contains(reason, "Connection timed out") || len(recorded) != 0 {
			t.Errorf("rsync exit %q, ssh exit %q: missed = %q, reason = %q, recorded = %q; want both not there, none recorded", c.rsync, c.ssh, missed, reason, recorded)
		}
		sshs = runsOf(t, dir, "ssh")
		switch {
		case c.rsync == "" && len(sshs) != 1:
			t.Errorf("ssh ran %d times after the copy, want once to rename", len(sshs))
		case c.rsync != "" && c.cleanup && (len(sshs) != 1 || !strings.HasPrefix(sshs[0][len(sshs[0])-1], "rm -rf -- /opt/tools/.graft-install-")):
			t.Errorf("rsync exit %s: ssh runs = %q, want one removing the directory", c.rsync, sshs)
		case c.rsync != "" && !c.cleanup && len(sshs) != 0:
			t.Errorf("rsync exit %s, its ssh failed: ssh ran %q, want no other connection", c.rsync, sshs)
		}
		runsOf(t, dir, "rsync")
	}
}

// TestInstallHostCopyNeverLeavesAMixWithARealRsync: a real rsync over a
// stand-in ssh to a host that is this machine. A source gone after the
// candidates were read fails rsync with exit 23 after it copied the rest;
// the host keeps every file old, with nothing left beside them. Then every
// file arrives new.
func TestInstallHostCopyNeverLeavesAMixWithARealRsync(t *testing.T) {
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync is not installed")
	}
	bin, src, host := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(localSSH), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var candidates []installCandidate
	for _, name := range []string{"a", "b"} {
		for path, data := range map[string]string{filepath.Join(src, name): "new " + name, filepath.Join(host, name): "old " + name} {
			if err := os.WriteFile(path, []byte(data), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		candidates = append(candidates, installCandidate{name: name, source: filepath.Join(src, name), destination: filepath.Join(host, name)})
	}
	var recorded []string
	record := func(c installCandidate) error { recorded = append(recorded, c.name); return nil }
	hostHas := func(want string) {
		t.Helper()
		entries, err := os.ReadDir(host)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if !slices.Equal(names, []string{"a", "b"}) {
			t.Errorf("host directory = %q, want a and b alone", names)
		}
		for _, name := range []string{"a", "b"} {
			if got, err := os.ReadFile(filepath.Join(host, name)); err != nil || string(got) != want+" "+name {
				t.Errorf("host %s = %q, %v; want %s", name, got, err, want)
			}
		}
	}

	if err := os.Remove(filepath.Join(src, "b")); err != nil {
		t.Fatal(err)
	}
	missed, reason, err := copyInstallToHost(t.Context(), "pc", candidates, record)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(missed, []string{"a", "b"}) || !strings.Contains(reason, "code 23") || len(recorded) != 0 {
		t.Errorf("missed = %q, reason = %q, recorded = %q; want both not there by rsync's exit 23", missed, reason, recorded)
	}
	hostHas("old")

	if err := os.WriteFile(filepath.Join(src, "b"), []byte("new b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if missed, reason, err = copyInstallToHost(t.Context(), "pc", candidates, record); err != nil || len(missed) != 0 {
		t.Fatalf("copyInstallToHost = %q, %q, %v", missed, reason, err)
	}
	hostHas("new")
	if !slices.Equal(recorded, []string{"a", "b"}) {
		t.Errorf("recorded = %q, want both", recorded)
	}
}
