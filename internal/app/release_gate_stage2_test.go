package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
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

func TestGateCommitReleaseRecordsPassedHead(t *testing.T) {
	root, _ := releaseGateProject(t, "true")
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("release: %v", err)
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record["kind"] == stats.KindTask && record["task"] == stats.GateTask {
			if record["commit"] != head {
				t.Fatalf("release gate commit = %v; want released HEAD %s", record["commit"], head)
			}
			return
		}
	}
	t.Fatal("release gate stats record missing")
}

func TestGateCommitMergeRecordsTrunkHead(t *testing.T) {
	root, _, _ := installRaiseProject(t, "none", "[{sh: 'true'}]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	gittest.Run(t, root, "checkout", "-q", "-b", "feature")
	if err := os.WriteFile(filepath.Join(root, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "feature.txt")
	gittest.Run(t, root, "commit", "-q", "-m", "feature")
	gittest.Run(t, root, "push", "-q", "-u", "origin", "feature")
	gittest.Run(t, root, "checkout", "-q", "main")
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Merge(context.Background(), MergeOptions{Branch: "feature"}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record["kind"] == stats.KindTask && record["task"] == stats.GateTask {
			if record["commit"] != head {
				t.Fatalf("merge gate commit = %v; want trunk HEAD %s", record["commit"], head)
			}
			return
		}
	}
	t.Fatal("merge gate stats record missing")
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

func TestReleaseGateRejectsDirtyTree(t *testing.T) {
	root, _ := releaseGateProject(t, "true")
	if err := os.WriteFile(filepath.Join(root, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), ReleaseOptions{})
	if err == nil || !strings.Contains(err.Error(), "work tree is dirty") {
		t.Fatalf("release of dirty tree = %v", err)
	}
	if strings.Contains(gittest.Run(t, root, "tag"), "v0.1.0") {
		t.Fatal("dirty release left a tag")
	}
}

// TestReleaseGateRetriesWhenHeadMovesDuringGate: a commit B made and pushed
// while the gate ran is gated again and tagged. One that is not pushed is
// refused (TestReleaseRefusesACommitTheGateMade).
func TestReleaseGateRetriesWhenHeadMovesDuringGate(t *testing.T) {
	dir := t.TempDir()
	count := filepath.Join(dir, "gate-count")
	gate := fmt.Sprintf("if [ ! -e .once ]; then touch .once; git add .once; git -c user.name=Test -c user.email=test@example.invalid commit -q -m B; git push -q origin HEAD; fi; printf x >> %q", count)
	root, _ := releaseGateProject(t, gate)
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	if err := app.Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("release after gate commit: %v", err)
	}
	got, err := os.ReadFile(count)
	if err != nil || string(got) != "xx" {
		t.Fatalf("gate count = %q, err %v", got, err)
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	tagged := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v0.1.0^{commit}"))
	if tagged != head {
		t.Fatalf("tag points to %s, HEAD %s", tagged, head)
	}
}

func TestReleaseGateStopsAfterThreeHeadChanges(t *testing.T) {
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	gate := fmt.Sprintf("printf x >> %q; git -c user.name=Test -c user.email=test@example.invalid commit -q --allow-empty -m B", count)
	root, _ := releaseGateProject(t, gate)
	err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), ReleaseOptions{})
	if err == nil || !strings.Contains(err.Error(), "HEAD or its environment keep changing") {
		t.Fatalf("release result = %v", err)
	}
	got, readErr := os.ReadFile(count)
	if readErr != nil || string(got) != "xxx" {
		t.Fatalf("gate count = %q, err %v", got, readErr)
	}
	if strings.Contains(gittest.Run(t, root, "tag"), "v0.1.0") {
		t.Fatal("changing HEAD left a tag")
	}
}

func TestReleaseGateRefusesGateChangesThatLeaveTreeDirty(t *testing.T) {
	dir := t.TempDir()
	gate := fmt.Sprintf("printf x >> %q", filepath.Join(dir, "outside-count")) + "; printf dirty >> source.txt"
	root, _ := releaseGateProject(t, gate)
	err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), ReleaseOptions{})
	if err == nil || !strings.Contains(err.Error(), "work tree is dirty") {
		t.Fatalf("release result = %v", err)
	}
	if strings.Contains(gittest.Run(t, root, "tag"), "v0.1.0") {
		t.Fatal("dirty gate left a tag")
	}
}
