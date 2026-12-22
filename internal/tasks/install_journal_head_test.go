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
    run: [{sh: "printf note >> ../docs/tasks/x.md"}]
    dir: units
  install:
    dir: units
    deps: [build, journal]
    run: [{install: projectA.slice, to: 'DEST'}]
`
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml":          cfg,
		"units/projectA.slice": "[Slice]\n",
	})
	out, err := runInstall(t, root)
	if err == nil {
		t.Fatalf("install accepted the journal-dirty clone\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dest, "projectA.slice")); !os.IsNotExist(err) {
		t.Fatalf("non-Go file was installed from a dirty build: %v", err)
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

const r5EmbedDirMain = `package main

import (
	"embed"
	"io/fs"
)

//go:embed docs/tasks
var journal embed.FS

func main() {
	_ = fs.WalkDir(journal, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := journal.ReadFile(p)
			print(string(b))
		}
		return nil
	})
}
`

func TestInstallJournalEmbedFromUntrackedFileNeverInstallsUngatedBytes(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "build-count")
	const cfg = `schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "printf x >> 'COUNTER'; printf UNGATED > docs/tasks/PROJ-124.md; go build -o bin/tool ."}]
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
`
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": strings.ReplaceAll(cfg, "COUNTER", counter), "main.go": r5EmbedDirMain})
	gittest.Run(t, root, "config", "status.showUntrackedFiles", "no")
	out, err := runInstall(t, root)
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("install error = %v, want dirty clone refusal\n%s", err, out)
	}
	if got, readErr := os.ReadFile(counter); readErr != nil || string(got) != "x" {
		t.Fatalf("build count = %q, %v; want one build", got, readErr)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Fatalf("installed binary despite dirty clone refusal: %v", err)
	}
}

func TestInstallJournalNoteAfterGoStatusStaysOut(t *testing.T) {
	wrap := t.TempDir()
	root, dest, _, head := snapshotProject(t, map[string]string{
		".graft.yaml": strings.ReplaceAll(`schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "PATH=WRAP:$PATH go build -o bin/tool ."}]
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
`, "WRAP", wrap),
		"main.go": r5EmbedDirMain,
	})
	script := "#!/bin/sh\n/usr/bin/git \"$@\"\nrc=$?\ncase \"$*\" in *'status --porcelain'*) printf UNGATED >> '" + filepath.Join(root, "docs/tasks/x.md") + "';; esac\nexit $rc\n"
	if err := os.WriteFile(filepath.Join(wrap, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runInstall(t, root)
	if err != nil {
		t.Fatalf("install after journal note during build: %v\n%s", err, out)
	}
	got, err := exec.Command(filepath.Join(dest, "tool")).CombinedOutput()
	if err != nil || strings.Contains(string(got), "UNGATED") {
		t.Fatalf("installed binary includes journal note: %q, %v\n%s", got, err, out)
	}
	if revision, modified := installedRevision(t, dest); revision != head || modified != "false" {
		t.Fatalf("installed build info = %q, %q; want %q and false", revision, modified, head)
	}
}

func TestInstallHostsCopyCandidateBytes(t *testing.T) {
	const cfg = `schema: 1
version: {mode: none}
tasks:
  install:
    run: [{install: docs/tasks/units.md, to: 'DEST'}]
`
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": cfg, "docs/tasks/units.md": "units\n"})
	bin := t.TempDir()
	hostCopy := filepath.Join(t.TempDir(), "host-units.md")
	rsSync := "#!/bin/sh\nfor a; do src=$prev; prev=$a; done\nprintf UNGATED >> '" + filepath.Join(root, "docs/tasks/units.md") + "'\ncp \"$src\" '" + hostCopy + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "rsync"), []byte(rsSync), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml"), "install:\n  hosts: [projectA-host]\n")
	if out, err := runInstall(t, root); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	local, err := os.ReadFile(filepath.Join(dest, "units.md"))
	if err != nil {
		t.Fatal(err)
	}
	host, err := os.ReadFile(hostCopy)
	if err != nil {
		t.Fatal(err)
	}
	if string(local) != "units\n" || string(host) != string(local) {
		t.Fatalf("local=%q host=%q, want identical candidate bytes", local, host)
	}
}

// A clean tree that cannot be cloned installs from itself, and a commit or an
// edit made after its gate refuses the install.
func TestInstallWithoutCloneRefusesATreeChangedAfterTheGate(t *testing.T) {
	const cfg = `schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "CHANGE; go build -o bin/tool ."}]
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
`
	module := filepath.Join(t.TempDir(), "vendorlib")
	writeFile(t, filepath.Join(module, "lib.go"), "package vendorlib\n")
	gittest.Run(t, module, "init", "-q", "-b", "main")
	gittest.Run(t, module, "add", "-A")
	gittest.Run(t, module, "commit", "-q", "-m", "vendorlib")
	for name, change := range map[string]string{
		"unchanged": "true",
		"edit":      "printf note >> 'ROOT/docs/tasks/x.md'",
		"commit":    "git -c user.name=Test -c user.email=test@example.invalid commit -q --allow-empty -m C2",
	} {
		t.Run(name, func(t *testing.T) {
			root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": strings.ReplaceAll(cfg, "CHANGE", change)})
			gittest.Run(t, root, "-c", "protocol.file.allow=always", "submodule", "add", "-q", module, "vendorlib")
			gittest.Run(t, root, "add", "-A")
			gittest.Run(t, root, "commit", "-q", "-m", "add submodule")
			out, runErr := runInstall(t, root)
			if !strings.Contains(out, "installs from the main tree") || !strings.Contains(out, "it has submodules") {
				t.Errorf("install did not say why it runs without a clone:\n%s", out)
			}
			_, statErr := os.Stat(filepath.Join(dest, "tool"))
			if name == "unchanged" {
				if runErr != nil || statErr != nil {
					t.Fatalf("install of an unchanged tree: %v, %v\n%s", runErr, statErr, out)
				}
				return
			}
			if runErr == nil || !strings.Contains(runErr.Error(), "the tree changed after the gate") {
				t.Fatalf("install = %v, want the refusal of a changed tree\n%s", runErr, out)
			}
			if !os.IsNotExist(statErr) {
				t.Fatalf("a refused install wrote a binary: %v", statErr)
			}
		})
	}
}
