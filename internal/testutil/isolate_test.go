package testutil

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsolateUserTrapsRemoteCommands(t *testing.T) {
	restoreIsolated(t)
	home, cache, gocache := os.Getenv("HOME"), os.Getenv("XDG_CACHE_HOME"), goEnv(t, "GOCACHE")
	isolateUser(t)
	if os.Getenv("HOME") == home || !strings.HasPrefix(os.Getenv("XDG_CONFIG_HOME"), filepath.Dir(os.Getenv("HOME"))) {
		t.Errorf("HOME = %q, XDG_CONFIG_HOME = %q; want both fresh", os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"))
	}
	if os.Getenv("XDG_CACHE_HOME") == cache || !strings.HasPrefix(os.Getenv("XDG_CACHE_HOME"), filepath.Dir(os.Getenv("HOME"))) {
		t.Errorf("XDG_CACHE_HOME = %q; want a fresh cache", os.Getenv("XDG_CACHE_HOME"))
	}
	if out, err := exec.Command("go", "telemetry").Output(); err != nil || strings.TrimSpace(string(out)) != "off" {
		t.Errorf("go telemetry = %q, %v; want off in the test config", out, err)
	}
	if got := goEnv(t, "GOCACHE"); got != gocache {
		t.Errorf("GOCACHE = %q, want %q kept", got, gocache)
	}
	out, err := exec.Command("ssh", "projectA", "true").CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 255 || !strings.Contains(string(out), TrapMessage+"ssh") {
		t.Errorf("ssh = %v:\n%s\nwant the trap", err, out)
	}
	again, err := IsolateUser()
	if err != nil || os.Getenv("HOME") != filepath.Join(os.Getenv(userEnv), "home") || strings.Count(os.Getenv("PATH"), os.Getenv(trapEnv)) != 1 {
		t.Errorf("isolated again: HOME %q, PATH %q, %v; want it as it was", os.Getenv("HOME"), os.Getenv("PATH"), err)
	} else if err := again(); err != nil {
		t.Error(err)
	}
}

// TestIsolateUserLeavesTheRunOfGraft: a test graft runs must not report to the
// task it runs in. A child of a test keeps what the test gave it.
func TestIsolateUserLeavesTheRunOfGraft(t *testing.T) {
	restoreIsolated(t)
	run := []string{"GRAFT_CHILD_WAITS", "GRAFT_RUN_ID", "GRAFT_TEST_REPORT", "GRAFT_X_NEW"}
	for _, name := range append(run, "GRAFT_TEST_PG_DSN") {
		t.Setenv(name, "outer")
	}
	isolateUser(t)
	for _, name := range run {
		if value, ok := os.LookupEnv(name); ok {
			t.Errorf("%s = %q; want it gone", name, value)
		}
	}
	if got := os.Getenv("GRAFT_TEST_PG_DSN"); got != "outer" {
		t.Errorf("GRAFT_TEST_PG_DSN = %q; want it kept", got)
	}
	t.Setenv("GRAFT_X_NEW", "test")
	isolateUser(t)
	if got := os.Getenv("GRAFT_X_NEW"); got != "test" {
		t.Errorf("isolated again: GRAFT_X_NEW = %q; want the test's own", got)
	}
}

// restoreIsolated puts back after the test what IsolateUser changes, and lets
// it isolate a process that is isolated already.
func restoreIsolated(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "PATH", "GOCACHE", "GOMODCACHE", "GOPATH", "GOENV", "GOGC", "GOMEMLIMIT", "GORACE", trapEnv, userEnv} {
		t.Setenv(name, os.Getenv(name))
	}
	for _, entry := range os.Environ() {
		if name, value, _ := strings.Cut(entry, "="); strings.HasPrefix(name, "GRAFT_") {
			t.Setenv(name, value)
		}
	}
	if err := errors.Join(os.Unsetenv(trapEnv), os.Unsetenv(userEnv)); err != nil {
		t.Fatal(err)
	}
}

func isolateUser(t *testing.T) {
	t.Helper()
	cleanup, err := IsolateUser()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cleanup(); err != nil {
			t.Error(err)
		}
	})
}

func goEnv(t *testing.T, name string) string {
	t.Helper()
	out, err := exec.Command("go", "env", name).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}
