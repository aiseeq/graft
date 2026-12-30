package testutil

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const TrapMessage = "test isolation: no real "

const (
	trapEnv = "GRAFT_TEST_SSH_TRAP"
	userEnv = "GRAFT_TEST_USER"
)

var remoteCommands = []string{"ssh", "scp", "sftp"}

// TrapSSH puts a refusing ssh command first on PATH for tests that must keep
// the caller's HOME.
func TrapSSH(dir string) error { return trapCommands(dir, []string{"ssh"}) }

// TrapRemote puts refusing remote commands first on PATH. Tests that need one
// put their own fake first. A child process inherits the trap unchanged.
func TrapRemote(dir string) error { return trapCommands(dir, remoteCommands) }

func trapCommands(dir string, commands []string) error {
	if os.Getenv(trapEnv) != "" {
		return nil
	}
	trap := filepath.Join(dir, "trap")
	if err := os.MkdirAll(trap, 0o755); err != nil {
		return fmt.Errorf("trap directory: %w", err)
	}
	for _, name := range commands {
		script := "#!/bin/sh\necho \"" + TrapMessage + name + " from a test: put a fake " + name + " first on PATH ($*)\" >&2\nexit 255\n"
		if err := os.WriteFile(filepath.Join(trap, name), []byte(script), 0o755); err != nil {
			return fmt.Errorf("trap %s: %w", name, err)
		}
	}
	if err := os.Setenv("PATH", trap+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		return fmt.Errorf("trap on PATH: %w", err)
	}
	return os.Setenv(trapEnv, trap)
}

// IsolateUser gives tests a private HOME, config and cache, takes them out of
// the run of a graft that started them and traps remote commands. Go caches
// and settings are pinned before HOME changes. The returned function removes
// the private directory; children inherit it.
func IsolateUser() (func() error, error) {
	if os.Getenv(userEnv) != "" {
		return func() error { return nil }, nil
	}
	if err := leaveRun(); err != nil {
		return nil, err
	}
	if err := pinGo(); err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp("", "graft-test-user-")
	if err != nil {
		return nil, fmt.Errorf("test user directory: %w", err)
	}
	cleanup := func() error { return os.RemoveAll(root) }
	fail := func(err error) (func() error, error) { return nil, errors.Join(err, cleanup()) }
	for name, dir := range map[string]string{
		"HOME":            filepath.Join(root, "home"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"),
		"XDG_CACHE_HOME":  filepath.Join(root, "cache"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fail(fmt.Errorf("test %s: %w", name, err))
		}
		if err := os.Setenv(name, dir); err != nil {
			return fail(fmt.Errorf("test %s: %w", name, err))
		}
	}
	// go turns telemetry on in a fresh config directory and may leave a
	// child writing there after the command, racing the directory's removal.
	mode := filepath.Join(root, "config", "go", "telemetry", "mode")
	if err := os.MkdirAll(filepath.Dir(mode), 0o700); err != nil {
		return fail(fmt.Errorf("test go telemetry: %w", err))
	}
	if err := os.WriteFile(mode, []byte("off\n"), 0o600); err != nil {
		return fail(fmt.Errorf("test go telemetry: %w", err))
	}
	if err := ShortSwapWindow(filepath.Join(root, "config")); err != nil {
		return fail(err)
	}
	if err := quickRaceExit(); err != nil {
		return fail(err)
	}
	if err := SpareGC(); err != nil {
		return fail(err)
	}
	if err := TrapRemote(root); err != nil {
		return fail(err)
	}
	if err := os.Setenv(userEnv, root); err != nil {
		return fail(err)
	}
	return cleanup, nil
}

// leaveRun unsets the variables graft gives the steps of a task: with them a
// graft under test reports its waits to the task the tests run in.
func leaveRun() error {
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !RunVariable(name) {
			continue
		}
		if err := os.Unsetenv(name); err != nil {
			return fmt.Errorf("leave the run of graft: %w", err)
		}
	}
	return nil
}

// RunVariable tells whether tests must not inherit the variable from a graft
// that runs them. It goes by the prefix, so that a new one needs no change
// here; GRAFT_TEST_* are the tests' own but for the report file of a step.
func RunVariable(name string) bool {
	return name == "GRAFT_TEST_REPORT" || strings.HasPrefix(name, "GRAFT_") && !strings.HasPrefix(name, "GRAFT_TEST_")
}

func pinGo() error {
	names := []string{"GOCACHE", "GOMODCACHE", "GOPATH", "GOENV"}
	out, err := exec.Command("go", append([]string{"env", "-json"}, names...)...).Output()
	if errors.Is(err, exec.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("go env: %w", err)
	}
	values := map[string]string{}
	if err := json.Unmarshal(out, &values); err != nil {
		return fmt.Errorf("go env: %w", err)
	}
	for _, name := range names {
		if err := os.Setenv(name, values[name]); err != nil {
			return fmt.Errorf("pin %s: %w", name, err)
		}
	}
	return nil
}

// ShortSwapWindow makes the load check of a test whose config directory is
// dir watch the swap for 20 ms and not the 1 s of the default limits, which
// all stay as they are.
func ShortSwapWindow(dir string) error {
	path := filepath.Join(dir, "akit", "pressure.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("test pressure limits: %w", err)
	}
	if err := os.WriteFile(path, []byte("swap_window: 20ms\n"), 0o600); err != nil {
		return fmt.Errorf("test pressure limits: %w", err)
	}
	return nil
}

// quickRaceExit is for a test binary that is also the reaper of the commands
// under test: built with -race it sleeps atexit_sleep_ms, 1s by default,
// before it exits with status 0. graft itself is not built with -race. The
// runtime read GORACE before main, so this process keeps its own value.
func quickRaceExit() error {
	return os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
}
