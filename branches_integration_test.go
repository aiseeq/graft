package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// workBranchRepo has a trunk that bumps the version and work branches w/*
// that neither bump nor mind being rebased.
func workBranchRepo(t *testing.T) *fixture {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion:\n  mode: file\n  skip_branches: ['w/*']\n" +
			"  sync:\n    - {path: version.go, format: regex, pattern: 'Version = \"([^\"]*)\"'}\n" +
			"push:\n  force_with_lease: ['w/*']\ngate: []\n",
		"VERSION":    "1.0.0\n",
		"version.go": "package main\n\nconst Version = \"1.0.0\"\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.write("VERSION", "1.0.1\n")
	f.write("version.go", "package main\n\nconst Version = \"1.0.1\"\n")
	f.mustPlainCommit("feat: base")
	f.git("push", "-u", "origin", "HEAD")
	return f
}

func TestWorkBranchLeavesVersionAndPushesWithLease(t *testing.T) {
	f := workBranchRepo(t)
	f.git("checkout", "-q", "-b", "w/one")
	f.write("a.txt", "a\n")
	out := f.mustGraft("commit", "-m", "feat: on the work branch")
	if !strings.Contains(out, "version untouched on w/one (version.skip_branches)") || f.read("VERSION") != "1.0.1\n" {
		t.Errorf("work branch bumped (VERSION %q):\n%s", f.read("VERSION"), out)
	}
	f.write("a.txt", "a, more\n")
	if out, code := f.graft("", "commit", "--minor", "-m", "feat: x"); code == 0 || !strings.Contains(out, "skip_branches") {
		t.Errorf("--minor on a work branch: %d\n%s", code, out)
	}
	f.write("a.txt", "a\n")

	// The trunk moves on; the work branch is rebased and pushed again.
	f.git("checkout", "-q", "main")
	f.write("b.txt", "b\n")
	f.mustGraft("commit", "-m", "feat: trunk moves")
	f.git("checkout", "-q", "w/one")
	f.git("-c", "core.hooksPath=/dev/null", "rebase", "-q", "main")
	f.write("a.txt", "a2\n")
	out = f.mustGraft("commit", "-m", "fix: after the rebase")
	if !strings.Contains(out, "pushed to origin") {
		t.Errorf("rebased work branch not pushed:\n%s", out)
	}
	if got, want := f.gitIn(f.remote("origin"), "rev-parse", "w/one"), f.git("rev-parse", "HEAD"); got != want {
		t.Errorf("origin w/one = %s, want %s", got, want)
	}

	// Merging: the trunk bumps once for the whole branch.
	f.git("checkout", "-q", "main")
	f.git("merge", "-q", "--ff-only", "w/one")
	out = f.mustGraft("version", "bump")
	if !strings.Contains(out, "version 1.0.2 -> 1.0.3") || !strings.Contains(f.read("version.go"), `"1.0.3"`) {
		t.Errorf("bump on merge:\n%s\n%s", out, f.read("version.go"))
	}
	f.git("checkout", "-q", "w/one")
	if out, code := f.graft("", "version", "bump"); code == 0 || !strings.Contains(out, "skip_branches") {
		t.Errorf("bump on a work branch: %d\n%s", code, out)
	}
}

func TestTrunkPushIsNotForced(t *testing.T) {
	f := workBranchRepo(t)
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "--amend", "-m", "rewritten")
	f.write("c.txt", "c\n")
	out, code := f.graft("", "commit", "-m", "feat: on a rewritten trunk")
	if code == 0 || !strings.Contains(out, "push to origin FAILED") || strings.Contains(out, "force-with-lease") {
		t.Errorf("a rewritten trunk was pushed, or the retry suggests forcing it: %d\n%s", code, out)
	}
}

