package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
