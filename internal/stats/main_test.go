package stats

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	cache, err := os.MkdirTemp("", "graft-stats-test-cache-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "stats test cache:", err)
		os.Exit(1)
	}
	for _, name := range []string{"XDG_CACHE_HOME", "LOCALAPPDATA"} {
		if err := os.Setenv(name, filepath.Clean(cache)); err != nil {
			fmt.Fprintln(os.Stderr, "stats test cache:", err)
			_ = os.RemoveAll(cache)
			os.Exit(1)
		}
	}
	indexDir := filepath.Join(cache, "graft", "gate-index")
	if err := os.MkdirAll(indexDir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "stats test gate index cache:", err)
		_ = os.RemoveAll(cache)
		os.Exit(1)
	}
	if err := os.Setenv("GRAFT_GATE_INDEX_DIR", indexDir); err != nil {
		fmt.Fprintln(os.Stderr, "stats test cache:", err)
		_ = os.RemoveAll(cache)
		os.Exit(1)
	}
	code := m.Run()
	if err := os.RemoveAll(cache); err != nil {
		fmt.Fprintln(os.Stderr, "remove stats test cache:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// buildMissingGateIndex is the gate index of file, built and saved when it is
// missing, as the recovery after a gate builds it: quiet on a fallback.
func buildMissingGateIndex(file gateFile) (*gateFileIndex, bool) {
	return getGateIndexWithFallback(file, true, gateIndexFallbackQuiet)
}
