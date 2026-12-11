package tasks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

func TestInstallFreshnessSkipsBinaryWithoutVCSRevision(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a synthetic Go binary")
	}
	root, dest := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"go.mod":         "module example.org/tool\ngo 1.22\n",
		"main.go":        "package main\nfunc main() {}\n",
		"scripts/run.sh": "#!/bin/sh\necho run\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("add", "go.mod", "main.go")
	git("commit", "-q", "-m", "fixture")
	head := git("rev-parse", "HEAD")
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(root, "bin", "tool"), ".")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for source, destination := range map[string]string{
		filepath.Join(root, "bin", "tool"):       filepath.Join(dest, "tool"),
		filepath.Join(root, "scripts", "run.sh"): filepath.Join(dest, "run.sh"),
	} {
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destination, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{Root: root, Config: &config.Config{Tasks: map[string]*config.Task{
		"install": {Run: []config.Step{{Install: &config.InstallStep{Path: "bin/tool scripts/run.sh", To: dest}}}},
	}}}
	if got := r.InstallFreshnessWarnings(context.Background(), head); len(got) != 0 {
		t.Fatalf("binary without vcs.revision produced warnings: %q", got)
	}
}

func TestInstallTreeCleanJournalBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		move [2]string
		file string
	}{
		{name: "rename out", move: [2]string{"docs/tasks/x.md", "outside.md"}},
		{name: "rename in", move: [2]string{"main.go", "docs/tasks/main.go"}},
		{name: "tasks old", file: "docs/tasks-old/x"},
		{name: "tasks suffix", file: "docs/tasksX"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _, _, _ := snapshotProject(t, nil)
			if tc.move[0] != "" {
				gittest.Run(t, root, "mv", tc.move[0], tc.move[1])
			} else {
				writeFile(t, filepath.Join(root, tc.file), "outside\n")
			}
			repo, err := gitx.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if tc.move[0] != "" {
				paths, err := repo.ChangedFilesIncludingSubmodules()
				if err != nil {
					t.Fatal(err)
				}
				for _, want := range tc.move {
					if !slices.Contains(paths, want) {
						t.Errorf("ChangedFilesIncludingSubmodules() = %q, missing rename path %q", paths, want)
					}
				}
			}
			clean, journalChanged, err := installTreeClean(repo)
			if err != nil {
				t.Fatal(err)
			}
			if clean || journalChanged {
				t.Fatalf("installTreeClean = (%v, %v), want (false, false)", clean, journalChanged)
			}
		})
	}
}

