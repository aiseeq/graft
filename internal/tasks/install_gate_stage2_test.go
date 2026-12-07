package tasks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/loadgate"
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
