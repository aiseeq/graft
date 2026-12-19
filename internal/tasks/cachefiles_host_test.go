package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// TestCacheFilesOnHost: a task whose cache.files are of the tree goes to the
// host, and its step starts there only over the same files: one that differs,
// is missing or is there alone sends the step back here, unstarted.
func TestCacheFilesOnHost(t *testing.T) {
	for name, c := range map[string]struct {
		change, file string
	}{
		"the same":           {change: "true"},
		"another content":    {"echo v2 > lib/pkgs/.lock", "lib/pkgs/.lock"},
		"missing there":      {"rm -r lib/pkgs", "lib/pkgs/.lock"},
		"a link to nothing":  {"rm .env && ln -s nowhere .env", ".env"},
		"there and not here": {"echo x > 'no such'", "no such"},
	} {
		t.Run(name, func(t *testing.T) {
			p, cfg := jestProject(t, jestPass, jestPass)
			writeTestFile(t, filepath.Join(p.root, ".env"), "KEY=1\n")
			writeTestFile(t, filepath.Join(p.root, "lib", "pkgs", ".lock"), "v1\n")
			cfg.Tasks["jest"].Cache = &config.TaskCache{Files: []string{"lib/pkgs/.lock", ".env", "no such", "no/such"}}
			p.elsewhere(t, c.change)
			for i := 1; i <= 2; i++ {
				// Another tree, so the pass of the first run is not taken.
				writeTestFile(t, filepath.Join(p.root, "run.txt"), strings.Repeat("x", i))
				stdout, stderr, err := p.runJest(t, cfg)
				want, admitted := "ran-there\n", 0
				if c.file != "" {
					want, admitted = "ran-here\n", i
				}
				if err != nil || stdout != want || p.admitted != admitted || p.callCount(t) != i {
					t.Fatalf("run %d: error %v, output %q, sent %d times, admitted here %d; want %q\n%s", i, err, stdout, p.callCount(t), p.admitted, want, stderr)
				}
				if why := c.file + " (cache.files) there is not the one here, running here"; c.file != "" && (!strings.Contains(stderr, why) || strings.Contains(stderr, "not used")) {
					t.Errorf("no line with %q:\n%s", why, stderr)
				}
			}
		})
	}
}

// TestCacheFilesOutsideTheTreeStayHere: the host gets only the tree, so a
// file beside it, named or reached by a link, keeps the task here at once.
func TestCacheFilesOutsideTheTreeStayHere(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "models")
	writeTestFile(t, outside, "a\n")
	for name, file := range map[string]string{"absolute": outside, "above": "../models", "home": "~/models", "link": "pkgs/models", "missing by a link": "pkgs/none", "missing above": "../no/such"} {
		t.Run(name, func(t *testing.T) {
			p, cfg := jestProject(t, "exit 9", jestPass)
			if err := os.Symlink(filepath.Dir(outside), filepath.Join(p.root, "pkgs")); err != nil {
				t.Fatal(err)
			}
			cfg.Tasks["jest"].Cache = &config.TaskCache{Files: []string{"app/jest.sh", file}}
			if _, stderr, err := p.runJest(t, cfg); err != nil || p.callCount(t) != 0 || !strings.Contains(stderr, "the task reads "+file+" (cache.files), which the host does not have") {
				t.Fatalf("error %v, sent %d times\n%s", err, p.callCount(t), stderr)
			}
		})
	}
}
