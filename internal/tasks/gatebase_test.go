package tasks

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// A check that does not name the base gives the same result whatever the base:
// the trunk moving, a merge and the install after it must not rerun it. One
// that names it, itself or through a dep, an inner task or cache.env, compares
// against it. A new graft reruns neither.
func TestGateBaseChangesCachedTaskKey(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = root
		drop, err := gitx.LocalEnvVars()
		if err != nil {
			t.Fatal(err)
		}
		c.Env = gitx.Without(os.Environ(), drop)
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
	}
	run("init", "-q")
	run("config", "user.name", "Synthetic")
	run("config", "user.email", "synthetic@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "synthetic")
	cfg, err := config.Parse([]byte(`schema: 1
version: {mode: none, reason: synthetic}
tasks:
  plain:
    cache: tree
    run: [[true]]
  named:
    cache: tree
    run: [{sh: 'git diff --quiet "$GRAFT_GATE_BASE"'}]
  dep:
    cache: tree
    deps: [named]
    run: [[true]]
  inner:
    cache: tree
    run: [{task: named}]
  script:
    cache: {env: [GRAFT_GATE_BASE]}
    run: [[sh, check.sh]]
`))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Root: root, Config: cfg}
	for name, reads := range map[string]bool{"plain": false, "named": true, "dep": true, "inner": true, "script": true} {
		key := func(base, graft string) string {
			r.GateBase, r.GraftVersion = base, graft
			k, _, err := r.cacheKey(context.Background(), name, nil)
			if err != nil {
				t.Fatal(err)
			}
			return k
		}
		outside, a, b := key("", "v1"), key("synthetic-base-A", "v1"), key("synthetic-base-B", "v1")
		if (outside != a) != reads || (a != b) != reads {
			t.Errorf("%s: key follows the gate base: outside=%s A=%s B=%s, want %t", name, outside, a, b, reads)
		}
		if newer := key("synthetic-base-A", "v2"); newer != a {
			t.Errorf("%s: key %s of a newer graft, want %s", name, newer, a)
		}
	}
}