func TestInstallTreeCleanAllowsDeletingLastTicket(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	gittest.Run(t, root, "rm", "docs/tasks/x.md")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	clean, journalChanged, err := installTreeClean(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !clean || !journalChanged {
		t.Fatalf("installTreeClean = (%v, %v), want (true, true)", clean, journalChanged)
	}
}

func TestInstallTreeCleanRejectsGitlinkInJournal(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	module := filepath.Join(t.TempDir(), "vendorlib")
	writeFile(t, filepath.Join(module, "lib.go"), "package vendorlib\n")
	gittest.Run(t, module, "init", "-q", "-b", "main")
	gittest.Run(t, module, "add", "-A")
	gittest.Run(t, module, "commit", "-q", "-m", "vendorlib")
	gittest.Run(t, root, "-c", "protocol.file.allow=always", "submodule", "add", "-q", module, "docs/tasks/vendorlib")
	gittest.Run(t, root, "commit", "-q", "-m", "add journal submodule")
	writeFile(t, filepath.Join(root, "docs/tasks/vendorlib/lib.go"), "package vendorlib\n// dirty\n")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	paths, gitlinks, err := repo.ChangedFilesAndGitlinks()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(paths, "docs/tasks/vendorlib") || !slices.Contains(gitlinks, "docs/tasks/vendorlib") {
		t.Fatalf("ChangedFilesAndGitlinks() = (%q, %q), want changed gitlink path", paths, gitlinks)
	}
	clean, journalChanged, err := installTreeClean(repo)
	if err != nil {
		t.Fatal(err)
	}
	if clean || journalChanged {
		t.Fatalf("installTreeClean = (%v, %v), want (false, false)", clean, journalChanged)
	}
}

func TestPrepareInstallAllowsHeadJournalBlobWithJournalChanges(t *testing.T) {
	root, _, _, head := snapshotProject(t, map[string]string{"docs/tasks/units.md": "# PROJ-123\nunit\n"})
	writeFile(t, filepath.Join(root, "docs/tasks/x.md"), "# PROJ-123\nnote\n")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := prepareInstall(context.Background(), repo, head, head, filepath.Join(root, "docs/tasks/units.md"), t.TempDir())
	if err != nil {
		t.Fatalf("prepareInstall() refused HEAD journal blob: %v", err)
	}
	if string(candidate.data) != "# PROJ-123\nunit\n" {
		t.Fatalf("installed journal bytes %q, want unchanged HEAD blob", candidate.data)
	}
}

func TestHasInstallRevision(t *testing.T) {
	for _, tc := range []struct {
		revision string
		present  bool
		want     bool
	}{
		{revision: "abc1234", present: true, want: true},
		{revision: "", present: true, want: false},
		{revision: "", present: false, want: false},
	} {
		if got := hasInstallRevision(tc.revision, tc.present); got != tc.want {
			t.Errorf("hasInstallRevision(%q, %v) = %v, want %v", tc.revision, tc.present, got, tc.want)
		}
	}
}

// TestInstallFreshnessNamesTheInstalledFile checks that a glob with no local
// matches finds stale installed binaries from this repository, while skipping
// binaries built in another repository.
func TestInstallFreshnessNamesTheInstalledFile(t *testing.T) {
	if testing.Short() {
		t.Skip("builds synthetic Go binaries")
	}
	build := func(root, out, message string) string {
		t.Helper()
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{
			"go.mod":  "module example.org/tool\ngo 1.22\n",
			"main.go": "package main\nfunc main() {}\n",
		} {
			if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		gittest.Run(t, root, "init", "-q", "-b", "main")
		gittest.Run(t, root, "add", "go.mod", "main.go")
		gittest.Run(t, root, "commit", "-q", "-m", message)
		cmd := exec.Command("go", "build", "-buildvcs=true", "-o", out, ".")
		cmd.Dir = root
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build: %v\n%s", err, output)
		}
		return gittest.Run(t, root, "rev-parse", "HEAD")
	}
	// Glob characters in the install directory's own path are not a pattern.
	root, dest := t.TempDir(), filepath.Join(t.TempDir(), "install[1]")
	built := build(root, filepath.Join(dest, "tool"), "fixture")
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc main() { println(2) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "main.go")
	gittest.Run(t, root, "commit", "-q", "-m", "two")
	head := gittest.Run(t, root, "rev-parse", "HEAD")
	build(t.TempDir(), filepath.Join(dest, "other-tool"), "another repository")
	runner := func(path string) *Runner {
		return &Runner{Root: root, Config: &config.Config{Tasks: map[string]*config.Task{
			"install": {Run: []config.Step{{Install: &config.InstallStep{Path: path, To: dest}}}},
		}}}
	}
	want := []string{"tool is from " + shortRevision(built) + ", 1 commit behind; run graft install"}
	if got := runner("bin/tool").InstallFreshnessWarnings(context.Background(), head); !slices.Equal(got, want) {
		t.Errorf("unbuilt path: %q, want %q", got, want)
	}
	// A FIFO among the installed files is not opened: reading it would wait
	// for a writer and hang the commit.
	if err := syscall.Mkfifo(filepath.Join(dest, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runner("bin/*").InstallFreshnessWarnings(context.Background(), head); !slices.Equal(got, want) {
		t.Errorf("unmatched glob: %q, want only the local stale binary %q", got, want)
	}
	// Another message: the same tree, author and second would give the
	// other repository the very same commit.
	build(t.TempDir(), filepath.Join(dest, "tool"), "another repository, same name")
	if got := runner("bin/tool").InstallFreshnessWarnings(context.Background(), head); len(got) != 0 {
		t.Errorf("binary of another repository: %q, want nothing", got)
	}
	if got := runner("bin/*").InstallFreshnessWarnings(context.Background(), head); len(got) != 0 {
		t.Errorf("unmatched glob over binaries of other repositories: %q, want nothing", got)
	}
}

func TestInstallFreshnessCountsOnlyInstalledPackageInputs(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a synthetic Go binary")
	}
	root, dest := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/projectA\ngo 1.22\n")
	writeFile(t, filepath.Join(root, "cmd/tool/main.go"), "package main\nimport \"example.org/projectA/lib/used\"\nfunc main() { used.Value() }\n")
	writeFile(t, filepath.Join(root, "lib/used/used.go"), "package used\nfunc Value() int { return 1 }\n")
	writeFile(t, filepath.Join(root, "lib/unused/unused.go"), "package unused\nfunc Value() int { return 1 }\n")
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "initial")
	built := git("rev-parse", "HEAD")
	cmd := exec.Command("go", "build", "-buildvcs=true", "-o", filepath.Join(dest, "tool"), "./cmd/tool")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	inputs, err := installPackageInputs(context.Background(), root, root, "example.org/projectA/cmd/tool")
	if err != nil {
		t.Fatalf("listing installed package inputs: %v", err)
	}
	if _, included := inputs["lib/unused/unused.go"]; included {
		t.Fatalf("unimported package was included in build inputs: %v", inputs)
	}
	r := &Runner{Root: root, Config: &config.Config{Tasks: map[string]*config.Task{
		"install": {Run: []config.Step{{Install: &config.InstallStep{Path: "bin/tool", To: dest}}}},
	}}}
	warnings := func() []string {
		t.Helper()
		return r.InstallFreshnessWarnings(context.Background(), git("rev-parse", "refs/heads/main"))
	}
	commit := func(name, file, body string) {
		t.Helper()
		writeFile(t, filepath.Join(root, file), body)
		git("add", file)
		git("commit", "-q", "-m", name)
	}
	commit("docs only", "docs/notes.md", "notes\n")
	if got := warnings(); len(got) != 0 {
		t.Fatalf("docs-only commit warned: %q", got)
	}
	commit("test only", "lib/used/used_test.go", "package used\nfunc testHelper() {}\n")
	if got := warnings(); len(got) != 0 {
		t.Fatalf("test-only commit warned: %q", got)
	}
	commit("unused package", "lib/unused/unused.go", "package unused\nfunc Value() int { return 2 }\n")
	if got := warnings(); len(got) != 0 {
		t.Fatalf("unimported package commit warned: %q", got)
	}
	commit("module metadata", "go.mod", "module example.org/projectA\ngo 1.22\n\nrequire example.org/unused v1.0.0\n")
	want := []string{"tool is from " + shortRevision(built) + ", 1 commit behind; run graft install"}
	if got := warnings(); !slices.Equal(got, want) {
		t.Fatalf("go.mod change: got %q, want %q", got, want)
	}
	commit("broken package list", "go.mod", "module\n")
	want = []string{"tool is from " + shortRevision(built) + ", about 4 commits behind (build inputs unknown); run graft install"}
	if got := warnings(); !slices.Equal(got, want) {
		t.Fatalf("go list fallback: got %q, want %q", got, want)
	}
}

func TestInstallCheapInputDistanceSkipsGoTests(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/projectA\ngo 1.22\n")
	writeFile(t, filepath.Join(root, "main.go"), "package main\nfunc main() {}\n")
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "initial")
	base := git("rev-parse", "HEAD")
	commit := func(name, file, body string) {
		t.Helper()
		writeFile(t, filepath.Join(root, file), body)
		git("add", file)
		git("commit", "-q", "-m", name)
	}
	commit("docs", "docs/notes.md", "notes\n")
	commit("Go test", "main_test.go", "package main\n")
	ref := git("rev-parse", "HEAD")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := installCheapInputDistance(repo, base, ref); err != nil || got != 1 {
		t.Fatalf("docs and Go tests: count=%d err=%v, want docs candidate 1", got, err)
	}
	commit("source", "main.go", "package main\nfunc main() { println(1) }\n")
	ref = git("rev-parse", "HEAD")
	if got, err := installCheapInputDistance(repo, base, ref); err != nil || got != 2 {
		t.Fatalf("source change: count=%d err=%v, want docs and source candidates 2", got, err)
	}
}