// TestConcurrentCommitsTakeTurns holds the repository lock through a slow
// push and makes a commit in another worktree wait for it.
func TestConcurrentCommitsTakeTurns(t *testing.T) {
	state := t.TempDir()
	started, release := filepath.Join(state, "push-started"), filepath.Join(state, "release-push")
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\nlock: {timeout: 100ms}\ngate: []\n"}, "origin")
	f.mustPlainCommit("feat: base")
	second := filepath.Join(f.base, "second")
	f.git("worktree", "add", "-q", "-b", "w/two", second)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *push*) : > '" + started + "'; while [ ! -e '" + release + "' ]; do sleep 0.02; done;; esac\nexec '" + git + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.write("first.txt", "first\n")
	first, firstOut := f.start(f.work, "commit", "-m", "feat: first")
	waitForFile(t, started)
	writeFile(t, filepath.Join(second, "second.txt"), "second\n")
	secondCmd, secondOut := f.start(second, "commit", "-m", "feat: second")
	waitFor(t, func() bool {
		return strings.Contains(secondOut.String(), "still waiting for the write lock graft.lock")
	})
	writeFile(t, release, "go\n")
	if err := first.Wait(); err != nil {
		t.Fatalf("first commit: %v\n%s", err, firstOut.String())
	}
	if err := secondCmd.Wait(); err != nil {
		t.Fatalf("second commit: %v\n%s", err, secondOut.String())
	}
	if !strings.Contains(secondOut.String(), "still waiting for the write lock graft.lock") {
		t.Fatalf("second commit did not wait for the first push:\n%s", secondOut.String())
	}
}

func TestConcurrentCommitsUseWorktreeLocks(t *testing.T) {
	state := t.TempDir()
	firstBranch := "main"
	firstStarted, secondStarted := filepath.Join(state, "first-push"), filepath.Join(state, "second-push")
	release := filepath.Join(state, "release-push")
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nlock: {scope: worktree, timeout: 100ms}\n",
	}, "origin")
	f.mustPlainCommit("feat: base")
	firstBranch = strings.TrimSpace(f.git("branch", "--show-current"))
	second := filepath.Join(f.base, "second")
	f.git("worktree", "add", "-q", "-b", "w/two", second)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *push*) branch=\"$(" + realGit + " branch --show-current)\"; " +
		"if [ \"$branch\" = \"" + firstBranch + "\" ]; then : > '" + firstStarted + "'; while [ ! -e '" + release + "' ]; do sleep 0.02; done; " +
		"else : > '" + secondStarted + "'; fi;; esac\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.write("first.txt", "first\n")
	first, firstOut := f.start(f.work, "commit", "-m", "feat: first")
	waitForFile(t, firstStarted)
	writeFile(t, filepath.Join(second, "second.txt"), "second\n")
	secondCmd, secondOut := f.start(second, "commit", "-m", "feat: second")
	waitForFile(t, secondStarted)
	writeFile(t, release, "go\n")
	if err := first.Wait(); err != nil {
		t.Fatalf("first commit: %v\n%s", err, firstOut.String())
	}
	if err := secondCmd.Wait(); err != nil {
		t.Fatalf("second commit: %v\n%s", err, secondOut.String())
	}
}

func TestAmendRewritesOnlyLeaseBranches(t *testing.T) {
	f := workBranchRepo(t)
	f.write("t.txt", "trunk\n")
	if out, code := f.graft("", "amend"); code == 0 || !strings.Contains(out, "already on origin/main") {
		t.Errorf("amended a published trunk commit: %d\n%s", code, out)
	}
	if err := os.Remove(filepath.Join(f.work, "t.txt")); err != nil {
		t.Fatal(err)
	}
	f.git("checkout", "-q", "-b", "w/one")
	f.write("a.txt", "a\n")
	f.mustGraft("commit", "-m", "feat: work")
	// The work branch is pushed and the trunk has not moved: rebasing it
	// changes nothing, and the merge folds the version bump in with amend.
	f.git("checkout", "-q", "-B", "merge", "origin/w/one")
	f.mustGraft("version", "bump")
	out := f.mustGraft("amend")
	if !strings.Contains(out, "amended the last commit") || f.git("show", "HEAD:VERSION") != "1.0.2" {
		t.Errorf("amend on a pushed work branch commit:\n%s\nVERSION %s", out, f.git("show", "HEAD:VERSION"))
	}
}

