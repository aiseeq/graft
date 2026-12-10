package services

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

func TestManagerRunTwiceSharesJournalInstallSnapshot(t *testing.T) {
	testManagerRunTwiceSharesInstallSnapshot(t, true)
}

func TestManagerRunTwiceSharesCheckedInstallSnapshot(t *testing.T) {
	testManagerRunTwiceSharesInstallSnapshot(t, false)
}

func testManagerRunTwiceSharesInstallSnapshot(t *testing.T, journal bool) {
	t.Helper()
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	base := t.TempDir()
	root, tmp := filepath.Join(base, "projectA"), filepath.Join(base, "tmp")
	paths, count := filepath.Join(base, "build-paths"), filepath.Join(base, "gate-count")
	for _, dir := range []string{root, tmp} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfgText := `schema: 1
version: {mode: none}
gate: [{sh: "printf x >> 'COUNT'"}]
go_vet: {enabled: false, reason: fixture}
go_fmt: {enabled: false, reason: fixture}
tasks:
  build-a:
    run: [{sh: "pwd >> 'PATHS'; go build -o bin/a ."}]
  build-b:
    run: [{sh: "pwd >> 'PATHS'; go build -o bin/b ."}]
  install-a:
    deps: [build-a]
    run: [{install: bin/a, to: 'DEST_A'}]
  install-b:
    deps: [build-b]
    run: [{install: bin/b, to: 'DEST_B'}]
`
	for _, replace := range [][2]string{{"COUNT", count}, {"PATHS", paths}, {"DEST_A", filepath.Join(base, "a")}, {"DEST_B", filepath.Join(base, "b")}} {
		cfgText = strings.ReplaceAll(cfgText, replace[0], replace[1])
	}
	for name, body := range map[string]string{
		".graft.yaml": cfgText,
		".gitignore":  "bin/\n",
		"go.mod":      "module example.com/projecta\n\ngo 1.22\n",
		"main.go":     "package main\nfunc main() {}\n",
	} {
		writeServiceFile(t, filepath.Join(root, name), body)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "fixture")
	if journal {
		writeServiceFile(t, filepath.Join(root, "docs/tasks/x.md"), "dirty\n")
	} else {
		writeServiceFile(t, filepath.Join(root, "local.txt"), "dirty outside journal\n")
	}
	t.Setenv("TMPDIR", tmp)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := tasks.NewRunner(root, cfg, io.Discard, io.Discard)
	m := New(root, cfg, r, io.Discard)
	for _, name := range []string{"install-a", "install-b"} {
		if _, err := m.prepareStart(context.Background(), name, &config.Service{Build: name}); err != nil {
			t.Fatalf("Manager.prepareStart(%s): %v", name, err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	gotPaths, err := os.ReadFile(paths)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(gotPaths))
	if len(lines) != 2 || lines[0] != lines[1] || (journal && lines[0] != root) || (!journal && lines[0] == root) {
		t.Fatalf("service build roots = %q, journal=%v", gotPaths, journal)
	}
	gotCount, err := os.ReadFile(count)
	if err != nil || string(gotCount) != "x" {
		t.Fatalf("gate count = %q, err %v", gotCount, err)
	}
	if leftovers, err := os.ReadDir(tmp); err != nil || len(leftovers) != 0 {
		t.Fatalf("install clone remains after Runner.Close: %v, %v", leftovers, err)
	}
}

func writeServiceFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
