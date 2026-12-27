package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

func TestGateCommitUsesRunnerSnapshot(t *testing.T) {
	main, _ := gateBaseRepo(t)
	cfg := &config.Config{}
	snapshot, _ := gateBaseRepo(t)
	mainHead := strings.TrimSpace(gittest.Run(t, main.Root, "rev-parse", "HEAD"))
	gittest.Run(t, snapshot.Root, "commit", "--allow-empty", "-m", "snapshot")
	snapshotHead := strings.TrimSpace(gittest.Run(t, snapshot.Root, "rev-parse", "HEAD"))
	if snapshotHead == mainHead {
		t.Fatal("fixture snapshot HEAD did not differ from main")
	}
	r := (&App{Dir: main.Root}).runner(main, cfg)
	r.Repo = snapshot
	got, err := r.GateCommitHead()
	if err != nil || got != snapshotHead {
		t.Fatalf("snapshot gate commit = %q, err=%v; want %q", got, err, snapshotHead)
	}
}

func TestGateCommitCacheHitUsesCurrentHead(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	app, repo := newGatePassAppFixture(t, gatePassShellConfig("true"))
	first := strings.TrimSpace(gittest.Run(t, repo.Root, "rev-parse", "HEAD"))
	if err := app.Gate(t.Context()); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo.Root, "commit", "--allow-empty", "-m", "same tree new commit")
	second := strings.TrimSpace(gittest.Run(t, repo.Root, "rev-parse", "HEAD"))
	if first == second || gittest.Run(t, repo.Root, "rev-parse", "HEAD^{tree}") != gittest.Run(t, repo.Root, "rev-parse", "HEAD^1^{tree}") {
		t.Fatal("fixture did not create a new commit with the same tree")
	}
	if err := app.Gate(t.Context()); err != nil {
		t.Fatal(err)
	}
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cacheCommit string
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record["kind"] == "cache-hit" && record["task"] == "gate" {
			cacheCommit, _ = record["commit"].(string)
		}
	}
	if cacheCommit != second {
		t.Fatalf("cached gate commit = %q; want current HEAD %s (previous %s)", cacheCommit, second, first)
	}
}

