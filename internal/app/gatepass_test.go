package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/checks"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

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
}

func TestGatePassKeyNormalizesBuildParallelismAndKeepsOtherFlags(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	t.Setenv("GOFLAGS", "-p=1 -modcacherw")
	first, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOFLAGS", "-p=8 -modcacherw")
	second, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil || second != first {
		t.Fatalf("different -p changed key: %q %q (%v)", first, second, err)
	}
	t.Setenv("GOFLAGS", "-p=8 -modcacherw -tags=contractA")
	third, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil || third == first {
		t.Fatalf("other GOFLAGS did not change key: %q %q (%v)", first, third, err)
	}
}

func TestGatePassKeyIgnoresModulesHold(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	t.Setenv("GRAFT_MODULES_HOLD", "1")
	first, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_MODULES_HOLD", "0")
	second, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil || second != first {
		t.Fatalf("GRAFT_MODULES_HOLD changed key: %q %q (%v)", first, second, err)
	}
}

func TestGatePassKeyIgnoresHookGitEnvironment(t *testing.T) {
	repo, cfg, runner, configBytes := newGatePassKeyFixture(t)
	first, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "foreign.git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "foreign.index"))
	second, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", configBytes)
	if err != nil || second != first {
		t.Fatalf("hook git environment changed key: %q %q (%v)", first, second, err)
	}
}

