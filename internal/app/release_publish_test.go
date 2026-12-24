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
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/version"
)

// TestReleaseGatePublishesRaiseLeftByInstall: install raises modules in a
// gated commit and pushes nothing; that local raise over the published HEAD
// is release's own commit, and the next release gates, pushes and tags it.
func TestReleaseGatePublishesRaiseLeftByInstall(t *testing.T) {
	count := filepath.Join(t.TempDir(), "gate-count")
	root, remote, _ := installRaiseProject(t, "git-tag", fmt.Sprintf("[{sh: %q}]", "printf x >> '"+count+"'"))
	h := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	r := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if r == h {
		t.Fatal("install did not raise modules")
	}
	originRef := "refs/graft/raise/" + r
	if got := strings.TrimSpace(gittest.Run(t, root, "show-ref", "--verify", originRef)); !strings.HasSuffix(got, " "+originRef) {
		t.Fatalf("successful raise has no provenance ref %s: %q", originRef, got)
	}
	if err := os.Remove(count); err != nil {
		t.Fatalf("the install gates left no count: %v", err)
	}
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("release over the raise install left: %v\n%s", err, stderr.String())
	}
	if got, err := os.ReadFile(count); err != nil || string(got) != "x" {
		t.Fatalf("release gate count = %q, err %v, want one gate of the raise", got, err)
	}
	if tagged := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v0.1.0^{commit}")); tagged != r {
		t.Fatalf("tag points to %s, want the raise %s", tagged, r)
	}
	if pushed := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); pushed != r {
		t.Fatalf("remote branch points to %s, want the raise %s", pushed, r)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("show-ref", "--verify", originRef); err == nil {
		t.Fatalf("published raise provenance ref %s still exists", originRef)
	}
}

// TestForgetRaiseOriginsKeepsWhatItCannotJudge: an old raise on no branch is
// abandoned and its ref goes; one a branch holds, and one whose branches
// cannot all be read, keep theirs, and the unread branch is said.
func TestForgetRaiseOriginsKeepsWhatItCannotJudge(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "base")
	t.Setenv("GIT_COMMITTER_DATE", "2001-02-03T04:05:06Z")
	tree := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD^{tree}"))
	raise := strings.TrimSpace(gittest.Run(t, root, "commit-tree", tree, "-p", "HEAD", "-m", "raise"))
	ref := raiseOriginRef(raise)
	gittest.Run(t, root, "update-ref", ref, raise)
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	kept := func() bool { return gittest.Run(t, root, "for-each-ref", ref) != "" }

	gittest.Run(t, root, "update-ref", "refs/heads/holds", raise)
	if err := forgetPublishedRaiseOrigins(repo); err != nil || !kept() {
		t.Fatalf("a raise a branch holds: err %v, ref kept %v; want it kept", err, kept())
	}
	gittest.Run(t, root, "update-ref", "-d", "refs/heads/holds")

	unread := filepath.Join(root, ".git", "refs", "heads", "unread")
	if err := os.WriteFile(unread, []byte(strings.Repeat("1", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := forgetPublishedRaiseOrigins(repo); err == nil || !kept() {
		t.Fatalf("a branch that cannot be read: err %v, ref kept %v; want an error and the ref", err, kept())
	}
	if err := os.Remove(unread); err != nil {
		t.Fatal(err)
	}
	if err := forgetPublishedRaiseOrigins(repo); err != nil || kept() {
		t.Fatalf("an abandoned raise: err %v, ref kept %v; want it gone", err, kept())
	}
}

func TestAdvanceRaisedModulesDoesNotRecordFailedFastForward(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projecta\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "go.mod")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	gittest.Run(t, root, "checkout", "-q", "-b", "raise")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projecta\n\ngo 1.22\n\nrequire example.com/own/lib v0.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "-q", "-am", "build(deps): raise modules")
	revision := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	gittest.Run(t, root, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "main.go")
	gittest.Run(t, root, "commit", "-q", "-m", "diverge")
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := advanceRaisedModules(repo, head, "main", revision, io.Discard); err == nil || !strings.Contains(err.Error(), "advancing to raised modules") {
		t.Fatalf("divergent raise fast-forward error = %v", err)
	}
	if _, err := repo.Git("show-ref", "--verify", raiseOriginRef(revision)); err == nil {
		t.Fatalf("failed fast-forward left provenance ref %s", raiseOriginRef(revision))
	}
}

