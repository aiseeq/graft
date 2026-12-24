package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// busyGateRunner is a runner of a one-step gate on a machine that is always
// busy.
func busyGateRunner(t *testing.T) *Runner {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte("schema: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q", root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	configDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(configDir, "graft"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "graft", "config.yaml"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv(HeavyEnv, "")
	t.Setenv(AdmittedEnv, "")
	oldConfigureHeavy := configureHeavy
	t.Cleanup(func() { configureHeavy = oldConfigureHeavy })
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	oldBusy := checkMachineBusy
	t.Cleanup(func() { checkMachineBusy = oldBusy })
	checkMachineBusy = func(context.Context, string, string, userconfig.MachineLoad, string, io.Writer) (bool, error) {
		return true, nil
	}
	r := NewRunner(root, &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		Gate:  []config.Step{{Argv: []string{"/bin/true"}, Source: "synthetic gate step"}},
	}, io.Discard, io.Discard)
	r.Stats = stats.NewRecorder(io.Discard)
	r.Load = func() (userconfig.MachineLoad, error) { return userconfig.MachineLoad{Threads: 1}, nil }
	r.gateHistory = &gateHistory{loaded: true}
	return r
}

func readGateRecord(t *testing.T) stats.Record {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var rec stats.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind == stats.KindTask && rec.Task == stats.GateTask {
			return rec
		}
	}
	t.Fatal("gate stats record missing")
	return stats.Record{}
}

func TestGateCommitHeadIsNotReadWithoutStats(t *testing.T) {
	r := busyGateRunner(t)
	r.Stats = nil
	calls := 0
	r.GateCommitHead = func() (string, error) {
		calls++
		return "head", nil
	}
	if err := r.Gate(t.Context()); err != nil {
		t.Fatalf("gate: %v", err)
	}
	if calls != 0 {
		t.Fatalf("GateCommitHead called %d times without stats; want 0", calls)
	}
}

func TestGateCommitIsRecordedForCleanTree(t *testing.T) {
	r := busyGateRunner(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	gitTest(t, r.Root, "config", "user.name", "Test")
	gitTest(t, r.Root, "config", "user.email", "test@example.invalid")
	gitTest(t, r.Root, "add", ".graft.yaml")
	gitTest(t, r.Root, "commit", "-m", "fixture")
	head := gitTest(t, r.Root, "rev-parse", "HEAD")
	r.GateCommitHead = func() (string, error) { return head, nil }

	r.Stats = stats.NewRecorder(io.Discard)
	if err := r.Gate(t.Context()); err != nil {
		t.Fatalf("gate: %v", err)
	}
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("decode stats record: %v", err)
		}
		if record["kind"] == stats.KindTask && record["task"] == stats.GateTask {
			if record["commit"] != head {
				t.Fatalf("gate commit = %v; want %s", record["commit"], head)
			}
			return
		}
	}
	t.Fatal("gate stats record missing")
}

func TestGateCommitOmittedWhenTreeChangesDuringGate(t *testing.T) {
	r := busyGateRunner(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	gitTest(t, r.Root, "config", "user.name", "Test")
	gitTest(t, r.Root, "config", "user.email", "test@example.invalid")
	gitTest(t, r.Root, "add", ".graft.yaml")
	gitTest(t, r.Root, "commit", "-m", "fixture")
	head := gitTest(t, r.Root, "rev-parse", "HEAD")
	calls := 0
	r.GateCommitHead = func() (string, error) {
		calls++
		if calls == 1 {
			return head, nil
		}
		return "", nil
	}
	r.Stats = stats.NewRecorder(io.Discard)
	if err := r.Gate(t.Context()); err != nil {
		t.Fatalf("gate: %v", err)
	}
	if record := readGateRecord(t); record.Commit != "" {
		t.Fatalf("gate commit = %s; want empty after tree change", record.Commit)
	}
}

func TestGateCommitRemainsOnFailedGate(t *testing.T) {
	r := busyGateRunner(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	gitTest(t, r.Root, "config", "user.name", "Test")
	gitTest(t, r.Root, "config", "user.email", "test@example.invalid")
	gitTest(t, r.Root, "add", ".graft.yaml")
	gitTest(t, r.Root, "commit", "-m", "fixture")
	head := gitTest(t, r.Root, "rev-parse", "HEAD")
	r.Config.Gate[0].Argv = []string{"/bin/false"}
	r.GateCommitHead = func() (string, error) { return head, nil }
	r.Stats = stats.NewRecorder(io.Discard)
	if err := r.Gate(t.Context()); err == nil {
		t.Fatal("gate passed; want failure")
	}
	if record := readGateRecord(t); record.Commit != head || record.Exit == 0 {
		t.Fatalf("failed gate record = %+v; want commit %s and nonzero exit", record, head)
	}
}

func gitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s: %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}
