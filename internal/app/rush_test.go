package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// Keep the cold sampling window inside the deadlines of gate concurrency tests.
func shortGateWindow(t *testing.T) string {
	t.Helper()
	cfgHome := quietConfigHome(t)
	if err := os.Mkdir(filepath.Join(cfgHome, "graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgHome, "graft", "config.yaml"), []byte("load: {settle: 10ms, interval: 10ms, poll: 20ms}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgHome
}

func TestRushGateContinuesUnderCommitLock(t *testing.T) {
	trimProc(t, 0, 0)
	serveTrimDisk(t, 0)
	pressureDir := filepath.Join(shortGateWindow(t), "akit")
	if err := os.Mkdir(pressureDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pressureDir, "pressure.yaml"), []byte("runnable: 22\nswap_window: 20ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(loadgate.RootEnv, "")
	t.Setenv(loadgate.EnvPriority, "")
	t.Setenv(tasks.AdmittedEnv, "")

	base := t.TempDir()
	own, foreign := filepath.Join(base, "projectA"), filepath.Join(base, "projectB")
	tasksDir := filepath.Join(own, "docs", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const stamp = "20260101-1000"
	ticket := filepath.Join(tasksDir, stamp+"-HIGH-ARCH-proj-123.md")
	if err := os.WriteFile(ticket, []byte("# PROJ-123\n\nСтатус: в работе\n## Журнал\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, own, "init", "-q")
	gittest.Run(t, foreign, "init", "-q")
	cfgFile := filepath.Join(foreign, ".graft.yaml")
	if err := os.WriteFile(cfgFile, []byte("schema: 1\nversion: {mode: none, reason: synthetic project}\ngate: [[touch, gate-ran]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	a := &App{Dir: foreign, Stdout: &output, Stderr: &output}
	repo, cfg, err := a.open()
	if err != nil {
		t.Fatal(err)
	}
	rushPath, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	path := commitLock(repo, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err = a.withLock(ctx, path, cfg, "graft commit", func() error {
		if err := pressure.SetRush(rushPath, pressure.Rush{Project: own, Ticket: "proj-123", TicketStamp: stamp, Since: time.Now()}); err != nil {
			return err
		}
		return a.runner(repo, cfg).Gate(ctx)
	})
	if holders, lockErr := lock.Holders(path); lockErr != nil || len(holders) != 0 {
		t.Errorf("commit lock after the gate: holders %v, error %v", holders, lockErr)
	}
	if err != nil || strings.Contains(output.String(), "waits for the end of rush") {
		t.Fatalf("gate under commit lock: %v\n%s", err, &output)
	}
	if _, err := os.Stat(filepath.Join(foreign, "gate-ran")); err != nil {
		t.Fatalf("gate step did not complete: %v\n%s", err, &output)
	}
}
