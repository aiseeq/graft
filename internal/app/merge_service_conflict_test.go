package app

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

func newMergeServiceConflictFixture(t *testing.T) *moduleSyncFixture {
	t.Helper()
	f := newModuleSyncFixture(t, []string{"lib"})
	f.setModulesSettings("modules:\n  latest: [example.com/lib]\n")
	if err := os.WriteFile(filepath.Join(f.repo, ".graft.yaml"), []byte("schema: 1\nversion: {mode: file, file: VERSION}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func mergeServiceConflictSetVersion(t *testing.T, f *moduleSyncFixture, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.repo, "VERSION"), []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mergeServiceConflictAddUnusedSum(t *testing.T, f *moduleSyncFixture, hash string) {
	t.Helper()
	path := filepath.Join(f.repo, "go.sum")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := "example.com/unused v1.0.0/go.mod h1:" + hash + "\n"
	if err := os.WriteFile(path, append(data, []byte(line)...), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMergeResolvesVersionAndGoModuleServiceConflicts(t *testing.T) {
	f := newMergeServiceConflictFixture(t)
	f.setVersions(map[string]string{"lib": "v1.0.0"}, true)
	mergeServiceConflictSetVersion(t, f, "1.0.0")
	f.commit("base PROJ-123")
	f.git("checkout", "-q", "-b", "PROJ-123")
	f.setVersions(map[string]string{"lib": "v1.2.0"}, true)
	mergeServiceConflictSetVersion(t, f, "1.0.1")
	mergeServiceConflictAddUnusedSum(t, f, strings.Repeat("A", 44))
	f.commit("raise graft modules and version")
	f.git("checkout", "-q", "main")
	f.setVersions(map[string]string{"lib": "v1.1.0"}, true)
	mergeServiceConflictSetVersion(t, f, "1.0.2")
	mergeServiceConflictAddUnusedSum(t, f, strings.Repeat("B", 44))
	f.commit("trunk raises graft modules and version")
	trunkBefore := f.git("rev-parse", "HEAD")
	var stderr bytes.Buffer
	app := &App{Dir: f.repo, Stdout: io.Discard, Stderr: &stderr}
	// The focused test isolates merge conflict handling from the host gate's
	// cgroup requirements; candidate integrity and content checks still run.
	app.runCommitGate = func(context.Context, *gitx.Repo, *config.Config, string, string) error { return nil }
	err := app.Merge(context.Background(), MergeOptions{Branch: "PROJ-123"})
	if err != nil {
		t.Fatalf("Merge: %v\nstderr: %s", err, stderr.String())
	}
	if got := strings.TrimSpace(string(f.read("VERSION"))); got != "1.0.3" {
		t.Errorf("merged VERSION = %q; want trunk's 1.0.2 followed by merge bump 1.0.3", got)
	}
	if got := string(f.read("go.mod")); !strings.Contains(got, "example.com/lib v1.2.0") {
		t.Errorf("merged go.mod did not retain higher allowed module version:\n%s", got)
	}
	if got := f.git("rev-parse", "HEAD"); got == trunkBefore {
		t.Errorf("local HEAD did not advance to accepted merge: %s", got)
	}
	verify := exec.Command("go", "mod", "verify")
	verify.Dir = f.repo
	if out, err := verify.CombinedOutput(); err != nil {
		t.Errorf("go mod verify: %v: %s", err, out)
	}
}

func TestMergeStillRejectsConflictOutsideServiceFiles(t *testing.T) {
	f := newMergeServiceConflictFixture(t)
	f.setVersions(map[string]string{"lib": "v1.0.0"}, true)
	mergeServiceConflictSetVersion(t, f, "1.0.0")
	if err := os.WriteFile(filepath.Join(f.repo, "README.md"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.commit("base PROJ-123")
	f.git("checkout", "-q", "-b", "PROJ-123")
	if err := os.WriteFile(filepath.Join(f.repo, "README.md"), []byte("branch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.commit("branch edit")
	f.git("checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(f.repo, "README.md"), []byte("trunk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.commit("trunk edit")
	before := f.git("rev-parse", "HEAD")
	app := &App{Dir: f.repo, Stdout: io.Discard, Stderr: io.Discard}
	app.runCommitGate = func(context.Context, *gitx.Repo, *config.Config, string, string) error { return nil }
	err := app.Merge(context.Background(), MergeOptions{Branch: "PROJ-123"})
	if err == nil || !strings.Contains(err.Error(), "merge conflict in README.md") {
		t.Fatalf("Merge error = %v; want refusal naming README.md", err)
	}
	if got := f.git("rev-parse", "HEAD"); got != before {
		t.Errorf("failed merge moved trunk: %s -> %s", before, got)
	}
}

func TestMergeDoesNotDiscardBranchGoModRequirement(t *testing.T) {
	f := newModuleSyncFixture(t, []string{"lib", "owned"})
	f.setModulesSettings("modules:\n  latest: [example.com/lib]\n")
	if err := os.WriteFile(filepath.Join(f.repo, ".graft.yaml"), []byte("schema: 1\nversion: {mode: file, file: VERSION}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.setVersions(map[string]string{"lib": "v1.0.0", "owned": "v1.0.0"}, true)
	mergeServiceConflictSetVersion(t, f, "1.0.0")
	f.commit("base PROJ-123")
	f.git("checkout", "-q", "-b", "PROJ-123")
	branchMod := strings.Replace(string(f.read("go.mod")), "example.com/lib v1.0.0", "example.com/lib v1.2.0", 1)
	branchMod = strings.Replace(branchMod, "example.com/owned v1.0.0", "example.com/owned v1.2.0", 1)
	if err := os.WriteFile(filepath.Join(f.repo, "go.mod"), []byte(branchMod), 0o600); err != nil {
		t.Fatal(err)
	}
	f.commit("branch adds its own requirement")
	f.git("checkout", "-q", "main")
	trunkMod := strings.Replace(string(f.read("go.mod")), "example.com/lib v1.0.0", "example.com/lib v1.1.0", 1)
	if err := os.WriteFile(filepath.Join(f.repo, "go.mod"), []byte(trunkMod), 0o600); err != nil {
		t.Fatal(err)
	}
	f.commit("trunk raises graft module")
	app := &App{Dir: f.repo, Stdout: io.Discard, Stderr: io.Discard}
	app.runCommitGate = func(context.Context, *gitx.Repo, *config.Config, string, string) error { return nil }
	err := app.Merge(context.Background(), MergeOptions{Branch: "PROJ-123"})
	if err == nil || !strings.Contains(err.Error(), "merge conflict in go.mod") {
		t.Fatalf("Merge error = %v; want conservative refusal for branch go.mod changes", err)
	}
	if strings.Contains(string(f.read("go.mod")), "example.com/owned v1.2.0") {
		t.Fatal("failed merge changed trunk go.mod")
	}
}
