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

func TestInstallRevisionDistance(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "one")
	old := git("rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "two")
	middle := git("rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "three")
	head := git("rev-parse", "HEAD")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if count, behind, err := installRevisionDistance(repo, old, head); err != nil || !behind || count != 2 {
		t.Errorf("old ancestor: count=%d behind=%v err=%v", count, behind, err)
	}
	if count, behind, err := installRevisionDistance(repo, head, head); err != nil || behind || count != 0 {
		t.Errorf("equal revision: count=%d behind=%v err=%v", count, behind, err)
	}
	git("checkout", "-q", "--detach", middle)
	git("commit", "-q", "--allow-empty", "-m", "side")
	side := git("rev-parse", "HEAD")
	if count, behind, err := installRevisionDistance(repo, side, head); err != nil || behind || count != 0 {
		t.Errorf("divergent revision: count=%d behind=%v err=%v", count, behind, err)
	}
	if count, behind, err := installRevisionDistance(repo, strings.Repeat("f", 40), head); !errors.Is(err, errInstallRevisionUnknown) || behind || count != 0 {
		t.Errorf("unknown revision: count=%d behind=%v err=%v", count, behind, err)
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
	inputs, err := installPackageInputs(root, "example.org/projectA/cmd/tool")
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
	want = []string{"tool is from " + shortRevision(built) + ", 3 commits behind; run graft install"}
	if got := warnings(); !slices.Equal(got, want) {
		t.Fatalf("go list fallback: got %q, want %q", got, want)
	}
}

func TestInstallCheapInputDistanceSkipsDocsAndGoTests(t *testing.T) {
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
	if got, err := installCheapInputDistance(repo, base, ref); err != nil || got != 0 {
		t.Fatalf("docs and Go tests: count=%d err=%v, want 0", got, err)
	}
	commit("source", "main.go", "package main\nfunc main() { println(1) }\n")
	ref = git("rev-parse", "HEAD")
	if got, err := installCheapInputDistance(repo, base, ref); err != nil || got != 1 {
		t.Fatalf("source change: count=%d err=%v, want 1", got, err)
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