func TestInstallFreshnessCountsEmbeddedDocumentation(t *testing.T) {
	root, dest := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/embedtool\ngo 1.22\n")
	writeFile(t, filepath.Join(root, "main.go"), "package main\nimport _ \"embed\"\n//go:embed docs/guide.md\nvar guide string\nfunc main() { println(guide) }\n")
	writeFile(t, filepath.Join(root, "docs/guide.md"), "first\n")
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "initial")
	built := git("rev-parse", "HEAD")
	cmd := exec.Command("go", "build", "-buildvcs=true", "-o", filepath.Join(dest, "tool"), ".")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	writeFile(t, filepath.Join(root, "docs/guide.md"), "second\n")
	git("add", "docs/guide.md")
	git("commit", "-q", "-m", "embedded guide")
	head := git("rev-parse", "HEAD")
	r := &Runner{Root: root, Config: &config.Config{Tasks: map[string]*config.Task{
		"install": {Run: []config.Step{{Install: &config.InstallStep{Path: "bin/tool", To: dest}}}},
	}}}
	want := []string{"tool is from " + shortRevision(built) + ", 1 commit behind; run graft install"}
	if got := r.InstallFreshnessWarnings(context.Background(), head); !slices.Equal(got, want) {
		t.Fatalf("embedded documentation commit: got %q, want %q", got, want)
	}
}

