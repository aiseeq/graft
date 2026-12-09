package testutil

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// TrapMessage starts what a trapped remote command says.
const TrapMessage = "test isolation: no real "

// trapEnv and userEnv mark a process isolated already: a test binary run
// again as a child of a test keeps what its parent set, the fakes the
// test put first on PATH too.
const (
	trapEnv = "GRAFT_TEST_SSH_TRAP"
	userEnv = "GRAFT_TEST_USER"
)

// remoteCommands are the programs that reach another machine by the
// user's own configuration (~/.ssh/config, a host of ~/.config/graft).
// rsync reaches one only through ssh: it stays real for the tests that
// copy through a fake ssh.
var remoteCommands = []string{"ssh", "scp", "sftp"}

// TrapRemote puts first on PATH a directory under dir whose ssh, scp and
// sftp refuse loudly and exit 255, as ssh does when it cannot connect. A
// test that needs one puts its own fake before it on PATH. In a process
// that inherited the trap it does nothing.
func TrapRemote(dir string) error {
	if os.Getenv(trapEnv) != "" {
		return nil
	}
	trap := filepath.Join(dir, "trap")
	if err := os.MkdirAll(trap, 0o755); err != nil {
		return fmt.Errorf("trap directory: %w", err)
	}
	for _, name := range remoteCommands {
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

// IsolateUser keeps the tests of a package that reaches an install or a
// deploy away from the user's own configuration and hosts: HOME and
// XDG_CONFIG_HOME become fresh directories, and PATH starts with the trap
// of TrapRemote, so a test without its own config or fake cannot reach a
// host of the machine's config. Go keeps the user's caches and settings:
// GOCACHE, GOMODCACHE, GOPATH and GOENV are pinned first. The returned
// function removes the directories. In a process that inherited the
// isolation it does nothing.
func IsolateUser() (func() error, error) {
	if os.Getenv(userEnv) != "" {
		return func() error { return nil }, nil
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
	home, config := filepath.Join(root, "home"), filepath.Join(root, "config")
	for name, dir := range map[string]string{"HOME": home, "XDG_CONFIG_HOME": config} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fail(fmt.Errorf("test %s: %w", name, err))
		}
		if err := os.Setenv(name, dir); err != nil {
			return fail(fmt.Errorf("test %s: %w", name, err))
		}
	}
	if err := TrapRemote(root); err != nil {
		return fail(err)
	}
	if err := os.Setenv(userEnv, root); err != nil {
		return fail(err)
	}
	return cleanup, nil
}

// pinGo sets the go variables that follow HOME and XDG_CONFIG_HOME to what
// they are now. Without go on PATH there is nothing to pin.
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
