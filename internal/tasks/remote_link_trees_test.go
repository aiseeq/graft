package tasks

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestGlintLinkTreesArePassedToRemoteRun(t *testing.T) {
	p := newPCFirst(t)
	targetDir := t.TempDir()
	targetFile := filepath.Join(t.TempDir(), "package.json")
	if err := os.WriteFile(targetFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"node_modules": targetDir,
		"package.json": targetFile,
		"alias":        targetDir,
	} {
		if err := os.Symlink(target, filepath.Join(p.root, name)); err != nil {
			t.Fatal(err)
		}
	}
	ownList := filepath.Join(t.TempDir(), "own-trees")
	if err := os.WriteFile(ownList, []byte("/already/shared\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outputEnv, outputList := filepath.Join(t.TempDir(), "env"), filepath.Join(t.TempDir(), "list")
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "glint"), "#!/bin/sh\nprintf '%s' \"$WORKER_PC_TREES\" > '"+outputEnv+"'\ncat \"$WORKER_PC_TREES\" > '"+outputList+"'\n")
	t.Setenv("WORKER_PC_TREES", ownList)
	rh := &config.RemoteHeavy{Host: "hostA", Up: []string{"/bin/true"}, Run: []string{"sh", p.run, "--tree", "{root}", "--"}, When: "always", TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Key: []string{"package-lock.json"}, Paths: []string{"node_modules", "package.json", "alias"}, Setup: "install"}}}}
	task := &config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "./..."}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	defer func() {
		if err := r.cleanupLinkTreesFiles(); err != nil {
			t.Error(err)
		}
	}()
	if why, err := r.stayHere(task, p.root, true); err != nil || why != "" {
		t.Fatalf("stayHere = %q, %v", why, err)
	}
	cmd := exec.Command("glint", "check", "./...")
	cmd.Dir = p.root
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+"/usr/bin:/bin")
	cmd = r.remoteCmd(context.Background(), cmd, task, nil, "")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	gotEnv, err := os.ReadFile(outputEnv)
	if err != nil {
		t.Fatal(err)
	}
	listPath := strings.TrimSpace(string(gotEnv))
	if listPath == ownList || listPath == "" {
		t.Fatalf("run got trees list path %q, want generated list", listPath)
	}
	got, err := os.ReadFile(outputList)
	if err != nil {
		t.Fatal(err)
	}
	want := "/already/shared\n" + targetDir + "\n" + targetFile + "\n"
	if string(got) != want {
		t.Fatalf("tree list = %q, want %q", got, want)
	}
}

func TestGlintLinkTreesRequireTreesEnv(t *testing.T) {
	p := newPCFirst(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA", Run: []string{"true"}}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Key: []string{"lock"}, Paths: []string{"node_modules"}, Setup: "install"}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	why, err := r.glintPackagesHere(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "./..."}}}})
	if err != nil || !strings.Contains(why, "remote_heavy.trees_env") {
		t.Fatalf("glintPackagesHere = %q, %v; want trees_env explanation", why, err)
	}
}

func TestBrokenGlintLinkStaysHere(t *testing.T) {
	p := newPCFirst(t)
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA", TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Key: []string{"lock"}, Paths: []string{"node_modules"}, Setup: "install"}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	why, err := r.glintPackagesHere(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "./..."}}}})
	if err != nil || !strings.Contains(why, "cannot be carried") {
		t.Fatalf("glintPackagesHere = %q, %v; want broken-link stay reason", why, err)
	}
}
