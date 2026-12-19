package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
)

// TestDailySweepSaysNothingOutsideGit: exec runs outside git too, and there
// is no project to sweep there; a config that cannot be read is still told.
func TestDailySweepSaysNothingOutsideGit(t *testing.T) {
	var stderr strings.Builder
	(&App{Dir: t.TempDir(), Stderr: &stderr}).DailySweep(context.Background())
	if stderr.String() != "" {
		t.Errorf("outside git the sweep says %q", stderr.String())
	}

	repo := t.TempDir()
	gittest.Run(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, ".graft.yaml"), []byte("tasks: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	(&App{Dir: repo, Stderr: &stderr}).DailySweep(context.Background())
	if !strings.Contains(stderr.String(), "sweep: ") {
		t.Errorf("a broken config is not told: %q", stderr.String())
	}
}