func TestGatePassCleanFilterChangesVisibleBytes(t *testing.T) {
	repo, _ := gateBaseRepo(t)
	if err := os.WriteFile(filepath.Join(repo.Root, ".gitattributes"), []byte("*.txt filter=contractA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte("text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGateTestGit(t, repo.Root, "config", "filter.contractA.clean", "sed s/text/clean/g")
	t.Setenv("GOWORK", "off")
	if err := gatePassEligible(t.Context(), repo, &config.Config{}); err != nil {
		t.Fatalf("configured clean filter must allow raw keys: %v", err)
	}
	before, _, err := gatePassInputs(t.Context(), repo, &config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte("clean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, _, err := gatePassInputs(t.Context(), repo, &config.Config{})
	if err != nil || before == after {
		t.Fatalf("filter hid visible bytes: before=%q after=%q err=%v", before, after, err)
	}
}

func TestGatePassDirtyContentsSurviveCommit(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	app, repo := newGatePassAppFixture(t, gatePassShellConfig("printf 'run\\n' >> '"+counter+"'"))
	path := filepath.Join(repo.Root, "source.txt")
	if err := os.WriteFile(path, []byte("same content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := repo.WorkTreeID()
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Gate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "source.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "same synthetic content"); err != nil {
		t.Fatal(err)
	}
	after, err := repo.WorkTreeID()
	if err != nil || after != before {
		t.Fatalf("work tree id changed after commit: %q %q (%v)", before, after, err)
	}
	if err := app.Gate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if countGatePassRuns(t, counter) != 1 {
		t.Fatalf("gate step runs after commit of cached contents = %d, want 1", countGatePassRuns(t, counter))
	}
}

func TestGatePassSymlinkBeforeAfterCommit(t *testing.T) {
	repo, _ := gateBaseRepo(t)
	target := filepath.Join(repo.Root, "link")
	if err := os.Symlink("source.txt", target); err != nil {
		t.Fatal(err)
	}
	before, err := repo.WorkTreeID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "link"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "synthetic symlink"); err != nil {
		t.Fatal(err)
	}
	after, err := repo.WorkTreeID()
	if err != nil || after != before {
		t.Fatalf("symlink work tree id changed after commit: %q %q (%v)", before, after, err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo.Root, "portal")); err != nil {
		t.Fatal(err)
	}
	if err := gatePassEligible(t.Context(), repo, &config.Config{}); err == nil || !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("untracked outside symlink error = %v", err)
	}
}

func gatePassEligible(ctx context.Context, repo *gitx.Repo, cfg *config.Config) error {
	_, _, err := gatePassInputs(ctx, repo, cfg)
	return err
}

func TestGatePassIneligibleIndexAndIgnoredSources(t *testing.T) {
	checkEdit := func(t *testing.T, repo *gitx.Repo) {
		t.Helper()
		before, _, err := gatePassInputs(t.Context(), repo, &config.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte("edited\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		after, _, err := gatePassInputs(t.Context(), repo, &config.Config{})
		if err != nil || after == before {
			t.Fatalf("index setting hid an edit: before=%s after=%s err=%v", before, after, err)
		}
	}
	t.Run("gitlink", func(t *testing.T) {
		repo, _ := gateBaseRepo(t)
		if err := os.Mkdir(filepath.Join(repo.Root, "submodule"), 0o700); err != nil {
			t.Fatal(err)
		}
		empty, err := repo.Git("hash-object", "-t", "tree", "/dev/null")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Git("update-index", "--add", "--cacheinfo", "160000,"+strings.TrimSpace(empty)+",submodule"); err != nil {
			t.Fatal(err)
		}
		if err := gatePassEligible(t.Context(), repo, &config.Config{}); err == nil || !errors.Is(err, errGatePassIneligible) {
			t.Fatalf("gitlink error = %v", err)
		}
	})
	t.Run("skip-worktree", func(t *testing.T) {
		repo, _ := gateBaseRepo(t)
		if _, err := repo.Git("update-index", "--skip-worktree", "source.txt"); err != nil {
			t.Fatal(err)
		}
		checkEdit(t, repo)
	})
	t.Run("assume-unchanged", func(t *testing.T) {
		repo, _ := gateBaseRepo(t)
		if _, err := repo.Git("update-index", "--assume-unchanged", "source.txt"); err != nil {
			t.Fatal(err)
		}
		checkEdit(t, repo)
	})
	t.Run("sparse", func(t *testing.T) {
		repo, _ := gateBaseRepo(t)
		if _, err := repo.Git("config", "core.sparseCheckout", "true"); err != nil {
			t.Fatal(err)
		}
		checkEdit(t, repo)
	})
	t.Run("ignored Go source", func(t *testing.T) {
		repo, _ := gateBaseRepo(t)
		name := "gatepass-hidden-source-" + strings.ReplaceAll(t.Name(), "/", "-") + ".go"
		if err := os.WriteFile(filepath.Join(repo.Root, ".gitignore"), []byte("/gatepass-hidden-source-*.go\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo.Root, name), []byte("package projectA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{}
		cfg.Checks.IgnoredSources.Extensions = config.DefaultSourceExtensions
		findings, err := checks.IgnoredSources(repo, cfg.Checks.IgnoredSources)
		if err != nil || len(findings) == 0 {
			t.Fatalf("ignored source findings = %v, err = %v", findings, err)
		}
		if err := gatePassEligible(context.Background(), repo, cfg); err == nil || !errors.Is(err, errGatePassIneligible) {
			t.Fatalf("ignored source eligibility error = %v", err)
		}
	})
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
	p := gatePassEntry{Schema: 2, Kind: "full-gate", Tree: "tree", Base: "base", Time: now.Add(2 * time.Minute), Passed: true}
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
	if err := gatePassEligible(t.Context(), repo, &config.Config{}); err == nil || !errors.Is(err, errGatePassIneligible) {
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
	if err := gatePassEligible(t.Context(), repo, &config.Config{}); err == nil || !errors.Is(err, errGatePassIneligible) {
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
	if err := gatePassEligible(t.Context(), repo, &config.Config{}); err != nil {
		t.Fatalf("inside symlink rejected: %v", err)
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

	// A dirty tracked edit has its own content key and can be cached.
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
	// Checkout restores Git's executable bit but the fixture was private.
	if err := os.Chmod(filepath.Join(repo.Root, "source.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	call(true)

	// Untracked files are part of the content key too.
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
	if _, err := repo.Git("tag", "v1.0.0"); err != nil {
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
	files := gatePassFiles(t)
	if len(files) != 1 {
		t.Fatalf("failed gate marker files = %v, want one", files)
	}
	if data, err := os.ReadFile(files[0]); err != nil {
		t.Fatal(err)
	} else if entry, ok := decodeGatePass(data); !ok || entry.Passed {
		t.Fatalf("failed gate marker = %s; valid=%v", data, ok)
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
	files := gatePassFiles(t)
	if len(files) != 1 {
		t.Fatalf("cancelled gate marker files = %v, want one failed marker", files)
	}
	if data, err := os.ReadFile(files[0]); err != nil {
		t.Fatal(err)
	} else if entry, ok := decodeGatePass(data); !ok || entry.Passed {
		t.Fatalf("cancelled gate marker = %s; valid=%v", data, ok)
	}
}

func TestGatePassAppGateTaskCacheDoesNotStorePass(t *testing.T) {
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
	if files := gatePassFiles(t); len(files) != 0 {
		t.Fatalf("task cache hit incorrectly created a full-gate pass: %v", files)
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

type gatePassTestBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *gatePassTestBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *gatePassTestBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type gatePassTestApp struct {
	*App
	stdout *gatePassTestBuffer
	stderr *gatePassTestBuffer
}

func newGatePassAppForRoot(root string) *gatePassTestApp {
	stdout, stderr := &gatePassTestBuffer{}, &gatePassTestBuffer{}
	rush := &loadgate.RushRun{}
	rush.Start()
	return &gatePassTestApp{App: &App{Dir: root, ToolVersion: "1.0.0", Stdout: stdout, Stderr: stderr, Rush: rush}, stdout: stdout, stderr: stderr}
}

func newGatePassAppFixture(t *testing.T, configText string) (*gatePassTestApp, *gitx.Repo) {
	t.Helper()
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
	p := gatePassEntry{Schema: 2, Kind: "full-gate", Tree: "synthetic-tree", Base: "synthetic-base", Time: now, Passed: true}
	if err := storeGatePass(dir, "synthetic-key", p); err != nil {
		t.Fatal(err)
	}
	got, ok, err := lookupGatePass(dir, "synthetic-key", p.Tree, p.Base, now)
	if err != nil || !ok || got.Tree != p.Tree || got.Base != p.Base || !got.Time.Equal(p.Time) {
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
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Schema != 2 {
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
	tree, err := repo.WorkTreeID()
	if err != nil {
		t.Fatal(err)
	}
	previous := gatePassKeyHook
	gatePassKeyHook = func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error) {
		return "synthetic-key", map[string]string{"tree": tree, "base": "base-part"}, nil
	}
	t.Cleanup(func() { gatePassKeyHook = previous })
	cfg := &config.Config{}
	var stderr strings.Builder
	a := &App{Stderr: &stderr}
	runner := &tasks.Runner{GraftVersion: "synthetic"}
	runs := 0
	run := func() error { runs++; return nil }
	if err := a.cachedGate(context.Background(), repo, cfg, runner, base, true, run); err != nil {
		t.Fatal(err)
	}
	if err := a.cachedGate(context.Background(), repo, cfg, runner, base, true, run); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || !strings.Contains(stderr.String(), "skipped (cache; --no-cache runs it)") {
		t.Fatalf("runs = %d, stderr = %q", runs, stderr.String())
	}
	if _, ok, err := lookupGatePass(mustPassDir(t), "synthetic-key", tree, base, time.Now()); err != nil || !ok {
		t.Fatalf("stored pass valid = %v, err = %v", ok, err)
	}
}

func TestGatePassHitConcurrentEdit(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	app, repo := newGatePassAppFixture(t, gatePassShellConfig("true"))
	if err := app.Gate(context.Background()); err != nil {
		t.Fatal(err)
	}
	previous := gatePassAfterLookupHook
	gatePassAfterLookupHook = func() {
		gatePassAfterLookupHook = nil
		if err := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte("edited after pass lookup\n"), 0o600); err != nil {
			panic(err)
		}
	}
	t.Cleanup(func() { gatePassAfterLookupHook = previous })
	opened, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	base, _ := gateBase(opened, cfg, "")
	var stderr strings.Builder
	a := &App{Stderr: &stderr}
	runner := app.runner(opened, cfg)
	runs := 0
	err = a.cachedGate(context.Background(), opened, cfg, runner, base, true, func() error { runs++; return nil })
	if !errors.Is(err, errGatePassRestart) || runs != 0 {
		t.Fatalf("cached gate = %v, runs=%d; want restart without treating hit as pass", err, runs)
	}
}

func TestGatePassGateEditDuringRunDoesNotStore(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	app, repo := newGatePassAppFixture(t, gatePassShellConfig("printf 'changed during gate\\n' > source.txt"))
	path := filepath.Join(repo.Root, "source.txt")
	if err := os.WriteFile(path, []byte("before gate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opened, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	base, _ := gateBase(opened, cfg, "")
	runner := app.runner(opened, cfg)
	state, err := prepareGatePass(context.Background(), opened, cfg, runner, base)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Gate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(state.dir, state.key+".json")); !os.IsNotExist(err) {
		t.Fatalf("pass for pre-gate tree was stored: data=%s err=%v", data, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "changed during gate\n" {
		t.Fatalf("gate step did not edit source: %q (%v)", got, err)
	}
}

func TestGatePassTimeoutFailureAndInterruptedRun(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	app, repo := newGatePassAppFixture(t, gatePassShellConfig("true"))
	opened, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	base, _ := gateBase(opened, cfg, "")
	runner := app.runner(opened, cfg)
	state, err := prepareGatePass(context.Background(), opened, cfg, runner, base)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	// A later failed attempt must win over an earlier run that finishes late.
	time.Sleep(time.Millisecond)
	a := &App{Stderr: &strings.Builder{}}
	a.markGatePassFailure(state, base, time.Now())
	a.keepGatePass(context.Background(), opened, cfg, runner, base, state, started)
	readEntry := func() gatePassEntry {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(state.dir, state.key+".json"))
		if err != nil {
			t.Fatal(err)
		}
		entry, ok := decodeGatePass(data)
		if !ok {
			t.Fatalf("invalid gate marker: %s", data)
		}
		return entry
	}
	entry := readEntry()
	if entry.Passed || entry.Time.Before(started) {
		t.Fatalf("late success replaced failed marker: %+v", entry)
	}

	// A lock timeout followed by a failed fallback run also records failure.
	if err := os.Remove(filepath.Join(state.dir, state.key+".json")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	lockPath := filepath.Join(state.dir, state.key+".lock")
	held, err := lock.Acquire(context.Background(), lockPath, time.Second, "synthetic holder", &strings.Builder{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	previousHook := gatePassKeyHook
	gatePassKeyHook = func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error) {
		cancel()
		return state.key, map[string]string{"tree": state.tree}, nil
	}
	runErr := errors.New("synthetic gate failure")
	err = a.cachedGate(ctx, opened, cfg, runner, base, true, func() error { return runErr })
	gatePassKeyHook = previousHook
	cancel()
	_ = held.Release()
	if !errors.Is(err, runErr) {
		t.Fatalf("fallback result = %v, want %v", err, runErr)
	}
	entry = readEntry()
	if entry.Passed {
		t.Fatalf("fallback failure marker = %+v", entry)
	}
	_ = repo
}

func mustPassDir(t *testing.T) string {
	t.Helper()
	dir, err := passDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
