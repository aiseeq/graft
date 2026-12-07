package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/message"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

func TestLightPushWaitsAfterWarning(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	started, signal := filepath.Join(root, "started"), filepath.Join(root, "continue")
	shim := "#!/bin/sh\nif [ \"$1\" = push ]; then touch '" + started + "'; while [ ! -f '" + signal + "' ]; do sleep 0.01; done; exit 0; fi\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := pushSlowAfter
	pushSlowAfter = 25 * time.Millisecond
	t.Cleanup(func() { pushSlowAfter = old })
	var stderr bytes.Buffer
	a := &App{Stderr: &stderr}
	done := make(chan error, 1)
	go func() { done <- a.gitPushWaiting(&gitx.Repo{Root: root}, "origin", "push") }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatal("push shim did not start")
	}
	for time.Now().Before(deadline) && !strings.Contains(stderr.String(), "graft: push to origin is taking longer than 60s; still waiting") {
		time.Sleep(2 * time.Millisecond)
	}
	if !strings.Contains(stderr.String(), "graft: push to origin is taking longer than 60s; still waiting") {
		t.Fatalf("missing slow push warning: %q", stderr.String())
	}
	if err := os.WriteFile(signal, []byte("continue"), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("push: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("push did not finish after signal")
	}
}

func TestLightCommitWaitsForSlowPushAndFinishes(t *testing.T) {
	root := t.TempDir()
	remote := t.TempDir()
	gittest.Run(t, remote, "init", "--bare", "-q")
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("config", "user.name", "Synthetic Test")
	git("config", "user.email", "synthetic@example.invalid")
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte("schema: 1\nversion: {mode: none}\ncommit: {conventional: false}\ngate: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "base")
	git("remote", "add", "origin", remote)
	git("push", "-q", "-u", "origin", "main")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("commit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	started, signal := filepath.Join(root, "push-started"), filepath.Join(root, "continue-push")
	shim := "#!/bin/sh\nif [ \"$1\" = push ]; then touch '" + started + "'; while [ ! -f '" + signal + "' ]; do sleep 0.01; done; fi\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := pushSlowAfter
	pushSlowAfter = 25 * time.Millisecond
	t.Cleanup(func() { pushSlowAfter = old })
	var stdout, stderr bytes.Buffer
	app := &App{Dir: root, Stdout: &stdout, Stderr: &stderr, Command: "commit"}
	done := make(chan error, 1)
	go func() {
		done <- app.Commit(context.Background(), CommitOptions{Message: message.Source{Parts: []string{"feat: PROJ-123 work"}}})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatal("push shim did not start")
	}
	for time.Now().Before(deadline) && !strings.Contains(stderr.String(), "graft: push to origin is taking longer than 60s; still waiting") {
		time.Sleep(2 * time.Millisecond)
	}
	if !strings.Contains(stderr.String(), "graft: push to origin is taking longer than 60s; still waiting") {
		t.Fatalf("missing push warning: %q", stderr.String())
	}
	if err := os.WriteFile(signal, []byte("continue"), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("commit after push signal: %v\n%s", err, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("commit did not finish after push signal")
	}
	if got, want := gittest.Run(t, remote, "rev-parse", "refs/heads/main"), strings.TrimSpace(git("rev-parse", "HEAD")); got != want {
		t.Fatalf("remote HEAD=%s, local=%s", got, want)
	}
}

func TestLightVisibilityUsesDiskCacheAndRetriesErrors(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	oldRun, oldValues := runGitHubVisibility, visibilityCache.values
	t.Cleanup(func() { runGitHubVisibility, visibilityCache.values = oldRun, oldValues })
	visibilityCache.values = map[string]string{}
	calls := 0
	runGitHubVisibility = func(context.Context, string, string) (string, error) { calls++; return "private", nil }
	leaks := &userconfig.Leaks{PublicRemotes: []string{"github.com/owner/"}, GitHubVisibility: true}
	var stderr bytes.Buffer
	if public, err := remoteIsPublic(context.Background(), "https://github.com/owner/projectA", leaks, &stderr); err != nil || public {
		t.Fatalf("first lookup: %v %v", public, err)
	}
	visibilityCache.values = map[string]string{}
	if public, err := remoteIsPublic(context.Background(), "https://github.com/owner/projectA", leaks, &stderr); err != nil || public {
		t.Fatalf("cached lookup: %v %v", public, err)
	}
	if calls != 1 {
		t.Fatalf("gh calls=%d, want 1", calls)
	}
	visibilityCache.values = map[string]string{}
	runGitHubVisibility = func(context.Context, string, string) (string, error) { calls++; return "", os.ErrDeadlineExceeded }
	_, _ = remoteIsPublic(context.Background(), "https://github.com/owner/other", leaks, &stderr)
	_, _ = remoteIsPublic(context.Background(), "https://github.com/owner/other", leaks, &stderr)
	if calls != 3 {
		t.Fatalf("failed lookups were cached: calls=%d", calls)
	}
}

func TestLightVisibilityExpiresMemoryCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	name := "expired-" + strings.ReplaceAll(filepath.Base(t.TempDir()), "-", "")
	key := "owner/" + name
	oldRun, oldValues, oldExpires := runGitHubVisibility, visibilityCache.values, visibilityCache.expires
	t.Cleanup(func() {
		runGitHubVisibility, visibilityCache.values, visibilityCache.expires = oldRun, oldValues, oldExpires
	})
	visibilityCache.values = map[string]string{key: "private"}
	visibilityCache.expires = map[string]time.Time{key: time.Now().Add(-25 * time.Hour)}
	calls := 0
	runGitHubVisibility = func(context.Context, string, string) (string, error) { calls++; return "public", nil }
	leaks := &userconfig.Leaks{PublicRemotes: []string{"github.com/owner/"}, GitHubVisibility: true}
	var stderr bytes.Buffer
	leaks.PublicRemotes = []string{"github.com/owner/"}
	public, err := remoteIsPublic(context.Background(), "https://github.com/owner/"+name, leaks, &stderr)
	if err != nil || !public || calls != 1 {
		t.Fatalf("expired memory lookup: public=%v err=%v gh calls=%d", public, err, calls)
	}
}

func TestLightVisibilityDoesNotCacheUnexpectedAnswers(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	oldRun, oldValues := runGitHubVisibility, visibilityCache.values
	t.Cleanup(func() { runGitHubVisibility, visibilityCache.values = oldRun, oldValues })
	visibilityCache.values = map[string]string{}
	calls := 0
	runGitHubVisibility = func(context.Context, string, string) (string, error) {
		calls++
		return "unknown", nil
	}
	leaks := &userconfig.Leaks{PublicRemotes: []string{"github.com/owner/"}, GitHubVisibility: true}
	var stderr bytes.Buffer
	for range 2 {
		if public, err := remoteIsPublic(context.Background(), "https://github.com/owner/projectA", leaks, &stderr); err != nil || !public {
			t.Fatalf("unexpected visibility fallback: public=%v err=%v", public, err)
		}
	}
	if calls != 2 {
		t.Fatalf("unexpected answer cached: gh calls=%d, want 2", calls)
	}
}

func TestLightVisibilityGhTimeoutWarnsAndContinues(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	oldValues := visibilityCache.values
	visibilityCache.values = map[string]string{}
	t.Cleanup(func() { visibilityCache.values = oldValues })
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nsleep 30\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	leaks := &userconfig.Leaks{PublicRemotes: []string{"github.com/owner/"}, GitHubVisibility: true}
	var stderr bytes.Buffer
	started := time.Now()
	public, err := remoteIsPublic(context.Background(), "https://github.com/owner/projectA", leaks, &stderr)
	if err != nil || !public {
		t.Fatalf("timed out lookup: public=%v err=%v", public, err)
	}
	if time.Since(started) > 5*time.Second || !strings.Contains(stderr.String(), "cannot check GitHub visibility for owner/projectA") {
		t.Fatalf("lookup did not warn and fall back near the 3s timeout: elapsed %s, stderr %q", time.Since(started), stderr.String())
	}
}

func TestLightCommitAndAmendWriteStats(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	root, _ := newAllowEmptyCommitRepo(t)
	if err := os.WriteFile(filepath.Join(root, "guide.md"), []byte("# Synthetic guide\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("commit work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	app := &App{Dir: root, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Command: "commit"}
	if err := app.Commit(context.Background(), CommitOptions{Message: message.Source{Parts: []string{"feat: PROJ-123 work"}}}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("amended work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "guide.md"), []byte("# Updated synthetic guide\n"), 0600); err != nil {
		t.Fatal(err)
	}
	app.Command = "amend"
	if err := app.Amend(context.Background(), false); err != nil {
		t.Fatalf("amend: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(cache, "graft", "stats.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	tasks, steps := map[string]bool{}, map[string]map[string]bool{}
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var record stats.Record
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Kind == stats.KindTask && (record.Task == "commit" || record.Task == "amend") {
			tasks[record.Task] = true
		}
		if record.Kind == stats.KindStep && (record.Task == "commit" || record.Task == "amend") {
			if steps[record.Task] == nil {
				steps[record.Task] = map[string]bool{}
			}
			steps[record.Task][record.Step] = true
		}
	}
	for _, task := range []string{"commit", "amend"} {
		if !tasks[task] {
			t.Errorf("stats task record %q missing", task)
		}
		for _, step := range []string{"lock", "stage", "checks", "commit"} {
			if !steps[task][step] {
				t.Errorf("stats step %q missing for %s: %#v", step, task, steps[task])
			}
		}
		if steps[task]["lex check"] {
			t.Errorf("lex check was recorded for Markdown without a lex output codex in %s stats", task)
		}
	}
	if steps["commit"]["push "] || steps["amend"]["push "] {
		t.Fatal("empty push step should not be recorded")
	}
}

func TestLightCommitExcludesIndexWritesMadeDuringChecks(t *testing.T) {
	root, _ := newAllowEmptyCommitRepo(t)
	if err := os.WriteFile(filepath.Join(root, "mine.txt"), []byte("checked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hookDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hookDir, "pre-commit"), []byte("#!/bin/sh\nprintf 'late\\n' > late.txt\nenv -u GIT_INDEX_FILE git add late.txt\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hookDir)
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	if err := app.Commit(context.Background(), CommitOptions{Message: message.Source{Parts: []string{"feat: PROJ-123 checked"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		if _, err := os.Stat(filepath.Join(root, "late.txt")); err != nil {
			t.Fatal(err)
		}
	}
	if got := gittest.Run(t, root, "ls-tree", "--name-only", "HEAD"); strings.Contains(got, "late.txt") {
		t.Fatalf("late.txt entered commit: %q", got)
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "diff", "--cached", "--name-only")); got != "late.txt" {
		t.Fatalf("later staged path=%q, want late.txt", got)
	}
}

func TestLightAmendExcludesIndexWritesMadeDuringChecks(t *testing.T) {
	root, _ := newAllowEmptyCommitRepo(t)
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("amended\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hookDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hookDir, "pre-commit"), []byte("#!/bin/sh\nprintf 'late\\n' > late.txt\nenv -u GIT_INDEX_FILE git add late.txt\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hookDir)
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "amend"}
	if err := app.Amend(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Run(t, root, "ls-tree", "--name-only", "HEAD"); strings.Contains(got, "late.txt") {
		t.Fatalf("late.txt entered amended commit: %q", got)
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "diff", "--cached", "--name-only")); got != "late.txt" {
		t.Fatalf("later staged path=%q, want late.txt", got)
	}
}

func TestLightCommitLeavesOutPathsWrittenDuringChecks(t *testing.T) {
	root, _ := newAllowEmptyCommitRepo(t)
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("commit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hookDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hookDir, "pre-commit"), []byte("#!/bin/sh\nprintf 'late\\n' > late.txt\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hookDir)
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	if err := app.Commit(context.Background(), CommitOptions{Message: message.Source{Parts: []string{"feat: PROJ-123 checked"}}}); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "ls-tree", "--name-only", "HEAD")); strings.Contains(got, "late.txt") {
		t.Fatalf("late.txt entered commit: %q", got)
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "status", "--short")); got != "?? late.txt" {
		t.Fatalf("late worktree path status=%q, want untracked late.txt", got)
	}
}

func TestLightAmendLeavesOutPathsWrittenDuringChecks(t *testing.T) {
	root, _ := newAllowEmptyCommitRepo(t)
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("amended\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hookDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hookDir, "pre-commit"), []byte("#!/bin/sh\nprintf 'late\\n' > late.txt\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hookDir)
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "amend"}
	if err := app.Amend(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "ls-tree", "--name-only", "HEAD")); strings.Contains(got, "late.txt") {
		t.Fatalf("late.txt entered amended commit: %q", got)
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "status", "--short")); got != "?? late.txt" {
		t.Fatalf("late worktree path status=%q, want untracked late.txt", got)
	}
}

func TestLightCommitLeavesChecksWritesUnderStartPathOut(t *testing.T) {
	root, _ := newAllowEmptyCommitRepo(t)
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("checked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hookDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hookDir, "pre-commit"), []byte("#!/bin/sh\nprintf 'writer\\n' > tracked.txt\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hookDir)
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	if err := app.Commit(context.Background(), CommitOptions{Message: message.Source{Parts: []string{"feat: PROJ-123 checked"}}}); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Run(t, root, "show", "HEAD:tracked.txt"); got != "checked" {
		t.Fatalf("committed start-path content=%q, want checked", got)
	}
	if got, err := os.ReadFile(filepath.Join(root, "tracked.txt")); err != nil || string(got) != "writer\n" {
		t.Fatalf("worktree writer content=%q err=%v", got, err)
	}
}

func TestLightAmendCommitsStartPathContentWhenChecksWriteIt(t *testing.T) {
	root, _ := newAllowEmptyCommitRepo(t)
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("checked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hookDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hookDir, "pre-commit"), []byte("#!/bin/sh\nprintf 'writer\\n' > tracked.txt\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hookDir)
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "amend"}
	if err := app.Amend(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Run(t, root, "show", "HEAD:tracked.txt"); got != "checked" {
		t.Fatalf("amended start-path content=%q, want checked", got)
	}
	if got, err := os.ReadFile(filepath.Join(root, "tracked.txt")); err != nil || string(got) != "writer\n" {
		t.Fatalf("worktree writer content=%q err=%v", got, err)
	}
}

func TestLightCommitAndAmendSkipLoadLockAndRush(t *testing.T) {
	cache, configHome := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	root, _ := newAllowEmptyCommitRepo(t)
	loadLockPath := filepath.Join(cache, "graft", "load.lock")
	if err := os.MkdirAll(filepath.Dir(loadLockPath), 0700); err != nil {
		t.Fatal(err)
	}
	holder, err := lock.TryAcquire(loadLockPath, "synthetic heavy command")
	if err != nil || holder == nil {
		t.Fatalf("hold load.lock: holder=%v err=%v", holder, err)
	}
	defer holder.Release()
	rushPath, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	rushRoot := t.TempDir()
	gittest.Run(t, rushRoot, "init", "-q")
	if err := pressure.SetRush(rushPath, pressure.Rush{Project: rushRoot, Ticket: "proj-123", TicketStamp: "20260101-1000", Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("commit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Rush: loadgate.NewProcessRushRun(root, false, false, io.Discard), Command: "commit"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := app.Commit(ctx, CommitOptions{Message: message.Source{Parts: []string{"feat: PROJ-123 work"}}}); err != nil {
		t.Fatalf("commit waited for load.lock or rush: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("amend\n"), 0600); err != nil {
		t.Fatal(err)
	}
	app.Command = "amend"
	if err := app.Amend(ctx, false); err != nil {
		t.Fatalf("amend waited for load.lock or rush: %v", err)
	}
}

func TestLightReleaseGateRefusesTreeChanges(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("config", "user.name", "Synthetic Test")
	git("config", "user.email", "synthetic@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.0.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "VERSION")
	git("commit", "-q", "-m", "base")
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.0.1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "VERSION")
	before := strings.TrimSpace(git("write-tree"))
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("gate edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := releaseGateUnchanged(mustOpenLightRepo(t, root), before)
	if err == nil || !strings.Contains(err.Error(), "graft release: the gate changed tracked.txt") {
		t.Fatalf("release guard error=%v", err)
	}
}

func TestLightReleaseGateRefusesStagedTreeChanges(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("config", "user.name", "Synthetic Test")
	git("config", "user.email", "synthetic@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.0.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "base")
	git("checkout", "--", "tracked.txt")
	before := strings.TrimSpace(git("write-tree"))
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("gate edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked.txt")
	err := releaseGateUnchanged(mustOpenLightRepo(t, root), before)
	if err == nil || !strings.Contains(err.Error(), "graft release: the gate changed tracked.txt") {
		t.Fatalf("staged release tree change error=%v", err)
	}
}

func TestLightOperationHooksRunChecksWithoutGate(t *testing.T) {
	for _, tc := range []struct{ state, kind string }{{"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"}} {
		state, kind := tc.state, tc.kind
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			git := func(args ...string) string { return gittest.Run(t, root, args...) }
			git("init", "-q", "-b", "main")
			git("config", "user.name", "Synthetic Test")
			git("config", "user.email", "synthetic@example.invalid")
			if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte("schema: 1\nversion: {mode: none}\ngate: []\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("base\n"), 0600); err != nil {
				t.Fatal(err)
			}
			git("add", ".")
			git("commit", "-q", "-m", "base")
			repo := mustOpenLightRepo(t, root)
			if err := os.WriteFile(filepath.Join(repo.GitDir, state), []byte("synthetic\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("const token = \"AKIA"+strings.Repeat("Q", 16)+"\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			git("add", "secret.txt")
			var stderr bytes.Buffer
			app := &App{Dir: root, Stdout: &bytes.Buffer{}, Stderr: &stderr}
			if err := app.HookPreCommit(context.Background()); err == nil || !strings.Contains(err.Error(), "secret.txt") {
				t.Fatalf("pre-commit did not reject staged secret: %v", err)
			}
			if want := kind + " commit: running the checks (the gate runs in graft gate)"; !strings.Contains(stderr.String(), want) {
				t.Fatalf("hook message %q missing from %q", want, stderr.String())
			}
		})
	}
}

func TestLightOperationHooksCheckRealCherryPickConflictAndRevert(t *testing.T) {
	for _, kind := range []string{"cherry-pick", "revert"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			git := func(args ...string) string { return gittest.Run(t, root, args...) }
			git("init", "-q", "-b", "main")
			git("config", "user.name", "Synthetic Test")
			git("config", "user.email", "synthetic@example.invalid")
			if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte("schema: 1\nversion: {mode: none}\ngate: []\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("base\n"), 0600); err != nil {
				t.Fatal(err)
			}
			git("add", ".")
			git("commit", "-q", "-m", "base")
			if kind == "cherry-pick" {
				git("switch", "-q", "-c", "side")
				if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("side\n"), 0600); err != nil {
					t.Fatal(err)
				}
				git("add", "secret.txt")
				git("commit", "-q", "-m", "side")
				side := strings.TrimSpace(git("rev-parse", "HEAD"))
				git("switch", "-q", "main")
				if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("main\n"), 0600); err != nil {
					t.Fatal(err)
				}
				git("add", "secret.txt")
				git("commit", "-q", "-m", "main")
				cmd := exec.Command("git", "cherry-pick", side)
				cmd.Dir = root
				if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "conflict") {
					t.Fatalf("cherry-pick did not conflict: %v\n%s", err, output)
				}
				if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("const token = \"AKIA"+strings.Repeat("Q", 16)+"\"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				git("add", "secret.txt")
			} else {
				if err := os.WriteFile(filepath.Join(root, "ordinary.txt"), []byte("change\n"), 0600); err != nil {
					t.Fatal(err)
				}
				git("add", "ordinary.txt")
				git("commit", "-q", "-m", "change")
				git("revert", "--no-commit", "HEAD")
				if _, err := os.Stat(filepath.Join(mustOpenLightRepo(t, root).GitDir, "REVERT_HEAD")); err != nil {
					t.Fatalf("revert did not leave operation state: %v", err)
				}
				if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("const token = \"AKIA"+strings.Repeat("Q", 16)+"\"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				git("add", "secret.txt")
			}
			var stderr bytes.Buffer
			app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr}
			if err := app.HookPreCommit(context.Background()); err == nil || !strings.Contains(err.Error(), "secret.txt") {
				t.Fatalf("%s pre-commit did not reject staged secret: %v", kind, err)
			}
			if !strings.Contains(stderr.String(), kind+" commit: running the checks") {
				t.Fatalf("%s operation was not recognized: %q", kind, stderr.String())
			}
		})
	}
}

func TestLightStatsWallStartsAtCommandEntry(t *testing.T) {
	root, _ := newAllowEmptyCommitRepo(t)
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	repo := mustOpenLightRepo(t, root)
	var stderr bytes.Buffer
	a := &App{Stderr: &stderr, Command: "commit"}
	run := a.startLightStatsAt("commit", repo, time.Now().Add(-250*time.Millisecond))
	run.finish(nil)
	data, err := os.ReadFile(filepath.Join(cache, "graft", "stats.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var record stats.Record
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Kind == stats.KindTask && record.Task == "commit" {
			if record.WallS < 0.2 {
				t.Fatalf("commit wall time %.3fs omitted time before stats recorder start", record.WallS)
			}
			return
		}
	}
	t.Fatal("commit task stats record missing")
}

func TestLightPostMergeOnlyReminds(t *testing.T) {
	var stderr bytes.Buffer
	if err := (&App{Stderr: &stderr}).HookPostMerge(); err != nil {
		t.Fatalf("post-merge: %v", err)
	}
	if got, want := strings.TrimSpace(stderr.String()), "merge commit is not checked: run graft gate before push and before graft merge"; got != want {
		t.Fatalf("post-merge message=%q, want %q", got, want)
	}
}

func TestLightValidateTrunkAllowsTagOnCommit(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Synthetic Test")
	gittest.Run(t, root, "config", "user.email", "synthetic@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("synthetic\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	s := &mergeState{
		repo:   repo,
		cfg:    &config.Config{Version: config.Version{Mode: config.ModeFile, TagOnCommit: true}},
		branch: "main", trunkRef: "main",
	}
	if err := s.validateTrunk(); err != nil {
		t.Fatalf("tag_on_commit should not block graft merge: %v", err)
	}
}

func TestLightCommitLimitDefaultsToTenSeconds(t *testing.T) {
	limits, err := userconfig.LimitSettingsFor(config.ProjectLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := limits.Values.Commit, 10*time.Second; got != want {
		t.Fatalf("default limits.commit=%s, want %s", got, want)
	}
}

func TestLightMergeReadsJiraHintsBeforePushPath(t *testing.T) {
	calls := 0
	failReads := false
	expectedRemote := ""
	remote := t.TempDir()
	gittest.Run(t, remote, "init", "--bare", "-q")
	setupCommitHintJira(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/rest/api/3/issue/PROJ-"):
			calls++
			if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != expectedRemote {
				t.Fatalf("remote trunk=%s while reading merge hints, want %s", got, expectedRemote)
			}
			if failReads {
				http.Error(w, "synthetic Jira failure", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"fields":{"status":{"name":"Open","statusCategory":{"key":"new"}},"assignee":{"accountId":"other","displayName":"Alex Example"},"issuetype":{"name":"Task","subtask":false}}}`))
		case r.URL.Path == "/rest/api/3/myself":
			_, _ = w.Write([]byte(`{"accountId":"token-user"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	root := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("config", "user.name", "Synthetic Test")
	git("config", "user.email", "synthetic@example.invalid")
	git("commit", "--allow-empty", "-q", "-m", "base")
	base := strings.TrimSpace(git("rev-parse", "HEAD"))
	expectedRemote = base
	git("remote", "add", "origin", remote)
	git("push", "-q", "-u", "origin", "main")
	git("commit", "--allow-empty", "-q", "-m", "feat: PROJ-123 change")
	result := strings.TrimSpace(git("rev-parse", "HEAD"))
	var stderr bytes.Buffer
	var stdout bytes.Buffer
	s := &mergeState{
		a: &App{Stderr: &stderr, Stdout: &stdout}, ctx: context.Background(), repo: mustOpenLightRepo(t, root),
		resultCfg: commitHintConfig(), A: base, R: result, primary: "origin", trunk: "main",
	}
	if err := s.push(); err != nil {
		t.Fatalf("merge push with Jira hints: %v", err)
	}
	if calls != 1 || !strings.Contains(stderr.String(), "PROJ-123 is Alex Example 's task") {
		t.Fatalf("Jira calls=%d, hints=%q", calls, stderr.String())
	}
	if got := gittest.Run(t, remote, "rev-parse", "refs/heads/main"); got != result {
		t.Fatalf("remote main=%s, want pushed result %s", got, result)
	}
	expectedRemote = result
	failReads = true
	if err := s.push(); err != nil {
		t.Fatalf("merge push after Jira reader failure: %v", err)
	}
	if calls != 2 || !strings.Contains(stderr.String(), "PROJ-123 not checked in Jira: HTTP 503") {
		t.Fatalf("reader failure calls=%d, warning missing from %q", calls, stderr.String())
	}
}

func mustOpenLightRepo(t *testing.T, root string) *gitx.Repo {
	t.Helper()
	r, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