func TestInstallFreshnessUsesNestedTaskModule(t *testing.T) {
	root, dest := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "sub/go.mod"), "module example.org/sub\ngo 1.22\n\nrequire example.org/other v0.0.0\nreplace example.org/other => ../other\n")
	writeFile(t, filepath.Join(root, "sub/main.go"), "package main\nimport \"example.org/other\"\nfunc main() { other.Value() }\n")
	writeFile(t, filepath.Join(root, "other/go.mod"), "module example.org/other\ngo 1.22\n")
	writeFile(t, filepath.Join(root, "other/go.sum"), "")
	writeFile(t, filepath.Join(root, "other/other.go"), "package other\nfunc Value() int { return 1 }\n")
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "initial")
	built := git("rev-parse", "HEAD")
	cmd := exec.Command("go", "build", "-buildvcs=true", "-o", filepath.Join(dest, "tool"), ".")
	cmd.Dir = filepath.Join(root, "sub")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	r := &Runner{Root: root, Config: &config.Config{Tasks: map[string]*config.Task{
		"install": {Dir: "sub", Run: []config.Step{{Install: &config.InstallStep{Path: "bin/tool", To: dest}}}},
	}}}
	commit := func(path, body, message string) string {
		t.Helper()
		writeFile(t, filepath.Join(root, path), body)
		git("add", path)
		git("commit", "-q", "-m", message)
		return git("rev-parse", "HEAD")
	}
	head := commit("other/other.go", "package other\nfunc Value() int { return 2 }\n", "other module")
	if got := r.InstallFreshnessWarnings(context.Background(), head); !slices.Equal(got, []string{"tool is from " + shortRevision(built) + ", 1 commit behind; run graft install"}) {
		t.Fatalf("replaced local module commit: got %q", got)
	}
	head = commit("other/go.mod", "module example.org/other\ngo 1.22\n\n// metadata change\n", "replaced module metadata")
	want := []string{"tool is from " + shortRevision(built) + ", 2 commits behind; run graft install"}
	if got := r.InstallFreshnessWarnings(context.Background(), head); !slices.Equal(got, want) {
		t.Fatalf("replaced module go.mod commit: got %q, want %q", got, want)
	}
	head = commit("other/go.sum", "example.org/other v0.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n", "replaced module sum")
	want = []string{"tool is from " + shortRevision(built) + ", 3 commits behind; run graft install"}
	if got := r.InstallFreshnessWarnings(context.Background(), head); !slices.Equal(got, want) {
		t.Fatalf("replaced module go.sum commit: got %q, want %q", got, want)
	}
	head = commit("sub/main.go", "package main\nimport \"example.org/other\"\nfunc main() { other.Value(); println(2) }\n", "task module")
	want = []string{"tool is from " + shortRevision(built) + ", 4 commits behind; run graft install"}
	if got := r.InstallFreshnessWarnings(context.Background(), head); !slices.Equal(got, want) {
		t.Fatalf("task module commit: got %q, want %q", got, want)
	}
}