func TestGatePassKeyIsStableAndIncludesLexVersion(t *testing.T) {
	repo, _ := gateBaseRepo(t)
	writeGatePassConfig(t, repo.Root, "")
	cfg, err := config.Load(repo.Root)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	lex := filepath.Join(bin, "lex")
	writeLex := func(version string) {
		t.Helper()
		if err := os.WriteFile(lex, []byte("#!/bin/sh\nprintf '%s\\n' '"+version+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeLex("lex 1")
	runner := &tasks.Runner{Root: repo.Root, Config: cfg, Repo: repo, GraftVersion: "synthetic"}
	first, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", []byte("schema: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", []byte("schema: 1\n"))
	if err != nil || first != second {
		t.Fatalf("successive keys = %q, %q; err = %v", first, second, err)
	}
	writeLex("lex 2")
	third, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", []byte("schema: 1\n"))
	if err != nil || third == first {
		t.Fatalf("key after lex version change = %q, first = %q; err = %v", third, first, err)
	}
	// A project without lex files needs no lex. The PATH holds what the key
	// itself runs, as lex may stand beside git.
	bare := t.TempDir()
	for _, tool := range []string{"git", "go", "cc", "gcc"} {
		if path, err := exec.LookPath(tool); err == nil {
			if err := os.Symlink(path, filepath.Join(bare, tool)); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("PATH", bare)
	none, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", []byte("schema: 1\n"))
	if err != nil || none == third {
		t.Fatalf("key without lex = %q, with it %q; err = %v", none, third, err)
	}
}

func TestGatePassKeyChangesWithGoFlags(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	t.Setenv("GOFLAGS", "-tags=contractA")
	first, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOFLAGS", "-tags=contractB")
	second, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil || second == first {
		t.Fatalf("key after GOFLAGS change = %q, first = %q; err = %v", second, first, err)
	}
	// -p only says how many packages build and test at once.
	for _, flags := range []string{"-p=1 -tags=contractB", "-tags=contractB -p 4"} {
		t.Setenv("GOFLAGS", flags)
		if got, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes); err != nil || got != second {
			t.Fatalf("key with GOFLAGS %q = %q, without -p %q; err = %v", flags, got, second, err)
		}
	}
}

func TestGatePassKeyRefusesUnreadableGoFlags(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	t.Setenv("GOFLAGS", `"-p=1`)
	if key, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes); err == nil || key != "" || !strings.Contains(err.Error(), "GOFLAGS") {
		t.Fatalf("key = %q, err = %v; want an error that names GOFLAGS", key, err)
	}
}

func TestGatePassKeyTakesCompilerWithArguments(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	t.Setenv("CGO_ENABLED", "1")
	t.Setenv("CC", "env LC_ALL=C sh -c true")
	if key, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes); err != nil || key == "" {
		t.Fatalf("key = %q, err = %v; want a key with a compiler of several words", key, err)
	}
}

func TestGatePassKeyChangesWithGoEnvironment(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	key := func() string {
		t.Helper()
		got, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	t.Setenv("GOPATH", filepath.Join(t.TempDir(), "first"))
	t.Setenv("GOMODCACHE", filepath.Join(t.TempDir(), "fixed-mod-cache"))
	first := key()
	t.Setenv("GOPATH", filepath.Join(t.TempDir(), "second"))
	if second := key(); second == first {
		t.Fatal("GOPATH change did not change gate pass key")
	}
	t.Setenv("GOPATH", filepath.Join(t.TempDir(), "stable"))
	t.Setenv("GOFLAGS", "")
	first = key()
	t.Setenv("GOFLAGS", "-tags=contract")
	if second := key(); second == first {
		t.Fatal("GOFLAGS change did not change gate pass key")
	}
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOEXPERIMENT", "")
	first = key()
	t.Setenv("GOEXPERIMENT", "none")
	if second := key(); second == first {
		t.Fatal("GOEXPERIMENT change did not change gate pass key")
	}
}

// The declared inputs of a task count however a gate step runs the task.
func TestGatePassKeyTakesTheInputsOfStepTasks(t *testing.T) {
	for _, gate := range []string{
		"{task: chk}", "[graft, chk]", "{sh: 'true && graft run chk'}", "{sh: 'graft chk; true'}", "{sh: '(graft chk)'}",
		"{sh: 'graft run --no-cache chk'}", "[sh, -c, 'graft chk; true']", "[graft, all, one]",
	} {
		t.Run(gate, func(t *testing.T) {
			root, _ := releaseGateProject(t, "true")
			writeTestFile(t, filepath.Join(root, ".graft.yaml"), "schema: 1\nversion: {mode: git-tag}\ngate:\n  - "+gate+"\ntasks:\n  chk:\n    cache: {env: [PROBE_INPUT]}\n    run: [{sh: 'true'}]\n  plain: {run: [[true]]}\n  picked: {deps: [chk], run: [[true, '{args}']]}\n  all: {run: [['{task}', plain, picked, '{args}']]}\n")
			gittest.Run(t, root, "commit", "-qam", "gate")
			digest := func(input string) string {
				t.Setenv("PROBE_INPUT", input)
				a := newGatePassAppForRoot(root)
				repo, cfg, err := a.open()
				if err != nil {
					t.Fatal(err)
				}
				r := a.runner(repo, cfg)
				defer r.Close()
				d, err := gateInputsDigest(t.Context(), r)
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			one := digest("1")
			if digest("1") != one {
				t.Error("the key changes with the same input")
			}
			if digest("2") == one {
				t.Error("the key does not take the task's input")
			}
		})
	}
}

func TestGatePassKeyIsScopedToCheckout(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	if err := os.WriteFile(filepath.Join(repo.Root, "go.mod"), []byte("module example.test/pass\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "go.mod", ".graft.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "add module"); err != nil {
		t.Fatal(err)
	}
	cloneRoot := filepath.Join(t.TempDir(), "copy")
	cmd := exec.Command("git", "clone", "--quiet", repo.Root, cloneRoot)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	clone, err := gitx.Open(cloneRoot)
	if err != nil {
		t.Fatal(err)
	}
	cloneCfg, err := config.Load(cloneRoot)
	if err != nil {
		t.Fatal(err)
	}
	cloneRunner := &tasks.Runner{Root: cloneRoot, Config: cloneCfg, Repo: clone, GraftVersion: runner.GraftVersion}
	first, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := gatePassKey(t.Context(), clone, cloneCfg, cloneRunner, "base", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("separate copies share gate pass key %s", first)
	}
}

func TestGatePassKeyChangesWithBase(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	first, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base-A", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base-B", configBytes)
	if err != nil || second == first {
		t.Fatalf("key after base change = %q, first = %q; err = %v", second, first, err)
	}
}

func TestGatePassKeyChangesWithGraftVersion(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	first, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	runner.GraftVersion = "synthetic-2"
	second, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil || second == first {
		t.Fatalf("key after graft version change = %q, first = %q; err = %v", second, first, err)
	}
}

func TestGatePassEntryRejectsFarFutureTime(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	p := gatePassEntry{Schema: 1, Kind: "full-gate", Tree: "tree", Base: "base", Time: now.Add(2 * time.Minute)}
	if err := storeGatePass(dir, "future", p); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := lookupGatePass(dir, "future", p.Tree, p.Base, now); err != nil || ok {
		t.Fatalf("future pass valid = %v, err = %v", ok, err)
	}
}

func newGatePassKeyFixture(t *testing.T) (*gitx.Repo, *config.Config, *tasks.Runner, []byte) {
	t.Helper()
	repo, _ := gateBaseRepo(t)
	writeGatePassConfig(t, repo.Root, "")
	cfg, err := config.Load(repo.Root)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "lex"), []byte("#!/bin/sh\necho lex-test-1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	runner := &tasks.Runner{Root: repo.Root, Config: cfg, Repo: repo, GraftVersion: "synthetic-1"}
	return repo, cfg, runner, []byte("schema: 1\n")
}

func TestGatePassEligibilityParsesQuotedReplaceAndResolvesSymlinks(t *testing.T) {
	repo, _ := gateBaseRepo(t)
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo.Root, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	quoted := "module example.com/projectA\nreplace example.com/m => \"" + filepath.ToSlash(outside) + "\"\n"
	if err := checkLocalReplaces(repo.Root, repo.Root, quoted); err == nil || !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("quoted outside replace error = %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(repo.Root, "module-portal")); err != nil {
		t.Fatal(err)
	}
	if err := checkLocalReplaces(repo.Root, repo.Root, "module example.com/projectA\nreplace example.com/m => ./module-portal\n"); err == nil || !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("symlinked outside replace error = %v", err)
	}
	if err := os.Remove(filepath.Join(repo.Root, "module-portal")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo.Root, "portal")); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "portal"); err != nil {
		t.Fatal(err)
	}
	if err := trackedSymlinksEligible(repo); err == nil || !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("outside symlink error = %v", err)
	}
	if err := os.Remove(filepath.Join(repo.Root, "portal")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo.Root, "bridge")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("bridge", filepath.Join(repo.Root, "portal")); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "portal"); err != nil {
		t.Fatal(err)
	}
	if err := trackedSymlinksEligible(repo); err == nil || !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("chained outside symlink error = %v", err)
	}
	if _, err := repo.Git("rm", "--cached", "portal"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo.Root, "bridge")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo.Root, "portal")); err != nil {
		t.Fatal(err)
	}
	insideTarget := filepath.Join(repo.Root, "inside")
	if err := os.Symlink(insideTarget, filepath.Join(repo.Root, "portal")); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "portal"); err != nil {
		t.Fatal(err)
	}
	if err := trackedSymlinksEligible(repo); err != nil {
		t.Fatalf("inside symlink rejected: %v", err)
	}
}

