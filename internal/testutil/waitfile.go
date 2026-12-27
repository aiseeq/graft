package testutil

import (
	"os"
	"strings"
	"testing"
	"time"
)

// WaitFile returns the trimmed content of path once it is not empty.
func WaitFile(t *testing.T, path string) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return strings.TrimSpace(string(data))
		}
	}
	t.Fatalf("%s stays empty", path)
	return ""
}
