package tasks

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/gofrs/flock"
)

// TestInstallReadsTheDestinationsUnderTheGate (H1 of review 4): an install
// of a, b (b as in v1) waits for the gate while another writer puts v2
// there. Once it holds the gate it writes b too: it tells what is
// unchanged by the destinations then, not by what they held before the
// wait. The set is whole and no journal is left.
func TestInstallReadsTheDestinationsUnderTheGate(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, dest := t.TempDir(), t.TempDir()
	for name, data := range map[string]string{"a": "v3 a\n", "b": "v1 b\n"} {
		writeFile(t, filepath.Join(root, name), data)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-q", "-m", "files")
	for name, data := range map[string]string{"a": "v1 a\n", "b": "v1 b\n"} {
		writeFile(t, filepath.Join(dest, name), data)
	}
	dir, err := deploystate.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The other writer holds the gate.
	writer := flock.New(filepath.Join(dir, "gate.lock"))
	if err := writer.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Unlock() })
	out := &strings.Builder{}
	done := make(chan error, 1)
	go func() {
		r := &Runner{Root: root, Config: &config.Config{}, Stderr: out}
		done <- r.install(context.Background(), config.Step{Install: &config.InstallStep{Path: "a b", To: dest}}, &config.Task{})
	}()
	// The install waits for the gate once its note is there.
	deadline := time.Now().Add(20 * time.Second)
	for {
		notes, err := filepath.Glob(filepath.Join(dir, "iwait.*.reserve"))
		if err != nil {
			t.Fatal(err)
		}
		if len(notes) > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the install ended before the gate: %v\n%s", err, out)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the install did not wait for the gate")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for name, data := range map[string]string{"a": "v2 a\n", "b": "v2 b\n"} {
		writeFile(t, filepath.Join(dest, name+".w"), data)
		if err := os.Rename(filepath.Join(dest, name+".w"), filepath.Join(dest, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Unlock(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("install: %v\n%s", err, out)
		}
	case <-time.After(time.Minute):
		t.Fatal("the install did not end")
	}
	for name, want := range map[string]string{"a": "v3 a\n", "b": "v1 b\n"} {
		if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if journals, err := filepath.Glob(filepath.Join(dir, "swap.*.json")); err != nil || len(journals) != 0 {
		t.Errorf("journals = %q, %v; want none", journals, err)
	}
}

// TestStepOnAHostInTheMiddleRefuses (L6 of review 4): a deploy step placed
// on remote_heavy's host refuses while a journal keeps that host in the
// middle of a set; a step here or on another host goes on.
func TestStepOnAHostInTheMiddleRefuses(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, err := deploystate.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "gate.lock"), "")
	writeFile(t, filepath.Join(dir, "swap.j1.json"), `{"id": "j1", "dir": "/opt/set", "files": [{"name": "a", "dest": "/opt/set/a", "new": "0"}], "hosts": [{"name": "pc", "state": "renaming", "reason": "no answer"}]}`)
	step := func(host string, remote bool) error {
		r := &Runner{Stderr: io.Discard, Slot: deploystate.NewSlot("/src/projectA", "test", time.Minute, io.Discard), remoteHeavy: &config.RemoteHeavy{Host: host}, frames: []*frame{{remote: remote}}}
		return r.checkStepHost(t.Context())
	}
	if err := step("pc", true); err == nil || !strings.Contains(err.Error(), "pc may hold part of an install of a (no answer)") {
		t.Errorf("a step on pc: %v; want the refusal", err)
	}
	if err := step("pc", false); err != nil {
		t.Errorf("a step here: %v", err)
	}
	if err := step("other", true); err != nil {
		t.Errorf("a step on another host: %v", err)
	}
}

// TestStepOnAHostCountsItsWaitForAWriter (L3 of review 5): a step on
// remote_heavy's host that waits for another chain's writer of the gate
// counts that time as waiting for an install, not as its work.
func TestStepOnAHostCountsItsWaitForAWriter(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, err := deploystate.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(dir, "gate.lock")
	writeFile(t, gate, "")
	writer := flock.New(gate)
	if err := writer.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Unlock() })
	held := 300 * time.Millisecond
	go func() {
		time.Sleep(held)
		_ = writer.Unlock()
	}()
	f := &frame{remote: true}
	r := &Runner{Stderr: io.Discard, Slot: deploystate.NewSlot("/src/projectA", "test", time.Minute, io.Discard), remoteHeavy: &config.RemoteHeavy{Host: "pc"}, frames: []*frame{f}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := r.checkStepHost(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.use.WaitWhy[WhyInstall]; got < held/2 || f.use.Wait != got {
		t.Errorf("waits = %v (%v for an install), want the step's wait for the writer, about %v", f.use.Wait, got, held)
	}
}
