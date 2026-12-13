package app

// Review 1 probes of slice A1 (Review1). Each test asserts the behaviour the
// slice promises; a failure is a finding. Synthetic data only.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

func Review1Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return runGateTestGit(t, dir, args...)
}

func Review1Write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gateRuns runs app.Gate and reports its error and whether the step ran.
func Review1Gate(t *testing.T, app *gatePassTestApp, counter string) (error, int) {
	t.Helper()
	before := countGatePassRuns(t, counter)
	err := app.Gate(context.Background())
	return err, countGatePassRuns(t, counter) - before
}

func Review1Step(counter, check string) string {
	return "printf 'run\\n' >> '" + counter + "' && " + check
}

// Normal flow: worker gate on a dirty tree, acceptance on it, then a
// commit of the same contents and the gate again: one run.
func TestReview1NormalFlowDirtyAcceptCommit(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	app, repo := newGatePassAppFixture(t, gatePassShellConfig(Review1Step(counter, "true")))
	Review1Write(t, filepath.Join(repo.Root, "source.txt"), "worker edit\n")
	Review1Write(t, filepath.Join(repo.Root, "new.txt"), "untracked new\n")
	t.Setenv("GOFLAGS", "-p=4")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 1 {
		t.Fatalf("worker gate: err=%v runs=%d", err, n)
	}
	t.Setenv("GOFLAGS", "-p=2")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 0 {
		t.Fatalf("acceptance gate: err=%v runs=%d, want hit", err, n)
	}
	Review1Git(t, repo.Root, "add", "-A")
	Review1Git(t, repo.Root, "commit", "-m", "same contents")
	t.Setenv("GOFLAGS", "-p=1")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 0 {
		t.Fatalf("gate after commit (hold still set): err=%v runs=%d, want hit", err, n)
	}
}

// The same flow where the gate after the commit runs in a session without
// GRAFT_MODULES_HOLD (the master), which graft gate no longer acts on.
func TestReview1NormalFlowMasterWithoutModulesHold(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	app, repo := newGatePassAppFixture(t, gatePassShellConfig(Review1Step(counter, "true")))
	Review1Write(t, filepath.Join(repo.Root, "source.txt"), "worker edit\n")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 1 {
		t.Fatalf("worker gate: err=%v runs=%d", err, n)
	}
	Review1Git(t, repo.Root, "add", "-A")
	Review1Git(t, repo.Root, "commit", "-m", "same contents")
	os.Unsetenv("GRAFT_MODULES_HOLD")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 0 {
		t.Fatalf("master gate without GRAFT_MODULES_HOLD: err=%v runs=%d, want hit; stderr:\n%s", err, n, app.stderr.String())
	}
}

// C1: a tree edited after the pass lookup is not reported as passed; the
// gate runs on the edited tree and its red is the result.
func TestReview1C1EditAfterLookup(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	app, repo := newGatePassAppFixture(t, gatePassShellConfig(Review1Step(counter, "grep -q good source.txt")))
	Review1Write(t, filepath.Join(repo.Root, "source.txt"), "good\n")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 1 {
		t.Fatalf("first gate: err=%v runs=%d", err, n)
	}
	previous := gatePassAfterLookupHook
	gatePassAfterLookupHook = func() {
		gatePassAfterLookupHook = nil
		if err := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte("bad\n"), 0o644); err != nil {
			panic(err)
		}
	}
	t.Cleanup(func() { gatePassAfterLookupHook = previous })
	err, n := Review1Gate(t, app, counter)
	if err == nil || n != 1 {
		t.Fatalf("gate after edit at lookup: err=%v runs=%d, want red run", err, n)
	}
}

