package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

// TestMain makes the test binary a subreaper on Linux and gives the tests a
// cache directory of their own: a Runner makes a golangci-lint cache for each
// work tree it runs a step in, and the tests' temporary trees would leave
// theirs in the user's cache. A private home and trapped remote commands
// keep installs and deploys in these tests off the machine's hosts.
func TestMain(m *testing.M) {
	if err := gittest.IsolateTestProcess(); err != nil {
		fmt.Fprintln(os.Stderr, "isolate tasks test git environment:", err)
		os.Exit(1)
	}
	if err := akitproc.BecomeChildSubreaper(); err != nil {
		panic(err)
	}
	user, err := testutil.IsolateUser()
	if err != nil {
		fmt.Fprintln(os.Stderr, "isolate tasks test user:", err)
		os.Exit(1)
	}

	// Each command a Runner starts has this test binary for its reaper. Built
	// with -race it would sleep atexit_sleep_ms, 1s by default, on its exit.
	// The runtime read GORACE before main: this process keeps its own value.
	if err := os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0")); err != nil {
		fmt.Fprintln(os.Stderr, "tasks test race options:", err)
		_ = user()
		os.Exit(1)
	}
	if err := shortSwapWindow(os.Getenv("XDG_CONFIG_HOME")); err != nil {
		fmt.Fprintln(os.Stderr, "tasks test pressure limits:", err)
		_ = user()
		os.Exit(1)
	}

	cache, err := os.MkdirTemp("", "graft-tasks-cache-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "tasks test cache:", err)
		_ = user()
		os.Exit(1)
	}
	for _, name := range []string{"XDG_CACHE_HOME", "LOCALAPPDATA"} {
		if err := os.Setenv(name, filepath.Clean(cache)); err != nil {
			fmt.Fprintln(os.Stderr, "tasks test cache:", err)
			os.RemoveAll(cache)
			_ = user()
			os.Exit(1)
		}
	}
	// akit's modes of the machine (quiet, rush) must not reach the tests.
	if err := os.Setenv("XDG_STATE_HOME", filepath.Join(cache, "state")); err != nil {
		fmt.Fprintln(os.Stderr, "tasks test state:", err)
		_ = os.RemoveAll(cache)
		_ = user()
		os.Exit(1)
	}
	indexDir := filepath.Join(cache, "graft", "gate-index")
	if err := os.MkdirAll(indexDir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "tasks test gate index cache:", err)
		_ = os.RemoveAll(cache)
		_ = user()
		os.Exit(1)
	}
	if err := os.Setenv("GRAFT_GATE_INDEX_DIR", indexDir); err != nil {
		fmt.Fprintln(os.Stderr, "tasks test gate index cache:", err)
		_ = os.RemoveAll(cache)
		_ = user()
		os.Exit(1)
	}
	code := m.Run()
	if err := errors.Join(os.RemoveAll(cache), user()); err != nil {
		fmt.Fprintln(os.Stderr, "remove tasks test cache:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// shortSwapWindow makes the load check of a test under the config directory
// dir watch the swap for 20 ms and not the 1 s of the default limits, which
// all stay as they are. Limits already there are of the test that started
// this process: they stay too.
func shortSwapWindow(dir string) error {
	path := filepath.Join(dir, "akit", "pressure.yaml")
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("swap_window: 20ms\n"), 0o600)
}
