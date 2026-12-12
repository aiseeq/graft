package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
)

func TestInstallRaiseDoesNotPushConcurrentForeignCommit(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gate := fmt.Sprintf("[{sh: %q}]", "git -C "+root+" commit --allow-empty -m foreign-during-raise")
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(fmt.Sprintf(`schema: 1
version: {mode: none}
gate: %s
go_vet: {enabled: false, reason: fixture}
go_fmt: {enabled: false, reason: fixture}
tasks:
  build:
    run: [[go, build, -o, bin/tool, .]]
  install:
    deps: [build]
    run: [{install: bin/tool, to: %q}]
`, gate, filepath.Join(t.TempDir(), "bin"))), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".graft.yaml")
	gittest.Run(t, root, "commit", "-q", "-m", "race gate fixture")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	before := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main"))
	var stderr bytes.Buffer
	_ = (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil)
	for _, want := range []string{"modules not raised", "tree changed during the raise"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("freeze warning %q missing %q", stderr.String(), want)
		}
	}
	foreign := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if subject := strings.TrimSpace(gittest.Run(t, root, "show", "-s", "--format=%s", foreign)); subject != "foreign-during-raise" {
		t.Fatalf("gate did not create foreign commit, HEAD subject = %q", subject)
	}
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != before {
		t.Fatalf("install pushed concurrent foreign commit: remote %s, want %s", got, before)
	}
}

func TestInstallRaiseWarnsWhenTrunkIsUnknown(t *testing.T) {
	root, _, _ := installRaiseProject(t, "none", "[]")
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for _, want := range []string{"raised modules on branch main", head, "trunk may be ahead of remote", "could not determine trunk"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
}

func TestInstallRaiseNeverFollowsTags(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	gittest.Run(t, root, "config", "push.followTags", "true")
	gittest.Run(t, root, "tag", "-a", "v9.9.9", "-m", "unrelated")
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := exec.Command("git", "--git-dir", remote, "show-ref", "--verify", "refs/tags/v9.9.9").Output(); err == nil {
		t.Fatal("install published unrelated tag with push.followTags=true")
	}
}

func TestInstallRaiseWarnsWhenPushFails(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	hook := filepath.Join(remote, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install should continue after advisory push failure: %v", err)
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for _, want := range []string{"raised modules on branch main", head, "trunk may be ahead of remote", "push failed"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/graft/raise/"+head)); got != head {
		t.Fatalf("failed push lost raise provenance: %q", got)
	}
}

func TestInstallRaiseDoesNotPublishUnpushedParent(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	before := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main"))
	if err := os.WriteFile(filepath.Join(root, "manual.txt"), []byte("manual\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "manual.txt")
	gittest.Run(t, root, "commit", "-q", "-m", "unpublished manual commit")
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	revision := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for _, want := range []string{"raised modules on branch main", revision, "trunk has unpublished commits besides the raise", "commit/merge/release"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != before {
		t.Fatalf("install published raise with its manual parent: remote %s, want %s", got, before)
	}
}

func TestInstallRaiseRejectsBranchChangeAtSameHead(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gate := fmt.Sprintf("[{sh: %q}]", "git -C "+root+" checkout -q main")
	text := fmt.Sprintf(`schema: 1
version: {mode: none}
modules: {hold_branches: [main]}
gate: %s
go_vet: {enabled: false, reason: fixture}
go_fmt: {enabled: false, reason: fixture}
tasks:
  build:
    run: [[go, build, -o, bin/tool, .]]
  install:
    deps: [build]
    run: [{install: bin/tool, to: %q}]
`, gate, filepath.Join(t.TempDir(), "bin"))
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".graft.yaml")
	gittest.Run(t, root, "commit", "-q", "-m", "branch race fixture")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	gittest.Run(t, root, "checkout", "-q", "-b", "feature")
	gittest.Run(t, root, "push", "-q", "-u", "origin", "feature")
	before := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	var stderr bytes.Buffer
	_ = (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil)
	if !strings.Contains(stderr.String(), `branch changed during the raise (was "feature", now "main")`) {
		t.Fatalf("missing branch race reason in warning: %s", stderr.String())
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); got != before {
		t.Fatalf("branch race advanced HEAD to %s, want %s", got, before)
	}
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != before {
		t.Fatalf("branch race pushed main to %s, want %s", got, before)
	}
}

func TestInstallRaiseKeepsAdvanceWhenLockReleaseFails(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	var stderr bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr, beforeLockRelease: func() error { return errors.New("fixture release failure") }}
	if err := app.Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install after advisory lock release failure: %v", err)
	}
	revision := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if !strings.Contains(stderr.String(), "modules raised on branch main at "+revision) || !strings.Contains(stderr.String(), "releasing the lock failed") {
		t.Fatalf("missing post-advance warning: %s", stderr.String())
	}
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != revision {
		t.Fatalf("successful raise was not published after lock release error: got %s want %s", got, revision)
	}
}

func TestInstallRaiseWarnsForTrunkBranchResolutionFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*testing.T, string, *config.Config)
		branch string
		want   string
	}{
		{name: "trunk branch resolution error", setup: func(t *testing.T, root string, _ *config.Config) {
			gittest.Run(t, root, "symbolic-ref", "refs/remotes/origin/main", "refs/remotes/origin/missing")
		}, branch: "main", want: "could not resolve trunk branch"},
		{name: "branch mismatch", setup: func(*testing.T, string, *config.Config) {}, branch: "feature", want: "could not be confirmed as trunk"},
		{name: "push remotes resolution error", setup: func(_ *testing.T, _ string, cfg *config.Config) { cfg.Push.Remotes = []string{"missing"} }, branch: "main", want: "could not resolve push remotes"},
		{name: "no push remotes", setup: func(t *testing.T, root string, _ *config.Config) { gittest.Run(t, root, "remote", "remove", "origin") }, branch: "main", want: "no push remotes are configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _, _ := installRaiseProject(t, "none", "[]")
			gittest.Run(t, root, "remote", "set-head", "origin", "main")
			app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
			repo, cfg, err := app.open()
			if err != nil {
				t.Fatal(err)
			}
			tc.setup(t, root, cfg)
			revision := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
			var stderr bytes.Buffer
			app.Stderr = &stderr
			app.pushRaisedInstallTrunk(repo, cfg, revision, tc.branch)
			for _, want := range []string{"raised modules on branch " + tc.branch, revision, "trunk may be ahead of remote", tc.want} {
				if !strings.Contains(stderr.String(), want) {
					t.Fatalf("warning %q missing %q", stderr.String(), want)
				}
			}
		})
	}
}
