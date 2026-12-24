package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

const archivedPushMessage = "ERROR: This repository was archived so it is read-only."

type cleanReadOnlyFixture struct {
	root, work, remote, hookCount string
	app                           *App
	cleaner                       *cleaner
	output                        bytes.Buffer
}

func newCleanReadOnlyFixture(t *testing.T, hookMessage string, branches ...string) *cleanReadOnlyFixture {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	remote := filepath.Join(root, "remote.git")
	hookCount := filepath.Join(root, "hook-count")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(remote, 0o700); err != nil {
		t.Fatal(err)
	}
	git(work, "init", "-q", "-b", "main")
	git(work, "config", "user.name", "Test")
	git(work, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(work, "file"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(work, "add", "file")
	git(work, "commit", "-q", "-m", "base")
	git(remote, "init", "-q", "--bare", "-b", "main")
	git(work, "remote", "add", "origin", remote)
	git(work, "push", "-q", "origin", "main")
	for _, branch := range branches {
		git(work, "checkout", "-q", "-b", branch, "main")
		if err := os.WriteFile(filepath.Join(work, "file"), fmt.Appendf(nil, "%s\n", branch), 0o600); err != nil {
			t.Fatal(err)
		}
		git(work, "commit", "-qam", branch)
		git(work, "checkout", "-q", "main")
		git(work, "merge", "-q", "--ff-only", branch)
	}
	pushArgs := []string{"push", "-q", "origin", "main"}
	pushArgs = append(pushArgs, branches...)
	git(work, pushArgs...)
	if err := os.WriteFile(hookCount, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	hook := fmt.Sprintf("#!/bin/sh\nprintf 'called\\n' >> %q\nprintf '%%s\\n' %q >&2\nexit 1\n", hookCount, hookMessage)
	if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Open(work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("fetch", "--quiet", "origin"); err != nil {
		t.Fatal(err)
	}
	f := &cleanReadOnlyFixture{root: root, work: work, remote: remote, hookCount: hookCount}
	f.app = &App{Dir: work, Stdout: &f.output, Stderr: &bytes.Buffer{}}
	f.cleaner = &cleaner{
		ctx: context.Background(), app: f.app, repo: repo, cfg: &config.Config{},
		opts: WorktreeCleanOptions{Apply: true}, trunk: "origin/main",
		remotes: []string{"origin"}, now: time.Now(), counts: map[string]int{},
	}
	return f
}

func (f *cleanReadOnlyFixture) hookCalls(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(f.hookCount)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		return 0
	}
	return strings.Count(string(data), "called\n")
}

func TestWorktreeCleanVersionBatchRequiresBlobObject(t *testing.T) {
	repo := newWithheldRepo(t, "version data\n")
	repo.commitText("nested/file.txt", "content\n", "add nested file")
	c := &cleaner{repo: repo.repo}
	if _, err := c.batchTreeFiles([]string{repo.head()}, []string{"nested"}); err == nil {
		t.Fatal("batchTreeFiles accepted a tree object as a version file blob")
	}
}

func TestDirectiveVersionAtLeastRejectsUnrecognizedVersions(t *testing.T) {
	for _, tc := range []struct{ got, required string }{
		{"garbage", "1.22"},
		{"1.24", "garbage"},
	} {
		if directiveVersionAtLeast(tc.got, tc.required) {
			t.Errorf("directiveVersionAtLeast(%q, %q) = true, want false", tc.got, tc.required)
		}
	}
}

func TestWorktreeCleanArchivedRemoteKeepsBranchWithoutFailing(t *testing.T) {
	f := newCleanReadOnlyFixture(t, archivedPushMessage, "merged")
	if _, err := f.cleaner.repo.Git("push", "--porcelain", "origin", "--delete", "merged"); err == nil || !strings.Contains(err.Error(), archivedPushMessage) {
		t.Fatalf("git push error = %v, want archived hook response", err)
	}
	if err := os.WriteFile(f.hookCount, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.cleaner.deleteRemoteCopy("origin", "merged"); err != nil {
		t.Fatalf("deleteRemoteCopy returned an error: %v", err)
	}
	if !strings.Contains(f.output.String(), "kept      origin/merged: origin is read-only (archived); the branch stays") {
		t.Fatalf("output lacks kept reason: %s", f.output.String())
	}
	f.cleaner.summary()
	if !strings.Contains(f.output.String(), "kept 1") {
		t.Fatalf("summary lacks kept count: %s", f.output.String())
	}
	if f.hookCalls(t) != 1 {
		t.Fatalf("hook calls = %d, want 1", f.hookCalls(t))
	}
	if out, err := f.cleaner.repo.Git("ls-remote", "--exit-code", "origin", "refs/heads/merged"); err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("remote branch missing: output %q, error %v", out, err)
	}
}

func simulateArchivedDryRunResponse(t *testing.T, f *cleanReadOnlyFixture) {
	t.Helper()

	receivePack := filepath.Join(f.root, "receive-pack")
	script := fmt.Sprintf("#!/bin/sh\nprintf 'called\\n' >> %q\nprintf 'remote: %%s\\n' %q >&2\nexit 1\n", f.hookCount, archivedPushMessage)
	if err := os.WriteFile(receivePack, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "config", "remote.origin.receivepack", receivePack)
	cmd.Dir = f.work
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git config receivepack: %v\n%s", err, out)
	}
}

func TestWorktreeCleanDryRunKeepsArchivedRemoteBranch(t *testing.T) {
	f := newCleanReadOnlyFixture(t, archivedPushMessage, "merged")
	simulateArchivedDryRunResponse(t, f)
	f.cleaner.opts.Apply = false
	if err := f.cleaner.deleteRemoteCopy("origin", "merged"); err != nil {
		t.Fatal(err)
	}
	if got := f.output.String(); !strings.Contains(got, "kept      origin/merged: origin is read-only (archived); the branch stays") || strings.Contains(got, "would remove") {
		t.Fatalf("dry-run output = %q, want kept reason and no removal", got)
	}
	f.cleaner.summary()
	if !strings.Contains(f.output.String(), "dry run: graft worktree clean --apply removes 0") {
		t.Fatalf("dry-run summary counts archived branch for removal: %s", f.output.String())
	}
	if calls := f.hookCalls(t); calls != 1 {
		t.Fatalf("dry-run hook calls = %d, want 1", calls)
	}
}

func TestWorktreeCleanDryRunChecksArchivedRemoteOnce(t *testing.T) {
	f := newCleanReadOnlyFixture(t, archivedPushMessage, "merged-a", "merged-b")
	simulateArchivedDryRunResponse(t, f)
	f.cleaner.opts.Apply = false
	for _, branch := range []string{"merged-a", "merged-b"} {
		if err := f.cleaner.deleteRemoteCopy("origin", branch); err != nil {
			t.Fatalf("deleteRemoteCopy(%q): %v", branch, err)
		}
	}
	if calls := f.hookCalls(t); calls != 1 {
		t.Fatalf("dry-run hook calls = %d, want 1", calls)
	}
	for _, branch := range []string{"merged-a", "merged-b"} {
		if !strings.Contains(f.output.String(), "kept      origin/"+branch+": origin is read-only (archived); the branch stays") {
			t.Errorf("output lacks kept line for %s: %s", branch, f.output.String())
		}
	}
}

func TestWorktreeCleanStalePatchIDsIgnoreVersionBump(t *testing.T) {
	dir := t.TempDir()
	env := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.invalid", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.invalid")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	write(".graft.yaml", "schema: 1\nversion: {mode: file}\n")
	write("VERSION", "1.0.0\n")
	write("projectA.txt", "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\n")
	git("add", "-A")
	git("commit", "-qm", "base")
	git("switch", "-q", "-c", "PROJ-123/work")
	write("projectA.txt", "one\nfeature\nthree\nfour\nfive\nsix\nseven\neight\nnine\n")
	write("VERSION", "1.0.1\n")
	git("commit", "-qam", "PROJ-123: work")
	branch := git("rev-parse", "HEAD")
	git("switch", "-q", "main")
	write("projectA.txt", "one\nfeature\nthree\nfour\nfive\nsix\nseven\neight\nnine\n")
	write("VERSION", "1.0.5\n")
	git("commit", "-qam", "PROJ-123: work")
	write("projectA.txt", "one\nfeature later\nthree\nfour\nfive\nsix\nseven\neight\nnine\n")
	write("VERSION", "1.0.6\n")
	git("commit", "-qam", "later")
	repo, err := gitx.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	trunk := findLocalStaleTrunk(context.Background(), repo, "main")
	merged, _, _, why, err := staleMergeStatus(context.Background(), repo, trunk, branch, time.Now())
	if err != nil || !merged {
		t.Fatalf("stale merge status = merged %v, reason %q, error %v", merged, why, err)
	}
}

func TestWorktreeCleanArchivedRemoteSkipsFurtherPushes(t *testing.T) {
	f := newCleanReadOnlyFixture(t, archivedPushMessage, "merged-a", "merged-b")
	for _, branch := range []string{"merged-a", "merged-b"} {
		if err := f.cleaner.deleteRemoteCopy("origin", branch); err != nil {
			t.Fatalf("deleteRemoteCopy(%q): %v", branch, err)
		}
	}
	for _, branch := range []string{"main", "nonexistent"} {
		if err := f.cleaner.deleteRemoteCopy("origin", branch); err != nil {
			t.Fatalf("deleteRemoteCopy(%q): %v", branch, err)
		}
	}
	if calls := f.hookCalls(t); calls != 1 {
		t.Fatalf("hook calls = %d, want 1", calls)
	}
	for _, branch := range []string{"merged-a", "merged-b"} {
		if !strings.Contains(f.output.String(), "kept      origin/"+branch+": origin is read-only (archived); the branch stays") {
			t.Errorf("output lacks kept line for %s: %s", branch, f.output.String())
		}
	}
	if strings.Contains(f.output.String(), "origin/main:") || strings.Contains(f.output.String(), "origin/nonexistent:") {
		t.Fatalf("output reports an ineligible branch as kept: %s", f.output.String())
	}
}

func TestWorktreeCleanOtherRemotePushFailureStillFails(t *testing.T) {
	f := newCleanReadOnlyFixture(t, "policy: repository was archived so it is read-only? no, access denied", "merged")
	err := f.cleaner.deleteRemoteCopy("origin", "merged")
	if err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("deleteRemoteCopy error = %v, want policy denial", err)
	}
	if strings.Contains(f.output.String(), "kept") {
		t.Fatalf("policy denial was reported as kept: %s", f.output.String())
	}
	if f.hookCalls(t) != 1 {
		t.Fatalf("hook calls = %d, want 1", f.hookCalls(t))
	}
}
