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
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

func TestInstallRaiseDoesNotPushConcurrentForeignCommit(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gate := fmt.Sprintf("[{sh: %q}]", "git -C "+root+" commit --allow-empty -m foreign-during-raise")
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), fmt.Appendf(nil, `schema: 1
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
`, gate, filepath.Join(t.TempDir(), "bin")), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".graft.yaml")
	gittest.Run(t, root, "commit", "-q", "-m", "race gate fixture")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	before := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main"))
	// A raise the branch has left behind does not wait for the lock.
	held, err := lock.Acquire(t.Context(), filepath.Join(root, ".git", lockFile), 0, "graft merge", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var stderr bytes.Buffer
	_ = (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(ctx, nil, "install", nil)
	if err := errors.Join(ctx.Err(), held.Release()); err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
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

func TestInstallRaisesWithUnrelatedDirtyTreeAndBuildsRaisedHead(t *testing.T) {
	useNewerModuleTags(t)
	root, _, dest := installRaiseProject(t, "none", "[]")
	main := "package main\n\nimport (\"fmt\"; \"example.com/own/lib\")\n\nfunc main() { fmt.Print(lib.Value()) }\n"
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte(main), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "main.go")
	gittest.Run(t, root, "commit", "-q", "-m", "print dependency version")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	before := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	dirty := filepath.Join(root, "docs", "tasks", "PROJ-123.md")
	if err := os.MkdirAll(filepath.Dir(dirty), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dirty, []byte("keep this local edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install with unrelated dirty file: %v\n%s", err, stderr.String())
	}
	got := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if got == before || !strings.Contains(strings.TrimSpace(gittest.Run(t, root, "show", "-s", "--format=%s", got)), raiseSubject) {
		t.Fatalf("HEAD = %s, want a raised commit after %s", got, before)
	}
	if body, err := os.ReadFile(dirty); err != nil || string(body) != "keep this local edit\n" {
		t.Fatalf("dirty file = %q, err %v", body, err)
	}
	if status := gittest.Run(t, root, "status", "--porcelain", "--untracked-files=all"); !strings.Contains(status, "?? docs/tasks/PROJ-123.md") {
		t.Fatalf("install changed or committed dirty file: %q", status)
	}
	output, err := exec.Command(filepath.Join(dest, "tool")).Output()
	if err != nil || string(output) != "2" {
		t.Fatalf("installed binary output = %q, err %v; want raised module's value 2", output, err)
	}
}

func TestInstallRaiseRefusesDirtyGoModWithPathInStderr(t *testing.T) {
	useNewerModuleTags(t)
	root, _, _ := installRaiseProject(t, "none", "[]")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projectA\n\ngo 1.24\n\n// local edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	_ = (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil)
	if !strings.Contains(stderr.String(), "modules not raised") || !strings.Contains(stderr.String(), "go.mod") {
		t.Fatalf("missing overlap refusal with go.mod path: %s", stderr.String())
	}
	if subject := strings.TrimSpace(gittest.Run(t, root, "show", "-s", "--format=%s", "HEAD")); subject == raiseSubject {
		t.Fatalf("overlapping go.mod edit advanced to raise commit: %s", subject)
	}
}

func TestShouldReportNoNewModuleVersionsOnlyWhenSearchRan(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if shouldReportNoNewModuleVersions(&config.Config{}, "main") {
		t.Fatal("reported no newer versions when modules.latest was not configured")
	}
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	if err := os.MkdirAll(filepath.Join(configHome, "graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configHome, "graft", "config.yaml"), []byte("modules:\n  latest: [example.com/own]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !shouldReportNoNewModuleVersions(&config.Config{}, "main") {
		t.Fatal("did not report when a modules.latest search ran without a raise")
	}
	hold := &config.Config{Modules: config.ProjectModules{Hold: []*regexp.Regexp{regexp.MustCompile(`^main$`)}}}
	if shouldReportNoNewModuleVersions(hold, "main") {
		t.Fatal("reported no newer versions on a modules.hold_branches branch")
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
	for _, want := range []string{"raised modules on branch main", revision, "local trunk has commits absent from URL", "git push"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != before {
		t.Fatalf("install published raise with its manual parent: remote %s, want %s", got, before)
	}
}

// An install stopped while its raise waits for the lock has waited.
func TestInstallRecordsTheWaitOfARaiseStoppedAtTheLock(t *testing.T) {
	root, _, _ := installRaiseProject(t, "none", "[]")
	held, err := lock.Acquire(t.Context(), filepath.Join(root, ".git", lockFile), 0, "graft merge", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const wait = 300 * time.Millisecond
	app := &App{Dir: root, Stdout: io.Discard}
	app.Stderr = writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "graft merge") {
			time.AfterFunc(wait, cancel)
		}
		return len(p), nil
	})
	if err := app.Run(ctx, nil, "install", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("install: %v", err)
	}
	if rec, ok := app.LastTaskRecord("install"); !ok || rec.WaitWhy[tasks.WhyLock] < wait.Seconds() {
		t.Errorf("recorded %t: waited for %v; want the lock's", ok, rec.WaitWhy)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The raise waits inside the install: its row says for what.
func TestInstallRecordsTheWaitsOfItsRaise(t *testing.T) {
	root, _, _ := installRaiseProject(t, "none", "[]")
	held, err := lock.Acquire(t.Context(), filepath.Join(root, ".git", lockFile), 0, "graft merge", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{Dir: root, Stdout: io.Discard}
	const wait = 300 * time.Millisecond
	var release sync.Once
	var stderr bytes.Buffer
	app.Stderr = writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "graft merge") {
			release.Do(func() {
				time.AfterFunc(wait, func() { _ = held.Release() })
			})
		}
		return stderr.Write(p)
	})
	if err := app.Run(t.Context(), nil, "install", nil); err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
	rec, ok := app.LastTaskRecord("install")
	if !ok || rec.WaitWhy[tasks.WhyLock] < wait.Seconds() || rec.WaitS < wait.Seconds() {
		t.Errorf("recorded %t: waited %v s for %v; want the lock's\n%s", ok, rec.WaitS, rec.WaitWhy, stderr.String())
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

func TestInstallRaiseR3MultiPushURLOneBehind(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	missingURL := installRaiseBareRemote(t)
	gittest.Run(t, root, "remote", "set-url", "--add", "--push", "origin", remote)
	gittest.Run(t, root, "remote", "set-url", "--add", "--push", "origin", missingURL)
	before := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main"))
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	for _, want := range []string{missingURL, "has no branch refs/heads/main"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != before {
		t.Fatalf("pushed to first URL although second URL had no branch: %s", got)
	}
	if _, err := exec.Command("git", "--git-dir", missingURL, "show-ref", "--verify", "refs/heads/main").Output(); err == nil {
		t.Fatal("pushed to URL without the parent branch")
	}
}

func TestInstallRaiseR3MultiPushURLBothOnParent(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	mirror := installRaiseBareRemote(t)
	gittest.Run(t, root, "push", "-q", mirror, "main")
	gittest.Run(t, root, "remote", "set-url", "--add", "--push", "origin", remote)
	gittest.Run(t, root, "remote", "set-url", "--add", "--push", "origin", mirror)
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, stderr.String())
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for _, url := range []string{remote, mirror} {
		if got := strings.TrimSpace(gittest.Run(t, url, "rev-parse", "refs/heads/main")); got != head {
			t.Fatalf("%s at %s, want raised revision %s", url, got, head)
		}
	}
}

func TestInstallRaiseR3UnreachablePushURL(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	unreachable := filepath.Join(t.TempDir(), "unreachable.git")
	gittest.Run(t, root, "remote", "set-url", "--push", "origin", unreachable)
	before := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main"))
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	for _, want := range []string{"could not check branch main at URL " + unreachable, "raised modules on branch main"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
	if strings.Contains(stderr.String(), "push failed") {
		t.Fatalf("continued to push after ls-remote failed: %s", stderr.String())
	}
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != before {
		t.Fatalf("unexpected push to fetch URL: %s", got)
	}
}

func TestInstallRaiseMatchesFullRemoteRefName(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	clone := filepath.Join(t.TempDir(), "other")
	gittest.Run(t, filepath.Dir(clone), "clone", "-q", remote, clone)
	gittest.Run(t, clone, "-c", "user.email=other@example.com", "-c", "user.name=Other", "commit", "-q", "--allow-empty", "-m", "lookalike branch")
	gittest.Run(t, clone, "push", "-q", "origin", "HEAD:refs/heads/a/refs/heads/main")
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, stderr.String())
	}
	want := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != want {
		t.Fatalf("main has %s, want raised revision %s; warning: %s", got, want, stderr.String())
	}
}

func TestInstallRaisePushesAllConfiguredRemotes(t *testing.T) {
	root, origin, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	second := installRaiseBareRemote(t)
	configPath := filepath.Join(root, ".graft.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, append(data, []byte("\npush: {remotes: [origin, second]}\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".graft.yaml")
	gittest.Run(t, root, "commit", "-q", "-m", "configure two push remotes")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	gittest.Run(t, root, "remote", "add", "second", second)
	gittest.Run(t, root, "push", "-q", "second", "main")
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, stderr.String())
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for _, url := range []string{origin, second} {
		if got := strings.TrimSpace(gittest.Run(t, url, "rev-parse", "refs/heads/main")); got != head {
			t.Fatalf("%s at %s, want raised revision %s", url, got, head)
		}
	}
}

func TestInstallRaiseChecksEveryConfiguredRemoteBeforePushing(t *testing.T) {
	root, origin, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	second := installRaiseBareRemote(t)
	configPath := filepath.Join(root, ".graft.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, append(data, []byte("\npush: {remotes: [origin, second]}\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".graft.yaml")
	gittest.Run(t, root, "commit", "-q", "-m", "configure two push remotes")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	gittest.Run(t, root, "remote", "add", "second", second)
	before := strings.TrimSpace(gittest.Run(t, origin, "rev-parse", "refs/heads/main"))
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, stderr.String())
	}
	for _, want := range []string{second, "has no branch refs/heads/main"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
	if got := strings.TrimSpace(gittest.Run(t, origin, "rev-parse", "refs/heads/main")); got != before {
		t.Fatalf("pushed to first remote although second remote was behind: %s", got)
	}
	if _, err := exec.Command("git", "--git-dir", second, "show-ref", "--verify", "refs/heads/main").Output(); err == nil {
		t.Fatal("pushed to second remote without its parent branch")
	}
}

func TestInstallRaisePushesRaisedRevisionInsteadOfHEAD(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	parent := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "raised revision")
	revision := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	gittest.Run(t, root, "checkout", "-q", "--detach", parent)
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	app.pushRaisedInstallTrunk(repo, cfg, revision, "main")
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != revision {
		t.Fatalf("remote has %s, want requested raised revision %s", got, revision)
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); got != parent {
		t.Fatalf("test HEAD moved unexpectedly: %s, want %s", got, parent)
	}
}

func TestInstallRaiseWarnsWhenRaisedParentCannotResolve(t *testing.T) {
	root, _, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	app.Stderr = &stderr
	app.pushRaisedInstallTrunk(repo, cfg, strings.Repeat("f", 40), "main")
	for _, want := range []string{"raised modules on branch main", "could not resolve the raise parent"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
}

func TestInstallRaiseWarnsWhenPushURLResolutionFails(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "raised revision")
	revision := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "git")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = remote ] && [ \"$2\" = get-url ]; then\n  %q -C %q config --file %q --remove-section remote.origin\nfi\nexec %q \"$@\"\n", gitPath, root, filepath.Join(root, ".git", "config"), gitPath)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stderr bytes.Buffer
	app.Stderr = &stderr
	app.pushRaisedInstallTrunk(repo, cfg, revision, "main")
	for _, want := range []string{"raised modules on branch main", "could not resolve push URLs for origin"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != strings.TrimSpace(gittest.Run(t, root, "rev-parse", revision+"^1")) {
		t.Fatalf("remote moved despite unresolved push URL: %s", got)
	}
}

