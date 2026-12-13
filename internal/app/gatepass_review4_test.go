package app

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

func r4State(t *testing.T) (*gitx.Repo, *config.Config, *tasks.Runner, gatePassState) {
	t.Helper()
	t.Setenv("GOWORK", "off")
	repo, cfg, runner, _ := newGatePassKeyFixture(t)
	cb, err := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	key, parts, err := gatePassKey(t.Context(), repo, cfg, runner, "base", cb)
	if err != nil {
		t.Fatal(err)
	}
	return repo, cfg, runner, gatePassState{dir: t.TempDir(), key: key, tree: parts["tree"], config: cb}
}

// The hit path must re-read the marker only after it holds the marker lock:
// a red written by the lock holder while the hit waits must win.
func TestR4HitRereadAfterMarkerLock(t *testing.T) {
	repo, cfg, runner, state := r4State(t)
	if err := storeGatePass(state.dir, state.key, gatePassEntry{Schema: 2, Kind: "full-gate", Tree: state.tree, Base: "base", Passed: true, Time: time.Now().Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	held, err := lock.Acquire(t.Context(), gatePassMarkerLockPath(state.dir, state.key), 0, "review4", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var log gatePassTestBuffer
	ran := false
	done := make(chan error, 1)
	a := &App{Stderr: &log}
	go func() {
		done <- a.runWithGatePass(t.Context(), repo, cfg, runner, "base", state, true, func() error { ran = true; return errors.New("red") })
	}()
	// Wait for the lock waiter itself, so a read before Acquire would
	// already have happened when we install the red marker.
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(log.String(), "waiting for the write lock") {
		select {
		case e := <-done:
			held.Release()
			t.Fatalf("hit returned while the marker lock was held: err=%v ran=%v", e, ran)
		default:
		}
		if time.Now().After(deadline) {
			held.Release()
			t.Fatalf("hit did not wait for the marker lock: %s", log.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := storeGatePass(state.dir, state.key, gatePassEntry{Schema: 2, Kind: "full-gate", Tree: state.tree, Base: "base", Passed: false, Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	e := <-done
	t.Logf("red written under the held marker lock: ran=%v err=%v", ran, e)
	if !ran || e == nil {
		t.Errorf("false hit after red under marker lock: ran=%v err=%v", ran, e)
	}
}

func TestR4GoEligibilityMatrix(t *testing.T) {
	type tc struct {
		name  string
		setup func(t *testing.T, root string)
		want  string // "ok", "ineligible", "error"
	}
	write := func(t *testing.T, path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rmMod := func(t *testing.T, root string) {
		if err := os.Remove(filepath.Join(root, "go.mod")); err != nil {
			t.Fatal(err)
		}
	}
	cases := []tc{
		{"no-go-no-mod", func(t *testing.T, root string) { rmMod(t, root) }, "ok"},
		{"go-file-no-mod", func(t *testing.T, root string) { rmMod(t, root); write(t, filepath.Join(root, "a.go"), "package a\n") }, "ineligible"},
		{"deep-go-file-no-mod", func(t *testing.T, root string) {
			rmMod(t, root)
			write(t, filepath.Join(root, "x/y/a.go"), "package a\n")
		}, "ineligible"},
		{"go-work-only-no-mod", func(t *testing.T, root string) {
			rmMod(t, root)
			write(t, filepath.Join(root, "go.work"), "go 1.22\n")
			t.Setenv("GOWORK", "off")
		}, "ineligible"},
		{"nested-module-only", func(t *testing.T, root string) {
			rmMod(t, root)
			write(t, filepath.Join(root, "sub/go.mod"), "module example.invalid/sub\n\ngo 1.22\n")
			write(t, filepath.Join(root, "sub/a.go"), "package a\n")
		}, "ineligible"},
		{"root-mod-and-go", func(t *testing.T, root string) { write(t, filepath.Join(root, "a.go"), "package a\n") }, "ok"},
		{"ignored-go-file-no-mod", func(t *testing.T, root string) {
			rmMod(t, root)
			write(t, filepath.Join(root, ".gitignore"), "/cache/\n")
			write(t, filepath.Join(root, "cache/a.go"), "package a\n")
		}, "ineligible"},
		{"parent-mod-no-go", func(t *testing.T, root string) {
			rmMod(t, root)
			write(t, filepath.Join(filepath.Dir(root), "go.mod"), "module example.invalid/parent\n\ngo 1.22\n")
		}, "ok"},
		{"parent-mod-with-go", func(t *testing.T, root string) {
			rmMod(t, root)
			write(t, filepath.Join(filepath.Dir(root), "go.mod"), "module example.invalid/parent\n\ngo 1.22\n")
			write(t, filepath.Join(root, "a.go"), "package a\n")
		}, "ineligible"},
		{"nogo-mod-with-outside-replace", func(t *testing.T, root string) {
			write(t, filepath.Join(root, "go.mod"), "module example.invalid/x\n\ngo 1.22\n\nreplace example.invalid/m => "+filepath.ToSlash(t.TempDir())+"\n")
		}, "ineligible"},
		{"deleted-tracked-nested-mod-with-root-mod", func(t *testing.T, root string) {
			write(t, filepath.Join(root, "sub/go.mod"), "module example.invalid/sub\n\ngo 1.22\n")
			runGateTestGit(t, root, "add", "sub/go.mod")
			runGateTestGit(t, root, "commit", "-q", "-m", "sub")
			if err := os.Remove(filepath.Join(root, "sub/go.mod")); err != nil {
				t.Fatal(err)
			}
		}, "ok"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GOWORK", "off")
			repo, cfg, _, _ := newGatePassKeyFixture(t)
			c.setup(t, repo.Root)
			err := gatePassEligible(t.Context(), repo, cfg)
			got := "ok"
			if err != nil {
				got = "error"
				if errors.Is(err, errGatePassIneligible) {
					got = "ineligible"
				}
			}
			t.Logf("%s: got=%s err=%v", c.name, got, err)
			if got != c.want {
				t.Errorf("%s: got %s want %s (%v)", c.name, got, c.want, err)
			}
		})
	}
}

// Work tree bytes change, the git add -A blob does not: line endings under
// text=auto / core.autocrlf, executable bit under core.fileMode=false.
func r4FalseHit(t *testing.T, step string, prepare func(t *testing.T, root string), mutate func(t *testing.T, root string)) {
	checkGateAfterEdit(t, true, step, prepare, mutate)
}

func checkGateAfterEdit(t *testing.T, wantHit bool, step string, prepare, mutate func(*testing.T, string)) {
	t.Helper()
	checkGateConfigAfterEdit(t, wantHit, gatePassShellConfig(step), prepare, mutate)
}

func checkGateConfigAfterEdit(t *testing.T, wantHit bool, configText string, prepare, mutate func(*testing.T, string)) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	app, repo := newGatePassAppFixture(t, configText)
	prepare(t, repo.Root)
	if err := app.Gate(context.Background()); err != nil {
		t.Fatalf("first gate: %v\n%s", err, app.stderr.String())
	}
	unchanged := newGatePassAppForRoot(repo.Root)
	if err := unchanged.Gate(t.Context()); err != nil || strings.Contains(unchanged.stderr.String(), "skipped (cache") != wantHit {
		t.Errorf("expected hit=%v before editing: %v, %s", wantHit, err, unchanged.stderr.String())
	}
	mutate(t, repo.Root)
	status := runGateTestGit(t, repo.Root, "status", "--porcelain")
	second := newGatePassAppForRoot(repo.Root)
	err := second.Gate(context.Background())
	hit := strings.Contains(second.stderr.String(), "skipped (cache")
	full := newGatePassAppForRoot(repo.Root)
	full.NoCache = true
	fullErr := full.Gate(context.Background())
	t.Logf("status=%q cached: err=%v hit=%v | --no-cache: err=%v | cached stderr=%q", status, err, hit, fullErr, second.stderr.String())
	if hit || err == nil || fullErr == nil {
		t.Errorf("want two red runs, got hit=%v cached=%v full=%v", hit, err, fullErr)
	}
}

func TestR4FalseHitFileModeFalse(t *testing.T) {
	r4FalseHit(t, `./run.sh`,
		func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, "run.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			runGateTestGit(t, root, "add", "run.sh")
			runGateTestGit(t, root, "commit", "-q", "-m", "run")
			runGateTestGit(t, root, "config", "core.fileMode", "false")
		},
		func(t *testing.T, root string) {
			if err := os.Chmod(filepath.Join(root, "run.sh"), 0o644); err != nil {
				t.Fatal(err)
			}
		})
}

// A red run reached through a recheck error must invalidate the old pass.
func TestR4RedAfterRecheckErrorKeepsGreen(t *testing.T) {
	repo, cfg, runner, state := r4State(t)
	if err := storeGatePass(state.dir, state.key, gatePassEntry{Schema: 2, Kind: "full-gate", Tree: state.tree, Base: "base", Passed: true, Time: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	previous := gatePassKeyHook
	t.Cleanup(func() { gatePassKeyHook = previous })
	gatePassKeyHook = func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error) {
		gatePassKeyHook = nil
		return "", nil, errors.New("transient: go env failed")
	}
	a := &App{Stderr: io.Discard}
	ran1 := false
	e1 := a.runWithGatePass(t.Context(), repo, cfg, runner, "base", state, true, func() error { ran1 = true; return errors.New("red: flaky test") })
	data, err := os.ReadFile(filepath.Join(state.dir, state.key+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if entry, valid := decodeGatePass(data); !valid || entry.Passed {
		t.Errorf("missing red marker after recheck error: %s", data)
	}
	ran2 := false
	e2 := a.runWithGatePass(t.Context(), repo, cfg, runner, "base", state, true, func() error { ran2 = true; return nil })
	t.Logf("first: ran=%v err=%v; second on the same key: ran=%v err=%v", ran1, e1, ran2, e2)
	if !ran1 || e1 == nil || !ran2 || e2 != nil {
		t.Errorf("green kept after a red run of the same key: the next gate hit")
	}
}

func TestR4FalseHitTextAutoSafecrlfOff(t *testing.T) {
	r4FalseHit(t, `if grep -q "$(printf '\r')" source.txt; then echo CRLF; exit 1; fi`,
		func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, ".gitattributes"), []byte("* text=auto\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGateTestGit(t, root, "add", ".gitattributes")
			runGateTestGit(t, root, "commit", "-q", "-m", "attrs")
			runGateTestGit(t, root, "config", "core.safecrlf", "false")
		},
		func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("A\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
}

func TestR4FalseHitAutocrlfInputSafecrlfOff(t *testing.T) {
	r4FalseHit(t, `if grep -q "$(printf '\r')" source.txt; then echo CRLF; exit 1; fi`,
		func(t *testing.T, root string) {
			runGateTestGit(t, root, "config", "core.autocrlf", "input")
			runGateTestGit(t, root, "config", "core.safecrlf", "false")
		},
		func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("A\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
}
