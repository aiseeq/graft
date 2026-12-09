package testutil

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestIsolateUserTrapsRemoteCommands: after IsolateUser, HOME and
// XDG_CONFIG_HOME are fresh, ssh refuses with 255 and rsync stays real;
// the go caches are the ones before.
func TestIsolateUserTrapsRemoteCommands(t *testing.T) {
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "PATH", "GOCACHE", "GOMODCACHE", "GOPATH", "GOENV", trapEnv, userEnv} {
		t.Setenv(name, os.Getenv(name))
	}
	if err := errors.Join(os.Unsetenv(trapEnv), os.Unsetenv(userEnv)); err != nil {
		t.Fatal(err)
	}
	home, gocache := os.Getenv("HOME"), goEnv(t, "GOCACHE")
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
	if got := goEnv(t, "GOCACHE"); got != gocache {
		t.Errorf("GOCACHE = %q, want %q kept", got, gocache)
	}
	out, err := exec.Command("ssh", "pc", "true").CombinedOutput()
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
	if rsync, err := exec.LookPath("rsync"); err == nil && strings.HasPrefix(rsync, filepath.Dir(os.Getenv("HOME"))) {
		t.Errorf("rsync = %s, want the real one", rsync)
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
