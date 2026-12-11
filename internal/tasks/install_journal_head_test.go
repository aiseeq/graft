package tasks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
)

const journalNonGoInstallConfig = `schema: 1
version: {mode: none}
tasks:
  journal:
    run: [{sh: "printf UNGATED >> docs/tasks/x.md"}]
  install:
    deps: [journal]
    run: [{install: SOURCE, to: 'DEST'}]
`

func journalNonGoConfig(source string) string {
	return strings.ReplaceAll(journalNonGoInstallConfig, "SOURCE", source)
}

func wantInstallRefuseOrUseHead(t *testing.T, root, dest, name string) {
	t.Helper()
	out, err := runInstall(t, root)
	data, readErr := os.ReadFile(filepath.Join(dest, name))
	t.Logf("install err=%v installed=%q readErr=%v", err, data, readErr)
	if err == nil && strings.Contains(string(data), "UNGATED") {
		t.Fatalf("installed content absent from HEAD\n%s", out)
	}
}

func TestInstallJournalTrackedSymlinkIntoJournalRefused(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": journalNonGoConfig("units/alias.md")})
	if err := os.MkdirAll(filepath.Join(root, "units"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../docs/tasks/x.md", filepath.Join(root, "units/alias.md")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "units/alias.md")
	gittest.Run(t, root, "commit", "-q", "-m", "alias")
	wantInstallRefuseOrUseHead(t, root, dest, "alias.md")
}

func TestInstallJournalDirectorySymlinkIntoJournalRefused(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": journalNonGoConfig("notes/x.md")})
	if err := os.Symlink("docs/tasks", filepath.Join(root, "notes")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "notes")
	gittest.Run(t, root, "commit", "-q", "-m", "notes")
	wantInstallRefuseOrUseHead(t, root, dest, "x.md")
}

func TestInstallJournalGeneratedNonGoFileRefused(t *testing.T) {
	const cfg = `schema: 1
version: {mode: none}
tasks:
  gen:
    run: [{sh: "printf UNGATED >> docs/tasks/x.md; mkdir -p bin; cat docs/tasks/x.md > bin/gen"}]
  install:
    deps: [gen]
    run: [{install: bin/gen, to: 'DEST'}]
`
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": cfg})
	wantInstallRefuseOrUseHead(t, root, dest, "gen")
}

func TestInstallJournalGoBinaryWithoutVCSRefused(t *testing.T) {
	const cfg = `schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "printf UNGATED >> docs/tasks/x.md; go build -buildvcs=false -o bin/tool ."}]
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
`
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": cfg, "main.go": journalEmbedMain})
	out, err := runInstall(t, root)
	t.Logf("install err=%v", err)
	if err != nil {
		return
	}
	got, runErr := exec.Command(filepath.Join(dest, "tool")).CombinedOutput()
	t.Logf("installed binary prints %q (%v)", got, runErr)
	if strings.Contains(string(got), "UNGATED") {
		t.Fatalf("installed binary carries a journal note absent from HEAD\n%s", out)
	}
}

func TestInstallJournalTrackedNonGoAfterBuildPasses(t *testing.T) {
	const cfg = `schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "mkdir -p bin; printf tool > bin/tool"}]
  journal:
    run: [{sh: "printf note >> docs/tasks/x.md"}]
  install:
    deps: [build, journal]
    run: [{install: units/projectA.slice, to: 'DEST'}]
`
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml":          cfg,
		"units/projectA.slice": "[Slice]\n",
	})
	out, err := runInstall(t, root)
	if err != nil {
		t.Fatalf("journal-only change after build refused the install: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "projectA.slice")); err != nil || string(got) != "[Slice]\n" {
		t.Fatalf("installed slice = %q, %v", got, err)
	}
}

func TestInstallWithShowStashPassesGate(t *testing.T) {
	root, dest, _, head := snapshotProject(t, map[string]string{".graft.yaml": withGate(installConfig, "true")})
	gittest.Run(t, root, "config", "status.showStash", "true")
	gittest.Run(t, root, "update-ref", "--create-reflog", "-m", "stash", "refs/stash", "HEAD")
	out, err := runInstall(t, root)
	if err != nil {
		t.Fatalf("install with status.showStash: %v\n%s", err, out)
	}
	if revision, modified := installedRevision(t, dest); revision != head || modified != "false" {
		t.Fatalf("installed build info = revision %q modified %q; want %q and false", revision, modified, head)
	}
}

const journalEmbedMain = "package main\n\nimport _ \"embed\"\n\n//go:embed docs/tasks/x.md\nvar content string\n\nfunc main() { print(content) }\n"
