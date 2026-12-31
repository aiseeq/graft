package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

func TestMain(m *testing.M) {
	testutil.SplitTests(3)
	if err := gittest.IsolateTestProcess(); err != nil {
		fmt.Fprintln(os.Stderr, "isolate app test git environment:", err)
		os.Exit(1)
	}
	user, err := testutil.IsolateUser()
	if err != nil {
		fmt.Fprintln(os.Stderr, "isolate app test user:", err)
		os.Exit(1)
	}
	cache, err := os.MkdirTemp("", "graft-app-cache-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "app test cache:", err)
		_ = user()
		os.Exit(1)
	}
	for _, name := range []string{"XDG_CACHE_HOME", "LOCALAPPDATA"} {
		if err := os.Setenv(name, cache); err != nil {
			fmt.Fprintln(os.Stderr, "app test cache:", err)
			_ = os.RemoveAll(cache)
			_ = user()
			os.Exit(1)
		}
	}
	// akit's modes of the machine (quiet, rush) must not reach the tests.
	if err := os.Setenv("XDG_STATE_HOME", filepath.Join(cache, "state")); err != nil {
		fmt.Fprintln(os.Stderr, "app test state:", err)
		_ = os.RemoveAll(cache)
		_ = user()
		os.Exit(1)
	}
	indexDir := filepath.Join(cache, "graft", "gate-index")
	if err := os.MkdirAll(indexDir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "app test gate index cache:", err)
		_ = os.RemoveAll(cache)
		_ = user()
		os.Exit(1)
	}
	if err := os.Setenv("GRAFT_GATE_INDEX_DIR", indexDir); err != nil {
		fmt.Fprintln(os.Stderr, "app test cache:", err)
		_ = os.RemoveAll(cache)
		_ = user()
		os.Exit(1)
	}
	// A test that runs this binary again hands it its own config: keep it.
	if err := writeTestLoadConfigOnce(os.Getenv("XDG_CONFIG_HOME")); err != nil {
		fmt.Fprintln(os.Stderr, "app test load window:", err)
		_ = os.RemoveAll(cache)
		_ = user()
		os.Exit(1)
	}
	code := m.Run()
	if err := errors.Join(os.RemoveAll(cache), user()); err != nil {
		fmt.Fprintln(os.Stderr, "remove app test cache:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// testLoadConfig keeps heavy admission in these tests and shortens only the
// time it samples the machine: with the default load.settle each cold gate
// waited 10 seconds.
const testLoadConfig = "load: {settle: 10ms, interval: 10ms, poll: 20ms}\n"

// writeTestLoadConfig writes testLoadConfig as graft's config in a user
// config directory, a short swap window beside it.
func writeTestLoadConfig(configHome string) error {
	dir := filepath.Join(configHome, "graft")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("test config directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(testLoadConfig), 0o600); err != nil {
		return fmt.Errorf("test load config: %w", err)
	}
	return testutil.QuickSwapWindow(configHome)
}

func writeTestLoadConfigOnce(configHome string) error {
	_, err := os.Lstat(filepath.Join(configHome, "graft", "config.yaml"))
	if errors.Is(err, fs.ErrNotExist) {
		return writeTestLoadConfig(configHome)
	}
	return err
}

func TestLoadConfigOfAParentTestIsKept(t *testing.T) {
	home := t.TempDir()
	if err := writeTestLoadConfigOnce(home); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "graft", "config.yaml")
	if data, err := os.ReadFile(path); err != nil || string(data) != testLoadConfig {
		t.Fatalf("config = %q, %v", data, err)
	}
	if err := os.WriteFile(path, []byte("modules: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeTestLoadConfigOnce(home); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "modules: {}\n" {
		t.Errorf("the parent's config = %q, %v", data, err)
	}
}

func TestGateIndexCacheIsIsolated(t *testing.T) {
	cache := os.Getenv("XDG_CACHE_HOME")
	indexDir := os.Getenv("GRAFT_GATE_INDEX_DIR")
	if !strings.HasPrefix(filepath.Base(cache), "graft-app-cache-") || !strings.HasPrefix(indexDir, filepath.Join(cache, "graft")+string(filepath.Separator)) {
		t.Fatalf("gate index cache is not isolated: cache=%q index=%q", cache, indexDir)
	}
	info, err := os.Stat(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("gate index cache mode is %v, want private directory 0700", info.Mode())
	}
}

// TestRushStateIsIsolated: the rush mode of the machine does not reach these
// tests.
func TestRushStateIsIsolated(t *testing.T) {
	state, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	if cache := os.Getenv("XDG_CACHE_HOME"); !strings.HasPrefix(state, cache+string(filepath.Separator)) {
		t.Fatalf("rush mode state %s is not under the tests' own %s", state, cache)
	}
}
