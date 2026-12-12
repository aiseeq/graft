package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