func TestInstallFreshnessHandlesRepositorySymlink(t *testing.T) {
	realRoot, dest := t.TempDir(), t.TempDir()
	root := filepath.Join(t.TempDir(), "linked-repo")
	if err := os.Symlink(realRoot, root); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(realRoot, "go.mod"), "module example.org/linktool\ngo 1.22\n")
	writeFile(t, filepath.Join(realRoot, "main.go"), "package main\nfunc main() {}\n")
	git := func(args ...string) string { return gittest.Run(t, realRoot, args...) }
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "initial")
	built := git("rev-parse", "HEAD")
	cmd := exec.Command("go", "build", "-buildvcs=true", "-o", filepath.Join(dest, "tool"), ".")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	writeFile(t, filepath.Join(realRoot, "main.go"), "package main\nfunc main() { println(2) }\n")
	git("add", "main.go")
	git("commit", "-q", "-m", "source")
	head := git("rev-parse", "HEAD")
	r := &Runner{Root: root, Config: &config.Config{Tasks: map[string]*config.Task{
		"install": {Run: []config.Step{{Install: &config.InstallStep{Path: "bin/tool", To: dest}}}},
	}}}
	want := []string{"tool is from " + shortRevision(built) + ", 1 commit behind; run graft install"}
	if got := r.InstallFreshnessWarnings(context.Background(), head); !slices.Equal(got, want) {
		t.Fatalf("symlink root commit: got %q, want %q", got, want)
	}
}

func TestInstallFreshnessSkipsGoListWhenCheapFilterIsZero(t *testing.T) {
	root, dest, fakeBin := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/skiplist\ngo 1.22\n")
	writeFile(t, filepath.Join(root, "main.go"), "package main\nfunc main() {}\n")
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "initial")
	git("rev-parse", "HEAD")
	cmd := exec.Command("go", "build", "-buildvcs=true", "-o", filepath.Join(dest, "tool"), ".")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	marker := filepath.Join(t.TempDir(), "called")
	writeFile(t, filepath.Join(fakeBin, "go"), "#!/bin/sh\ntouch \""+marker+"\"\nexit 9\n")
	if err := os.Chmod(filepath.Join(fakeBin, "go"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "main_test.go"), "package main\n")
	git("add", "main_test.go")
	git("commit", "-q", "-m", "test only")
	head := git("rev-parse", "HEAD")
	pathEnv := fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", pathEnv)
	r := &Runner{Root: root, Config: &config.Config{Tasks: map[string]*config.Task{
		"install": {Run: []config.Step{{Install: &config.InstallStep{Path: "bin/tool", To: dest}}}},
	}}}
	if got := r.InstallFreshnessWarnings(context.Background(), head); len(got) != 0 {
		t.Fatalf("test-only commit warned: %q", got)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("go list called despite zero cheap count; marker stat error = %v", err)
	}
}

func TestPackageDirWithinRejectsDirectoryOutsideRepository(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	if rel, within, err := packageDirWithin(root, filepath.Join(outside, "pkg")); err == nil || within || rel != "" {
		t.Fatalf("outside package = (%q, %v, %v), want an error for missing directory", rel, within, err)
	}
	writeFile(t, filepath.Join(outside, "pkg/file.go"), "package pkg\n")
	if rel, within, err := packageDirWithin(root, filepath.Join(outside, "pkg")); err != nil || within || rel != "" {
		t.Fatalf("outside package = (%q, %v, %v), want outside", rel, within, err)
	}
}

