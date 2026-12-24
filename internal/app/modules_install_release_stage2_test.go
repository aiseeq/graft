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
)

func modulePublishFixture(t *testing.T, versionMode, gate string) (root, remote string) {
	t.Helper()
	root, _ = modulesHoldProject(t)
	trimProc(t, 0, 0)
	serveTrimDisk(t, 0)
	t.Setenv(loadgate.RootEnv, "")
	t.Setenv("GRAFT_MODULES_HOLD", "false")
	text := fmt.Sprintf("schema: 1\nversion: {mode: %s}\ngate:\n  - {sh: %q}\ngo_vet: {enabled: false, reason: fixture}\ngo_fmt: {enabled: false, reason: fixture}\n", versionMode, gate)
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".graft.yaml")
	gittest.Run(t, root, "commit", "-q", "-m", "release fixture")
	remote = filepath.Join(t.TempDir(), "remote.git")
	gittest.Run(t, root, "init", "--bare", "-q", "-b", "main", remote)
	gittest.Run(t, root, "remote", "add", "origin", remote)
	gittest.Run(t, root, "push", "-q", "-u", "origin", "main")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	return root, remote
}

func TestReleaseGateRaisesModulesBeforeTagAndPushesRaisedCommit(t *testing.T) {
	useNewerModuleTags(t)
	count := filepath.Join(t.TempDir(), "gate-count")
	root, remote := modulePublishFixture(t, "git-tag", fmt.Sprintf("printf x >> %q", count))
	h := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("release: %v\n%s", err, stderr.String())
	}
	r := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if r == h {
		t.Fatal("release did not advance to the raised module commit")
	}
	if tagged := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v0.1.0^{commit}")); tagged != r {
		t.Fatalf("tag points to %s, want raised commit %s", tagged, r)
	}
	if pushed := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); pushed != r {
		t.Fatalf("remote branch points to %s, want raised commit %s", pushed, r)
	}
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil || !bytes.Contains(mod, []byte("example.com/own/lib v1.1.0")) {
		t.Fatalf("raised go.mod = %s, err %v", mod, err)
	}
	got, err := os.ReadFile(count)
	if err != nil || string(got) != "xx" {
		t.Fatalf("gate count = %q, err %v, want raise gate and release gate", got, err)
	}
}

func TestReleaseGateFallsBackToHeadWhenRaisedGateIsRed(t *testing.T) {
	useNewerModuleTags(t)
	count := filepath.Join(t.TempDir(), "gate-count")
	gate := fmt.Sprintf("if grep -q v1.1.0 go.mod; then printf x >> %q; exit 1; fi; printf x >> %q", count, count)
	root, remote := modulePublishFixture(t, "git-tag", gate)
	h := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("release after rejected raise: %v\n%s", err, stderr.String())
	}
	if head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); head != h {
		t.Fatalf("red raised candidate advanced HEAD: %s -> %s", h, head)
	}
	if tagged := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v0.1.0^{commit}")); tagged != h {
		t.Fatalf("tag points to %s, want original HEAD %s", tagged, h)
	}
	if !strings.Contains(stderr.String(), "modules not raised: build(deps)") {
		t.Fatalf("missing rejected raise warning: %s", stderr.String())
	}
	got, err := os.ReadFile(count)
	if err != nil || string(got) != "xx" {
		t.Fatalf("gate count = %q, err %v, want raised candidate and release gate", got, err)
	}
	if pushed := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); pushed != h {
		t.Fatalf("remote branch points to %s, want original HEAD %s", pushed, h)
	}
}

func TestReleaseGateHoldLeavesModulesAtHead(t *testing.T) {
	useNewerModuleTags(t)
	root, remote := modulePublishFixture(t, "git-tag", "true")
	h := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	t.Setenv("GRAFT_MODULES_HOLD", "1")
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("held release: %v\n%s", err, stderr.String())
	}
	if head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); head != h {
		t.Fatalf("held release advanced HEAD: %s -> %s", h, head)
	}
	if !strings.Contains(stderr.String(), "modules not raised: held by GRAFT_MODULES_HOLD") {
		t.Fatalf("missing held warning: %s", stderr.String())
	}
	if tagged := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v0.1.0^{commit}")); tagged != h {
		t.Fatalf("tag points to %s, want original HEAD %s", tagged, h)
	}
	if pushed := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); pushed != h {
		t.Fatalf("remote branch moved despite held raise: %s", pushed)
	}
}