// TestBuildBranchBumpsFourthPart: a hotfix or release branch counts builds
// in a fourth part of its own, so it never takes a number the trunk takes,
// and a fourth part is never left on the trunk.
func TestBuildBranchBumpsFourthPart(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion:\n  mode: file\n  build_branches: ['hotfix/*']\n" +
			"  sync:\n    - {path: package.json, format: json, key: [version]}\ngate: []\n",
		"VERSION":      "1.0.0\n",
		"package.json": "{\"name\": \"app\", \"version\": \"1.0.0\"}\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.write("VERSION", "1.0.1\n")
	f.write("package.json", "{\"name\": \"app\", \"version\": \"1.0.1\"}\n")
	f.mustPlainCommit("feat: base")
	f.git("checkout", "-q", "-b", "hotfix/PROJ-7")
	f.write("a.txt", "a\n")
	out := f.mustGraft("commit", "-m", "fix: PROJ-7 one")
	if !strings.Contains(out, "version 1.0.1.1") || f.read("VERSION") != "1.0.1.1\n" || !strings.Contains(f.read("package.json"), `"1.0.1.1"`) {
		t.Errorf("first build: VERSION %q, package.json %q\n%s", f.read("VERSION"), f.read("package.json"), out)
	}
	f.write("a.txt", "a2\n")
	f.mustGraft("commit", "-m", "fix: PROJ-7 two")
	if f.read("VERSION") != "1.0.1.2\n" {
		t.Errorf("second build: VERSION %q", f.read("VERSION"))
	}
	f.write("a.txt", "a3\n")
	if out, code := f.graft("", "commit", "--minor", "-m", "feat: x"); code == 0 || !strings.Contains(out, "build_branches") {
		t.Errorf("--minor on a build branch: %d\n%s", code, out)
	}
	if out := f.mustGraft("version", "bump"); !strings.Contains(out, "version 1.0.1.2 -> 1.0.1.3") {
		t.Errorf("version bump on a build branch:\n%s", out)
	}
	f.git("checkout", "-q", "--", ".")

	// A merge that takes the build's version onto the trunk is caught by the
	// next commit there.
	f.git("checkout", "-q", "main")
	f.git("-c", "core.hooksPath=/dev/null", "merge", "-q", "--no-ff", "-X", "theirs", "-m", "merge hotfix", "hotfix/PROJ-7")
	f.write("b.txt", "b\n")
	if out, code := f.graft("", "commit", "-m", "feat: on main"); code == 0 || !strings.Contains(out, "VERSION is 1.0.1.2, a build_branches version, on main") {
		t.Errorf("a build version on the trunk: %d\n%s", code, out)
	}
}

// TestTicketRequired: with ticket.required a commit names a work item, in
// its message or by its branch; a revert and a change to files that ship
// nothing need none.
func TestTicketRequired(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: file}
ticket: {pattern: 'PROJ-[0-9]+', required: true, skip_branches: ['agent/*']}
envs: {local: {}}
deploy:
  remote: origin
  targets:
    prod: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/prod}, approved_release: {statuses: [Done], ignore_paths: ["docs/**"]}}
release_notes: {jira: {project_keys: [PROJ]}}
gate: []
`,
		"VERSION": "1.0.0\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.write("VERSION", "1.0.1\n")
	f.mustPlainCommit("feat: PROJ-1 base")
	f.write("a.txt", "a\n")
	const noItem = "names no work item (ticket.required)"
	if out := f.mustGraft("commit", "-m", "fix: no item"); strings.Count(out, noItem) != 1 {
		t.Errorf("a commit without a key is not named once:\n%s", out)
	}
	if got := f.git("log", "-1", "--format=%s"); got != "fix: no item" || f.read("VERSION") != "1.0.2\n" {
		t.Errorf("the commit without a key was not made: HEAD %q, version %q", got, f.read("VERSION"))
	}
	named := func(args ...string) {
		t.Helper()
		if out := f.mustGraft(args...); strings.Contains(out, noItem) {
			t.Errorf("graft %q is said to name no work item:\n%s", args, out)
		}
	}
	f.write("a.txt", "named\n")
	named("commit", "-m", "fix: PROJ-2 named")
	f.write("docs/guide.md", "g\n")
	named("commit", "-m", "docs: the guide")
	f.write("docs/sub/new/more.md", "m\n")
	f.git("mv", "docs/guide.md", "docs/sub/guide.md")
	named("commit", "-m", "docs: moved")
	f.git("mv", "docs/sub/guide.md", "guide.md")
	if out := f.mustGraft("commit", "-m", "docs: out of docs"); !strings.Contains(out, noItem) {
		t.Errorf("a rename out of ignore_paths is not named:\n%s", out)
	}
	f.write("a.txt", "a2\n")
	named("commit", "-m", `Revert "fix: PROJ-2 named"`)
	f.git("checkout", "-q", "-b", "w/PROJ-3-thing")
	f.write("b.txt", "b\n")
	named("commit", "-m", "feat: from the branch key")

	// On ticket.skip_branches a commit needs no work item, and the branch
	// lends it no key.
	f.git("checkout", "-q", "-b", "agent/PROJ-4-session")
	f.write("c.txt", "c\n")
	named("commit", "-m", "feat: from an agent session")
	if body := f.git("log", "-1", "--format=%B"); strings.Contains(body, "PROJ-4") {
		t.Errorf("a skipped branch lent its key:\n%s", body)
	}
}
