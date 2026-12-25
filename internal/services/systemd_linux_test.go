package services

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

// reportEvery sets how often a start that waits says so.
func reportEvery(t *testing.T, interval time.Duration) {
	t.Helper()
	old := startReport
	startReport = interval
	t.Cleanup(func() { startReport = old })
}

func TestStartUnitWaitsPastReportInterval(t *testing.T) {
	reportEvery(t, 20*time.Millisecond)
	dir := fakeSystemctl(t, "delayed")
	var log strings.Builder
	m := &Manager{Log: &log}
	s := &config.Service{SystemdUnit: "graft-test.service"}

	if err := m.startUnit(t.Context(), "svc", s, true); err != nil {
		t.Fatalf("startUnit: %v", err)
	}
	if got := log.String(); !strings.Contains(got, "waiting for service readiness") {
		t.Fatalf("log = %q, want readiness wait message", got)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "checks")); err != nil || strings.TrimSpace(string(got)) != "3" {
		t.Fatalf("readiness checks = %q, %v; want 3 checks through active state", got, err)
	}
}

// A unit that is active is not ready until its address listens, however many
// report intervals that takes.
func TestStartUnitWaitsForAddressPastReportInterval(t *testing.T) {
	reportEvery(t, 20*time.Millisecond)
	fakeSystemctl(t, "delayed")
	reservation, err := testutil.ReserveRefusedTCPAddr()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reservation.Close() })
	addr := reservation.Addr()
	said := make(chan struct{})
	log := &markLog{mark: "last check: not listening on " + addr, seen: said}
	m := New(t.TempDir(), &config.Config{}, nil, log)
	s := &config.Service{SystemdUnit: "graft-test.service", Addr: addr}
	result := make(chan error, 1)
	go func() { result <- m.startUnit(t.Context(), "svc", s, true) }()
	select {
	case <-said:
	case err := <-result:
		t.Fatalf("startUnit ended before the address listened: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("startUnit did not say what it waits for")
	}
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("startUnit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("startUnit did not see the address listen")
	}
}

// markLog closes seen at the first write that holds mark.
type markLog struct {
	mark string
	seen chan struct{}
	done bool
}

func (l *markLog) Write(p []byte) (int, error) {
	if !l.done && strings.Contains(string(p), l.mark) {
		l.done = true
		close(l.seen)
	}
	return len(p), nil
}

func TestStartUnitFailsAsSoonAsUnitFails(t *testing.T) {
	fakeSystemctl(t, "failed")
	m := &Manager{Log: io.Discard}
	s := &config.Service{SystemdUnit: "graft-test.service"}
	started := time.Now()

	err := m.startUnit(t.Context(), "svc", s, true)
	if err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("startUnit error = %v, want failed unit", err)
	}
	if elapsed := time.Since(started); elapsed >= 500*time.Millisecond {
		t.Fatalf("startUnit waited %s after unit failed", elapsed)
	}
}

func TestStartUnitStopsWaitingWhenContextIsCanceled(t *testing.T) {
	reportEvery(t, 20*time.Millisecond)
	dir := fakeSystemctl(t, "activating")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := &Manager{Log: io.Discard}
	s := &config.Service{SystemdUnit: "graft-test.service"}
	result := make(chan error, 1)
	go func() { result <- m.startUnit(ctx, "svc", s, true) }()

	checks := filepath.Join(dir, "checks")
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(checks); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("systemctl readiness check did not run")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Fatalf("startUnit error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("startUnit did not stop after context cancellation")
	}
}

// A unit that runs stays up when its build fails.
func TestRestartKeepsUnitWhenBuildFails(t *testing.T) {
	dir, root := fakeSystemctl(t, "delayed"), t.TempDir()
	writeServiceFile(t, filepath.Join(dir, "started"), "")
	writeServiceFile(t, filepath.Join(dir, "checks"), "3\n")
	writeServiceFile(t, filepath.Join(root, ".graft.yaml"),
		"schema: 1\nversion: {mode: none}\ntasks:\n  build:\n    run: [{sh: 'exit 3'}]\nservices:\n  svc: {systemd_unit: graft-test.service, build: build}\n")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := tasks.NewRunner(root, cfg, io.Discard, io.Discard)
	r.LockDir = t.TempDir()
	var log strings.Builder
	err = New(root, cfg, r, &log).Restart(t.Context(), "svc")
	if err == nil || !strings.Contains(err.Error(), "svc: build: ") {
		t.Errorf("restart = %v, want the failed build", err)
	}
	if calls, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || strings.Contains(string(calls), "stop") {
		t.Errorf("systemctl got %q, %v; want no stop\n%s", calls, err, log.String())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

func fakeSystemctl(t *testing.T, mode string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo "$2" >> "$GRAFT_FAKE_SYSTEMCTL_DIR/calls"
case "$2" in
start)
  : > "$GRAFT_FAKE_SYSTEMCTL_DIR/started"
  ;;
show)
  if [ "$3" = "--property=NeedDaemonReload" ]; then
    printf 'NeedDaemonReload=no\n'
  elif [ ! -f "$GRAFT_FAKE_SYSTEMCTL_DIR/started" ]; then
    printf 'MainPID=0\nActiveState=inactive\n'
  else
    n=0
    if [ -f "$GRAFT_FAKE_SYSTEMCTL_DIR/checks" ]; then
      read n < "$GRAFT_FAKE_SYSTEMCTL_DIR/checks"
    fi
    n=$((n + 1))
    printf '%s\n' "$n" > "$GRAFT_FAKE_SYSTEMCTL_DIR/checks"
    state=activating
    case "$GRAFT_FAKE_SYSTEMCTL_MODE" in
    delayed) [ "$n" -ge 3 ] && state=active ;;
    failed) state=failed ;;
    esac
    printf 'MainPID=123\nActiveState=%s\n' "$state"
  fi
  ;;
esac
`
	path := filepath.Join(bin, "systemctl")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_FAKE_SYSTEMCTL_DIR", dir)
	t.Setenv("GRAFT_FAKE_SYSTEMCTL_MODE", mode)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}
