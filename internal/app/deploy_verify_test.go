package app

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
)

// Change the config at the point where Deploy waits for the target lock.
// Neither case needs a concurrent writer or a timing assumption.
func TestDeployFullConfigAfterWait(t *testing.T) {
	for _, change := range []string{"new commit", "restored work tree"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			git := func(args ...string) { gittest.Run(t, dir, args...) }
			git("init", "-q", "-b", "main")
			git("remote", "add", "origin", ".")
			const full = `schema: 1
version: {mode: none}
envs: {local: {}}
deploy:
  remote: origin
  targets:
    prod:
      env: local
      verify: full
      run: [touch, .git/shipped]
verify: {full: [unit]}
tasks: {unit: {run: [[false]]}}
`
			plain := strings.Replace(full, "      verify: full\n", "", 1)
			path := filepath.Join(dir, config.FileName)
			writeTestFile(t, filepath.Join(dir, "projectA"), t.Name())
			writeTestFile(t, path, plain)
			if change == "restored work tree" {
				writeTestFile(t, path, full)
			}
			git("add", ".")
			git("commit", "-qm", "PROJ-123")
			writeTestFile(t, path, plain)
			a := &App{Dir: dir, Stdout: io.Discard, Stderr: io.Discard}
			opt := DeployOptions{Target: "prod"}
			r, err := a.prepareDeploy(t.Context(), opt)
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, path, full)
			if change == "new commit" {
				git("commit", "-qam", "PROJ-123")
			}
			if err := a.deploy(t.Context(), r, opt); err == nil || !strings.Contains(err.Error(), "missing full passes on this tree for unit") {
				t.Errorf("expected the published config to require unit, got %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, ".git/shipped")); !os.IsNotExist(err) {
				t.Fatalf("script ran or marker unreadable: %v", err)
			}
		})
	}
}
