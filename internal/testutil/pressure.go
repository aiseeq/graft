package testutil

import (
	"fmt"
	"os"
	"path/filepath"
)

// QuickSwapWindow keeps the pressure checks in tests and shortens only the
// time they watch the swap: without this file in a config directory every
// check waits akit's default second, even with no swap to measure.
func QuickSwapWindow(configHome string) error {
	dir := filepath.Join(configHome, "akit")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("test pressure directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pressure.yaml"), []byte("swap_window: 10ms\n"), 0o600); err != nil {
		return fmt.Errorf("test pressure limits: %w", err)
	}
	return nil
}