// Git status is silent about a file it is told not to look at, so a pass kept
// for the commit would answer for whatever the file holds now.
func TestGatePassEligibilityRefusesFilesGitDoesNotLookAt(t *testing.T) {
	for name, flags := range map[string][]string{
		"skip-worktree":    {"--skip-worktree"},
		"assume-unchanged": {"--assume-unchanged"},
		"both":             {"--skip-worktree", "--assume-unchanged"},
	} {
		t.Run(name, func(t *testing.T) {
			repo, _ := gateBaseRepo(t)
			if err := gatePassEligible(t.Context(), repo); err != nil {
				t.Fatalf("a clean checkout is refused: %v", err)
			}
			tracked, err := repo.Git("ls-files", "-z")
			if err != nil {
				t.Fatal(err)
			}
			file, _, _ := strings.Cut(tracked, "\x00")
			for _, flag := range flags {
				if _, err := repo.Git("update-index", flag, file); err != nil {
					t.Fatal(err)
				}
			}
			if err := gatePassEligible(t.Context(), repo); !errors.Is(err, errGatePassIneligible) || !strings.Contains(err.Error(), file) {
				t.Fatalf("err = %v, want a refusal that names %s", err, file)
			}
		})
	}
}

func TestGatePassAppGateContract(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GRAFT_MODULES_HOLD", "1")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GRAFT_NO_CACHE", "0")
	useGatePassFakeProcRoot(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "lex"), []byte("#!/bin/sh\necho lex-test-1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo, _ := gateBaseRepo(t)
	counter := filepath.Join(t.TempDir(), "runs")
	writeGatePassConfig(t, repo.Root, counter)
	commitGatePassConfig(t, repo)
	var out, stderr strings.Builder
	rush := &loadgate.RushRun{}
	rush.Start()
	a := &App{Dir: repo.Root, ToolVersion: "1.0.0", Stdout: &out, Stderr: &stderr, Rush: rush}
	call := func(wantHit bool) {
		t.Helper()
		out.Reset()
		stderr.Reset()
		if err := a.Gate(t.Context()); err != nil {
			t.Fatalf("App.Gate: %v; stderr=%s", err, stderr.String())
		}
		hit := strings.Contains(stderr.String(), "skipped (cache; --no-cache runs it)")
		if hit != wantHit {
			t.Fatalf("cache hit = %v, want %v; stderr=%q", hit, wantHit, stderr.String())
		}
	}
	count := func() int {
		t.Helper()
		b, err := os.ReadFile(counter)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "run\n")
	}
	call(false)
	call(true)
	if count() != 1 {
		t.Fatalf("step runs after hit = %d, want 1", count())
	}

	// An active workspace is ineligible even when it lives outside the repo.
	workspaceParent := t.TempDir()
	workspaceDir := filepath.Join(workspaceParent, "work")
	moduleDir := filepath.Join(workspaceParent, "x")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(moduleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(moduleDir, "go.mod"), []byte("module example.com/x\n\ngo 1.23\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(workspaceDir, "go.work")
	if err := os.WriteFile(workspace, []byte("go 1.23\n\nuse ../x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOWORK", workspace)
	call(false)
	if count() != 2 {
		t.Fatalf("active go.work step runs = %d, want 2", count())
	}
	t.Setenv("GOWORK", "off")
	call(true)

	// An overlay in GOFLAGS bypasses the pass even when its file is external.
	overlay := filepath.Join(t.TempDir(), "overlay.json")
	if err := os.WriteFile(overlay, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOFLAGS", "-overlay="+overlay)
	call(false)
	if count() != 3 {
		t.Fatalf("overlay step runs = %d, want 3", count())
	}
	t.Setenv("GOFLAGS", "")
	call(true)

	// A dirty tracked edit cannot use the clean-tree pass.
	if err := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	call(false)
	if count() != 4 {
		t.Fatalf("dirty tree step runs = %d, want 4", count())
	}
	if _, err := repo.Git("checkout", "--", "source.txt"); err != nil {
		t.Fatal(err)
	}
	call(true)

	// Untracked files also disable reading and writing passes.
	if err := os.WriteFile(filepath.Join(repo.Root, "untracked.txt"), []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	call(false)
	if err := os.Remove(filepath.Join(repo.Root, "untracked.txt")); err != nil {
		t.Fatal(err)
	}

	a.ToolVersion = "1.0.1"
	call(false)
	a.ToolVersion = "1.0.0"
	call(true)
	configPath := filepath.Join(repo.Root, ".graft.yaml")
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, append(configData, []byte("# synthetic config revision\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	commitGatePassConfig(t, repo)
	call(false)

	// A ref-only base change keeps HEAD/tree fixed while changing the key.
	if _, err := repo.Git("tag", "v1.0.0", "HEAD~2"); err != nil {
		t.Fatal(err)
	}
	call(false)

	a.NoCache = true
	call(false)
	a.NoCache = false
	call(false)
	a.NoCacheEnv = true
	call(false)
	a.NoCacheEnv = false
	call(false)

	// Expiry is tested through the actual App.Gate lookup path.
	repo, cfg, err := a.open()
	if err != nil {
		t.Fatal(err)
	}
	base, _ := gateBase(repo, cfg, "")
	runner := a.runner(repo, cfg)
	runner.GateBase = base
	configBytes, err := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := gatePassKey(t.Context(), repo, cfg, runner, base, configBytes)
	if err != nil {
		t.Fatal(err)
	}
	passFile := filepath.Join(mustPassDir(t), key+".json")
	data, err := os.ReadFile(passFile)
	if err != nil {
		t.Fatal(err)
	}
	var entry gatePassEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatal(err)
	}
	entry.Time = time.Now().Add(-13 * time.Hour)
	data, err = json.Marshal(entry)
	if err != nil {
		t.Fatalf("age pass: %v", err)
	}
	if err := os.WriteFile(passFile, data, 0o600); err != nil {
		t.Fatal(err)
	}
	call(false)
}

// releasedProject is projectA with a tag, a commit after it and a release of
// that commit. Its gate is the given step in YAML, install copies a file.
func releasedProject(t *testing.T, gate string) (*App, string, *strings.Builder) {
	t.Helper()
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GRAFT_NO_CACHE", "0")
	useGatePassFakeProcRoot(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "lex"), []byte("#!/bin/sh\necho lex-test-1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root, _ := releaseGateProject(t, "true")
	gittest.Run(t, root, "tag", "v0.1.0")
	config, err := os.ReadFile(filepath.Join(root, ".graft.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	config = bytes.Replace(config, []byte(`{sh: "true"}`), []byte(gate), 1)
	config = fmt.Appendf(config, "tasks:\n  install:\n    run: [{install: source.txt, to: %q}]\n", t.TempDir())
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "-q", "-a", "-m", "install task")
	gittest.Run(t, root, "push", "-q", "origin", "main", "v0.1.0")
	// The trunk is known, so the base is a tag and not the empty tree.
	gittest.Run(t, root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	var stderr strings.Builder
	a := &App{Dir: root, ToolVersion: "synthetic", Stdout: io.Discard, Stderr: &stderr}
	if err := a.Release(t.Context(), ReleaseOptions{}); err != nil {
		t.Fatalf("release: %v\n%s", err, stderr.String())
	}
	if tags := gittest.Run(t, root, "tag", "--points-at", "HEAD"); strings.TrimSpace(tags) == "" {
		t.Fatal("the release left no tag on HEAD")
	}
	return a, root, &stderr
}

// TestInstallAfterReleaseTakesTheGateOfTheRelease: the tag the release puts on
// HEAD does not become the base, so the install finds the pass of the gate the
// release ran. The step tells the two bases apart.
func TestInstallAfterReleaseTakesTheGateOfTheRelease(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "runs")
	a, root, stderr := releasedProject(t, fmt.Sprintf("{sh: %q}", fmt.Sprintf(`printf 'run\n' >> %q; test "$GRAFT_GATE_BASE" = "$(git rev-parse v0.1.0)"`, counter)))
	install := func(wantRuns int) {
		t.Helper()
		if err := a.Run(t.Context(), nil, "install", nil); err != nil {
			t.Fatalf("install: %v\n%s", err, stderr.String())
		}
		if got := countGatePassRuns(t, counter); got != wantRuns {
			t.Fatalf("the gate ran %d times, want %d\n%s", got, wantRuns, stderr.String())
		}
	}
	install(1)
	a.NoCache = true
	install(2)
	a.NoCache = false
	if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The base is now the release's tag, and the step fails with it.
	gittest.Run(t, root, "commit", "-q", "-a", "-m", "change")
	if err := a.Run(t.Context(), nil, "install", nil); err == nil {
		t.Fatalf("the install took the pass of another commit\n%s", stderr.String())
	}
}

func TestGatePassInstallSnapshotGateIsNotReusedByGate(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "runs")
	app, repo := reviewSnapshot(t, "touch .gate-ok && printf 'run\\n' >> '"+counter+"'", "")
	if err := app.Run(t.Context(), nil, "install", nil); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "A\n")
	if err := app.Gate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := countGatePassRuns(t, counter); got != 2 || strings.Contains(app.stderr.String(), "skipped (cache;") {
		t.Fatalf("expected snapshot and independent main gate, got %d runs: %s", got, app.stderr.String())
	}
	if err := app.Gate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := countGatePassRuns(t, counter); got != 2 {
		t.Fatalf("gate command ran %d times after main pass", got)
	}
	if !strings.Contains(app.stderr.String(), "passed on this tree") || !strings.Contains(app.stderr.String(), "skipped (cache; --no-cache runs it)") {
		t.Fatalf("App.Gate did not reuse its own pass: %s", app.stderr.String())
	}
}

func TestGatePassAppGateDoesNotStoreFailedGate(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GRAFT_MODULES_HOLD", "1")
	useGatePassFakeProcRoot(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "lex"), []byte("#!/bin/sh\necho lex-test-1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo, _ := gateBaseRepo(t)
	writeGatePassConfig(t, repo.Root, "", true)
	commitGatePassConfig(t, repo)
	var stderr strings.Builder
	rush := &loadgate.RushRun{}
	rush.Start()
	a := &App{Dir: repo.Root, ToolVersion: "1.0.0", Stdout: &strings.Builder{}, Stderr: &stderr, Rush: rush}
	if err := a.Gate(t.Context()); err == nil {
		t.Fatal("failing gate passed")
	}
	files, err := filepath.Glob(filepath.Join(mustPassDir(t), "*.json"))
	if err != nil || len(files) != 0 {
		t.Fatalf("failed gate pass files = %v, err = %v", files, err)
	}
}

func TestGatePassAppGateSerializesConcurrentRuns(t *testing.T) {
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	started := filepath.Join(t.TempDir(), "started")
	release := filepath.Join(t.TempDir(), "release")
	counter := filepath.Join(t.TempDir(), "runs")
	step := fmt.Sprintf("printf 'run\\n' >> '%s'; touch '%s'; while [ ! -e '%s' ]; do sleep 0.02; done", counter, started, release)
	app1, repo := newGatePassAppFixture(t, gatePassShellConfig(step))
	app2 := newGatePassAppForRoot(repo.Root)
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })

	firstDone := make(chan error, 1)
	go func() { firstDone <- app1.Gate(context.Background()) }()
	waitForGatePassFile(t, started)
	secondDone := make(chan error, 1)
	go func() { secondDone <- app2.Gate(context.Background()) }()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(app2.stderr.String(), "waiting for the write lock") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(app2.stderr.String(), "waiting for the write lock") {
		_ = os.WriteFile(release, nil, 0o600)
		<-firstDone
		<-secondDone
		t.Fatal("second App.Gate did not wait for the first pass lock")
	}
	if got := countGatePassRuns(t, counter); got != 1 {
		_ = os.WriteFile(release, nil, 0o600)
		<-firstDone
		<-secondDone
		t.Fatalf("runs while first gate was held = %d, want 1", got)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("first App.Gate: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second App.Gate: %v", err)
	}
	if got := countGatePassRuns(t, counter); got != 1 {
		t.Fatalf("total step runs = %d, want 1", got)
	}
	if !strings.Contains(app2.stderr.String(), "skipped (cache; --no-cache runs it)") {
		t.Fatalf("second gate did not use the completed pass: %s", app2.stderr.String())
	}
}

func TestGatePassAppGateCancellationDoesNotStorePass(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	started := filepath.Join(t.TempDir(), "started")
	release := filepath.Join(t.TempDir(), "release")
	counter := filepath.Join(t.TempDir(), "runs")
	step := fmt.Sprintf("printf 'run\\n' >> '%s'; touch '%s'; while [ ! -e '%s' ]; do sleep 0.02; done", counter, started, release)
	a, _ := newGatePassAppFixture(t, gatePassShellConfig(step))
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Gate(ctx) }()
	waitForGatePassFile(t, started)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled gate succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled gate did not return")
	}
	if files := gatePassFiles(t); len(files) != 0 {
		t.Fatalf("cancelled gate stored pass files: %v", files)
	}
}

func TestGatePassStoredAfterACachedTask(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	data := fmt.Sprintf("schema: 1\nversion: {mode: none}\ngo_vet: {enabled: false, reason: synthetic}\ngo_fmt: {enabled: false, reason: synthetic}\ntasks:\n  verify:\n    cache: tree\n    run: [{sh: %q}]\ngate: [{task: verify}]\n", "printf 'run\\n' >> '"+counter+"'")
	a, _ := newGatePassAppFixture(t, data)
	if err := a.Gate(context.Background()); err != nil {
		t.Fatalf("first App.Gate: %v", err)
	}
	if got := countGatePassRuns(t, counter); got != 1 {
		t.Fatalf("task runs after first gate = %d, want 1", got)
	}
	repo, cfg, err := a.open()
	if err != nil {
		t.Fatal(err)
	}
	base, _ := gateBase(repo, cfg, "")
	runner := a.runner(repo, cfg)
	runner.GateBase = base
	if err := runner.Run(context.Background(), "verify", nil); err != nil {
		t.Fatalf("preparing task cache: %v", err)
	}
	for _, file := range gatePassFiles(t) {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Gate(context.Background()); err != nil {
		t.Fatalf("App.Gate after task cache preparation: %v", err)
	}
	if got := countGatePassRuns(t, counter); got != 1 {
		t.Fatalf("task cache did not reuse its result: runs = %d, want 1", got)
	}
	if files := gatePassFiles(t); len(files) != 1 {
		t.Fatalf("passes after a gate with a cached task = %v, want one", files)
	}
}

func TestGatePassAppGateCacheMechanismErrorsRunGate(t *testing.T) {
	t.Run("cache directory unavailable", func(t *testing.T) {
		cacheHome := t.TempDir()
		graftCache := filepath.Join(cacheHome, "graft")
		if err := os.Mkdir(graftCache, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(graftCache, "gate-pass"), []byte("blocker"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CACHE_HOME", cacheHome)
		counter := filepath.Join(t.TempDir(), "runs")
		a, _ := newGatePassAppFixture(t, gatePassShellConfig("printf 'run\\n' >> '"+counter+"'"))
		if err := a.Gate(context.Background()); err != nil {
			t.Fatalf("App.Gate with unavailable pass directory: %v", err)
		}
		if got := countGatePassRuns(t, counter); got != 1 {
			t.Fatalf("gate runs after pass directory error = %d, want 1", got)
		}
		if !strings.Contains(a.stderr.String(), "pass not used") {
			t.Fatalf("missing pass-not-used diagnostic: %s", a.stderr.String())
		}
	})

	t.Run("damaged entry", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		counter := filepath.Join(t.TempDir(), "runs")
		a, _ := newGatePassAppFixture(t, gatePassShellConfig("printf 'run\\n' >> '"+counter+"'"))
		if err := a.Gate(context.Background()); err != nil {
			t.Fatalf("first App.Gate: %v", err)
		}
		files := gatePassFiles(t)
		if len(files) != 1 {
			t.Fatalf("pass files = %v, want one", files)
		}
		if err := os.WriteFile(files[0], []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := a.Gate(context.Background()); err != nil {
			t.Fatalf("App.Gate with damaged entry: %v", err)
		}
		if got := countGatePassRuns(t, counter); got != 2 {
			t.Fatalf("gate runs after damaged entry = %d, want 2", got)
		}
	})
}

type gatePassTestApp struct {
	*App
	stdout *testutil.SyncBuffer
	stderr *testutil.SyncBuffer
}

func newGatePassAppForRoot(root string) *gatePassTestApp {
	stdout, stderr := &testutil.SyncBuffer{}, &testutil.SyncBuffer{}
	rush := &loadgate.RushRun{}
	rush.Start()
	return &gatePassTestApp{App: &App{Dir: root, ToolVersion: "1.0.0", Stdout: stdout, Stderr: stderr, Rush: rush}, stdout: stdout, stderr: stderr}
}

func newGatePassAppFixture(t *testing.T, configText string) (*gatePassTestApp, *gitx.Repo) {
	t.Helper()
	quietConfigHome(t)
	t.Setenv("GRAFT_MODULES_HOLD", "1")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GRAFT_NO_CACHE", "0")
	useGatePassFakeProcRoot(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "lex"), []byte("#!/bin/sh\necho lex-test-1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo, _ := gateBaseRepo(t)
	if err := os.WriteFile(filepath.Join(repo.Root, ".graft.yaml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	commitGatePassConfig(t, repo)
	return newGatePassAppForRoot(repo.Root), repo
}

func gatePassShellConfig(step string) string {
	return fmt.Sprintf("schema: 1\nversion: {mode: none}\ngo_vet: {enabled: false, reason: synthetic}\ngo_fmt: {enabled: false, reason: synthetic}\ngate:\n  - {sh: %q}\n", step)
}

func waitForGatePassFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", filepath.Base(path))
}

func countGatePassRuns(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "run\n")
}

func TestGateCommitHeadAllowsOnlyTaskJournalChanges(t *testing.T) {
	repo, _ := gateBaseRepo(t)
	journal := filepath.Join(repo.Root, "docs", "tasks", "PROJ-123.md")
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "docs/tasks/PROJ-123.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("-c", "user.name=Synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-m", "ticket"); err != nil {
		t.Fatal(err)
	}
	head, err := repo.Git("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	head = strings.TrimSpace(head)
	cfg := &config.Config{}
	if got, err := gateStatsHead(repo, cfg); err != nil || got != head {
		t.Fatalf("clean gate commit = %q, err=%v; want %q", got, err, head)
	}
	if err := os.WriteFile(journal, []byte("ticket\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := gateStatsHead(repo, cfg); err != nil || got != head {
		t.Fatalf("gate commit with task journal change = %q, err=%v; want %q", got, err, head)
	}
	journalWithUnicode := filepath.Join(repo.Root, "docs", "tasks", "PROJ-123 новая задача.md")
	if err := os.WriteFile(journalWithUnicode, []byte("new ticket\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := gateStatsHead(repo, cfg); err != nil || got != head {
		t.Fatalf("gate commit with spaced Unicode ticket = %q, err=%v; want %q", got, err, head)
	}
	if err := os.Remove(journalWithUnicode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := gateStatsHead(repo, cfg); err != nil || got != "" {
		t.Fatalf("gate commit with source change = %q; want empty", got)
	}
	if _, err := repo.Git("add", "source.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "source"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(repo.Root, "source.txt"), filepath.Join(repo.Root, "docs", "tasks", "PROJ-123 moved.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "-A"); err != nil {
		t.Fatal(err)
	}
	if got, err := gateStatsHead(repo, cfg); err != nil || got != "" {
		t.Fatalf("gate commit with source renamed into docs/tasks = %q; want empty", got)
	}
}

// TestGateCommitHeadAllowsArchivedTickets: closed tickets move from docs/tasks
// to docs/tasks-archive, and the move alone does not change what was checked.
func TestGateCommitHeadAllowsArchivedTickets(t *testing.T) {
	repo, _ := gateBaseRepo(t)
	docs := filepath.Join(repo.Root, "docs")
	ticket := filepath.Join(docs, "tasks", "PROJ-123.md")
	writeTestFile(t, ticket, "closed\n")
	if _, err := repo.Git("add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("-c", "user.name=Synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-m", "ticket"); err != nil {
		t.Fatal(err)
	}
	head, err := headCommit(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(docs, "tasks-archive"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(ticket, filepath.Join(docs, "tasks-archive", "PROJ-123.md")); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	if got, err := gateStatsHead(repo, cfg); err != nil || got != head {
		t.Fatalf("gate commit with an archived ticket = %q, err=%v; want %q", got, err, head)
	}
	if _, err := repo.Git("add", "-A"); err != nil {
		t.Fatal(err)
	}
	if got, err := gateStatsHead(repo, cfg); err != nil || got != head {
		t.Fatalf("gate commit with a staged archived ticket = %q, err=%v; want %q", got, err, head)
	}
	writeTestFile(t, filepath.Join(docs, "tasks-archive.go"), "package docs\n")
	if got, err := gateStatsHead(repo, cfg); err != nil || got != "" {
		t.Fatalf("gate commit with docs/tasks-archive.go = %q, err=%v; want empty", got, err)
	}
}

func gatePassFiles(t *testing.T) []string {
	t.Helper()
	dir, err := passDir()
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func useGatePassFakeProcRoot(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "cgroup", "outside.slice", "scope.scope"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"meminfo":                       "MemTotal: 8388608 kB\nDirty: 1024 kB\nWriteback: 0 kB\n",
		"stat":                          "cpu  1 1 1 1\nprocs_running 1\n",
		"loadavg":                       "0.00 0.00 0.00 1/100 1\n",
		"pressure/memory":               "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n",
		"pressure/io":                   "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n",
		"vmstat":                        "nr_free_pages 1\npswpin 7\npswpout 0\n",
		"sys/vm/dirty_background_bytes": "67108864\n",
		"self/cgroup":                   "0::/outside.slice/scope.scope\n",
		"cgroup/outside.slice/scope.scope/cgroup.procs": fmt.Sprintf("1\n%d\n", os.Getpid()),
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(loadgate.ProcEnv, root)
}

func writeGatePassConfig(t *testing.T, root, counter string, fail ...bool) {
	t.Helper()
	step := "true"
	if counter != "" {
		step = "printf 'run\\n' >> '" + counter + "'"
	}
	if len(fail) > 0 && fail[0] {
		step = "exit 1"
	}
	data := fmt.Sprintf("schema: 1\nversion: {mode: none}\ngo_vet: {enabled: false, reason: synthetic}\ngo_fmt: {enabled: false, reason: synthetic}\ngate:\n  - {sh: %q}\n", step)
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func commitGatePassConfig(t *testing.T, repo *gitx.Repo) {
	t.Helper()
	if _, err := repo.Git("add", ".graft.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "configure synthetic gate"); err != nil {
		t.Fatal(err)
	}
}

func TestGatePassEntryExpiryAndAtomicStore(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	now := time.Now()
	p := gatePassEntry{Schema: 1, Kind: "full-gate", Head: "synthetic-head", Tree: "synthetic-tree", Base: "synthetic-base", Parts: map[string]string{"tree": "synthetic"}, Time: now}
	if err := storeGatePass(dir, "synthetic-key", p); err != nil {
		t.Fatal(err)
	}
	got, ok, err := lookupGatePass(dir, "synthetic-key", p.Tree, p.Base, now)
	if err != nil || !ok || got.Head != p.Head {
		t.Fatalf("lookup = %+v, %v, %v", got, ok, err)
	}
	if _, ok, err := lookupGatePass(dir, "synthetic-key", p.Tree, p.Base, now.Add(13*time.Hour)); err != nil || ok {
		t.Fatalf("expired pass valid: %v, %v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := lookupGatePass(dir, "bad", p.Tree, p.Base, now); err != nil || ok {
		t.Fatalf("broken JSON accepted: %v, %v", ok, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "synthetic-key.json"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded gatePassEntry
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Schema != 1 {
		t.Fatalf("stored entry = %s; err=%v", data, err)
	}
}

func TestGatePassHitSkipsRun(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	repo, _ := gateBaseRepo(t)
	if err := os.WriteFile(filepath.Join(repo.Root, ".graft.yaml"), []byte("schema: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", ".graft.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "config"); err != nil {
		t.Fatal(err)
	}
	base, _ := gateBase(repo, &config.Config{}, "")
	base = strings.TrimSpace(base)
	tree, err := repo.Git("rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	previous := gatePassKeyHook
	gatePassKeyHook = func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error) {
		return "synthetic-key", map[string]string{"tree": "tree-part", "base": "base-part"}, nil
	}
	t.Cleanup(func() { gatePassKeyHook = previous })
	cfg := &config.Config{}
	var stderr strings.Builder
	a := &App{Stderr: &stderr}
	runner := &tasks.Runner{GraftVersion: "synthetic"}
	runs := 0
	run := func() error { runs++; return nil }
	if err := a.cachedGate(context.Background(), repo, cfg, runner, base, gateOnDemand, run); err != nil {
		t.Fatal(err)
	}
	if err := a.cachedGate(context.Background(), repo, cfg, runner, base, gateOnDemand, run); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || !strings.Contains(stderr.String(), "skipped (cache; --no-cache runs it)") {
		t.Fatalf("runs = %d, stderr = %q", runs, stderr.String())
	}
	if _, ok, err := lookupGatePass(mustPassDir(t), "synthetic-key", strings.TrimSpace(tree), base, time.Now()); err != nil || !ok {
		t.Fatalf("stored pass valid = %v, err = %v", ok, err)
	}
}

func mustPassDir(t *testing.T) string {
	t.Helper()
	dir, err := passDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// An install at a release's tag installs the released code: the modules stay
// although a newer one is out, and the gate that passed there is not repeated.
// The next commit raises as before.
func TestInstallAtAVersionTagKeepsTheReleasedModules(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "runs")
	root, _, _ := installRaiseProject(t, "git-tag", fmt.Sprintf("[{sh: %q}]", `echo x >> '`+counter+`'`))
	gittest.Run(t, root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	// The build at the tag needs the sums of the version it keeps.
	tidy := exec.Command("go", "mod", "tidy")
	tidy.Dir = root
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy: %v\n%s", err, out)
	}
	gittest.Run(t, root, "add", "go.sum")
	gittest.Run(t, root, "commit", "-q", "-m", "sums")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	gittest.Run(t, root, "tag", "v0.2.0")
	tagged := gittest.Run(t, root, "rev-parse", "HEAD")
	gates := func() int {
		data, err := os.ReadFile(counter)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "x")
	}
	a := newGatePassAppForRoot(root)
	if err := a.Gate(t.Context()); err != nil {
		t.Fatalf("gate: %v\n%s", err, a.stderr.String())
	}
	a = newGatePassAppForRoot(root)
	if err := a.Run(t.Context(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, a.stderr.String())
	}
	if head := gittest.Run(t, root, "rev-parse", "HEAD"); head != tagged {
		t.Errorf("install at the tag moved HEAD: %s -> %s", tagged, head)
	}
	if got := gates(); got != 1 {
		t.Errorf("gate ran %d times, want 1\n%s", got, a.stderr.String())
	}
	if !strings.Contains(a.stderr.String(), "graft: modules not raised: HEAD is released as v0.2.0\n") {
		t.Errorf("install does not say why the modules stay:\n%s", a.stderr.String())
	}

	gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "after the release")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	next := gittest.Run(t, root, "rev-parse", "HEAD")
	a = newGatePassAppForRoot(root)
	if err := a.Run(t.Context(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, a.stderr.String())
	}
	if parent := gittest.Run(t, root, "rev-parse", "HEAD^"); parent != next {
		t.Errorf("install past the tag made no raise over %s\n%s", next, a.stderr.String())
	}
}

// A gate whose tools or inputs changed while it ran keeps no pass, and says
// what changed: the next gate of the commit runs in full.
func TestGatePassNotKeptNamesWhatChanged(t *testing.T) {
	a, repo, _ := mergeApp(t, "true")
	var stderr strings.Builder
	a.Stderr = &stderr
	version := "1.0"
	gatePassKeyHook = func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error) {
		return "key-" + version, map[string]string{"tree": "same", "tools": version, commitPart: version}, nil
	}
	t.Cleanup(func() { gatePassKeyHook = nil })
	cfg := &config.Config{}
	base, _ := gateBase(repo, cfg, "")
	run := func() error { version = "1.1"; return nil }
	if err := a.cachedGate(t.Context(), repo, cfg, &tasks.Runner{GraftVersion: "synthetic"}, base, gateOnDemand, run); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "the pass is not kept: the version of a tool changed while it ran\n") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}
