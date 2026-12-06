package app

import (
	"strings"
	"testing"
)

func TestMergeRewrittenPushedBranchSuggestsSyncPush(t *testing.T) {
	f := newSyncPushFixture(t, false)
	f.git(f.work, "checkout", "-q", "-b", "feature")
	f.commit(f.work, "feature-work")
	f.git(f.work, "push", "-q", "-u", "origin", "feature")
	f.git(f.work, "checkout", "-q", "main")
	f.commit(f.work, "main-work")
	f.git(f.work, "checkout", "-q", "feature")
	f.git(f.work, "rebase", "main")

	repo := mustOpenTestRepo(t, f.work)
	err := validateLocalMergeUpstream(repo, "feature", "refs/heads/feature", "refs/heads/main")
	if err == nil || !strings.Contains(err.Error(), "graft worktree sync --push") {
		t.Fatalf("merge validation error = %v, want sync --push hint", err)
	}
}

func TestMergeBranchBehindUpstreamSuggestsPull(t *testing.T) {
	f := newSyncPushFixture(t, false)
	f.git(f.work, "checkout", "-q", "-b", "feature")
	f.commit(f.work, "feature-work")
	f.git(f.work, "push", "-q", "-u", "origin", "feature")
	f.git(f.root, "clone", "-q", f.remote, f.root+"/other")
	f.git(f.root+"/other", "config", "user.name", "Test")
	f.git(f.root+"/other", "config", "user.email", "test@example.invalid")
	f.git(f.root+"/other", "checkout", "-q", "-b", "feature", "origin/feature")
	f.commit(f.root+"/other", "remote-work")
	f.git(f.root+"/other", "push", "-q", "origin", "HEAD:feature")
	f.git(f.work, "fetch", "-q", "origin")

	repo := mustOpenTestRepo(t, f.work)
	err := validateLocalMergeUpstream(repo, "feature", "refs/heads/feature", "refs/heads/main")
	if err == nil || !strings.Contains(err.Error(), "pull first") || strings.Contains(err.Error(), "sync --push") {
		t.Fatalf("merge validation error = %v, want pull hint", err)
	}
}
