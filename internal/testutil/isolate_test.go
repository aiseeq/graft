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
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "PATH", "GOCACHE", "GOMODCACHE", "GOPATH", "GOENV", "GOGC", "GOMEMLIMIT", trapEnv, userEnv} {
		t.Setenv(name, os.Getenv(name))
	}
	if err := errors.Join(os.Unsetenv(trapEnv), os.Unsetenv(userEnv)); err != nil {
		t.Fatal(err)
	}
	home, cache, gocache := os.Getenv("HOME"), os.Getenv("XDG_CACHE_HOME"), goEnv(t, "GOCACHE")
	cleanup, err := IsolateUser()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cleanup(); err != nil {
			t.Error(err)
		}
	})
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

func goEnv(t *testing.T, name string) string {
	t.Helper()
	out, err := exec.Command("go", "env", name).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}
