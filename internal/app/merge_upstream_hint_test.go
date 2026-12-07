package app

import (
	"os"
	"path/filepath"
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

func TestMergeUnknownReflogNamesBothRecoveryPaths(t *testing.T) {
	tests := []struct {
		name string
		prep func(*syncPushFixture)
	}{
		{
			name: "reflog disabled",
			prep: func(f *syncPushFixture) {
				f.git(f.work, "config", "core.logAllRefUpdates", "false")
				if err := os.Remove(filepath.Join(f.work, ".git", "logs", "refs", "heads", "feature")); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				f.git(f.work, "checkout", "-q", "feature")
				f.git(f.work, "rebase", "main")
			},
		},
		{
			name: "reflog expired",
			prep: func(f *syncPushFixture) {
				f.git(f.work, "checkout", "-q", "feature")
				f.git(f.work, "rebase", "main")
				f.git(f.work, "reflog", "expire", "--expire=now", "--expire-unreachable=now", "--all")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSyncPushFixture(t, false)
			f.git(f.work, "checkout", "-q", "-b", "feature")
			f.commit(f.work, "feature-work")
			f.git(f.work, "push", "-q", "-u", "origin", "feature")
			f.git(f.work, "checkout", "-q", "main")
			f.commit(f.work, "main-work")
			f.git(f.work, "checkout", "-q", "feature")
			tt.prep(f)

			repo := mustOpenTestRepo(t, f.work)
			err := validateLocalMergeUpstream(repo, "feature", "refs/heads/feature", "refs/heads/main")
			if err == nil || !strings.Contains(err.Error(), "if it is only behind, pull first") || !strings.Contains(err.Error(), "if it was rewritten after push, run graft worktree sync --push") {
				t.Fatalf("merge validation error = %v, want conditional pull and sync --push guidance", err)
			}
		})
	}
}