// C2: a clean filter hides a change from git add. The raw ID must see
// the change regardless of where the attribute is set.
func TestReview1C2CleanFilterLocations(t *testing.T) {
	for _, where := range []string{"tree", "info", "global"} {
		t.Run(where, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			counter := filepath.Join(t.TempDir(), "runs")
			app, repo := newGatePassAppFixture(t, gatePassShellConfig(Review1Step(counter, "grep -q DEBUG=0 conf.txt")))
			Review1Git(t, repo.Root, "config", "filter.strip.clean", "sed /DEBUG/d")
			Review1Git(t, repo.Root, "config", "filter.strip.smudge", "cat")
			switch where {
			case "tree":
				Review1Write(t, filepath.Join(repo.Root, ".gitattributes"), "conf.txt filter=strip\n")
			case "info":
				Review1Write(t, filepath.Join(repo.Root, ".git", "info", "attributes"), "conf.txt filter=strip\n")
			case "global":
				attrs := filepath.Join(t.TempDir(), "attributes")
				Review1Write(t, attrs, "conf.txt filter=strip\n")
				Review1Git(t, repo.Root, "config", "core.attributesFile", attrs)
			}
			Review1Write(t, filepath.Join(repo.Root, "conf.txt"), "name=a\nDEBUG=0\n")
			id0, _, err := gatePassInputs(t.Context(), repo, &config.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if err, n := Review1Gate(t, app, counter); err != nil || n != 1 {
				t.Fatalf("first gate: err=%v runs=%d", err, n)
			}
			Review1Write(t, filepath.Join(repo.Root, "conf.txt"), "name=a\nDEBUG=1\n")
			id1, _, err := gatePassInputs(t.Context(), repo, &config.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if id0 == id1 {
				t.Fatal("clean filter hid a DEBUG change from the gate tree")
			}
			if err, n := Review1Gate(t, app, counter); err == nil || n != 1 {
				t.Fatalf("gate after filtered change: err=%v runs=%d, want red run", err, n)
			}
		})
	}
}

// The ident attribute collapses $Id: ...$ on add like a clean filter.
func TestReview1IdentAttribute(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	app, repo := newGatePassAppFixture(t, gatePassShellConfig(Review1Step(counter, "grep -q 'good' conf.txt")))
	Review1Write(t, filepath.Join(repo.Root, ".gitattributes"), "conf.txt ident\n")
	Review1Write(t, filepath.Join(repo.Root, "conf.txt"), "$Id: good $\n")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 1 {
		t.Fatalf("first gate: err=%v runs=%d", err, n)
	}
	if err, n := Review1Gate(t, app, counter); err != nil || n != 0 {
		t.Fatalf("unchanged ident file: err=%v runs=%d, want hit", err, n)
	}
	Review1Write(t, filepath.Join(repo.Root, "conf.txt"), "$Id: bad $\n")
	if err, n := Review1Gate(t, app, counter); err == nil || n != 1 {
		t.Fatalf("gate after change inside $Id$: err=%v runs=%d, want red run", err, n)
	}
}

// C3: a modified tracked symlink keeps the key through the commit.
func TestReview1C3ModifiedLinkCommit(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	app, repo := newGatePassAppFixture(t, gatePassShellConfig(Review1Step(counter, "true")))
	Review1Write(t, filepath.Join(repo.Root, "a"), "a\n")
	Review1Write(t, filepath.Join(repo.Root, "b"), "b\n")
	if err := os.Symlink("a", filepath.Join(repo.Root, "cur")); err != nil {
		t.Fatal(err)
	}
	Review1Git(t, repo.Root, "add", "-A")
	Review1Git(t, repo.Root, "commit", "-m", "link")
	os.Remove(filepath.Join(repo.Root, "cur"))
	if err := os.Symlink("b", filepath.Join(repo.Root, "cur")); err != nil {
		t.Fatal(err)
	}
	if err, n := Review1Gate(t, app, counter); err != nil || n != 1 {
		t.Fatalf("dirty gate: err=%v runs=%d", err, n)
	}
	Review1Git(t, repo.Root, "commit", "-am", "relink")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 0 {
		t.Fatalf("gate after commit: err=%v runs=%d, want hit", err, n)
	}
}

// C3 second half and a variant: an outside symlink, new untracked or a
// tracked regular file replaced by it without staging, must not let a
// change of the outside file reuse the pass.
func TestReview1OutsideSymlinks(t *testing.T) {
	for _, kind := range []string{"new-untracked", "tracked-file-replaced"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			counter := filepath.Join(t.TempDir(), "runs")
			app, repo := newGatePassAppFixture(t, gatePassShellConfig(Review1Step(counter, "grep -q good data.txt")))
			outside := filepath.Join(t.TempDir(), "outside.txt")
			Review1Write(t, outside, "good\n")
			link := filepath.Join(repo.Root, "data.txt")
			if kind == "tracked-file-replaced" {
				Review1Write(t, link, "good\n")
				Review1Git(t, repo.Root, "add", "data.txt")
				Review1Git(t, repo.Root, "commit", "-m", "data")
				os.Remove(link)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if err, n := Review1Gate(t, app, counter); err != nil || n != 1 {
				t.Fatalf("first gate: err=%v runs=%d", err, n)
			}
			Review1Write(t, outside, "bad\n")
			if err, n := Review1Gate(t, app, counter); err == nil || n != 1 {
				t.Fatalf("gate after outside change: err=%v runs=%d, want red run; stderr:\n%s", err, n, app.stderr.String())
			}
		})
	}
}

