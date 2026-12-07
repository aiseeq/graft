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
	cfg, err := config.Parse([]byte("schema: 1\nversion: {mode: none, reason: synthetic}\ntasks:\n  verify:\n    cache: tree\n    run: [[true]]\n"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Root: root, Config: cfg, GraftVersion: "synthetic"}
	key := func() string {
		k, _, err := r.cacheKey(context.Background(), "verify", nil)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	before := key()
	r.GateBase = "synthetic-base-A"
	a := key()
	r.GateBase = "synthetic-base-B"
	b := key()
	if before == a || a == b {
		t.Fatalf("keys did not include gate base: outside=%s A=%s B=%s", before, a, b)
	}
}
