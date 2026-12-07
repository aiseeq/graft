package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

func releaseGateProject(t *testing.T, gate string) (string, string) {
	t.Helper()
	trimProc(t, 0, 0)
	serveTrimDisk(t, 0)
	quietConfigHome(t)
	t.Setenv(loadgate.RootEnv, "")
	t.Setenv(loadgate.EnvPriority, "")
	t.Setenv(tasks.AdmittedEnv, "")
	root := filepath.Join(t.TempDir(), "projectA")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(t.TempDir(), "remote.git")
	git := func(dir string, args ...string) string { return gittest.Run(t, dir, args...) }
	git(root, "init", "-q", "-b", "main")
	git(root, "config", "user.name", "Test")
	git(root, "config", "user.email", "test@example.invalid")
	configText := fmt.Sprintf("schema: 1\nversion: {mode: git-tag}\ngate:\n  - {sh: %q}\ngo_vet: {enabled: false, reason: empty fixture}\ngo_fmt: {enabled: false, reason: empty fixture}\n", gate)
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(configText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("source\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(root, "add", ".")
	git(root, "commit", "-q", "-m", "fixture")
	git(root, "init", "--bare", "-q", "-b", "main", remote)
	git(root, "remote", "add", "origin", remote)
	git(root, "push", "-q", "-u", "origin", "main")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	return root, remote
}

func TestReleaseGateGitTagRunsBeforeTag(t *testing.T) {
	count := filepath.Join(t.TempDir(), "gate-count")
	root, remote := releaseGateProject(t, "printf x >> '"+count+"'")
	var stderr strings.Builder
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr}
	if err := app.Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("release: %v\n%s", err, &stderr)
	}
	got, err := os.ReadFile(count)
	if err != nil || len(got) != 1 {
		t.Fatalf("gate count = %q, err %v", got, err)
	}
	head := gittest.Run(t, root, "rev-parse", "HEAD")
	tagged := gittest.Run(t, root, "rev-parse", "refs/tags/v0.1.0^{commit}")
	if strings.TrimSpace(tagged) != strings.TrimSpace(head) {
		t.Fatalf("tag points to %s, HEAD %s", tagged, head)
	}
	remoteHead := gittest.Run(t, remote, "rev-parse", "refs/heads/main")
	if strings.TrimSpace(remoteHead) != strings.TrimSpace(head) {
		t.Fatalf("remote HEAD = %s, local HEAD %s", remoteHead, head)
	}
}

func TestReleaseGateRedDoesNotTag(t *testing.T) {
	root, _ := releaseGateProject(t, "exit 1")
	err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), ReleaseOptions{})
	if err == nil {
		t.Fatal("release passed a red gate")
	}
	if strings.Contains(gittest.Run(t, root, "tag"), "v0.1.0") {
		t.Fatal("red gate left a release tag")
	}
}