func TestInstallRaiseOnFeatureBranchDoesNotWarnTrunkMayBeAhead(t *testing.T) {
	root, _, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	gittest.Run(t, root, "checkout", "-q", "-b", "feature")
	gittest.Run(t, root, "push", "-q", "-u", "origin", "feature")
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, stderr.String())
	}
	if strings.Contains(stderr.String(), "trunk may be ahead of remote") || strings.Contains(stderr.String(), "could not be confirmed as trunk") {
		t.Fatalf("feature install emitted a false trunk warning: %s", stderr.String())
	}
}

func TestInstallRaiseWarnsWhenRemoteIsAhead(t *testing.T) {
	root, remote, _ := installRaiseProject(t, "none", "[]")
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	clone := filepath.Join(t.TempDir(), "other")
	gittest.Run(t, filepath.Dir(clone), "clone", "-q", remote, clone)
	gittest.Run(t, clone, "-c", "user.email=other@example.com", "-c", "user.name=Other", "commit", "-q", "--allow-empty", "-m", "remote advance")
	gittest.Run(t, clone, "push", "-q", "origin", "main")
	remoteHead := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main"))
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	for _, want := range []string{"remote URL " + remote + " is ahead at " + remoteHead, "Fetch and reconcile"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("warning %q missing %q", stderr.String(), want)
		}
	}
	if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != remoteHead {
		t.Fatalf("remote moved from its concurrent commit %s to %s", remoteHead, got)
	}
}

func installRaiseBareRemote(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "remote.git")
	gittest.Run(t, filepath.Dir(path), "init", "-q", "--bare", path)
	return path
}
