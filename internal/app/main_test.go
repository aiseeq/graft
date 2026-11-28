package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
)

func TestMain(m *testing.M) {
	if err := gittest.IsolateTestProcess(); err != nil {
		fmt.Fprintln(os.Stderr, "isolate app test git environment:", err)
		os.Exit(1)
	}
	cache, err := os.MkdirTemp("", "graft-app-cache-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "app test cache:", err)
		os.Exit(1)
	}
	for _, name := range []string{"XDG_CACHE_HOME", "LOCALAPPDATA"} {
		if err := os.Setenv(name, cache); err != nil {
			fmt.Fprintln(os.Stderr, "app test cache:", err)
			_ = os.RemoveAll(cache)
			os.Exit(1)
		}
	}
	indexDir := filepath.Join(cache, "graft", "gate-index")
	if err := os.MkdirAll(indexDir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "app test gate index cache:", err)
		_ = os.RemoveAll(cache)
		os.Exit(1)
	}
	if err := os.Setenv("GRAFT_GATE_INDEX_DIR", indexDir); err != nil {
		fmt.Fprintln(os.Stderr, "app test cache:", err)
		_ = os.RemoveAll(cache)
		os.Exit(1)
	}
	code := m.Run()
	if err := os.RemoveAll(cache); err != nil {
		fmt.Fprintln(os.Stderr, "remove app test cache:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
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