// installRaiseProject is a published project with an install task whose own
// modules have newer versions; gate is the YAML value of its gate list.
func installRaiseProject(t *testing.T, versionMode, gate string) (root, remote, dest string) {
	t.Helper()
	realBranchLookups(t)
	dest = filepath.Join(t.TempDir(), "bin")
	text := fmt.Sprintf(`schema: 1
version: {mode: %s}
gate: %s
go_vet: {enabled: false, reason: fixture}
go_fmt: {enabled: false, reason: fixture}
tasks:
  build:
    run: [[go, build, -o, bin/tool, .]]
  install:
    deps: [build]
    run: [{install: bin/tool, to: %q}]
`, versionMode, gate, dest)
	root, remote = modulePublishFixture(t, versionMode, "true")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("bin/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".graft.yaml", ".gitignore")
	gittest.Run(t, root, "commit", "-q", "-m", "install fixture")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	return root, remote, dest
}

func TestGateCommitInstallRaiseUsesSnapshotHead(t *testing.T) {
	useNewerModuleTags(t)
	root, _, _ := installRaiseProject(t, "none", "[{sh: 'true'}]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	before := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install with module raise: %v", err)
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if head == before {
		t.Fatal("install did not create the raised snapshot commit")
	}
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
				t.Fatalf("install gate commit = %v; want raised snapshot HEAD %s (original %s)", record["commit"], head, before)
			}
			return
		}
	}
	t.Fatal("install gate stats record missing")
}

func TestInstallGateRaisesModulesPushesTrunkAndAllowsMerge(t *testing.T) {
	root, remote, dest := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	h := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	var stderr bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr}
	if err := app.Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	r := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if r == h {
		t.Fatal("install did not raise modules")
	}
	if pushed := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); pushed != r {
		t.Fatalf("install left raised commit %s ahead of remote %s\n%s", r, pushed, stderr.String())
	}
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil || !bytes.Contains(mod, []byte("example.com/own/lib v1.1.0")) {
		t.Fatalf("raised go.mod = %s, err %v", mod, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); err != nil {
		t.Fatalf("install did not write binary: %v", err)
	}
	gittest.Run(t, root, "checkout", "-q", "-b", "feature")
	if err := os.WriteFile(filepath.Join(root, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "feature.txt")
	gittest.Run(t, root, "commit", "-q", "-m", "feature change")
	gittest.Run(t, root, "push", "-q", "-u", "origin", "feature")
	gittest.Run(t, root, "checkout", "-q", "main")
	if err := app.Merge(context.Background(), MergeOptions{Branch: "feature"}); err != nil {
		t.Fatalf("merge after published install raise: %v\n%s", err, stderr.String())
	}
}

func TestMergeStillRejectsManualUnpushedTrunkCommit(t *testing.T) {
	root, _, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	gittest.Run(t, root, "checkout", "-q", "-b", "feature")
	if err := os.WriteFile(filepath.Join(root, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "feature.txt")
	gittest.Run(t, root, "commit", "-q", "-m", "feature change")
	gittest.Run(t, root, "push", "-q", "-u", "origin", "feature")
	gittest.Run(t, root, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(root, "local.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "local.txt")
	gittest.Run(t, root, "commit", "-q", "-m", "manual local trunk commit")
	err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Merge(context.Background(), MergeOptions{Branch: "feature"})
	if err == nil || !strings.Contains(err.Error(), "local trunk has commits absent from its remote") {
		t.Fatalf("merge with manual unpushed trunk commit = %v, want remote history refusal", err)
	}
}

func TestInstallRaiseDoesNotPushFeatureOrDetachedHead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, string)
	}{
		{name: "feature", prepare: func(t *testing.T, root string) {
			gittest.Run(t, root, "checkout", "-q", "-b", "feature")
			gittest.Run(t, root, "push", "-q", "-u", "origin", "feature")
		}},
		{name: "detached", prepare: func(t *testing.T, root string) {
			gittest.Run(t, root, "checkout", "-q", "--detach", "HEAD")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, remote, _ := installRaiseProject(t, "none", "[]")
			gittest.Run(t, root, "remote", "set-head", "origin", "main")
			tc.prepare(t, root)
			before := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
			app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
			if err := app.Run(context.Background(), nil, "install", nil); err != nil {
				t.Fatalf("install: %v", err)
			}
			if after := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); after == before {
				t.Fatal("install did not raise modules")
			}
			if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != before {
				t.Fatalf("install pushed non-trunk raise to main: %s -> %s", before, got)
			}
			if tc.name == "feature" {
				if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/feature")); got != before {
					t.Fatalf("install pushed feature raise: %s -> %s", before, got)
				}
			}
		})
	}
}
