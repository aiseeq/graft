package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
  graft:
    cache: tree
    run: [[graft, run, named]]
  before:
    cache: tree
    deps: [named, plain]
    run: [{task: plain}]
  script:
    cache: {env: [GRAFT_GATE_BASE]}
    run: [[sh, check.sh]]
`))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Root: root, Config: cfg}
	// Empty, not unset, from the start: cache.env of script tells the two apart,
	// and the map visits the tasks in any order.
	t.Setenv(GateBaseEnv, "")
	for name, reads := range map[string]bool{"plain": false, "named": true, "dep": true, "inner": true, "graft": true, "before": true, "script": true} {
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
		t.Setenv(GateBaseEnv, "synthetic-base-A")
		// cache.env of script counts the variable itself besides.
		if nested := key("", "v1"); name != "script" && nested != a {
			t.Errorf("%s: key %s of a graft started by a step of the gate, want %s", name, nested, a)
		}
		t.Setenv(GateBaseEnv, "")
		if newer := key("synthetic-base-A", "v2"); newer != a {
			t.Errorf("%s: key %s of a newer graft, want %s", name, newer, a)
		}
	}
}

// The format of a task's kept passes counts in its key, and the message of the
// commit does when one of its tasks names it, whichever comes last.
func TestCacheKeyFormatAndMessage(t *testing.T) {
	root := t.TempDir()
	gitStaticcheckTest(t, root, "init", "-q")
	cfg, err := config.Parse([]byte(`schema: 1
version: {mode: none, reason: synthetic}
verify: {full: [checked]}
tasks:
  plain:
    cache: tree
    run: [[true]]
  checked:
    cache: tree
    run: [[true]]
  reader:
    cache: tree
    run: [{sh: 'grep -q PROJ-123 "$GRAFT_COMMIT_MESSAGE_FILE"'}]
  before:
    cache: tree
    deps: [reader, plain]
    run: [[true]]
`))
	if err != nil {
		t.Fatal(err)
	}
	message := filepath.Join(t.TempDir(), "message")
	r := &Runner{Root: root, Config: cfg, Extra: map[string]string{MessageFileEnv: message}}
	key := func(name, text string) (string, map[string]string) {
		t.Helper()
		if err := os.WriteFile(message, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		k, parts, err := r.cacheKey(t.Context(), name, nil)
		if err != nil {
			t.Fatal(err)
		}
		return k, parts
	}
	for name, format := range map[string]string{"plain": taskCacheFormat, "checked": checkCacheFormat} {
		h := sha256.New()
		addTo(h, format, runtime.GOOS, runtime.GOARCH, name)
		if _, parts := key(name, ""); parts["graft"] != hex.EncodeToString(h.Sum(nil)) {
			t.Errorf("%s: the graft part of the key is not of the format %q", name, format)
		}
	}
	for name, reads := range map[string]bool{"plain": false, "reader": true, "before": true} {
		first, _ := key(name, "PROJ-123: one")
		second, _ := key(name, "PROJ-123: two")
		if (first != second) != reads {
			t.Errorf("%s: key follows the message: %t, want %t", name, first != second, reads)
		}
	}
}