// Ignored sources: a literally named ignored .go file is compiled by Go
// but not seen by the key.
func TestReview1LiteralIgnoredSource(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	app, repo := newGatePassAppFixture(t, gatePassShellConfig(Review1Step(counter, "grep -q good gen.go")))
	Review1Write(t, filepath.Join(repo.Root, ".gitignore"), "/gen.go\n")
	Review1Git(t, repo.Root, "add", ".gitignore")
	Review1Git(t, repo.Root, "commit", "-m", "ignore")
	Review1Write(t, filepath.Join(repo.Root, "gen.go"), "package projectA // good\n")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 1 {
		t.Fatalf("first gate: err=%v runs=%d", err, n)
	}
	Review1Write(t, filepath.Join(repo.Root, "gen.go"), "package projectA // bad\n")
	if err, n := Review1Gate(t, app, counter); err == nil || n != 1 {
		t.Fatalf("gate after ignored gen.go changed: err=%v runs=%d, want red run; stderr:\n%s", err, n, app.stderr.String())
	}
}

// An untracked nested repository has no gitlink in the index yet.
func TestReview1UntrackedNestedRepository(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	app, repo := newGatePassAppFixture(t, gatePassShellConfig(Review1Step(counter, "grep -q good nested/a.txt")))
	nested := filepath.Join(repo.Root, "nested")
	Review1Write(t, filepath.Join(nested, "a.txt"), "good\n")
	Review1Git(t, nested, "init", "-q")
	if err, n := Review1Gate(t, app, counter); err != nil || n != 1 {
		t.Fatalf("first gate: err=%v runs=%d", err, n)
	}
	Review1Write(t, filepath.Join(nested, "a.txt"), "bad\n")
	if err, n := Review1Gate(t, app, counter); err == nil || n != 1 {
		t.Fatalf("gate after nested repo change: err=%v runs=%d, want red run; stderr:\n%s", err, n, app.stderr.String())
	}
}

// An untracked go.mod with a replace outside the repository.
func TestReview1UntrackedGoModReplaceOutside(t *testing.T) {
	repo, cfg, _, _ := newGatePassKeyFixture(t)
	t.Setenv("GOWORK", "off")
	outside := t.TempDir()
	Review1Write(t, filepath.Join(outside, "go.mod"), "module example.invalid/dep\n\ngo 1.22\n")
	Review1Write(t, filepath.Join(repo.Root, "sub", "go.mod"), "module example.invalid/projecta\n\ngo 1.22\n\nreplace example.invalid/dep => "+outside+"\n")
	if err := gatePassEligible(t.Context(), repo, cfg); !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("untracked go.mod with outside replace: eligibility err = %v, want ineligible", err)
	}
}

