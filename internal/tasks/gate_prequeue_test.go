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
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

func preQueueRunner(t *testing.T) *Runner {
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

func TestGatePreQueueTimeIsSeparateFromAdmissionWait(t *testing.T) {
	r := preQueueRunner(t)
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		// The gaps are wide so that sleep overshoot on a busy machine stays
		// inside the bounds while each mutant (wait counted twice, end taken
		// after admission) still lands outside them.
		time.Sleep(100 * time.Millisecond) // Before joining the queue.
		time.Sleep(400 * time.Millisecond) // A preliminary check already in wait_s.
		r.Waited("load-check", 400*time.Millisecond)
		queueAt := time.Now()
		time.Sleep(600 * time.Millisecond) // After joining the queue.
		return loadgate.Admission{QueueAt: queueAt}, func() error { return nil }, nil
	}
	if err := r.Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v", err)
	}
	gate := readGateRecord(t)
	if gate.PreQueueS == nil || *gate.PreQueueS < 0.09 || *gate.PreQueueS > 0.45 {
		t.Errorf("pre_queue_s = %v, want only the pre-queue delay (~0.1s)", gate.PreQueueS)
	}
	if gate.WaitS < 0.38 || gate.WaitS > 0.5 || gate.WaitWhy["load-check"] < 0.38 {
		t.Errorf("wait fields should contain only load-check: wait_s=%v wait_why=%v", gate.WaitS, gate.WaitWhy)
	}
}

func TestSplitGatePreQueueIsRecordedOnGateFrame(t *testing.T) {
	r := preQueueRunner(t)
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		time.Sleep(40 * time.Millisecond)
		return loadgate.Admission{QueueAt: time.Now()}, func() error { return nil }, nil
	}
	gateFrame := r.begin(context.Background(), stats.GateTask)
	stepFrame := r.begin(context.Background(), "projectA/PROJ-123")
	if err := r.enterSplit(stepFrame.ctx, stepFrame.task, "", "", false); err != nil {
		t.Fatalf("split step admission: %v", err)
	}
	if err := r.splitLeave(); err != nil {
		t.Fatal(err)
	}
	r.splitLeave = nil
	r.end(stepFrame, nil)
	r.end(gateFrame, nil)
	gate := readGateRecord(t)
	if gate.PreQueueS == nil || *gate.PreQueueS < 0.02 {
		t.Errorf("split gate pre_queue_s = %v, want a positive value", gate.PreQueueS)
	}
}

func TestGatePreQueueKeepsFirstHeavyAdmission(t *testing.T) {
	r := preQueueRunner(t)
	calls := 0
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		calls++
		if calls == 1 {
			time.Sleep(70 * time.Millisecond)
		} else {
			time.Sleep(600 * time.Millisecond)
		}
		return loadgate.Admission{QueueAt: time.Now()}, func() error { return nil }, nil
	}
	gateFrame := r.begin(context.Background(), stats.GateTask)
	leave, err := r.enterHeavy(gateFrame.ctx, stats.GateTask, "", "")
	if err != nil {
		t.Fatalf("first admission: %v", err)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	leave, err = r.enterHeavy(gateFrame.ctx, "projectA/PROJ-123", "", "")
	if err != nil {
		t.Fatalf("second admission: %v", err)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	r.end(gateFrame, nil)
	gate := readGateRecord(t)
	if gate.PreQueueS == nil || *gate.PreQueueS < 0.04 || *gate.PreQueueS > 0.45 {
		t.Errorf("pre_queue_s = %v, want first admission (~0.07s), not second", gate.PreQueueS)
	}
}
