package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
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
	files, err := filepath.Glob(filepath.Join(mustPassDir(t), "*.json"))
	if err != nil || len(files) != 0 {
		t.Fatalf("failed gate pass files = %v, err = %v", files, err)
	}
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
	if err := a.cachedGate(context.Background(), repo, cfg, runner, base, run); err != nil {
		t.Fatal(err)
	}
	if err := a.cachedGate(context.Background(), repo, cfg, runner, base, run); err != nil {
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