func TestAdvanceRaisedModulesPreservesUnrelatedDirtyFiles(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projecta\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "go.mod")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	wt := filepath.Join(t.TempDir(), "raise")
	gittest.Run(t, root, "worktree", "add", "--detach", "-q", wt, head)
	if err := os.WriteFile(filepath.Join(wt, "go.mod"), []byte("module example.com/projecta\n\ngo 1.22\n\nrequire example.com/own/lib v0.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, wt, "commit", "-q", "-am", "raise")
	revision := strings.TrimSpace(gittest.Run(t, wt, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(root, "PROJ-123.md"), []byte("keep me dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got, branch, err := advanceRaisedModules(repo, head, "main", revision, io.Discard)
	if err != nil {
		t.Fatalf("advance with unrelated dirty file: %v", err)
	}
	if got != revision || branch != "main" {
		t.Fatalf("advanced = (%q, %q), want (%q, main)", got, branch, revision)
	}
	if body, err := os.ReadFile(filepath.Join(root, "PROJ-123.md")); err != nil || string(body) != "keep me dirty\n" {
		t.Fatalf("dirty file = %q, err %v", body, err)
	}
	if status := gittest.Run(t, root, "status", "--porcelain"); !strings.Contains(status, "?? PROJ-123.md") {
		t.Fatalf("dirty file was not left untracked: %q", status)
	}
}

func TestAdvanceRaisedModulesRefusesOverlappingDirtyPath(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projecta\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "go.mod")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	wt := filepath.Join(t.TempDir(), "raise")
	gittest.Run(t, root, "worktree", "add", "--detach", "-q", wt, head)
	if err := os.WriteFile(filepath.Join(wt, "go.mod"), []byte("module example.com/projecta\n\ngo 1.22\n\nrequire example.com/own/lib v0.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, wt, "commit", "-q", "-am", "raise")
	revision := strings.TrimSpace(gittest.Run(t, wt, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("local edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := advanceRaisedModules(repo, head, "main", revision, io.Discard); err == nil || !strings.Contains(err.Error(), "go.mod") {
		t.Fatalf("overlapping dirty path error = %v, want go.mod refusal", err)
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); got != head {
		t.Fatalf("HEAD advanced despite overlap: %s", got)
	}
}

func TestForgetPublishedRaiseOriginsUsesOnlyMarkedRefs(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	var stream strings.Builder
	for n := 1; n <= 5000; n++ {
		fmt.Fprintf(&stream, "commit refs/heads/main\nmark :%d\nauthor Test <test@example.invalid> 1234567890 +0000\ncommitter Test <test@example.invalid> 1234567890 +0000\ndata 1\nx\n", n)
		if n > 1 {
			fmt.Fprintf(&stream, "from :%d\n", n-1)
		}
		stream.WriteString("M 100644 inline file\ndata 1\nx\n\n")
	}
	cmd := exec.Command("git", "-C", root, "fast-import", "--quiet")
	cmd.Stdin = strings.NewReader(stream.String())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fast-import history: %v\n%s", err, output)
	}
	commit := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/heads/main~4999"))
	gittest.Run(t, root, "update-ref", raiseOriginRef(commit), commit)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	shim := fmt.Sprintf("#!/bin/sh\nprintf x\\n >> %q\nexec %q \"$@\"\n", log, realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := forgetPublishedRaiseOrigins(repo); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(calls), "x"); count > 5 {
		t.Fatalf("cleanup ran git %d times for one raise ref in a 5000-commit history, want at most 5", count)
	}
	if exists, err := repo.RefExists(raiseOriginRef(commit)); err != nil || exists {
		t.Fatalf("published origin ref exists = %v, err %v", exists, err)
	}
}

func TestForgetPublishedRaiseOriginsRemovesOldUnreachableRefs(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "base.txt")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	tree := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD^{tree}"))
	cmd := exec.Command("git", "-C", root, "commit-tree", tree, "-m", "abandoned raise")
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(string(output))
	gittest.Run(t, root, "update-ref", raiseOriginRef(commit), commit)
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := forgetPublishedRaiseOrigins(repo); err != nil {
		t.Fatal(err)
	}
	if exists, err := repo.RefExists(raiseOriginRef(commit)); err != nil || exists {
		t.Fatalf("old unreachable origin ref exists = %v, err %v", exists, err)
	}
}

func TestReleaseKeepsFreshRaiseOriginOutsideHead(t *testing.T) {
	root, _ := modulePublishFixture(t, "git-tag", "true")
	tree := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD^{tree}"))
	cmd := exec.Command("git", "-C", root, "commit-tree", tree, "-p", "HEAD", "-m", raiseSubject)
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(string(output))
	ref := raiseOriginRef(commit)
	gittest.Run(t, root, "update-ref", ref, commit)

	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("release: %v", err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if exists, err := repo.RefExists(ref); err != nil || !exists {
		t.Fatalf("fresh raise origin outside HEAD exists = %v, err %v; want it retained", exists, err)
	}
}

func TestReleaseKeepsOldRaiseOriginReachableFromOtherBranch(t *testing.T) {
	root, _ := modulePublishFixture(t, "git-tag", "true")
	tree := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD^{tree}"))
	cmd := exec.Command("git", "-C", root, "commit-tree", tree, "-p", "HEAD", "-m", raiseSubject)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(string(output))
	ref := raiseOriginRef(commit)
	gittest.Run(t, root, "update-ref", ref, commit)
	gittest.Run(t, root, "update-ref", "refs/heads/other", commit)

	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("release: %v", err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if exists, err := repo.RefExists(ref); err != nil || !exists {
		t.Fatalf("old raise origin reachable from other branch exists = %v, err %v; want it retained", exists, err)
	}
}

func TestAdvanceRaisedModulesWarnsIfOriginRefCannotBeRecorded(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projecta\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "go.mod")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	gittest.Run(t, root, "checkout", "-q", "-b", "raised")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projecta\n\ngo 1.22\n\nrequire example.com/own/lib v0.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "-q", "-am", "raised")
	revision := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	gittest.Run(t, root, "checkout", "-q", "main")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	shim := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = update-ref ] && [ \"$2\" != -d ]; then exit 1; fi\nexec %q \"$@\"\n", realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	if _, _, err := advanceRaisedModules(repo, head, "main", revision, &warnings); err != nil {
		t.Fatalf("raise failed after successful fast-forward: %v", err)
	}
	if !strings.Contains(warnings.String(), "provenance ref was not recorded") {
		t.Fatalf("missing provenance warning: %s", warnings.String())
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); got != revision {
		t.Fatalf("HEAD = %s, want advanced raise %s", got, revision)
	}
}

func TestReleaseWarningWhenPublishedRaiseRefRemovalFails(t *testing.T) {
	root, _, _ := installRaiseProject(t, "git-tag", "[]")
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Run(context.Background(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v", err)
	}
	raised := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	shim := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = update-ref ] && [ \"$2\" = -d ]; then echo synthetic removal failure >&2; exit 1; fi\nexec %q \"$@\"\n", realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Release(context.Background(), ReleaseOptions{}); err != nil {
		t.Fatalf("published release returned cleanup error: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning: could not clean raise provenance refs") {
		t.Fatalf("missing cleanup warning: %s", stderr.String())
	}
	if tag := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v0.1.0^{commit}")); tag != raised {
		t.Fatalf("published tag points to %s, want raised commit %s", tag, raised)
	}
}

func TestFileReleaseRemovesPublishedRaiseOrigin(t *testing.T) {
	root, remote := modulePublishFixture(t, "file", "true")
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "VERSION")
	gittest.Run(t, root, "commit", "-q", "-m", "version file")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projectA\n\ngo 1.24\n\nrequire example.com/own/lib v1.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "-q", "-am", raiseSubject)
	raised := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	gittest.Run(t, root, "update-ref", raiseOriginRef(raised), raised)
	gittest.Run(t, root, "push", "-q", "origin", "main")
	ref := raiseOriginRef(raised)
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("show-ref", "--verify", ref); err != nil {
		t.Fatalf("raise origin ref missing before file release: %v", err)
	}
	t.Setenv("GRAFT_MODULES_HOLD", "1")
	if err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), ReleaseOptions{Level: version.Minor}); err != nil {
		t.Fatalf("file release: %v", err)
	}
	if _, err := repo.Git("show-ref", "--verify", ref); err == nil {
		t.Fatalf("published file-mode raise ref %s still exists", ref)
	}
	if pushed := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); pushed == raised {
		t.Fatal("file release did not publish a version commit")
	}
}

// TestReleaseFileRefusesHeadMovedDuringRaise: a commit another writer makes
// while the raise is gated drops the raise; the release commit would go on
// that commit, which no remote has, so release refuses before it.
func TestReleaseFileRefusesHeadMovedDuringRaise(t *testing.T) {
	realBranchLookups(t)
	gate := func(root string) string {
		return fmt.Sprintf("if [ \"$(git rev-parse --show-toplevel)\" != %q ]; then git -C %q -c user.name=Test -c user.email=test@example.invalid commit -q --allow-empty -m X; fi", root, root)
	}
	root, remote := modulePublishFixture(t, "file", "true")
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf("schema: 1\nversion: {mode: file}\ngate:\n  - {sh: %q}\ngo_vet: {enabled: false, reason: fixture}\ngo_fmt: {enabled: false, reason: fixture}\n", gate(root))
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", ".graft.yaml", "VERSION")
	gittest.Run(t, root, "commit", "-q", "-m", "file release fixture")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	published := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	var stderr bytes.Buffer
	err = (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Release(context.Background(), ReleaseOptions{Level: version.Minor})
	if err == nil || !strings.Contains(err.Error(), "is not on origin yet") {
		t.Fatalf("release over a HEAD moved during the raise = %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "modules not raised: the tree changed during the raise") {
		t.Fatalf("the raise was not dropped for the moved HEAD:\n%s", stderr.String())
	}
	if subject := strings.TrimSpace(gittest.Run(t, root, "log", "-1", "--format=%s")); subject != "X" {
		t.Fatalf("HEAD subject = %q, want the other writer's X and no release commit", subject)
	}
	if pushed := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); pushed != published {
		t.Fatalf("remote branch points to %s, want %s", pushed, published)
	}
	if tags := strings.TrimSpace(gittest.Run(t, root, "tag")); tags != "" {
		t.Fatalf("tags = %q, want none", tags)
	}
}

// TestReleaseFileRefusesUnpublishedHeadBeforeRaise: a HEAD no remote has is
// refused before the raise and its gate, not after them.
func TestReleaseFileRefusesUnpublishedHeadBeforeRaise(t *testing.T) {
	realBranchLookups(t)
	count := filepath.Join(t.TempDir(), "gate-count")
	root, remote := modulePublishFixture(t, "file", "printf x >> '"+count+"'")
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "VERSION")
	gittest.Run(t, root, "commit", "-q", "-m", "file release fixture")
	gittest.Run(t, root, "push", "-q", "origin", "main")
	published := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(root, "local.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "local.txt")
	gittest.Run(t, root, "commit", "-q", "-m", "local only")
	local := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	var stderr bytes.Buffer
	err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Release(context.Background(), ReleaseOptions{Level: version.Minor})
	if err == nil || !strings.Contains(err.Error(), "is not on origin yet") {
		t.Fatalf("release of an unpublished HEAD = %v\n%s", err, stderr.String())
	}
	if head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); head != local {
		t.Fatalf("HEAD moved from %s to %s: the raise ran before the refusal", local, head)
	}
	if _, err := os.Stat(count); err == nil {
		t.Fatal("a gate ran before the refusal")
	}
	if pushed := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); pushed != published {
		t.Fatalf("remote branch points to %s, want %s", pushed, published)
	}
}

// realBranchLookups is useNewerModuleTags with the branch lookups of a file
// release (git ls-remote <remote> refs/heads/<branch>) answered by the real
// git: the fake one answers every ls-remote with tags.
func realBranchLookups(t *testing.T) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	useNewerModuleTags(t)
	fakeGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in\n*ls-remote*refs/heads/*) exec %q \"$@\" ;;\nesac\nexec %q \"$@\"\n", realGit, fakeGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}