// C5: -p is normalised, other GOFLAGS, config bytes, graft version and the
// first word of a step (also through deps and as an absolute path) are in the key.
func TestReview1C5KeyParts(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	key := func(cfg *config.Config, runner *tasks.Runner, cb []byte) string {
		t.Helper()
		k, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", cb)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	t.Setenv("GOFLAGS", "-p=1 -modcacherw")
	k1 := key(cfg, runner, configBytes)
	t.Setenv("GOFLAGS", "-p=12 -modcacherw")
	if k := key(cfg, runner, configBytes); k != k1 {
		t.Errorf("-p changed the key")
	}
	t.Setenv("GOFLAGS", "-p=12 -modcacherw -race")
	if k := key(cfg, runner, configBytes); k == k1 {
		t.Errorf("-race did not change the key")
	}
	t.Setenv("GOFLAGS", "-p=1 -modcacherw")
	if k := key(cfg, runner, []byte("schema: 1\n# other\n")); k == k1 {
		t.Errorf(".graft.yaml bytes did not change the key")
	}
	other := tasks.Runner{Root: repo.Root, Config: cfg, Repo: repo, GraftVersion: "synthetic-2"}
	if k := key(cfg, &other, configBytes); k == k1 {
		t.Errorf("graft version did not change the key")
	}

	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tool := filepath.Join(bin, "projecta-check")
	abs := filepath.Join(t.TempDir(), "projecta-abs")
	writeTool := func(path, body string, mtime time.Time) {
		t.Helper()
		Review1Write(t, path, "#!/bin/sh\n"+body+"\n")
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now().Add(-time.Hour)
	writeTool(tool, "exit 0", t0)
	writeTool(abs, "exit 0", t0)
	cases := map[string]*config.Config{}
	direct := *cfg
	direct.Gate = []config.Step{{Argv: []string{"projecta-check"}}}
	cases["direct"] = &direct
	viaTask := *cfg
	viaTask.Gate = []config.Step{{Task: "t"}}
	viaTask.Tasks = map[string]*config.Task{"t": {Run: []config.Step{{Argv: []string{"projecta-check"}}}}}
	cases["task"] = &viaTask
	viaDeps := *cfg
	viaDeps.Gate = []config.Step{{Task: "t"}}
	viaDeps.Tasks = map[string]*config.Task{"t": {Deps: []string{"d"}, Run: []config.Step{{Argv: []string{"true"}}}}, "d": {Run: []config.Step{{Argv: []string{"projecta-check"}}}}}
	cases["deps"] = &viaDeps
	absolute := *cfg
	absolute.Gate = []config.Step{{Argv: []string{abs}}}
	cases["absolute"] = &absolute
	for name, c := range cases {
		writeTool(tool, "exit 0", t0)
		writeTool(abs, "exit 0", t0)
		before := key(c, runner, configBytes)
		writeTool(tool, "exit 1 # newer", t0.Add(time.Minute))
		writeTool(abs, "exit 1 # newer", t0.Add(time.Minute))
		if after := key(c, runner, configBytes); after == before {
			t.Errorf("%s: replaced executable did not change the key", name)
		}
	}
}

// C8: a red run that started before a green pass was kept and ended after
// it leaves no usable pass.
func TestReview1C8RedEndsAfterGreen(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	app, _ := newGatePassAppFixture(t, gatePassShellConfig("true"))
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	base, _ := gateBase(repo, cfg, "")
	runner := app.runner(repo, cfg)
	state, err := prepareGatePass(context.Background(), repo, cfg, runner, base)
	if err != nil {
		t.Fatal(err)
	}
	redStarted := time.Now()         // B starts (no lock)
	time.Sleep(5 * time.Millisecond) // A runs green meanwhile
	app.keepGatePass(context.Background(), repo, cfg, runner, base, state, redStarted.Add(-time.Second))
	time.Sleep(5 * time.Millisecond) // B ends red after A kept its pass
	app.markGatePassFailure(state, base, redStarted)
	if _, hit, err := lookupGatePass(state.dir, state.key, state.tree, base, time.Now()); err != nil || hit {
		t.Fatalf("pass usable after a red run that ended later: hit=%v err=%v", hit, err)
	}
}

// Hook environment: a pre-commit style GIT_DIR, GIT_WORK_TREE and a
// different GIT_INDEX_FILE leave the key and eligibility as without them.
func TestReview1HookEnvironment(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	Review1Write(t, filepath.Join(repo.Root, "dirty.txt"), "dirty\n")
	k1, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "next-index")
	data, err := os.ReadFile(filepath.Join(repo.Root, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, data, 0o600); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("git", "update-index", "--add", "dirty.txt")
	c.Dir = repo.Root
	c.Env = append(os.Environ(), "GIT_INDEX_FILE="+other)
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	t.Setenv("GIT_DIR", filepath.Join(repo.Root, ".git"))
	t.Setenv("GIT_WORK_TREE", repo.Root)
	t.Setenv("GIT_INDEX_FILE", other)
	k2, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil || k2 != k1 {
		t.Fatalf("hook environment key differs: %v (%v)", k2 != k1, err)
	}
	if err := gatePassEligible(t.Context(), repo, cfg); err != nil {
		t.Fatalf("eligibility under hook env: %v", err)
	}
	// Only the real index has a gitlink. A hook index must not hide it.
	t.Setenv("GIT_DIR", "")
	os.Unsetenv("GIT_DIR")
	os.Unsetenv("GIT_WORK_TREE")
	os.Unsetenv("GIT_INDEX_FILE")
	Review1Git(t, repo.Root, "update-index", "--skip-worktree", "source.txt")
	Review1Write(t, filepath.Join(repo.Root, "source.txt"), "edited\n")
	if edited, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes); err != nil || edited == k1 {
		t.Fatalf("skip-worktree edit: key=%q err=%v", edited, err)
	}
	head := strings.TrimSpace(runGateTestGit(t, repo.Root, "rev-parse", "HEAD"))
	Review1Git(t, repo.Root, "update-index", "--add", "--cacheinfo", "160000,"+head+",submodule")
	t.Setenv("GIT_DIR", filepath.Join(repo.Root, ".git"))
	t.Setenv("GIT_INDEX_FILE", other)
	if err := gatePassEligible(t.Context(), repo, cfg); !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("gitlink in the real index under hook GIT_INDEX_FILE: err = %v, want ineligible", err)
	}
}