func TestInstallFreshnessTimeoutUsesApproximateCount(t *testing.T) {
	root, dest, fakeBin := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/slowlist\ngo 1.22\n")
	writeFile(t, filepath.Join(root, "main.go"), "package main\nfunc main() {}\n")
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "initial")
	built := git("rev-parse", "HEAD")
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(realGo, "build", "-buildvcs=true", "-o", filepath.Join(dest, "tool"), ".")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	binary, err := os.ReadFile(filepath.Join(dest, "tool"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "tool2"), binary, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "main.go"), "package main\nfunc main() { println(2) }\n")
	git("add", "main.go")
	git("commit", "-q", "-m", "source")
	head := git("rev-parse", "HEAD")
	writeFile(t, filepath.Join(fakeBin, "go"), "#!/bin/sh\nif [ \"$1\" = list ]; then exec sleep 5; fi\nexec \""+realGo+"\" \"$@\"\n")
	if err := os.Chmod(filepath.Join(fakeBin, "go"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := &Runner{Root: root, Config: &config.Config{Tasks: map[string]*config.Task{
		"install": {Run: []config.Step{{Install: &config.InstallStep{Path: "bin/*", To: dest}}}},
	}}}
	start := time.Now()
	want := []string{
		"tool is from " + shortRevision(built) + ", about 1 commit behind (build inputs unknown); run graft install",
		"tool2 is from " + shortRevision(built) + ", about 1 commit behind (build inputs unknown); run graft install",
	}
	if got := r.installFreshnessWarnings(context.Background(), head, 100*time.Millisecond); !slices.Equal(got, want) {
		t.Fatalf("timeout fallback: got %q, want %q", got, want)
	}
	if elapsed := time.Since(start); elapsed > 1800*time.Millisecond {
		t.Fatalf("freshness check took %s after go list timeout", elapsed)
	}
}

func TestInstallKeepsConfigurationFilesNotExecutable(t *testing.T) {
	root, dest, bin := t.TempDir(), t.TempDir(), t.TempDir()
	configHome := t.TempDir()
	// go env can start a telemetry child that outlives the command.
	writeFile(t, filepath.Join(configHome, "go", "telemetry", "mode"), "off\n")
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GOBIN", bin)
	files := map[string]struct {
		body string
		mode os.FileMode
		want os.FileMode
	}{
		"unit.slice":  {"[Slice]\nIOWeight=10\n", 0o644, 0o644},
		"private.cnf": {"key = value\n", 0o600, 0o600},
		"group.cnf":   {"key = value\n", 0o664, 0o644},
		"tool":        {"binary\n", 0o755, 0o755},
		"script.sh":   {"#!/bin/sh\n", 0o644, 0o755},
	}
	for name, f := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(f.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, name), f.mode); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-q", "-m", "files")
	// What an older graft left: the same bytes, the executable bit wrong.
	if err := os.WriteFile(filepath.Join(dest, "unit.slice"), []byte(files["unit.slice"].body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "tool"), []byte(files["tool"].body), 0o644); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	install := func(path, to string) {
		t.Helper()
		log.Reset()
		r := &Runner{Root: root, Config: &config.Config{}, Stderr: &log}
		if err := r.install(context.Background(), config.Step{Install: &config.InstallStep{Path: path, To: to}}, &config.Task{}); err != nil {
			t.Fatalf("install: %v\n%s", err, log.String())
		}
	}
	mode := func(path string) os.FileMode {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	install("unit.slice private.cnf group.cnf tool script.sh", dest)
	for name, f := range files {
		if got := mode(filepath.Join(dest, name)); got != f.want {
			t.Errorf("%s installed with mode %o, want %o", name, got, f.want)
		}
	}
	// The second run finds each file right.
	install("unit.slice private.cnf group.cnf tool script.sh", dest)
	if got := strings.Count(log.String(), " unchanged: "); got != len(files) {
		t.Errorf("second install: %d files unchanged, want %d\n%s", got, len(files), log.String())
	}
	// Without to the file goes where programs live, whatever its mode.
	install("unit.slice", "")
	if got := mode(filepath.Join(bin, "unit.slice")); got != 0o755 {
		t.Errorf("a file in the tools directory has mode %o, want 755", got)
	}
}
