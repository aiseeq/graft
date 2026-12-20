package tasks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

func TestInstallGateGraphFindsDepsAndNestedTasks(t *testing.T) {
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"plain":  {},
		"leaf":   {Run: []config.Step{{Install: &config.InstallStep{Path: "bin/tool"}}}},
		"middle": {Run: []config.Step{{Task: "leaf"}}},
		"root":   {Deps: []string{"plain", "middle"}},
	}}
	for name, want := range map[string]bool{"root": true, "middle": true, "leaf": true, "plain": false, "unknown": false} {
		if got := hasInstallInGraph(cfg, name); got != want {
			t.Errorf("hasInstallInGraph(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestInstallGateDirtyRunnerSharesCheckedCloneAcrossInstalls(t *testing.T) {
	if testing.Short() {
		t.Skip("builds synthetic Go binaries")
	}
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	base := t.TempDir()
	root := filepath.Join(base, "projectA")
	destA, destB := filepath.Join(base, "bin-a"), filepath.Join(base, "bin-b")
	count, paths := filepath.Join(base, "gate-count"), filepath.Join(base, "build-paths")
	t.Setenv("TMPDIR", filepath.Join(base, "tmp"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	for _, p := range []string{root, filepath.Join(base, "tmp")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	text := `schema: 1
version: {mode: none}
gate:
  - sh: "touch .gate-ok; printf x >> 'COUNT'"
go_vet: {enabled: false, reason: synthetic fixture}
go_fmt: {enabled: false, reason: synthetic fixture}
tasks:
  build-a:
    run:
      - sh: "test -f .gate-ok && pwd >> 'PATHS' && go build -o bin/a ."
  build-b:
    run:
      - sh: "test -f .gate-ok && pwd >> 'PATHS' && go build -o bin/b ."
  install-a:
    deps: [build-a]
    run: [{install: bin/a, to: 'DEST_A'}]
  install-b:
    deps: [build-b]
    run: [{install: bin/b, to: 'DEST_B'}]
  all:
    deps: [install-a, install-b]
`
	text = strings.NewReplacer("COUNT", count, "PATHS", paths, "DEST_A", destA, "DEST_B", destB).Replace(text)
	files := map[string]string{".graft.yaml": text, ".gitignore": "bin/\n.gate-ok\n", "go.mod": "module example.com/projecta\n\ngo 1.22\n", "main.go": "package main\nfunc main() {}\n"}
	for name, body := range files {
		writeFile(t, filepath.Join(root, name), body)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "fixture")
	writeFile(t, filepath.Join(root, "docs/tasks/x.md"), "dirty\n")
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(root, cfg, os.Stdout, os.Stderr)
	defer r.Close()
	if err := r.Run(context.Background(), "all", nil); err != nil {
		t.Fatalf("install graph: %v", err)
	}
	gotCount, err := os.ReadFile(count)
	if err != nil || string(gotCount) != "x" {
		t.Fatalf("gate count %q, err %v", gotCount, err)
	}
	gotPaths, err := os.ReadFile(paths)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(gotPaths))
	if len(lines) != 2 || lines[0] != lines[1] || strings.Contains(lines[0], root) {
		t.Fatalf("build roots = %q, want same checked clone", gotPaths)
	}
	for _, dest := range []string{destA, destB} {
		if _, err := os.Stat(filepath.Join(dest, "a")); dest == destA && err != nil {
			t.Errorf("install A: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dest, "b")); dest == destB && err != nil {
			t.Errorf("install B: %v", err)
		}
	}
}

func TestInstallSnapshotRebuildsAfterInstallPrepareAdvancesHead(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "projectA")
	destA, destB := filepath.Join(base, "bin-a"), filepath.Join(base, "bin-b")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf(`schema: 1
version: {mode: none}
go_vet: {enabled: false, reason: synthetic fixture}
go_fmt: {enabled: false, reason: synthetic fixture}
tasks:
  build-a: {run: [[go, build, -o, bin/a, .]]}
  install-a:
    deps: [build-a]
    run: [{install: bin/a, to: %q}]
  build-b: {run: [[go, build, -o, bin/b, .]]}
  install-b:
    deps: [build-b]
    run: [{install: bin/b, to: %q}]
  all: {deps: [install-a, install-b]}
`, destA, destB)
	files := map[string]string{
		".graft.yaml": text,
		".gitignore":  "bin/\n",
		"go.mod":      "module example.com/projecta\n\ngo 1.22\n",
		"main.go":     "package main\nimport \"fmt\"\nfunc main() { fmt.Print(\"old\") }\n",
	}
	for name, body := range files {
		writeFile(t, filepath.Join(root, name), body)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "fixture")
	writeFile(t, filepath.Join(root, "docs/tasks/PROJ-123.md"), "local dirty file\n")
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(root, cfg, os.Stdout, os.Stderr)
	defer r.Close()
	prepareCalls := 0
	r.InstallPrepare = func(context.Context) error {
		prepareCalls++
		if prepareCalls != 2 {
			return nil
		}
		writeFile(t, filepath.Join(root, "main.go"), "package main\nimport \"fmt\"\nfunc main() { fmt.Print(\"raised\") }\n")
		gittest.Run(t, root, "add", "main.go")
		gittest.Run(t, root, "commit", "-q", "-m", "raised head")
		return nil
	}
	if err := r.Run(context.Background(), "all", nil); err != nil {
		t.Fatalf("install graph: %v", err)
	}
	if prepareCalls != 2 {
		t.Fatalf("InstallPrepare called %d times, want 2", prepareCalls)
	}
	for _, binary := range []string{filepath.Join(destA, "a"), filepath.Join(destB, "b")} {
		got, err := exec.Command(binary).Output()
		if err != nil {
			t.Fatalf("run %s: %v", binary, err)
		}
		want := "old"
		if filepath.Base(filepath.Dir(binary)) == "bin-b" {
			want = "raised"
		}
		if string(got) != want {
			t.Errorf("%s output = %q, want %q", binary, got, want)
		}
	}
}

func TestInstallGateDirtyCloneRefusesLocalReplaceOutsideRoot(t *testing.T) {
	root, dest, tmp, _ := snapshotProject(t, map[string]string{"go.mod": "module example.org/projecta\n\ngo 1.22\n\nreplace example.com/m => ../outside\n"})
	writeFile(t, filepath.Join(filepath.Dir(root), "outside/go.mod"), "module example.com/m\n\ngo 1.22\n")
	writeFile(t, filepath.Join(root, "docs/tasks/x.md"), "dirty\n")
	out, err := runInstall(t, root)
	if err == nil || !strings.Contains(err.Error(), "cannot be built in a clean clone") || !strings.Contains(err.Error(), "outside the repository") {
		t.Fatalf("local replace refusal = %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed despite unsafe replace: %v", err)
	}
	noClone(t, root, tmp)
}

func TestInstallGateFailsBeforeInstallOnRedGate(t *testing.T) {
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": strings.Replace(installConfig, "version: {mode: none}", "version: {mode: none}\ngate: [{sh: exit 1}]", 1)})
	writeFile(t, filepath.Join(root, "docs/tasks/x.md"), "dirty\n")
	out, err := runInstall(t, root)
	if err == nil || !strings.Contains(err.Error(), "gate") {
		t.Fatalf("red gate result = %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed after red gate: %v", err)
	}
}

func TestInstallGateCleanTreeRunsOnceBeforeInstall(t *testing.T) {
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	count := filepath.Join(t.TempDir(), "gate-count")
	configText := withGate(installConfig, fmt.Sprintf("printf x >> %q", count))
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml": configText,
	})
	out, err := runInstall(t, root)
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	got, err := os.ReadFile(count)
	if err != nil || string(got) != "x" {
		t.Fatalf("gate count = %q, err %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); err != nil {
		t.Fatalf("install did not run after the gate: %v", err)
	}
}

func TestInstallGateCleanThenDirtyRunsAgainInClone(t *testing.T) {
	base := t.TempDir()
	count, paths := filepath.Join(base, "gate-count"), filepath.Join(base, "gate-paths")
	configText := strings.Replace(installConfig, "version: {mode: none}", "version: {mode: none}\ngate: [{sh: \"printf x >> 'COUNT'; pwd >> 'PATHS'\"}]", 1)
	configText += `  build-two:
    run: [[go, build, -o, bin/tool-two, .]]
  install-two:
    deps: [build-two]
    run: [{install: bin/tool-two, to: 'DEST'}]
`
	configText = strings.NewReplacer("COUNT", count, "PATHS", paths).Replace(configText)
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": configText})
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(root, cfg, os.Stdout, os.Stderr)
	defer r.Close()
	if err := r.Run(context.Background(), "install", nil); err != nil {
		t.Fatalf("first install: %v", err)
	}
	writeFile(t, filepath.Join(root, "docs/tasks/x.md"), "dirty after first install\n")
	if err := r.Run(context.Background(), "install-two", nil); err != nil {
		t.Fatalf("second install: %v", err)
	}
	got, err := os.ReadFile(count)
	if err != nil || string(got) != "xx" {
		t.Fatalf("gate count = %q, err %v; want one gate per source tree", got, err)
	}
	got, err = os.ReadFile(paths)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(got))
	if len(lines) != 2 || lines[0] != root || lines[1] == root {
		t.Fatalf("gate roots = %q, want main tree then clean clone", got)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool-two")); err != nil {
		t.Fatalf("second install did not run: %v", err)
	}
}

func TestInstallGateCacheHitUsesPreexistingEntry(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	marker := "ran"
	root, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": `schema: 1
version: {mode: none}
tasks:
  cached:
    cache: tree
    run: [[touch, ran]]
`})
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	r := NewRunner(root, cfg, &out, &out)
	defer r.Close()
	key, parts, err := r.cacheKey(context.Background(), "cached", nil)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := taskcache.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := taskcache.Store(dir, key, taskcache.Entry{Project: root, Task: "cached", Time: time.Now(), Parts: parts}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background(), "cached", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, marker)); !os.IsNotExist(err) {
		t.Fatalf("cached task executed instead of hitting the preexisting entry: %v", err)
	}
	if !strings.Contains(out.String(), "skipped (cache") {
		t.Fatalf("cache hit was not reported: %s", out.String())
	}
}

func TestInstallGateCacheReadErrorRunsTask(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	marker := "ran"
	root, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": `schema: 1
version: {mode: none}
tasks:
  cached:
    cache: tree
    run: [[touch, ran]]
`})
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	r := NewRunner(root, cfg, &out, &out)
	defer r.Close()
	key, _, err := r.cacheKey(context.Background(), "cached", nil)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := taskcache.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, key+".json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background(), "cached", nil); err != nil {
		t.Fatalf("cache read failure should fall back to running: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, marker)); err != nil {
		t.Fatalf("task did not run after cache read failure: %v", err)
	}
}

func TestInstallGateCacheIgnoredForInstallGraph(t *testing.T) {
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	base := t.TempDir()
	count := filepath.Join(base, "gate-count")
	configText := strings.Replace(installConfig, "  install:\n", "  install:\n    cache: tree\n", 1)
	configText = withGate(configText+`  all:
    cache: tree
    deps: [install]
`, fmt.Sprintf("printf x >> %q", count))
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml": configText,
	})
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	r := NewRunner(root, cfg, &out, &out)
	err = r.Run(context.Background(), "all", nil)
	err = errors.Join(err, r.Close())
	if err != nil {
		t.Fatalf("all: %v\n%s", err, &out)
	}
	if !strings.Contains(out.String(), "install: cache ignored: install always runs the gate") || !strings.Contains(out.String(), "all: cache ignored: install always runs the gate") {
		t.Fatalf("missing cache warning: %s", &out)
	}
	got, err := os.ReadFile(count)
	if err != nil || string(got) != "x" {
		t.Fatalf("gate count = %q, err %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); err != nil {
		t.Fatalf("install did not run: %v", err)
	}
}

func TestInstallGateNestedInstallDoesNotRecurseBeforeRedGate(t *testing.T) {
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	configText := withGate(installConfig, "true")
	configText = strings.Replace(configText, "\ntasks:", "\n  - task: install\n  - sh: exit 1\ntasks:", 1)
	root, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": configText})
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(root, cfg, &strings.Builder{}, &strings.Builder{})
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	err = errors.Join(r.Run(ctx, "install", nil), r.Close())
	if err == nil || !strings.Contains(err.Error(), "gate") {
		t.Fatalf("red gate after nested install = %v, want gate failure (and bounded recursion check)", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("nested install recursed until the test deadline: %v", err)
	}
}

func TestInstallGateNestedTaskDoesNotRecurseAndRedGateRefusesInstall(t *testing.T) {
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	count := filepath.Join(t.TempDir(), "gate-count")
	configText := withGate(installConfig+`  inner:
    run: [{task: install}]
  all:
    run: [{task: inner}]
`, fmt.Sprintf("printf x >> %q; exit 1", count))
	configText = strings.Replace(configText, "\ntasks:", "\n  - task: install\ntasks:", 1)
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml": configText,
	})
	out, err := runTask(t, root, "all")
	if err == nil || !strings.Contains(err.Error(), "gate") {
		t.Fatalf("red nested install result = %v\n%s", err, out)
	}
	got, readErr := os.ReadFile(count)
	if readErr != nil || string(got) != "x" {
		t.Fatalf("gate count = %q, err %v; recursion or skipped gate", got, readErr)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed after nested red gate: %v", err)
	}
}

func TestInstallGateInstallDepsShareRedGateRefusal(t *testing.T) {
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	base := t.TempDir()
	count := filepath.Join(base, "gate-count")
	destA, destB := filepath.Join(base, "dest-a"), filepath.Join(base, "dest-b")
	configText := fmt.Sprintf(`schema: 1
version: {mode: none}
gate: [{sh: "printf x >> '%s'; exit 1"}]
go_vet: {enabled: false, reason: fixture}
go_fmt: {enabled: false, reason: fixture}
tasks:
  install-a:
    run: [{install: source-a, to: '%s'}]
  install-b:
    run: [{install: source-b, to: '%s'}]
`, count, destA, destB)
	root, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": configText, "source-a": "a", "source-b": "b"})
	var out strings.Builder
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(root, cfg, &out, &out)
	failed := make(map[string]error)
	depsErr := r.RunDepsWithAdvisory(context.Background(), []string{"install-a", "install-b"}, func(name string, err error) bool {
		failed[name] = err
		return true
	})
	for _, failure := range failed {
		depsErr = errors.Join(depsErr, failure)
	}
	err = errors.Join(depsErr, r.Close())
	if err == nil || !strings.Contains(err.Error(), "gate") {
		t.Fatalf("red install deps = %v\n%s", err, out.String())
	}
	for _, name := range []string{"install-a", "install-b"} {
		if failure := failed[name]; failure == nil || !strings.Contains(failure.Error(), "gate") {
			t.Errorf("%s failure = %v, want gate refusal", name, failure)
		}
	}
	got, readErr := os.ReadFile(count)
	if readErr != nil || string(got) != "x" {
		t.Fatalf("gate count = %q, err %v; want one shared gate result", got, readErr)
	}
	for _, dest := range []string{destA, destB} {
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Errorf("red gate installed into %s: %v", dest, err)
		}
	}

	noGateConfig := strings.Replace(configText, fmt.Sprintf("gate: [{sh: \"printf x >> '%s'; exit 1\"}]\n", count), "", 1)
	noGateDestA, noGateDestB := filepath.Join(base, "no-gate-a"), filepath.Join(base, "no-gate-b")
	noGateConfig = strings.ReplaceAll(noGateConfig, destA, noGateDestA)
	noGateConfig = strings.ReplaceAll(noGateConfig, destB, noGateDestB)
	noGateRoot, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": noGateConfig, "source-a": "a", "source-b": "b"})
	noGateCfg, err := config.Load(noGateRoot)
	if err != nil {
		t.Fatal(err)
	}
	noGateRunner := NewRunner(noGateRoot, noGateCfg, &out, &out)
	noGateFailures := make(map[string]error)
	noGateErr := noGateRunner.RunDepsWithAdvisory(context.Background(), []string{"install-a", "install-b"}, func(name string, err error) bool {
		noGateFailures[name] = err
		return true
	})
	noGateErr = errors.Join(noGateErr, noGateRunner.Close())
	if noGateErr != nil || len(noGateFailures) != 0 {
		t.Fatalf("install deps without a gate failed: %v; failures %#v", noGateErr, noGateFailures)
	}
	for _, dest := range []string{noGateDestA, noGateDestB} {
		if _, err := os.Stat(dest); err != nil {
			t.Errorf("install without gate did not create %s: %v", dest, err)
		}
	}
}

func TestInstallGateCanceledWhileWaitingForGateLock(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(root, cfg, &strings.Builder{}, &strings.Builder{})
	defer r.Close()
	started, release := make(chan struct{}), make(chan struct{})
	r.InstallGate = func(context.Context) error {
		close(started)
		<-release
		return nil
	}
	first := make(chan error, 1)
	go func() { first <- r.runInstallGate(context.Background()) }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	waitStarted := make(chan struct{})
	waiting := make(chan error, 1)
	go func() {
		close(waitStarted)
		waiting <- r.runInstallGate(ctx)
	}()
	<-waitStarted
	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting gate call = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first gate call = %v", err)
	}
}

func TestCloneHeadCanceledBeforeCreatingClone(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := cloneHead(ctx, repo, "HEAD"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cloneHead = %v, want context.Canceled", err)
	}
}

func TestCloneHeadCanceledAfterCloneStartsRemovesPartialClone(t *testing.T) {
	root, _, tmp, _ := snapshotProject(t, nil)
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	writeFile(t, filepath.Join(fakeBin, "git"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(fakeBin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	guardKilled := make(chan struct{})
	var guard *time.Timer
	_, _, _, err = cloneHeadWithGit(ctx, repo, "HEAD", func(ctx context.Context, dir string, args ...string) error {
		if slices.Contains(args, "clone") {
			return runCloneGitStarted(ctx, dir, func(cmd *exec.Cmd) {
				close(started)
				cancel()
				guard = time.AfterFunc(2*time.Second, func() {
					close(guardKilled)
					_, _ = akitproc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
				})
			}, args...)
		}
		return errors.New("unexpected git command after cancellation")
	})
	if guard != nil {
		guard.Stop()
	}
	select {
	case <-guardKilled:
		t.Fatal("clone command did not stop when its context was canceled")
	default:
	}
	select {
	case <-started:
	default:
		t.Fatal("clone command did not start")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cloneHead = %v, want context.Canceled", err)
	}
	left, readErr := filepath.Glob(filepath.Join(tmp, clonePattern+"*"))
	if readErr != nil || len(left) != 0 {
		t.Fatalf("partial clone directories = %q, err %v", left, readErr)
	}
}

func TestInstallGateDirtyCloneRejectsAbsoluteReplaceIntoRoot(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, map[string]string{
		"m/go.mod": "module example.com/m\n\ngo 1.22\n",
		"m/m.go":   "package m\n\nconst Word = \"committed\"\n",
		"main.go":  "package main\n\nimport \"example.com/m\"\n\nfunc main() { _ = m.Word }\n",
	})
	mod := fmt.Sprintf("module example.org/projecta\n\ngo 1.22\n\nrequire example.com/m v0.0.0\n\nreplace example.com/m => %s/m\n", filepath.ToSlash(root))
	writeFile(t, filepath.Join(root, "go.mod"), mod)
	gittest.Run(t, root, "add", "go.mod")
	gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "absolute replace fixture")
	writeFile(t, filepath.Join(root, "m/m.go"), "package m\n\nconst Word = \"uncommitted\"\n")
	out, err := runInstall(t, root)
	if err == nil || !strings.Contains(err.Error(), "cannot be built in a clean clone") || !strings.Contains(err.Error(), "outside the repository") {
		t.Fatalf("absolute replace install = %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed despite absolute replace refusal: %v", err)
	}
}

func TestInstallGateRefusesGateCommit(t *testing.T) {
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	dir := t.TempDir()
	flag := filepath.Join(dir, "committed")
	gate := fmt.Sprintf("if [ ! -e %q ]; then touch %q .gate-commit-marker; git add .gate-commit-marker; git -c user.name=Test -c user.email=test@example.invalid commit -q -m gate; fi", flag, flag)
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml": withGate(installConfig, gate),
	})
	out, err := runInstall(t, root)
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("install after gate commit = %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed after gate moved HEAD: %v", err)
	}
}

func TestInstallGateFindsUntrackedWhenGitStatusHidesIt(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml": withGate(installConfig, "touch gate-output.txt"),
	})
	gittest.Run(t, root, "config", "status.showUntrackedFiles", "no")
	out, err := runInstall(t, root)
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("install after gate creates hidden untracked file = %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed after the gate changed the tree: %v", err)
	}
}

func withGate(configText, gate string) string {
	return strings.Replace(configText, "version: {mode: none}", "version: {mode: none}\ngate:\n  - sh: "+fmt.Sprintf("%q", gate), 1)
}

func runTask(t *testing.T, root, task string) (string, error) {
	t.Helper()
	var out strings.Builder
	cfg, err := config.Load(root)
	if err != nil {
		return "", err
	}
	r := NewRunner(root, cfg, &out, &out)
	err = errors.Join(r.Run(context.Background(), task, nil), r.Close())
	return out.String(), err
}

func TestInstallGateRejectsTreeChangedAfterGate(t *testing.T) {
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml": strings.Replace(installConfig, "version: {mode: none}", "version: {mode: none}\ngate: [{sh: \"printf '\\\\n// changed\\\\n' >> main.go\"}]", 1),
	})
	out, err := runInstall(t, root)
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("install result = %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed after tree changed: %v", err)
	}
}

func TestInstallGateRefusesHeadMovedByJournalCommit(t *testing.T) {
	for _, tc := range []struct{ name, tail string }{
		{name: "journal only", tail: "printf note >> docs/tasks/x.md"},
		{name: "outside too", tail: "printf note >> docs/tasks/x.md; printf x > outside.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgText := strings.Replace(installConfig, "deps: [build]", "deps: [build, journal]", 1) + "  journal:\n    run: [{sh: \"printf note >> docs/tasks/x.md && git add docs/tasks/x.md && git -c user.name=Test -c user.email=test@example.invalid commit -q -m journal && printf more >> docs/tasks/x.md; " + tc.tail + "\"}]\n"
			// The dependency runs after the gate and advances HEAD in the journal.
			root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": cfgText, "docs/tasks/x.md": "# PROJ-123\n"})
			out, err := runInstall(t, root)
			if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
				t.Fatalf("install = %v\n%s", err, out)
			}
			if _, statErr := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(statErr) {
				t.Fatalf("installed after gate refusal: %v", statErr)
			}
		})
	}
}

func TestInstallModifiedBinaryJournalRetryHint(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		hint         bool
	}{
		{name: "journal only", change: "printf note >> docs/tasks/x.md"},
		{name: "outside too", change: "printf note >> docs/tasks/x.md; printf x > outside.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _, _, head := snapshotProject(t, nil)
			writeFile(t, filepath.Join(root, "docs/tasks/x.md"), "# PROJ-123\nnote\n")
			if strings.Contains(tc.change, "outside.txt") {
				writeFile(t, filepath.Join(root, "outside.txt"), "x")
			}
			cmd := exec.Command("go", "build", "-o", filepath.Join(root, "bin/tool"), ".")
			cmd.Dir = root
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go build: %v\n%s", err, output)
			}
			repo, err := gitx.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			_, err = prepareInstall(context.Background(), repo, head, filepath.Join(root, "bin/tool"), t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "refusing uncommitted binary") {
				t.Fatalf("prepareInstall = %v", err)
			}
			got := strings.Contains(err.Error(), "retry install to build the binary in a clean clone")
			if got != tc.hint {
				t.Fatalf("error %q, retry hint=%v want %v", err, got, tc.hint)
			}
		})
	}
}

func TestInstallJournalAfterBuildBeforeNonGoCandidateRefusesWithoutPartialInstall(t *testing.T) {
	const cfgText = `schema: 1
version: {mode: none}
tasks:
  build:
    run: [[go, build, -o, bin/tool, .]]
  journal:
    run: [{sh: "printf note >> docs/tasks/x.md"}]
  install:
    deps: [build, journal]
    run:
      - {install: bin/tool, to: 'DEST'}
      - {install: units/projectA.slice, to: 'DEST'}
`
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": cfgText, "units/projectA.slice": "[Slice]\n"})
	out, err := runInstall(t, root)
	if err == nil {
		t.Fatalf("install accepted dirty clone: %s", out)
	}
	for _, name := range []string{"tool", "projectA.slice"} {
		if _, statErr := os.Stat(filepath.Join(dest, name)); !os.IsNotExist(statErr) {
			t.Errorf("%s was partially installed: %v", name, statErr)
		}
	}
}

func TestInstallJournalAppearingDuringAdmissionBuildsInClone(t *testing.T) {
	root, dest, _, head := snapshotProject(t, map[string]string{
		".graft.yaml": withGate(installConfig, "true"),
	})
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(root, cfg, os.Stdout, os.Stderr)
	defer r.Close()
	called := false
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		called = true // This is the simulated end of the queue wait.
		writeFile(t, filepath.Join(root, "docs/tasks/PROJ-123.md"), "queued note\n")
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	if err := r.Run(context.Background(), "install", nil); err != nil {
		t.Fatalf("install after admission journal write: %v", err)
	}
	if !called {
		t.Fatal("gate did not reach admission")
	}
	if got, modified := installedRevision(t, dest); got != head || modified != "false" {
		t.Fatalf("installed build info = revision %q modified %q; want HEAD %q and clean clone", got, modified, head)
	}
}

func TestInstallJournalWrittenDuringBuildRepeatsOnceInCleanClone(t *testing.T) {
	count := filepath.Join(t.TempDir(), "build-count")
	configText := strings.Replace(installConfig, "[[go, build, -o, bin/tool, .]]",
		"[{sh: \"printf x >> 'COUNT'; printf UNGATED >> 'ROOT/docs/tasks/x.md'; go build -o bin/tool .\"}]", 1)
	configText = strings.ReplaceAll(configText, "COUNT", count)
	root, dest, _, head := snapshotProject(t, map[string]string{".graft.yaml": configText, "main.go": r5EmbedDirMain})
	out, err := runInstall(t, root)
	if err != nil {
		t.Fatalf("install after build journal write: %v\n%s", err, out)
	}
	if strings.Count(out, "repeating deps and steps in a clean clone") != 1 {
		t.Fatalf("retry message count = %d, want one:\n%s", strings.Count(out, "repeating deps and steps in a clean clone"), out)
	}
	if got, err := os.ReadFile(count); err != nil || string(got) != "xx" {
		t.Fatalf("build count = %q, %v, want exactly two", got, err)
	}
	got, err := exec.Command(filepath.Join(dest, "tool")).CombinedOutput()
	if err != nil || strings.Contains(string(got), "UNGATED") {
		t.Fatalf("installed clone binary includes journal bytes: %q, %v", got, err)
	}
	if revision, modified := installedRevision(t, dest); revision != head || modified != "false" {
		t.Fatalf("installed build info = %q, %q; want %q, false", revision, modified, head)
	}
}

func TestInstallGateRejectsDocsTasksSymlinkReplacement(t *testing.T) {
	configText := withGate(installConfig, "rm -rf docs/tasks; mkdir -p docs/tasks; printf replacement > docs/tasks/x.md")
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": configText})
	// Make docs/tasks itself a tracked symlink, then let the gate replace it
	// with a directory. The changed path is the boundary, not a journal file.
	gittest.Run(t, root, "rm", "-r", "docs/tasks")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../elsewhere", filepath.Join(root, "docs/tasks")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "journal symlink")
	out, err := runInstall(t, root)
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("symlink replacement result = %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed after docs/tasks boundary replacement: %v", err)
	}
}

func TestInstallGateRejectsDocsTasksSymlinkSwitch(t *testing.T) {
	const configText = `schema: 1
version: {mode: none}
gate: [{sh: "ln -sfn ../B docs/tasks"}]
tasks:
  build:
    run: [{sh: 'mkdir -p bin; cat docs/tasks/input > bin/tool'}]
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
`
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml": configText,
		"A/input":     "checked\n",
		"B/input":     "not checked\n",
	})
	gittest.Run(t, root, "rm", "-r", "docs/tasks")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../A", filepath.Join(root, "docs/tasks")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "projectA journal symlink")
	out, err := runInstall(t, root)
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("symlink switch result = %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed after docs/tasks symlink switch: %v", err)
	}
}

func TestInstallTreeCleanSeesIgnoredDirtySubmodule(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	module := filepath.Join(t.TempDir(), "vendorlib")
	writeFile(t, filepath.Join(module, "lib.go"), "package vendorlib\n")
	gittest.Run(t, module, "init", "-q", "-b", "main")
	gittest.Run(t, module, "add", "-A")
	gittest.Run(t, module, "commit", "-q", "-m", "vendorlib")
	gittest.Run(t, root, "-c", "protocol.file.allow=always", "submodule", "add", "-q", module, "vendorlib")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "add vendorlib")
	writeFile(t, filepath.Join(root, "vendorlib/lib.go"), "package vendorlib\n// dirty\n")
	gittest.Run(t, root, "config", "submodule.vendorlib.ignore", "all")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	clean, journalChanged, err := installTreeClean(repo)
	if err != nil {
		t.Fatal(err)
	}
	if clean || journalChanged {
		t.Fatalf("ignored dirty submodule returned clean=%v journalChanged=%v; want both false", clean, journalChanged)
	}
}

func TestInstallGateInCloneGetsHeadAsGateBase(t *testing.T) {
	base := filepath.Join(t.TempDir(), "gate-base")
	configText := strings.Replace(installConfig, "version: {mode: none}", "version: {mode: none}\ngate: [{sh: \"printf '%s' \\\"$GRAFT_GATE_BASE\\\" > 'OUTFILE'\"}]", 1)
	configText = strings.ReplaceAll(configText, "OUTFILE", base)
	root, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": configText})
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "docs/tasks/x.md"), "dirty: install builds HEAD in a clone\n")
	r := NewRunner(root, cfg, os.Stdout, os.Stderr)
	defer r.Close()
	if err := r.Run(context.Background(), "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	drop, err := gitx.LocalEnvVars()
	if err != nil {
		t.Fatal(err)
	}
	headCmd := exec.Command("git", "-C", root, "rev-parse", "HEAD")
	headCmd.Env = gitx.Without(os.Environ(), drop)
	head, err := headCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimSpace(string(head)); string(got) != want {
		t.Fatalf("GRAFT_GATE_BASE in the clone gate = %q, want HEAD %q", got, want)
	}
	if r.GateBase != "" {
		t.Fatalf("GateBase after install = %q, want it restored to empty", r.GateBase)
	}
}
