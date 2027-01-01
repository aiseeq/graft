package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"

	"github.com/aiseeq/graft/v2/internal/app"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
)

// TestWorktreeClean: a worktree goes, with its branch, only when no process
// works in it and merging it into the trunk, its uncommitted changes and
// untracked files included, gives the trunk's tree, the version files aside:
// content, not ancestry. Uncommitted changes the trunk lacks keep it, named;
// so do changes made less than --min-age ago. A worktree whose commit
// subjects are all in the trunk but whose content is not is shown apart, for
// a look; branches without a worktree go the same way.
func TestWorktreeClean(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
		"shared.txt":  "one\n",
		"doc.txt":     "a\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	commitSetup := func(dir, file, content, msg string) {
		t.Helper()
		if file != "" {
			writeFile(t, filepath.Join(dir, file), content)
		}
		f.mustVersionedCommit(dir, msg, false)
	}
	commitSetup(f.work, "", "", "feat: base")
	f.git("remote", "set-head", "origin", "main")

	wt := func(name string) string { return filepath.Join(f.base, "wt-"+name) }
	add := func(name string) string {
		f.git("worktree", "add", "-q", "-b", "w/"+name, wt(name), "main")
		return wt(name)
	}
	commitIn := commitSetup

	// Merged by content under another hash and another version.
	commitIn(add("merged"), "merged.txt", "m\n", "feat: merged work")
	// Not merged.
	commitIn(add("open"), "open.txt", "o\n", "feat: open work")
	// Uncommitted changes, one of them the trunk lacks.
	dirty := add("dirty")
	writeFile(t, filepath.Join(dirty, "scratch.txt"), "s\n")
	writeFile(t, filepath.Join(dirty, "doc.txt"), "b\n")
	// Uncommitted changes, a tracked file and an untracked one, that other
	// commits merged into the trunk.
	landed := add("landed")
	writeFile(t, filepath.Join(landed, "doc.txt"), "b\n")
	writeFile(t, filepath.Join(landed, "other.txt"), "three\n")
	// Merged, but a process works in it; another holds a file of one open
	// from elsewhere; a third waits between its runs and locked it.
	busy := add("busy")
	held := add("held")
	locked := add("locked")
	f.git("worktree", "lock", "--reason", "job 7 runs here until it is done", locked)
	// A commit whose subject the trunk has, with other content.
	commitIn(add("look"), "shared.txt", "two\n", "feat: shared change")
	// Branches without a worktree.
	f.git("branch", "b/old", "main")
	f.git("branch", "b/new", "main")
	f.git("switch", "-q", "b/new")
	commitSetup(f.work, "new.txt", "n\n", "feat: new work")
	f.git("switch", "-q", "main")
	commitSetup(f.work, "merged.txt", "m\n", "feat: merged work, rewritten")
	commitSetup(f.work, "other.txt", "three\n", "feat: shared change")
	commitSetup(f.work, "doc.txt", "b\n", "docs: b")

	sleep := exec.Command("sleep", "60")
	sleep.Dir = busy
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestChild(sleep); _ = sleep.Wait() })
	writeFile(t, filepath.Join(held, "notes.txt"), "n\n")
	f.git("-C", held, "add", "notes.txt")
	f.git("-C", held, "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feat: notes")
	commitSetup(f.work, "notes.txt", "n\n", "feat: notes")
	reader := exec.Command("sh", "-c", "exec 3<notes.txt; cd / && exec sleep 60 3<&3")
	reader.Dir = held
	if err := reader.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestChild(reader); _ = reader.Wait() })

	// Fresh worktrees wait an hour by default, and so do fresh changes in
	// one whose HEAD is old.
	old := time.Now().Add(-2 * time.Hour)
	gitDir := strings.TrimSpace(f.git("-C", landed, "rev-parse", "--path-format=absolute", "--git-dir"))
	ageHead(t, gitDir, old)
	out := f.mustGraft("worktree", "clean")
	for _, want := range []string{
		"in work   " + wt("merged") + " (w/merged): used less than 1h0m0s ago",
		"in work   " + landed + " (w/landed): 2 uncommitted changes, changed less than 1h0m0s ago",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("fresh work: no %q:\n%s", want, out)
		}
	}

	out = f.mustGraft("worktree", "clean", "--min-age", "0s")
	for _, want := range []string{
		"would remove " + wt("merged") + " (w/merged): clean, in origin/main",
		"unmerged  " + wt("open") + " (w/open): adds +1 -0 lines to origin/main",
		"in work   " + dirty + " (w/dirty): 2 uncommitted changes, working tree not in origin/main: scratch.txt",
		"would remove " + landed + " (w/landed): 2 uncommitted changes, all in origin/main",
		"in work   " + busy + " (w/busy): a process works in it (sleep, pid ",
		"in work   " + held + " (w/held): a process works in it (sleep, pid ",
		"in work   " + locked + " (w/locked): locked: job 7 runs here until it is done (git worktree unlock to let it go)",
		"check     " + wt("look") + " (w/look): its commits are all in origin/main by subject, but it adds +1 -1 lines to origin/main: looks merged, check",
		"would remove branch b/old: in origin/main",
		"unmerged  branch b/new: adds +1 -0 lines to origin/main",
		"dry run: graft worktree clean --apply removes 3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run: no %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(wt("merged")); err != nil {
		t.Errorf("the dry run removed a worktree: %v", err)
	}

	out = f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	for _, want := range []string{"removed   " + wt("merged") + " (w/merged)", "removed   " + landed + " (w/landed)", "removed   branch b/old"} {
		if !strings.Contains(out, want) {
			t.Errorf("apply: no %q:\n%s", want, out)
		}
	}
	for _, gone := range []string{wt("merged"), landed} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	for _, branch := range []string{"w/merged", "w/landed", "b/old"} {
		if _, code := f.tryGit("rev-parse", "--verify", "-q", "refs/heads/"+branch); code == 0 {
			t.Errorf("branch %s is still there", branch)
		}
	}
	if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/w/merged"); code != 0 {
		t.Error("remote w/merged was removed despite its unmerged VERSION change")
	}
	for _, kept := range []string{wt("open"), dirty, busy, held, locked, wt("look")} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s is gone: %v", kept, err)
		}
	}
}

// ageReflog gives every entry of the reflog at path the time at.
func ageReflog(t *testing.T, path string, at time.Time) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	aged := regexp.MustCompile(`> \d+ `).ReplaceAll(data, fmt.Appendf(nil, "> %d ", at.Unix()))
	if bytes.Equal(aged, data) {
		t.Fatalf("%s has no entry to age:\n%s", path, data)
	}
	if err := os.WriteFile(path, aged, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ageHead makes the last move of HEAD in gitDir one at the time at.
func ageHead(t *testing.T, gitDir string, at time.Time) {
	t.Helper()
	ageReflog(t, filepath.Join(gitDir, "logs", "HEAD"), at)
	if err := os.Chtimes(filepath.Join(gitDir, "HEAD"), at, at); err != nil {
		t.Fatal(err)
	}
}

// The age of a worktree and of a branch is that of their last move, whenever
// git gc rewrote the reflogs that tell it.
func TestWorktreeCleanAgeAfterGC(t *testing.T) {
	t.Parallel()
	for _, expire := range []string{"90.days", "now"} {
		t.Run(expire, func(t *testing.T) {
			t.Parallel()
			f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"}, "origin")
			f.git("checkout", "-q", "-b", "main")
			old := time.Now().Add(-48 * time.Hour)
			gitThen := func(args ...string) {
				t.Helper()
				date := old.Format(time.RFC3339)
				f.run(f.work, "env", append([]string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date, "git"}, args...)...)
			}
			f.git("add", "-A")
			gitThen("-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "feat: base")
			f.git("push", "-q", "-u", "origin", "main")
			f.git("remote", "set-head", "origin", "main")
			path := filepath.Join(f.base, "wt-old")
			gitThen("worktree", "add", "-q", "-b", "w/old", path, "main")
			gitThen("branch", "b/old", "main")
			fresh := filepath.Join(f.base, "wt-fresh")
			f.git("worktree", "add", "-q", "-b", "w/fresh", fresh, "main")
			f.git("branch", "b/fresh", "main")
			head := f.gitIn(path, "rev-parse", "--path-format=absolute", "--git-path", "HEAD")
			if err := os.Chtimes(head, old, old); err != nil {
				t.Fatal(err)
			}
			f.git("reflog", "expire", "--expire="+expire, "--all")
			f.git("gc", "-q")
			out := f.mustGraft("worktree", "clean")
			for _, want := range []string{"wt-old (w/old)", "branch b/old"} {
				if !strings.Contains(out, want) || strings.Contains(out, want+": used less than") {
					t.Errorf("%s is not old:\n%s", want, out)
				}
			}
			if want := "wt-fresh (w/fresh): used less than 1h0m0s ago"; !strings.Contains(out, want) {
				t.Errorf("no %q in:\n%s", want, out)
			}
			// An expired reflog leaves of a branch only its commit, an old one.
			if got := strings.Contains(out, "branch b/fresh: used less than 1h0m0s ago"); got != (expire != "now") {
				t.Errorf("b/fresh in work = %v:\n%s", got, out)
			}
		})
	}
}

// The last entry of a reflog tells the age, and a damaged end of the file
// neither makes fresh work old nor stops the sweep.
func TestWorktreeCleanAgeByLastEntry(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "main")
	f.git("remote", "set-head", "origin", "main")
	old := time.Now().Add(-48 * time.Hour)
	common := f.git("rev-parse", "--path-format=absolute", "--git-common-dir")
	moved := filepath.Join(f.base, "wt-moved")
	f.git("worktree", "add", "-q", "-b", "w/moved", moved, "main")
	gitDir := f.gitIn(moved, "rev-parse", "--path-format=absolute", "--git-dir")
	ageHead(t, gitDir, old)
	f.gitIn(moved, "reset", "-q", "--hard", "HEAD")
	if err := os.Chtimes(filepath.Join(gitDir, "HEAD"), old, old); err != nil {
		t.Fatal(err)
	}
	// Work made now with the date of another: the file HEAD is of now.
	date := "GIT_COMMITTER_DATE=" + old.Format(time.RFC3339)
	f.run(f.work, "env", date, "git", "worktree", "add", "-q", "-b", "w/dated", filepath.Join(f.base, "wt-dated"), "main")
	unborn := filepath.Join(f.base, "wt-unborn")
	f.git("worktree", "add", "-q", "--detach", unborn, "main")
	f.gitIn(unborn, "symbolic-ref", "HEAD", "refs/heads/w/unborn")
	// A tag of the same name does not hide a branch.
	f.git("branch", "b/tagged", "main")
	f.git("tag", "b/tagged", "main")
	ageReflog(t, filepath.Join(common, "logs", "refs", "heads", "b", "tagged"), old)
	// The ends of the files: NUL bytes after a power loss, a cut entry.
	id := f.git("rev-parse", "main")
	for name, tail := range map[string]string{"b/zeros": strings.Repeat("\x00", 64), "b/cut": strings.Repeat("0", 40) + " " + id} {
		for _, branch := range []string{name, name + "-old"} {
			f.git("branch", branch, "main")
			path := filepath.Join(common, "logs", "refs", "heads", filepath.FromSlash(branch))
			if strings.HasSuffix(branch, "-old") {
				ageReflog(t, path, old)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(data, tail...), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	out := f.mustGraft("worktree", "clean")
	for _, want := range []string{
		"wt-moved (w/moved): used less than 1h0m0s ago",
		"wt-dated (w/dated): used less than 1h0m0s ago",
		"in work   " + unborn,
		"would remove branch b/tagged: in origin/main",
		"in work   branch b/zeros: used less than 1h0m0s ago", "would remove branch b/zeros-old: in origin/main",
		"in work   branch b/cut: used less than 1h0m0s ago", "would remove branch b/cut-old: in origin/main",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

// Of what a killed merge left the temporary directory goes too, once its tree
// is gone; one of a live merge, of another repository, of no known owner, with
// a file or a process in it stays.
func TestWorktreeCleanRemovesDirectoryOfKilledMerge(t *testing.T) {
	t.Parallel()
	f, _ := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
	})
	tmp := t.TempDir()
	f.env = append(f.env, "TMPDIR="+tmp)
	const dead = 2147483647
	ours := f.git("rev-parse", "--path-format=absolute", "--git-common-dir")
	left := func(name string, pid int, commonDir string) string {
		t.Helper()
		root := filepath.Join(tmp, "graft-merge-"+name)
		if err := os.MkdirAll(filepath.Join(root, "tree"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(f.work, filepath.Join(root, "neighbour")); err != nil {
			t.Fatal(err)
		}
		if pid != 0 {
			writeFile(t, filepath.Join(root, ".graft-merge-owner"), fmt.Sprintf("%d\n%s\n", pid, commonDir))
			if pid == os.Getpid() {
				if err := akitproc.WriteOwnerMarker("/proc", root, pid, commonDir); err != nil {
					t.Fatal(err)
				}
			}
		}
		return root
	}
	killed := left("killed", dead, ours)
	f.git("worktree", "add", "-q", "--detach", filepath.Join(killed, "tree", "work"), "main")
	empty := left("empty", dead, ours)
	stay := map[string]string{
		"a live merge's":       left("live", os.Getpid(), ours),
		"another repository's": left("foreign", dead, filepath.Join(tmp, "other", ".git")),
		"one without an owner": left("unmarked", 0, ""),
		"one with a file":      left("kept", dead, ours),
		"one with a process":   left("busy", dead, ours),
	}
	writeFile(t, filepath.Join(stay["one with a file"], "tree", "notes.txt"), "n\n")
	unread := left("unread", dead, ours)
	writeFile(t, filepath.Join(unread, ".graft-merge-owner"), "nobody\n")
	stay["one with a broken owner"] = unread
	named := []string{unread}
	if os.Geteuid() != 0 { // nothing is closed to root
		closed := left("closed", dead, ours)
		if err := os.Mkdir(filepath.Join(closed, "tree", "closed"), 0); err != nil {
			t.Fatal(err)
		}
		stay["one with a closed directory"] = closed
		named = append(named, closed)
	}
	sleeper := exec.Command("sleep", "60")
	sleeper.Dir = filepath.Join(stay["one with a process"], "tree")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestChild(sleeper) })

	what := ": a killed graft merge left it"
	out := f.mustGraft("worktree", "clean", "--min-age", "0s")
	if !strings.Contains(out, "would remove "+empty+what) || strings.Count(out, what) != 1 || !fileExists(empty) || !fileExists(killed) {
		t.Errorf("a dry run names the empty directory and removes nothing:\n%s", out)
	}
	out = f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	for _, root := range []string{killed, empty} {
		if !strings.Contains(out, "removed   "+root+what) || fileExists(root) {
			t.Errorf("%s stays:\n%s", root, out)
		}
	}
	for _, root := range named {
		if !strings.Contains(out, "checking merge temporary directory "+root+": ") {
			t.Errorf("%s is not named:\n%s", root, out)
		}
	}
	if strings.Count(out, what) != 2 {
		t.Errorf("want two directories named:\n%s", out)
	}
	for name, root := range stay {
		if !fileExists(filepath.Join(root, "tree")) || !fileExists(filepath.Join(root, "neighbour")) {
			t.Errorf("%s is touched:\n%s", name, out)
		}
	}
	if !fileExists(f.work) {
		t.Error("the neighbour's own directory is gone")
	}
}

func TestWorktreeCleanRemoteOnlyBranches(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
		"base.txt":    "base\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustVersionedCommit(f.work, "feat: base", false)
	f.git("push", "-q", "-u", "origin", "main")
	f.git("remote", "set-head", "origin", "main")
	f.git("branch", "remote-merged", "main")
	f.git("push", "-q", "origin", "remote-merged")
	f.git("branch", "-D", "remote-merged")
	f.git("switch", "-q", "-c", "remote-open", "main")
	f.write("open.txt", "open\n")
	f.mustVersionedCommit(f.work, "feat: open", false)
	f.git("push", "-q", "origin", "remote-open")
	f.git("switch", "-q", "main")
	f.git("branch", "-D", "remote-open")

	out := f.mustGraft("worktree", "clean", "--min-age", "0s")
	if !strings.Contains(out, "would remove branch origin/remote-merged: in origin/main") {
		t.Fatalf("dry run did not list remote-only merged branch:\n%s", out)
	}
	if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/remote-merged"); code != 0 {
		t.Fatal("dry run removed remote-only branch")
	}

	out = f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	if !strings.Contains(out, "removed   branch origin/remote-merged: in origin/main") {
		t.Errorf("apply did not report remote-only merged branch:\n%s", out)
	}
	if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/remote-merged"); code == 0 {
		t.Error("merged remote-only branch remains on origin")
	}
	if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/remote-open"); code != 0 {
		t.Error("unmerged remote-only branch was removed")
	}
}

func TestWorktreeCleanWorktreeRemovalDeletesRemoteBranch(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
		"base.txt":    "base\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustVersionedCommit(f.work, "feat: base", false)
	f.git("push", "-q", "-u", "origin", "main")
	f.git("remote", "set-head", "origin", "main")
	wt := filepath.Join(f.base, "wt-merged")
	f.git("worktree", "add", "-q", "-b", "w/merged", wt, "main")
	f.git("push", "-q", "origin", "w/merged")
	f.git("worktree", "lock", "--reason", "age branch", wt)
	old := time.Now().Add(-2 * time.Hour)
	gitDir := strings.TrimSpace(f.git("-C", wt, "rev-parse", "--path-format=absolute", "--git-dir"))
	ageHead(t, gitDir, old)
	f.git("worktree", "unlock", wt)

	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	if !strings.Contains(out, "removed   "+wt+" (w/merged)") {
		t.Fatalf("worktree was not removed:\n%s", out)
	}
	if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/w/merged"); code == 0 {
		t.Error("remote copy of removed worktree branch remains")
	}
}

func reviewCleanRepo(t *testing.T) *fixture {
	t.Helper()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
		"base.txt":    "base\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustVersionedCommit(f.work, "feat: base", false)
	f.git("push", "-q", "-u", "origin", "main")
	f.git("remote", "set-head", "origin", "main")
	f.gitIn(f.remote("origin"), "config", "receive.denyDeleteCurrent", "ignore")
	return f
}

func pushRemoteOnlyBranch(t *testing.T, f *fixture, name string, edit func()) {
	t.Helper()
	f.git("switch", "-q", "-c", name, "main")
	if edit != nil {
		edit()
		f.mustVersionedCommit(f.work, "feat: "+name, false)
	}
	f.git("push", "-q", "origin", name)
	f.git("switch", "-q", "main")
	f.git("branch", "-D", name)
}

func TestWorktreeCleanRemoteReviewRegressions(t *testing.T) {
	t.Parallel()
	t.Run("version files are remote work", func(t *testing.T) {
		f := reviewCleanRepo(t)
		pushRemoteOnlyBranch(t, f, "version-only", func() {
			f.write("VERSION", "9.9.9\n")
		})
		f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
		if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/version-only"); code != 0 {
			t.Fatal("remote branch with an unmerged version change was deleted")
		}
	})

	for _, trunk := range []string{"origin/main", "refs/remotes/origin/main"} {
		t.Run("trunk ref "+trunk+" is protected", func(t *testing.T) {
			f := reviewCleanRepo(t)
			f.git("switch", "-q", "-c", "side", "main")
			f.git("branch", "-D", "main")
			f.mustGraft("worktree", "clean", "--trunk", trunk, "--min-age", "0s", "--apply")
			if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/main"); code != 0 {
				t.Fatal("selected trunk was deleted from origin")
			}
		})
	}
	for _, trunk := range []string{"main", "refs/heads/main"} {
		t.Run("local trunk alias "+trunk+" is protected", func(t *testing.T) {
			f := reviewCleanRepo(t)
			f.mustGraft("worktree", "clean", "--trunk", trunk, "--min-age", "0s", "--apply")
			if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/main"); code != 0 {
				t.Fatal("selected trunk was deleted from origin")
			}
		})
	}

	t.Run("remote HEAD target is protected", func(t *testing.T) {
		f := reviewCleanRepo(t)
		mirror := f.remote("mirror")
		f.gitIn(f.base, "init", "-q", "--bare", mirror)
		f.addRemote("mirror", mirror)
		f.git("push", "-q", "mirror", "main:main", "main:other-default")
		f.gitIn(mirror, "symbolic-ref", "HEAD", "refs/heads/other-default")
		f.git("fetch", "--quiet", "mirror")
		f.git("remote", "set-head", "mirror", "--auto")
		f.gitIn(mirror, "config", "receive.denyDeleteCurrent", "ignore")
		f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
		if _, code := f.tryGit("ls-remote", "--exit-code", "mirror", "refs/heads/other-default"); code != 0 {
			t.Fatal("mirror's remote HEAD target was deleted")
		}
	})

	t.Run("local and remote copies are judged independently", func(t *testing.T) {
		f := reviewCleanRepo(t)
		f.git("switch", "-q", "-c", "same-name", "main")
		f.write("local-only.txt", "unmerged\n")
		f.mustVersionedCommit(f.work, "feat: local-only", false)
		f.git("push", "-q", "--force", "origin", "main:refs/heads/same-name")
		f.git("switch", "-q", "main")
		f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
		if _, code := f.tryGit("show-ref", "--verify", "refs/heads/same-name"); code != 0 {
			t.Fatal("unmerged local branch was removed")
		}
		if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/same-name"); code == 0 {
			t.Fatal("merged remote copy was kept because the local copy is unmerged")
		}
	})

	t.Run("fresh remote-only branch respects min-age", func(t *testing.T) {
		f := reviewCleanRepo(t)
		pushRemoteOnlyBranch(t, f, "fresh-merged", nil)
		f.mustGraft("worktree", "clean", "--apply")
		if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/fresh-merged"); code != 0 {
			t.Fatal("fresh remote-only branch was removed before min-age")
		}
	})

	t.Run("live trunk keeps branch absent after trunk rollback", func(t *testing.T) {
		f := reviewCleanRepo(t)
		f.git("switch", "-q", "-c", "feature/stale-trunk", "main")
		f.write("feature.txt", "landed then rolled back\n")
		f.mustVersionedCommit(f.work, "feat: stale trunk", false)
		featureSHA := f.git("rev-parse", "HEAD")
		f.git("push", "-q", "origin", "feature/stale-trunk")
		f.git("push", "-q", "origin", "feature/stale-trunk:refs/heads/main")
		f.git("fetch", "--quiet", "origin", "main:refs/remotes/origin/main")
		f.git("push", "-q", "--force", "origin", "main:refs/heads/main")
		f.git("update-ref", "refs/remotes/origin/main", featureSHA)
		f.git("switch", "-q", "main")
		f.git("branch", "-D", "feature/stale-trunk")
		f.git("config", "--replace-all", "remote.origin.fetch", "+refs/heads/feature/*:refs/remotes/origin/feature/*")
		out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
		if !strings.Contains(out, "not an ancestor of origin/main; kept on origin") {
			t.Fatalf("live trunk ancestry was not reported:\n%s", out)
		}
		if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/feature/stale-trunk"); code != 0 {
			t.Fatal("branch was deleted against a stale local trunk")
		}
	})
}

func TestWorktreeCleanRemoteLiveRefs(t *testing.T) {
	t.Parallel()
	t.Run("local trunk ahead of live origin does not justify deletion", func(t *testing.T) {
		f := reviewCleanRepo(t)
		f.git("switch", "-q", "-c", "only-copy", "main")
		f.write("only-copy.txt", "work absent from live trunk\n")
		f.mustVersionedCommit(f.work, "feat: only copy", false)
		f.git("push", "-q", "origin", "only-copy")
		f.git("switch", "-q", "main")
		f.git("merge", "--ff-only", "-q", "only-copy")
		f.git("branch", "-D", "only-copy")
		f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
		if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/only-copy"); code != 0 {
			t.Fatal("remote branch was deleted based on local-only trunk work")
		}
	})

	t.Run("live mirror trunk is used despite stale origin tracking ref", func(t *testing.T) {
		f := reviewCleanRepo(t)
		mirror := f.remote("mirror")
		f.gitIn(f.base, "init", "-q", "--bare", mirror)
		f.addRemote("mirror", mirror)
		f.git("switch", "-q", "-c", "landed", "main")
		f.write("mirror-work.txt", "landed on mirror\n")
		f.mustVersionedCommit(f.work, "feat: mirror work", false)
		f.git("push", "-q", "origin", "HEAD:refs/heads/mirror-work")
		f.git("push", "-q", "mirror", "HEAD:refs/heads/main", "HEAD:refs/heads/mirror-work")
		f.git("switch", "-q", "main")
		f.git("fetch", "--quiet", "mirror")
		f.gitIn(mirror, "config", "receive.denyDeleteCurrent", "ignore")
		f.git("branch", "-D", "landed")
		f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
		if _, code := f.tryGit("ls-remote", "--exit-code", "mirror", "refs/heads/mirror-work"); code == 0 {
			t.Fatal("branch merged into mirror's live trunk was kept")
		}
	})

	t.Run("server HEAD change is observed without fetch", func(t *testing.T) {
		f := reviewCleanRepo(t)
		f.git("switch", "-q", "-c", "ahead", "main")
		f.write("default-work.txt", "local trunk work\n")
		f.mustVersionedCommit(f.work, "feat: default work", false)
		f.git("push", "-q", "origin", "HEAD:refs/heads/new-default", "HEAD:refs/heads/main")
		f.git("fetch", "--quiet", "origin", "main:refs/remotes/origin/main")
		f.git("fetch", "--quiet", "origin", "new-default:refs/remotes/origin/new-default")
		f.git("switch", "-q", "main")
		f.git("merge", "--ff-only", "-q", "ahead")
		f.git("branch", "-D", "ahead")
		f.git("remote", "set-head", "origin", "main")
		f.gitIn(f.remote("origin"), "symbolic-ref", "HEAD", "refs/heads/new-default")
		f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
		if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/new-default"); code != 0 {
			t.Fatal("live remote HEAD target was deleted using a stale local symbolic ref")
		}
	})

	t.Run("held local branch does not hide its merged remote copy", func(t *testing.T) {
		f := reviewCleanRepo(t)
		wt := filepath.Join(f.base, "wt-held")
		f.git("worktree", "add", "-q", "-b", "held", wt, "main")
		writeFile(t, filepath.Join(wt, "local-held.txt"), "local work\n")
		f.gitIn(wt, "add", "local-held.txt")
		f.gitIn(wt, "commit", "-qm", "feat: held local")
		f.git("push", "-q", "origin", "main:refs/heads/held")
		f.git("fetch", "--quiet", "origin", "held:refs/remotes/origin/held")
		f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
		if _, code := f.tryGit("show-ref", "--verify", "refs/heads/held"); code != 0 {
			t.Fatal("held local branch was removed")
		}
		if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/held"); code == 0 {
			t.Fatal("merged remote copy remains because its local branch is held")
		}
	})

	t.Run("selected trunk is protected when remote HEAD names another branch", func(t *testing.T) {
		f := reviewCleanRepo(t)
		f.git("push", "-q", "origin", "main:refs/heads/other-default")
		f.gitIn(f.remote("origin"), "symbolic-ref", "HEAD", "refs/heads/other-default")
		f.mustGraft("worktree", "clean", "--trunk", "origin/main", "--min-age", "0s", "--apply")
		if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/main"); code != 0 {
			t.Fatal("selected trunk was deleted when remote HEAD pointed elsewhere")
		}
	})
}

func TestWorktreeCleanReview4Regressions(t *testing.T) {
	t.Parallel()
	for _, trunk := range []string{"refs/heads/main", "refs/heads/origin/main"} {
		t.Run("explicit "+trunk+" keeps remote heads and preserves base local behavior", func(t *testing.T) {
			f := reviewCleanRepo(t)
			pushRemoteOnlyBranch(t, f, "remote-done", nil)
			if trunk == "refs/heads/origin/main" {
				f.git("branch", "origin/main", "main")
			}
			f.git("switch", "-q", "-c", "side", "main")
			if trunk == "refs/heads/origin/main" {
				f.git("config", "--unset-all", "remote.origin.fetch")
				f.git("update-ref", "-d", "refs/remotes/origin/main")
			}
			out := f.mustGraft("worktree", "clean", "--trunk", trunk, "--min-age", "0s", "--apply")
			if strings.Count(out, "--trunk given: remote branches are left alone") != 1 {
				t.Fatalf("expected one remote-skip message:\n%s", out)
			}
			if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/remote-done"); code != 0 {
				t.Fatal("remote-only merged branch was removed with explicit --trunk")
			}
			local := "main"
			if trunk == "refs/heads/origin/main" {
				local = "origin/main"
			}
			if _, code := f.tryGit("show-ref", "--verify", "refs/heads/"+local); code == 0 {
				t.Fatalf("local %s behavior differs from base cleanup", local)
			}
		})
	}

	t.Run("grafts cannot forge remote ancestry", func(t *testing.T) {
		f := reviewCleanRepo(t)
		f.git("switch", "-q", "-c", "grafted-feature", "main")
		f.write("grafted-only.txt", "not in the live trunk\n")
		f.mustVersionedCommit(f.work, "feat: grafted feature", false)
		featureSHA := f.git("rev-parse", "HEAD")
		f.git("push", "-q", "origin", "HEAD:refs/heads/grafted-feature")
		f.git("switch", "-q", "main")
		f.git("branch", "-D", "grafted-feature")
		trunkSHA := f.git("rev-parse", "refs/remotes/origin/main")
		grafts := f.git("rev-parse", "--git-path", "info/grafts")
		if !filepath.IsAbs(grafts) {
			grafts = filepath.Join(f.work, grafts)
		}
		writeFile(t, grafts, trunkSHA+" "+featureSHA+"\n")
		f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
		if _, code := f.tryGit("ls-remote", "--exit-code", "origin", "refs/heads/grafted-feature"); code != 0 {
			t.Fatal("local graft made an unmerged remote branch appear merged")
		}
	})
}

func TestWorktreeReview5DefaultAmbiguousRemote(t *testing.T) {
	t.Parallel()
	f := reviewCleanRepo(t)
	f.addRemote("origin/team", f.remote("origin"))
	f.git("fetch", "-q", "origin/team")
	f.git("remote", "set-head", "origin/team", "main")
	f.git("config", "branch.main.remote", "origin/team")
	f.git("config", "branch.main.merge", "refs/heads/main")

	// The real default trunk on origin/team is main. This similarly named
	// remote branch makes a shortened trunk name ambiguous across remotes.
	f.git("switch", "-q", "-c", "feature")
	f.write("feature-only.txt", "work absent from live trunk\n")
	f.mustVersionedCommit(f.work, "feat: feature", false)
	f.git("push", "-q", "origin/team", "HEAD:refs/heads/feature")
	f.git("push", "-q", "origin/team", "HEAD:refs/heads/team/main")
	f.git("switch", "-q", "main")
	f.git("branch", "-D", "feature")

	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	if !strings.Contains(out, "remote name contains '/': remote branches are left alone") {
		t.Fatalf("missing ambiguous-remote explanation:\n%s", out)
	}
	if _, code := f.tryGit("ls-remote", "--exit-code", "origin/team", "refs/heads/feature"); code != 0 {
		t.Fatal("remote branch was removed with an ambiguous remote name")
	}
}

func TestWorktreeCleanIgnoredData(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\nworktree:\n  disposable: [rebuild]\n",
		".gitignore":  "out/\nrebuild/\nnode_modules/\nlink-data\n",
		"VERSION":     "1.0.0\n",
		"tracked.txt": "before trunk\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustVersionedCommit(f.work, "feat: base", false)
	f.git("remote", "set-head", "origin", "main")
	add := func(name string) string {
		t.Helper()
		path := filepath.Join(f.base, "wt-"+name)
		f.git("worktree", "add", "-q", "-b", "w/"+name, path, "main")
		return path
	}
	data := add("data")
	writeFile(t, filepath.Join(data, "out", "notes.txt"), "keep\n")
	writeFile(t, filepath.Join(data, "rebuild", "cache.bin"), "rebuild\n")
	writeFile(t, filepath.Join(data, "node_modules", "package", "file.js"), "cache\n")
	if err := os.Symlink("out/notes.txt", filepath.Join(data, "link-data")); err != nil {
		t.Fatal(err)
	}
	rebuild := add("rebuild")
	writeFile(t, filepath.Join(rebuild, "rebuild", "cache.bin"), "rebuild\n")
	writeFile(t, filepath.Join(rebuild, "node_modules", "package", "file.js"), "cache\n")
	landed := add("landed")
	commit := func(file, body, message string) {
		t.Helper()
		writeFile(t, filepath.Join(f.work, file), body)
		f.mustVersionedCommit(f.work, message, false)
	}
	commit("tracked.txt", "in trunk\n", "feat: tracked change")
	writeFile(t, filepath.Join(landed, "tracked.txt"), "in trunk\n")
	writeFile(t, filepath.Join(landed, "out", "notes.txt"), "landed data\n")
	if ignored := f.git("-C", landed, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z"); !strings.Contains(ignored, "out/") {
		t.Fatalf("landed ignored paths = %q", ignored)
	}
	out := f.mustGraft("worktree", "clean", "--min-age", "0s")
	for _, want := range []string{
		"check     " + data + " (w/data): clean, in origin/main, but ignored data would go with it: out/ (1 file, 5 B); move it, or name it in worktree.disposable",
		"would remove " + rebuild + " (w/rebuild): clean, in origin/main",
		"check     " + landed + " (w/landed): 1 uncommitted change, all in origin/main, but ignored data would go with it: out/ (1 file, 12 B); move it, or name it in worktree.disposable",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run: no %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "link-data") {
		t.Errorf("symlink counted as ignored file data:\n%s", out)
	}
	out = f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	for _, kept := range []string{data, landed} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("protected worktree %s is gone: %v", kept, err)
		}
	}
	if _, err := os.Stat(rebuild); !os.IsNotExist(err) {
		t.Errorf("rebuildable worktree remains: %v\n%s", err, out)
	}
}

func TestWorktreeCleanKeepsEmptyUntrackedFile(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
		"landed.txt":  "before\n",
	})
	empty := add("empty-untracked")
	writeFile(t, filepath.Join(empty, "landed.txt"), "after\n")
	f.gitIn(empty, "add", "landed.txt")
	f.gitIn(empty, "-c", "core.hooksPath=/dev/null", "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "feat: landed change")

	writeFile(t, filepath.Join(f.work, "landed.txt"), "after\n")
	f.git("add", "landed.txt")
	f.git("-c", "core.hooksPath=/dev/null", "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "feat: equivalent change")
	f.git("push", "-q", "origin", "main")
	writeFile(t, filepath.Join(empty, "empty.txt"), "")

	check, checkCode := f.exec(f.work, "", graftBin, "worktree", "check", empty)
	if checkCode != app.ExitWorktreeHolds || !strings.Contains(check, "1 uncommitted change") {
		t.Fatalf("check does not hold the empty untracked file; exit %d:\n%s", checkCode, check)
	}
	cleanTree := add("no-own-files")
	out, code := f.exec(f.work, "", graftBin, "worktree", "clean", "--min-age", "0s")
	if code != 0 {
		t.Fatalf("clean dry run failed; exit %d:\n%s", code, out)
	}
	if strings.Contains(out, "would remove "+empty) || !strings.Contains(out, "in work   "+empty+" (w/empty-untracked): 1 uncommitted change, working tree not in origin/main: empty.txt") {
		t.Errorf("clean disagrees with check about the empty untracked file:\n%s", out)
	}
	if !strings.Contains(out, "would remove "+cleanTree+" (w/no-own-files): clean, in origin/main") {
		t.Errorf("clean no longer offers a tree with no own files:\n%s", out)
	}
}

func TestWorktreeCleanKeepsStagedStateOverriddenByWorktree(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n", "sub/keep": "x\n",
	})
	path := add("staged-hidden")
	writeFile(t, filepath.Join(path, "sub", "keep"), "valuable staged content\n")
	f.gitIn(path, "add", "sub/keep")
	writeFile(t, filepath.Join(path, "sub", "keep"), "x\n")
	if staged := f.gitIn(path, "diff", "--cached", "--", "sub/keep"); !strings.Contains(staged, "valuable staged content") {
		t.Fatalf("fixture does not contain unique staged work:\n%s", staged)
	}
	answer, checkCode, checkOut := worktreeCheckJSON(t, f, f.work, path)
	if checkCode != app.ExitWorktreeHolds || answer.Clear {
		t.Errorf("check does not name the unique staged state; exit %d:\n%s", checkCode, checkOut)
	}
	text, textCode := f.exec(f.work, "", graftBin, "worktree", "check", path)
	if textCode != app.ExitWorktreeHolds || !strings.Contains(text, "index is not in origin/main") {
		t.Errorf("text check does not name the unique staged state; exit %d:\n%s", textCode, text)
	}
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	line := outputLineForPath(out, path)
	if code != 0 || !strings.Contains(line, "in work") || !strings.Contains(line, "index not in origin/main") {
		t.Errorf("clean would remove unique staged content; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanKeepsDetachedCommitHiddenByWorktree(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n", "sub/keep": "x\n",
	})
	path := add("commit-hidden")
	f.gitIn(path, "checkout", "-q", "--detach")
	writeFile(t, filepath.Join(path, "sub", "keep"), "valuable committed content\n")
	treeCommit(f, path, "feat: work only here")
	writeFile(t, filepath.Join(path, "sub", "keep"), "x\n")
	answer, checkCode, checkOut := worktreeCheckJSON(t, f, f.work, path)
	if checkCode != app.ExitWorktreeHolds || answer.Clear {
		t.Errorf("check does not name the unique HEAD state; exit %d:\n%s", checkCode, checkOut)
	}
	text, textCode := f.exec(f.work, "", graftBin, "worktree", "check", path)
	if textCode != app.ExitWorktreeHolds || !strings.Contains(text, "HEAD is not in origin/main") {
		t.Errorf("text check does not name the unique HEAD state; exit %d:\n%s", textCode, text)
	}
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	line := outputLineForPath(out, path)
	if code != 0 || !strings.Contains(line, "in work") || !strings.Contains(line, "HEAD not in origin/main") {
		t.Errorf("clean would remove a unique detached commit; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanKeepsHeadCommitWhenIndexAndWorktreeMatchTrunk(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n", "sub/keep": "x\n",
	})
	path := add("head-only")
	f.gitIn(path, "checkout", "-q", "--detach")
	writeFile(t, filepath.Join(path, "sub", "keep"), "unique HEAD content\n")
	treeCommit(f, path, "feat: only in HEAD")
	if _, code := f.exec(path, "", "git", "read-tree", "HEAD^"); code != 0 {
		t.Fatal("resetting the index to trunk failed")
	}
	writeFile(t, filepath.Join(path, "sub", "keep"), "x\n")
	if diff := f.gitIn(path, "diff", "--"); diff != "" {
		t.Fatalf("fixture worktree differs from index: %s", diff)
	}
	if diff := f.gitIn(path, "diff", "--cached", "--", "sub/keep"); !strings.Contains(diff, "unique HEAD content") {
		t.Fatalf("fixture index does not match trunk: %s", diff)
	}
	answer, checkCode, checkOut := worktreeCheckJSON(t, f, f.work, path)
	if checkCode != app.ExitWorktreeHolds || answer.Clear {
		t.Errorf("check ignored HEAD content; exit %d:\n%s", checkCode, checkOut)
	}
	text, textCode := f.exec(f.work, "", graftBin, "worktree", "check", path)
	if textCode != app.ExitWorktreeHolds || !strings.Contains(text, "HEAD is not in origin/main") {
		t.Errorf("text check omits the unique HEAD reason; exit %d:\n%s", textCode, text)
	}
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	line := outputLineForPath(out, path)
	if code != 0 || !strings.Contains(line, "HEAD not in origin/main") {
		t.Errorf("clean ignored HEAD content; exit %d:\n%s", code, out)
	}
}

func newWorktreeCleanFixture(t *testing.T, files map[string]string) (*fixture, func(string) string) {
	t.Helper()
	f := newRepo(t, files, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustVersionedCommit(f.work, "feat: base", false)
	f.git("remote", "set-head", "origin", "main")
	add := func(name string) string {
		t.Helper()
		path := filepath.Join(f.base, "wt-"+name)
		f.git("worktree", "add", "-q", "-b", "w/"+name, path, "main")
		return path
	}
	return f, add
}

func TestWorktreeCleanNoConfigInTrunk(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		".gitignore":  "out/\n",
		"VERSION":     "1.0.0\n",
	})
	f.git("rm", "-q", ".graft.yaml")
	f.mustVersionedCommit(f.work, "chore: remove config", false)
	writeFile(t, filepath.Join(f.work, ".graft.yaml"), "schema: 1\nversion: {mode: file}\nworktree: {disposable: [out]}\n")
	path := add("no-config")
	writeFile(t, filepath.Join(path, "out", "keep.txt"), "data\n")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	if code != 0 || !strings.Contains(out, "check     "+path) || !strings.Contains(out, "out/") || !strings.Contains(out, "to check 1") {
		t.Fatalf("exit %d; trunk without config must ignore branch rules:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(path, "out", "keep.txt")); err != nil {
		t.Fatalf("ignored data is gone: %v", err)
	}
}

func TestWorktreeCleanSubmodule(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	sub := filepath.Join(f.base, "sub-source")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f.run(sub, "git", "init", "-q")
	writeFile(t, filepath.Join(sub, "base.txt"), "base\n")
	f.run(sub, "git", "add", "base.txt")
	f.run(sub, "git", "commit", "-q", "-m", "base")
	f.git("-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sm")
	f.mustVersionedCommit(f.work, "feat: submodule", false)
	f.git("remote", "set-head", "origin", "main")
	initialized := filepath.Join(f.base, "wt-initialized")
	f.git("worktree", "add", "-q", "-b", "w/initialized", initialized, "main")
	f.run(initialized, "git", "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--", "sm")
	writeFile(t, filepath.Join(initialized, "sm", "inside.dat"), "precious\n")
	writeFile(t, filepath.Join(initialized, "sm", "new.txt"), "also precious\n")
	uninitialized := filepath.Join(f.base, "wt-uninitialized")
	f.git("worktree", "add", "-q", "-b", "w/uninitialized", uninitialized, "main")
	stray := filepath.Join(f.base, "wt-stray")
	f.git("worktree", "add", "-q", "-b", "w/stray", stray, "main")
	writeFile(t, filepath.Join(stray, "sm", "stray.txt"), "precious\n")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if !strings.Contains(outputLineForPath(out, stray), "holds submodule sm") {
		t.Errorf("a file in an uninitialized submodule's folder should hold the tree:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(stray, "sm", "stray.txt")); err != nil {
		t.Errorf("a file in an uninitialized submodule's folder is gone: %v", err)
	}
	want := "holds submodule sm: look inside and remove it by hand"
	if code != 0 || !strings.Contains(out, "check     "+initialized) || !strings.Contains(out, want) {
		t.Fatalf("exit %d; initialized submodule should hold the tree:\n%s", code, out)
	}
	for _, file := range []string{"inside.dat", "new.txt"} {
		if _, err := os.Stat(filepath.Join(initialized, "sm", file)); err != nil {
			t.Errorf("submodule data %s is gone: %v", file, err)
		}
	}
	if !strings.Contains(out, "removed   "+uninitialized) {
		t.Errorf("uninitialized submodule should not hold its tree:\n%s", out)
	}
}

func TestWorktreeCleanRulesFromTrunk(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\nworktree: {disposable: [out]}\n",
		".gitignore":  "out/\n", "VERSION": "1.0.0\n",
	})
	path := add("trunk-rule")
	writeFile(t, filepath.Join(path, "out", "cache"), "data\n")
	writeFile(t, filepath.Join(f.work, ".graft.yaml"), "schema: 1\nversion: {mode: file}\nworktree: {disposable: []}\n")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if code != 0 || !strings.Contains(out, "removed   "+path) {
		t.Fatalf("trunk disposable rule should apply despite local edit; exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("worktree remains: %v", err)
	}
}

func TestWorktreeCleanDisposableUnignored(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\nworktree: {disposable: [out]}\n",
		".gitignore":  "", "VERSION": "1.0.0\n",
	})
	path := add("unignored")
	writeFile(t, filepath.Join(path, "out", "work.txt"), "work\n")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if code != 0 || !strings.Contains(out, "in work") || strings.Contains(out, "removed   "+path) {
		t.Fatalf("unignored work must keep its tree; exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(path, "out", "work.txt")); err != nil {
		t.Fatalf("unignored file is gone: %v", err)
	}
}

func TestWorktreeCleanIgnoredLimit(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		".gitignore":  "aaa/\nbbb/\nccc-data/\nzzz.txt\nzzzz/\nzzzzz/\n", "VERSION": "1.0.0\n",
	})
	path := add("limit")
	for i := range 10 {
		writeFile(t, filepath.Join(path, "aaa", fmt.Sprintf("%02d", i)), "x")
	}
	for i := range 1500 {
		writeFile(t, filepath.Join(path, "bbb", fmt.Sprintf("%04d", i)), "x\n")
	}
	writeFile(t, filepath.Join(path, "ccc-data", "x"), "x")
	writeFile(t, filepath.Join(path, "zzz.txt"), "x")
	writeFile(t, filepath.Join(path, "zzzz", "x"), "x")
	writeFile(t, filepath.Join(path, "zzzzz", "x"), "x")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	line := outputLineForPath(out, path)
	for _, want := range []string{"bbb/ (990+ files, 1.9+ KiB)", "ccc-data/", "zzz.txt", "and 1 more"} {
		if code != 0 || !strings.Contains(line, want) {
			t.Errorf("missing %q; exit %d:\n%s", want, code, out)
		}
	}
}

func TestWorktreeCleanNestedRoots(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		".gitignore":  "front/deps2\nfront/other\n", "VERSION": "1.0.0\n",
	})
	path := add("nested")
	writeFile(t, filepath.Join(path, "front", "deps2"), "a")
	writeFile(t, filepath.Join(path, "front", "other"), "b")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	line := outputLineForPath(out, path)
	if code != 0 || !strings.Contains(line, "front/ (2 files") || strings.Contains(line, "deps2") || strings.Contains(line, "other") {
		t.Fatalf("nested ignored roots were counted twice:\n%s", out)
	}
}

func TestWorktreeCleanSpecialFiles(t *testing.T) {
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		".gitignore":  "run/\n", "VERSION": "1.0.0\n",
	})
	path := add("special")
	// git does not list a FIFO or a socket of its own: only an ignored folder
	// holding them reaches the walk.
	if err := os.Mkdir(filepath.Join(path, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("mkfifo", filepath.Join(path, "run", "pipe")).Run(); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	// A relative address: the absolute path of a test directory can pass the 108
	// bytes a socket address holds. The subtest takes the working directory back,
	// or this process would count as working in the tree.
	var sock net.Listener
	t.Run("listen", func(t *testing.T) {
		t.Chdir(filepath.Join(path, "run"))
		var err error
		if sock, err = net.Listen("unix", "socket"); err != nil {
			t.Fatalf("unix socket: %v", err)
		}
	})
	if sock == nil {
		t.FailNow()
	}
	defer sock.Close()
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	if code != 0 || !strings.Contains(out, "would remove "+path) {
		t.Fatalf("special files held the tree; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanControlCharacters(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "*.bad\n", "VERSION": "1.0.0\n",
	})
	path := add("control")
	name := "line\nremoved   fake-tree (fake): clean.bad"
	writeFile(t, filepath.Join(path, name), "x")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	if code != 0 || !strings.Contains(out, strconv.Quote(name)) || strings.Contains(out, "\nremoved   fake-tree") {
		t.Fatalf("control character was not safely quoted; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanInWorkData(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "data/\n", "VERSION": "1.0.0\n",
	})
	path := add("fresh")
	writeFile(t, filepath.Join(path, "data", "fresh.txt"), "fresh\n")
	out, code := f.graft("", "worktree", "clean", "--min-age", "1h")
	if code != 0 || !strings.Contains(outputLineForPath(out, path), "in work") {
		t.Fatalf("fresh ignored data did not keep worktree; exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(path, "data", "fresh.txt")); err != nil {
		t.Fatalf("fresh file is gone: %v", err)
	}
}

func TestWorktreeCleanSymlinkData(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "link\n", "VERSION": "1.0.0\n",
	})
	path := add("symlink")
	if err := os.Symlink("missing-target", filepath.Join(path, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if code != 0 || !strings.Contains(out, "removed   "+path) {
		t.Fatalf("symlink held the tree; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanCopyAndLinkPaths(t *testing.T) {
	t.Parallel()
	config := "schema: 1\nversion: {mode: file}\nworktree:\n  copy: [.env]\n  link:\n    - key: [deps.lock]\n      paths: [deps, frontend/deps]\n      setup: install\ntasks:\n  install:\n    run: [[sh, -c, true]]\n"
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": config, ".gitignore": ".env\ndeps/\nfrontend/deps/\n", "VERSION": "1.0.0\n", "deps.lock": "v1\n",
	})
	path := add("paths")
	writeFile(t, filepath.Join(f.work, ".env"), "local\n")
	writeFile(t, filepath.Join(path, ".env"), "local\n")
	writeFile(t, filepath.Join(path, "deps", "module"), "cache\n")
	writeFile(t, filepath.Join(path, "frontend", "deps", "module"), "cache\n")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if code != 0 || !strings.Contains(out, "removed   "+path) {
		t.Fatalf("copy/link paths held the tree; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanUnreadableData(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "private/\n", "VERSION": "1.0.0\n",
	})
	path := add("unreadable")
	dir := filepath.Join(path, "private")
	writeFile(t, filepath.Join(dir, "file"), "data\n")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := os.ReadDir(dir); err == nil {
		t.Skip("effective user can read mode-000 directories")
	}
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	if code != 0 || !strings.Contains(outputLineForPath(out, path), "check") {
		t.Fatalf("unreadable data did not produce check; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanOneTreeFailure(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "node_modules/\n", "VERSION": "1.0.0\n",
	})
	refused := add("refused")
	protected := filepath.Join(refused, "node_modules", "p")
	writeFile(t, filepath.Join(protected, "file"), "cache\n")
	if err := os.Chmod(protected, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(protected, 0o700) })
	denied := add("denied")
	probe := filepath.Join(denied, "no-write")
	if err := os.Chmod(denied, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(probe, []byte("x"), 0o600); err == nil {
		_ = os.Remove(probe)
		_ = os.Chmod(denied, 0o755)
		t.Skip("effective user can write mode-555 directories")
	}
	t.Cleanup(func() { _ = os.Chmod(denied, 0o755) })
	next := add("after")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if code != 0 || !strings.Contains(outputLineForPath(out, refused), "not fully removed, and git no longer lists it:") ||
		!strings.Contains(outputLineForPath(out, denied), "not fully removed, and git no longer lists it:") ||
		!strings.Contains(out, "removed   "+next) || !strings.Contains(out, "to check 2") {
		t.Fatalf("one failed removal stopped the scan; exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(denied); err != nil {
		t.Errorf("failed tree was removed: %v", err)
	}
	if _, code := f.tryGit("rev-parse", "--verify", "refs/heads/w/denied"); code != 0 {
		t.Error("failed tree's branch was deleted")
	}
	if _, code := f.tryGit("rev-parse", "--verify", "refs/heads/w/refused"); code != 0 {
		t.Error("refused tree's branch was deleted")
	}
	if _, err := os.Stat(next); !os.IsNotExist(err) {
		t.Errorf("following tree was not removed: %v", err)
	}
}

func TestWorktreeCleanRebaseStateUnreadable(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "", "VERSION": "1.0.0\n",
	})
	blocked := add("rebase-state")
	gitDir := strings.TrimSpace(f.git("-C", blocked, "rev-parse", "--path-format=absolute", "--git-dir"))
	state := filepath.Join(gitDir, "rebase-apply")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	headName := filepath.Join(state, "head-name")
	writeFile(t, headName, "refs/heads/w/rebase-state\n")
	if err := os.Chmod(headName, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(headName, 0o600) })
	if _, err := os.ReadFile(headName); err == nil {
		t.Skip("effective user can read mode-000 files")
	}
	next := add("after-rebase-state")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if code != 0 || !strings.Contains(outputLineForPath(out, blocked), "check") || !strings.Contains(out, "removed   "+next) {
		t.Fatalf("unreadable rebase state stopped the scan; exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(blocked); err != nil {
		t.Errorf("unreadable tree was removed: %v", err)
	}
}

func TestWorktreeCleanDeinitializedSubmodule(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	sub := filepath.Join(f.base, "sub-source")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f.run(sub, "git", "init", "-q")
	writeFile(t, filepath.Join(sub, "base.txt"), "base\n")
	f.run(sub, "git", "add", "base.txt")
	f.run(sub, "git", "commit", "-q", "-m", "base")
	f.git("-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sm")
	f.mustVersionedCommit(f.work, "feat: submodule", false)
	f.git("remote", "set-head", "origin", "main")
	tree := filepath.Join(f.base, "wt-deinit")
	f.git("worktree", "add", "-q", "-b", "w/deinit", tree, "main")
	inner := filepath.Join(tree, "sm")
	f.run(tree, "git", "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--", "sm")
	writeFile(t, filepath.Join(inner, "local.txt"), "local\n")
	f.run(inner, "git", "add", "local.txt")
	f.run(inner, "git", "commit", "-q", "-m", "local only")
	local := strings.TrimSpace(f.run(inner, "git", "rev-parse", "HEAD"))
	f.run(tree, "git", "submodule", "deinit", "-q", "-f", "sm")
	// Uncommitted but in the trunk: the removal this tree gets is --force.
	writeFile(t, filepath.Join(f.work, "shared.txt"), "same\n")
	f.mustVersionedCommit(f.work, "feat: shared", false)
	writeFile(t, filepath.Join(tree, "shared.txt"), "same\n")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if code != 0 || !strings.Contains(outputLineForPath(out, tree), "holds submodule data in") {
		t.Fatalf("a deinitialized submodule's commits should hold the tree; exit %d:\n%s", code, out)
	}
	gitDir := strings.TrimSpace(f.run(tree, "git", "rev-parse", "--absolute-git-dir"))
	if _, code := f.tryGit("--git-dir", filepath.Join(gitDir, "modules", "sm"), "cat-file", "-e", local); code != 0 {
		t.Errorf("the submodule's local commit is gone:\n%s", out)
	}
}

func TestWorktreeCleanCheckoutConfigReleasesNothing(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		".gitignore":  "out/\n", "VERSION": "1.0.0\n",
	})
	ignored := add("ignored")
	writeFile(t, filepath.Join(ignored, "out", "cases"), "data\n")
	committed := add("committed")
	writeFile(t, filepath.Join(committed, "data.csv"), "data\n")
	f.run(committed, "git", "add", "data.csv")
	f.run(committed, "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "data")
	writeFile(t, filepath.Join(f.work, ".graft.yaml"),
		"schema: 1\nversion: {mode: file, file: data.csv}\nworktree: {disposable: [out]}\n")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	for _, file := range []string{filepath.Join(ignored, "out", "cases"), filepath.Join(committed, "data.csv")} {
		if _, err := os.Stat(file); err != nil {
			t.Errorf("an edit of the running tree's config released %s: %v\n%s", file, err, out)
		}
	}
}

func TestWorktreeCleanBranchFailureAfterRemoval(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", "VERSION": "1.0.0\n",
	})
	path := add("gone")
	f.git("push", "-q", "origin", "w/gone")
	hook := filepath.Join(f.base, "origin.git", "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	line := outputLineForPath(out, path)
	if code != 0 || !strings.Contains(line, "removed, its branch stays") || strings.Contains(line, "not removed") {
		t.Fatalf("the line should say the tree went and the branch stayed; exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the tree should be gone: %v", err)
	}
}

func TestWorktreeCleanErrorTextStaysOneLine(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "*.bad\n", "VERSION": "1.0.0\n",
	})
	path := add("error-text")
	dir := filepath.Join(path, "out\nremoved   fake-tree (fake): clean.bad")
	sealed := filepath.Join(dir, "sub")
	writeFile(t, filepath.Join(sealed, "file"), "x")
	if err := os.Chmod(sealed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sealed, 0o700) })
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	if code != 0 || strings.Contains(out, "\nremoved   fake-tree") || strings.Contains(out, "\ngraft: removed   fake-tree") {
		t.Fatalf("an error text forged a report line; exit %d:\n%s", code, out)
	}
}

func outputLineForPath(output, path string) string {
	for line := range strings.SplitSeq(output, "\n") {
		if strings.Contains(line, path+" ") {
			return line
		}
	}
	return ""
}

// TestWorktreeCleanRemoteRace: a merged branch goes from the remote only
// while it is at the commit checked. Commits another agent pushes there
// between the fetch of clean and its push keep it there; a branch another
// agent deleted there meanwhile is gone already, which is no error.
func TestWorktreeCleanRemoteRace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, race, want string
		kept             bool
	}{
		{"pushed", "update-ref refs/heads/b/raced refs/heads/later", "kept      origin/b/raced: new commits on origin since the check at ", true},
		{"deleted", "update-ref -d refs/heads/b/raced", "already gone origin/b/raced: deleted on origin since the fetch", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRepo(t, map[string]string{
				".graft.yaml": "schema: 1\nversion: {mode: file}\n",
				"VERSION":     "1.0.0\n",
			}, "origin")
			f.git("checkout", "-q", "-b", "main")
			commitSetup := func(msg string) {
				t.Helper()
				f.mustVersionedCommit(f.work, msg, false)
			}
			commitSetup("feat: base")
			f.git("remote", "set-head", "origin", "main")
			f.git("switch", "-q", "-c", "b/raced")
			f.write("raced.txt", "r\n")
			commitSetup("feat: raced work")
			later := f.git("commit-tree", "-p", "HEAD", "-m", "feat: more raced work", "HEAD^{tree}")
			f.git("push", "-q", "--no-verify", "origin", later+":refs/heads/later")
			f.git("switch", "-q", "main")
			f.git("merge", "--ff-only", "-q", "b/raced")
			f.git("push", "-q", "origin", "main")

			// The other agent acts as the push of clean reaches the remote,
			// after its fetch.
			race := filepath.Join(f.base, "race.sh")
			writeFile(t, race, "#!/bin/sh\ngit --git-dir=\"$1\" "+tc.race+"\nexec git receive-pack \"$1\"\n")
			if err := os.Chmod(race, 0o755); err != nil {
				t.Fatal(err)
			}
			f.git("config", "remote.origin.receivepack", race)

			out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
			if !strings.Contains(out, tc.want) || !strings.Contains(out, "removed   branch b/raced: in origin/main") {
				t.Errorf("apply:\n%s", out)
			}
			got, _ := f.exec(f.remote("origin"), "", "git", "rev-parse", "-q", "--verify", "refs/heads/b/raced")
			want := ""
			if tc.kept {
				want = later
			}
			if strings.TrimSpace(got) != want {
				t.Errorf("b/raced on origin is at %q, want %q", strings.TrimSpace(got), want)
			}
		})
	}
}

// TestWorktreeAdd: graft worktree add puts the worktree under the user's
// cache, out of the directory the repositories live in, on a new branch from
// the trunk, and links the modules go.work uses beside the repository next to
// it, so the worktree builds as the repository does.
func TestWorktreeAdd(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\ngo_vet: {enabled: false, reason: the fixture has no packages}\npush: {remotes: [mirror, origin]}\n",
		"VERSION":     "1.0.0\n",
		"go.mod":      "module example.com/app\n\ngo 1.22\n",
		"go.work":     "go 1.22\n\nuse (\n\t.\n\t../kit\n)\n",
	}, "origin", "mirror")
	writeFile(t, filepath.Join(f.base, "kit", "go.mod"), "module example.com/kit\n\ngo 1.22\n")
	f.git("checkout", "-q", "-b", "main")
	f.write("VERSION", "1.0.1\n")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("push", "-q", "mirror", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	f.git("remote", "set-head", "mirror", "main")
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)

	out := f.mustGraft("worktree", "add", "w/thing")
	dir := filepath.Join(cache, "worktrees", "work", "w-thing")
	if !strings.Contains(out, "worktree "+dir+" on w/thing from origin/main") || !strings.Contains(out, "linked "+filepath.Join(cache, "worktrees", "work", "kit")+" -> "+filepath.Join(f.base, "kit")) {
		t.Errorf("add:\n%s", out)
	}
	if got := f.gitIn(dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "w/thing" {
		t.Errorf("branch = %q", got)
	}
	if got := f.gitIn(dir, "for-each-ref", "--format=%(upstream)", "refs/heads/w/thing"); strings.TrimSpace(got) != "" {
		t.Errorf("new branch upstream = %q, want none", got)
	}
	if got := f.run(dir, "go", "list", "-m"); !strings.Contains(got, "example.com/kit") {
		t.Errorf("go.work in the worktree:\n%s", got)
	}
	// A second worktree reuses the link.
	f.mustGraft("worktree", "add", "w/other")

	// Adding an existing branch keeps its upstream.
	f.git("branch", "w/existing", "origin/main")
	f.git("branch", "--set-upstream-to=origin/main", "w/existing")
	f.mustGraft("worktree", "add", "w/existing")
	if got := f.git("for-each-ref", "--format=%(upstream)", "refs/heads/w/existing"); got != "refs/remotes/origin/main" {
		t.Errorf("existing branch upstream = %q, want refs/remotes/origin/main", got)
	}
	existing := filepath.Join(cache, "worktrees", "work", "w-existing")
	writeFile(t, filepath.Join(existing, "existing.txt"), "existing branch work\n")
	if out, code := f.exec(existing, "", graftBin, "commit", "-m", "feat: existing branch work"); code != 0 {
		t.Fatalf("graft commit on existing branch: exit %d\n%s", code, out)
	}
	if got := f.git("for-each-ref", "--format=%(upstream)", "refs/heads/w/existing"); got != "refs/remotes/origin/main" {
		t.Errorf("commit changed existing branch upstream = %q", got)
	}

	// A configured merge ref remains authoritative even when the fetch
	// refspec does not create its remote-tracking ref.
	f.git("branch", "w/no-ref", "origin/main")
	f.mustGraft("worktree", "add", "w/no-ref")
	f.git("config", "branch.w/no-ref.remote", "origin")
	f.git("config", "branch.w/no-ref.merge", "refs/heads/w/no-ref")
	f.git("config", "--replace-all", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	noRef := filepath.Join(cache, "worktrees", "work", "w-no-ref")
	writeFile(t, filepath.Join(noRef, "no-ref.txt"), "configured merge without fetch ref\n")
	if out, code := f.exec(noRef, "", graftBin, "commit", "-m", "feat: configured merge without fetch ref"); code != 0 {
		t.Fatalf("graft commit with missing tracking ref: exit %d\n%s", code, out)
	}
	if got := f.git("config", "--get", "branch.w/no-ref.merge"); got != "refs/heads/w/no-ref" {
		t.Errorf("configured branch merge changed to %q", got)
	}
	if got := f.git("for-each-ref", "--format=%(upstream)", "refs/heads/w/no-ref"); strings.TrimSpace(got) != "" {
		t.Errorf("branch with an unfetched upstream now resolves to %q", got)
	}

	// The first graft commit publishes the new branch and sets its upstream.
	writeFile(t, filepath.Join(dir, "new.txt"), "new work\n")
	if out, code := f.exec(dir, "", graftBin, "commit", "-m", "feat: new work"); code != 0 {
		t.Fatalf("graft commit on new branch: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/w/thing"); got != f.gitIn(dir, "rev-parse", "HEAD") {
		t.Errorf("origin branch tip = %q, worktree HEAD = %q", got, f.gitIn(dir, "rev-parse", "HEAD"))
	}
	if got := f.git("for-each-ref", "--format=%(upstream)", "refs/heads/w/thing"); got != "refs/remotes/mirror/w/thing" {
		t.Fatalf("new branch upstream = %q, want refs/remotes/mirror/w/thing", got)
	}
	if got := f.gitIn(f.remote("mirror"), "rev-parse", "refs/heads/w/thing"); got != f.gitIn(dir, "rev-parse", "HEAD") {
		t.Errorf("mirror branch tip = %q, worktree HEAD = %q", got, f.gitIn(dir, "rev-parse", "HEAD"))
	}
	if out, code := f.exec(dir, "", graftBin, "worktree", "sync", "--push"); code != 0 {
		t.Fatalf("sync --push after first commit: exit %d\n%s", code, out)
	}

	// A link that leads elsewhere is not replaced.
	if err := os.Remove(filepath.Join(cache, "worktrees", "work", "kit")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(cache, "worktrees", "work", "kit")); err != nil {
		t.Fatal(err)
	}
	if out, code := f.graft("", "worktree", "add", "w/third"); code == 0 || !strings.Contains(out, "go.work uses ../kit, and "+filepath.Join(cache, "worktrees", "work", "kit")+" leads elsewhere") {
		t.Errorf("a wrong link: exit %d\n%s", code, out)
	}
}

func TestWorktreeAddNestedNeighbourReusesParentLink(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
		"go.mod":      "module example.com/projectA\n\ngo 1.23\n",
		"go.work":     "go 1.23\n\nuse (\n .\n ../kit\n)\n",
	}, "origin")
	kit := filepath.Join(f.base, "kit")
	writeFile(t, filepath.Join(kit, "go.mod"), "module example.com/kit\n\ngo 1.23\n")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("chore: initial workspace")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)

	if out, code := f.graft("", "worktree", "add", "b1", "main"); code != 0 {
		t.Fatalf("first worktree add: exit %d\n%s", code, out)
	}
	f.write("go.work", "go 1.23\n\nuse (\n .\n ../kit/new-child\n)\n")
	f.mustPlainCommit("chore: nest workspace neighbour")
	if out, code := f.graft("", "worktree", "add", "b2", "main"); code != 0 {
		t.Fatalf("second worktree add: exit %d\n%s", code, out)
	}
	if _, err := os.Lstat(filepath.Join(kit, "new-child")); !os.IsNotExist(err) {
		t.Errorf("nested neighbour was created through the cache parent link: %v", err)
	}
}

func TestWorktreeAddNeighbourTwoParentsUpStaysInSharedCatalog(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n",
		"VERSION":     "1.0.0\n",
		"go.mod":      "module example.com/projectA\n\ngo 1.23\n",
		"go.work":     "go 1.23\n\nuse (\n .\n ../../shared\n)\n",
	}, "origin")
	shared := filepath.Clean(filepath.Join(f.work, "../../shared"))
	writeFile(t, filepath.Join(shared, "go.mod"), "module example.com/shared\n\ngo 1.23\n")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("chore: initial workspace")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)

	out, code := f.graft("", "worktree", "add", "b1", "main")
	if code != 0 {
		t.Fatalf("worktree add: exit %d\n%s", code, out)
	}
	wantLink := filepath.Join(cache, "worktrees", "shared")
	if target, err := os.Readlink(wantLink); err != nil || target != shared {
		t.Errorf("shared neighbour link = %q, %v; want %q", target, err, shared)
	}
}

func TestWorktreeAddNestedNeighbourRejectsForeignParentLink(t *testing.T) {
	t.Parallel()
	cache := t.TempDir()
	makeProject := func(neighbourPath string, withChild bool) (*fixture, string) {
		t.Helper()
		f := newRepo(t, map[string]string{
			".graft.yaml": "schema: 1\nversion: {mode: file}\n",
			"VERSION":     "1.0.0\n",
			"go.mod":      "module example.com/projectA\n\ngo 1.23\n",
			"go.work":     "go 1.23\n\nuse (\n .\n " + neighbourPath + "\n)\n",
		}, "origin")
		kit := filepath.Join(f.base, "kit")
		writeFile(t, filepath.Join(kit, "go.mod"), "module example.com/kit\n\ngo 1.23\n")
		if withChild {
			writeFile(t, filepath.Join(kit, "new-child", "go.mod"), "module example.com/kit/new-child\n\ngo 1.23\n")
		}
		f.git("checkout", "-q", "-b", "main")
		f.mustPlainCommit("chore: initial workspace")
		f.git("push", "-q", "-u", "origin", "HEAD")
		f.git("remote", "set-head", "origin", "main")
		f.env = append(f.env, "XDG_CACHE_HOME="+cache)
		return f, kit
	}

	first, _ := makeProject("../kit", false)
	second, secondKit := makeProject("../kit/new-child", true)
	if out, code := first.graft("", "worktree", "add", "b1", "main"); code != 0 {
		t.Fatalf("first project worktree add: exit %d\n%s", code, out)
	}
	out, code := second.graft("", "worktree", "add", "b2", "main")
	if code == 0 || !strings.Contains(out, "leads elsewhere") {
		t.Fatalf("second project should reject the foreign parent link: exit %d\n%s", code, out)
	}
	if branches := second.git("branch", "--list", "b2"); branches != "" {
		t.Errorf("failed neighbour validation created branch b2: %s", branches)
	}
	secondTree := filepath.Join(cache, "worktrees", "work", "b2")
	if _, err := os.Lstat(secondTree); !os.IsNotExist(err) {
		t.Errorf("failed neighbour validation created worktree %s: %v", secondTree, err)
	}
	if _, err := os.Stat(filepath.Join(secondKit, "new-child", "go.mod")); err != nil {
		t.Errorf("second project's neighbour was damaged: %v", err)
	}
}

func TestWorktreeAddRefusesProjectCatalogInsideNeighbourRepository(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	kitPath := filepath.Join(base, "kit")
	kit := newWorktreeRepoAt(t, kitPath, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/kit\n\ngo 1.23\n",
	})
	orgWork := filepath.Join(base, "org", "work")
	org := newWorktreeRepoAt(t, orgWork, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/org\n\ngo 1.23\n",
		"go.work":     "go 1.23\n\nuse (\n .\n ../../kit\n)\n",
	})
	kit.env = append(kit.env, "XDG_CACHE_HOME="+cache)
	org.env = append(org.env, "XDG_CACHE_HOME="+cache)

	if out, code := org.graft("", "worktree", "add", "b1", "main"); code != 0 {
		t.Fatalf("neighbour worktree add: exit %d\n%s", code, out)
	}
	projectCatalog := filepath.Join(cache, "worktrees", "kit")
	out, code := kit.graft("", "worktree", "add", "feat", "main")
	if code == 0 || !strings.Contains(out, projectCatalog) || !strings.Contains(out, kitPath) {
		t.Fatalf("worktree add should refuse a project catalog inside the kit repository: exit %d\n%s", code, out)
	}
	if branches := kit.git("branch", "--list", "feat"); branches != "" {
		t.Errorf("refused worktree add created branch feat: %s", branches)
	}
	if _, err := os.Lstat(filepath.Join(kitPath, "feat")); !os.IsNotExist(err) {
		t.Errorf("refused worktree add created a directory in the real kit: %v", err)
	}
}

func TestWorktreeAddRefusesSymlinkedProjectCatalog(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	shared := filepath.Join(base, "shared")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(shared, "go.mod"), "module example.com/shared\n\ngo 1.23\n")
	org := newWorktreeRepoAt(t, filepath.Join(base, "org", "svc"), map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/svc\n\ngo 1.23\n",
		"go.work":     "go 1.23\n\nuse (\n .\n ../../shared\n)\n",
	})
	project := newWorktreeRepoAt(t, filepath.Join(base, "elsewhere", "shared"), map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/other-shared\n\ngo 1.23\n",
	})
	org.env = append(org.env, "XDG_CACHE_HOME="+cache)
	project.env = append(project.env, "XDG_CACHE_HOME="+cache)
	if out, code := org.graft("", "worktree", "add", "b1", "main"); code != 0 {
		t.Fatalf("neighbour worktree add: exit %d\n%s", code, out)
	}
	projectCatalog := filepath.Join(cache, "worktrees", "shared")
	out, code := project.graft("", "worktree", "add", "feat", "main")
	if code == 0 || !strings.Contains(out, projectCatalog) || !strings.Contains(out, shared) {
		t.Fatalf("worktree add should refuse the symlinked project catalog and name its target: exit %d\n%s", code, out)
	}
	if branches := project.git("branch", "--list", "feat"); branches != "" {
		t.Errorf("refused worktree add created branch feat: %s", branches)
	}
	if entries, err := os.ReadDir(shared); err != nil || len(entries) != 1 || entries[0].Name() != "go.mod" {
		t.Errorf("refused worktree add changed the real shared directory: entries=%v err=%v", entries, err)
	}
}

func TestWorktreeAddAllowsCacheInsideGitRepository(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	repoPath := filepath.Join(base, "home", "repo")
	project := newWorktreeRepoAt(t, repoPath, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/project\n\ngo 1.23\n",
	})
	cache := filepath.Join(repoPath, "home", ".cache")
	project.env = append(project.env, "XDG_CACHE_HOME="+cache)
	out, code := project.graft("", "worktree", "add", "feat", "main")
	if code != 0 {
		t.Fatalf("worktree add with cache inside git repository: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(cache, "worktrees", "repo", "feat")); err != nil {
		t.Errorf("worktree was not created inside the configured cache: %v", err)
	}
}

func TestWorktreeAddRefusesBranchPathSymlinkToNeighbour(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	neighbour := filepath.Join(base, "feat")
	if err := os.MkdirAll(neighbour, 0o755); err != nil {
		t.Fatal(err)
	}
	project := newWorktreeRepoAt(t, filepath.Join(base, "work"), map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/work\n\ngo 1.23\n",
		"go.work":     "go 1.23\n\nuse (\n .\n ../feat\n)\n",
	})
	project.env = append(project.env, "XDG_CACHE_HOME="+cache)
	if out, code := project.graft("", "worktree", "add", "b1", "main"); code != 0 {
		t.Fatalf("initial worktree add: exit %d\n%s", code, out)
	}
	link := filepath.Join(cache, "worktrees", "work", "feat")
	if out, code := project.graft("", "worktree", "add", "feat", "main"); code == 0 || !strings.Contains(out, link) || !strings.Contains(out, neighbour) || !strings.Contains(out, "worktree directories below cache/worktrees must be real directories") || !strings.Contains(out, "move cache/worktrees as a whole") {
		t.Fatalf("worktree add should reject the neighbour link at its destination: exit %d\n%s", code, out)
	}
	if branches := project.git("branch", "--list", "feat"); branches != "" {
		t.Errorf("refused worktree add created branch feat: %s", branches)
	}
	if entries, err := os.ReadDir(neighbour); err != nil || len(entries) != 0 {
		t.Errorf("refused worktree add changed the real neighbour directory: entries=%v err=%v", entries, err)
	}
}

func TestWorktreeAddRefusesNestedBranchPathSymlinkToNeighbour(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	sharedSub := filepath.Join(base, "shared", "sub")
	if err := os.MkdirAll(sharedSub, 0o755); err != nil {
		t.Fatal(err)
	}
	service := newWorktreeRepoAt(t, filepath.Join(base, "org", "svc"), map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/svc\n\ngo 1.23\n",
		"go.work":     "go 1.23\n\nuse (\n .\n ../../shared/sub\n)\n",
	})
	shared := newWorktreeRepoAt(t, filepath.Join(base, "elsewhere", "shared"), map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/shared\n\ngo 1.23\n",
	})
	service.env = append(service.env, "XDG_CACHE_HOME="+cache)
	shared.env = append(shared.env, "XDG_CACHE_HOME="+cache)
	if out, code := service.graft("", "worktree", "add", "b1", "main"); code != 0 {
		t.Fatalf("service worktree add: exit %d\n%s", code, out)
	}
	link := filepath.Join(cache, "worktrees", "shared", "sub")
	if out, code := shared.graft("", "worktree", "add", "sub", "main"); code == 0 || !strings.Contains(out, link) || !strings.Contains(out, sharedSub) || !strings.Contains(out, "worktree directories below cache/worktrees must be real directories") || !strings.Contains(out, "move cache/worktrees as a whole") {
		t.Fatalf("shared worktree add should reject the nested neighbour link: exit %d\n%s", code, out)
	}
	if branches := shared.git("branch", "--list", "sub"); branches != "" {
		t.Errorf("refused worktree add created branch sub: %s", branches)
	}
	if entries, err := os.ReadDir(sharedSub); err != nil || len(entries) != 0 {
		t.Errorf("refused worktree add changed the real shared/sub directory: entries=%v err=%v", entries, err)
	}
}

func TestWorktreeAddChecksEveryNeighbourParentBeforeCreatingTree(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	kitPath := filepath.Join(base, "kit")
	libPath := filepath.Join(base, "lib")
	newWorktreeRepoAt(t, kitPath, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/kit\n\ngo 1.23\n",
	})
	newWorktreeRepoAt(t, libPath, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/lib\n\ngo 1.23\n",
	})
	project := newWorktreeRepoAt(t, filepath.Join(base, "work"), map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/projectA\n\ngo 1.23\n",
		"go.work":     "go 1.23\n\nuse (\n .\n ../kit/x\n ../lib/y\n)\n",
	})
	project.env = append(project.env, "XDG_CACHE_HOME="+cache)
	projectCatalog := filepath.Join(cache, "worktrees", "work")
	if err := os.MkdirAll(projectCatalog, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(kitPath, filepath.Join(projectCatalog, "kit")); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(base, "foreign-lib")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, filepath.Join(projectCatalog, "lib")); err != nil {
		t.Fatal(err)
	}

	out, code := project.graft("", "worktree", "add", "b2", "main")
	if code == 0 || !strings.Contains(out, "leads elsewhere") || !strings.Contains(out, filepath.Join(projectCatalog, "lib", "y")) {
		t.Fatalf("worktree add should reject the second foreign neighbour: exit %d\n%s", code, out)
	}
	if branches := project.git("branch", "--list", "b2"); branches != "" {
		t.Errorf("neighbour validation created branch b2: %s", branches)
	}
	if _, err := os.Lstat(filepath.Join(projectCatalog, "b2")); !os.IsNotExist(err) {
		t.Errorf("neighbour validation created worktree b2: %v", err)
	}
}

func TestWorktreeAddAllowsSymlinkedSharedCatalog(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	actualCatalog := filepath.Join(base, "external", "worktrees")
	if err := os.MkdirAll(actualCatalog, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actualCatalog, filepath.Join(cache, "worktrees")); err != nil {
		t.Fatal(err)
	}
	kitPath := filepath.Join(base, "projectA", "kit")
	writeFile(t, filepath.Join(kitPath, "go.mod"), "module example.com/kit\n\ngo 1.23\n")
	project := newWorktreeRepoAt(t, filepath.Join(base, "projectA", "work"), map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'test'}\n",
		"go.mod":      "module example.com/projectA\n\ngo 1.23\n",
		"go.work":     "go 1.23\n\nuse (\n .\n ../kit\n)\n",
	})
	project.env = append(project.env, "XDG_CACHE_HOME="+cache)
	out, code := project.graft("", "worktree", "add", "b1", "main")
	if code != 0 {
		t.Fatalf("worktree add with symlinked shared catalog: exit %d\n%s", code, out)
	}
	if target, err := os.Readlink(filepath.Join(actualCatalog, "work", "kit")); err != nil || target != kitPath {
		t.Errorf("neighbour link = %q, %v; want %q", target, err, kitPath)
	}
}

func newWorktreeRepoAt(t *testing.T, dir string, files map[string]string) *fixture {
	t.Helper()
	f := &fixture{t: t, base: filepath.Dir(dir), work: dir}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := f.exec(dir, "", "git", "init", "-q"); code != 0 {
		t.Fatalf("git init: exit %d\n%s", code, out)
	}
	for name, content := range files {
		f.write(name, content)
	}
	f.git("add", "-A")
	f.git("commit", "-qm", "chore: fixture")
	f.git("branch", "-M", "main")
	return f
}

func TestWorktreeFirstCommitRetrySetsUpstream(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\ngo_vet: {enabled: false, reason: the fixture has no packages}\n",
		"VERSION":     "1.0.0\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("worktree", "add", "w/retry")
	dir := filepath.Join(cache, "worktrees", "work", "w-retry")
	writeFile(t, filepath.Join(dir, "change.txt"), "first commit\n")
	hook := filepath.Join(f.remote("origin"), "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho rejected >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := f.exec(dir, "", graftBin, "commit", "-m", "feat: retry push")
	if code == 0 {
		t.Fatalf("first push unexpectedly succeeded:\n%s", out)
	}
	const retryPrefix = "retry with: git push --set-upstream origin HEAD"
	if !strings.Contains(out, retryPrefix) {
		t.Fatalf("push failure hint lacks set-upstream command:\n%s", out)
	}
	_, after, _ := strings.Cut(out, "retry with: ")
	retry := strings.TrimSpace(strings.SplitN(after, "\n", 2)[0])
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if _, code := f.exec(dir, "", "sh", "-c", retry); code != 0 {
		t.Fatalf("retry command failed:\n%s", out)
	}
	if got := f.git("config", "--get", "branch.w/retry.merge"); got != "refs/heads/w/retry" {
		t.Fatalf("retry branch merge = %q, want refs/heads/w/retry", got)
	}
}

func TestWorktreeAddExplicitTrunk(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
	})
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	// No remote, main and master both there, the main worktree on neither.
	f.git("branch", "master")
	f.git("switch", "-q", "-c", "feature/y")
	if out, code := f.graft("", "worktree", "add", "w/implicit"); code != 1 || !strings.Contains(out, "graft worktree add w/implicit <base>") || !strings.Contains(out, "graft worktree add --trunk <ref> w/implicit") {
		t.Fatalf("unknown trunk guidance: exit %d\n%s", code, out)
	}
	f.env = append(f.env, "XDG_CACHE_HOME="+t.TempDir())
	f.git("branch", "-D", "master")
	if out, code := f.graft("", "worktree", "add", "w/local"); code != 0 || !strings.Contains(out, "from main") {
		t.Fatalf("the local trunk: exit %d\n%s", code, out)
	}
	out, code := f.graft("", "worktree", "add", "--trunk", "main", "w/explicit")
	if code != 0 || !strings.Contains(out, "from main") {
		t.Fatalf("explicit trunk: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "worktree", "add", "--trunk", "main", "w/conflict", "main"); code != 2 || !strings.Contains(out, "--trunk") {
		t.Errorf("trunk and base: exit %d\n%s", code, out)
	}
}

func TestWorktreeAddBrokenGoWorkLeavesNoBranchOrTree(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
		"go.work":     "go 1.22\n\nuse (\n ../kit\n",
	})
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("chore: base")
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	dir := filepath.Join(cache, "worktrees", "work", "review-broken")
	if out, code := f.graft("", "worktree", "add", "review/broken", "main"); code == 0 || !strings.Contains(out, "go.work at") {
		t.Fatalf("broken go.work was accepted: exit %d\n%s", code, out)
	}
	if _, code := f.tryGit("show-ref", "--verify", "--quiet", "refs/heads/review/broken"); code == 0 {
		t.Error("worktree add left its new branch behind")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("worktree add left a directory at %s: %v", dir, err)
	}
	if got := strings.Count(f.git("worktree", "list", "--porcelain"), "worktree "); got != 1 {
		t.Errorf("worktree add left a registered worktree:\n%s", f.git("worktree", "list", "--porcelain"))
	}
}

// TestWorktreeSync: graft worktree sync puts the worktree's own commits on
// the fresh trunk and brings its uncommitted changes, untracked files too,
// back uncommitted, committing and pushing nothing; changes that conflict
// with the trunk keep their markers and stay in the stash.
func TestWorktreeSync(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
		"shared.txt":  "one\ntwo\nthree\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	wt := filepath.Join(f.base, "wt-sync")
	f.git("worktree", "add", "-q", "-b", "w/sync", wt, "main")
	writeFile(t, filepath.Join(wt, "own.txt"), "own\n")
	if out, code := f.exec(wt, "", graftBin, "commit", "-m", "feat: own work"); code != 0 {
		t.Fatalf("commit in the worktree: exit %d\n%s", code, out)
	}
	writeFile(t, filepath.Join(wt, "shared.txt"), "one\ntwo\nTHREE\n")
	writeFile(t, filepath.Join(wt, "notes.txt"), "notes\n")
	f.write("shared.txt", "ONE\ntwo\nthree\n")
	f.mustPlainCommit("feat: trunk moves")
	f.git("push", "-q", "origin", "HEAD")
	trunk := f.gitIn(f.work, "rev-parse", "HEAD")

	out, code := f.exec(wt, "", graftBin, "worktree", "sync")
	if code != 0 || !strings.Contains(out, "on origin/main (") {
		t.Fatalf("sync: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "nothing committed or pushed") {
		t.Errorf("sync without --push should say nothing was pushed:\n%s", out)
	}
	if got := f.gitIn(wt, "rev-parse", "HEAD~1"); got != trunk {
		t.Errorf("the own commit is on %s, want the trunk %s", got, trunk)
	}
	if got := f.gitIn(wt, "log", "-1", "--format=%s"); got != "feat: own work" {
		t.Errorf("HEAD is %q", got)
	}
	if got := f.gitIn(wt, "status", "--porcelain"); got != "M shared.txt\n?? notes.txt" && got != " M shared.txt\n?? notes.txt" {
		t.Errorf("status %q, want shared.txt changed and notes.txt untracked", got)
	}
	if data, _ := os.ReadFile(filepath.Join(wt, "shared.txt")); string(data) != "ONE\ntwo\nTHREE\n" {
		t.Errorf("shared.txt %q", data)
	}
	if got := f.gitIn(wt, "stash", "list"); got != "" {
		t.Errorf("stash left: %q", got)
	}
	if got := f.gitIn(wt, "ls-remote", "origin", "refs/heads/w/sync"); strings.HasPrefix(got, f.gitIn(wt, "rev-parse", "HEAD")) {
		t.Errorf("sync pushed the branch: %q", got)
	}

	f.write("shared.txt", "ONE\ntwo\nthree, trunk\n")
	f.mustPlainCommit("feat: trunk conflicts")
	f.git("push", "-q", "origin", "HEAD")
	out, code = f.exec(wt, "", graftBin, "worktree", "sync")
	if code == 0 || !strings.Contains(out, "the uncommitted changes conflict with") || !strings.Contains(out, "shared.txt") || strings.Contains(out, "worktree is as it was") {
		t.Errorf("a conflict: exit %d\n%s", code, out)
	}
	stashLines := strings.Split(f.gitIn(wt, "stash", "list", "--format=%H %gs"), "\n")
	var autostash string
	for _, line := range stashLines {
		sha, subject, ok := strings.Cut(line, " ")
		if ok && subject == "autostash" {
			autostash = sha
			break
		}
	}
	if autostash == "" || !strings.Contains(out, "autostash "+autostash+" is kept") {
		t.Errorf("the failure should name the retained autostash SHA %q:\n%s", autostash, out)
	}
	if strings.Contains(out, "newer") || strings.Contains(out, "go mod tidy") {
		t.Errorf("ordinary-file conflict received a Go version hint:\n%s", out)
	}
}

func TestWorktreeSyncAutostashGoModConflict(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
		"go.mod":      "module example.com/projectA\n\ngo 1.26\n\nrequire example.com/akit v1.8.0\n",
		"go.sum":      "example.com/akit v1.8.0 h1:base\n",
		"prior.txt":   "clean\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	wt := filepath.Join(f.base, "wt-sync-go-mod")
	f.git("worktree", "add", "-q", "-b", "w/go-mod", wt, "main")
	// A real pre-existing entry must survive the sync and not be mistaken for
	// its autostash.
	writeFile(t, filepath.Join(f.work, "prior.txt"), "dirty before sync\n")
	f.git("stash", "push", "-q", "-m", "pre-existing")
	priorStash := f.gitIn(f.work, "stash", "list", "--format=%H %gs")
	priorSHA, priorSubject, ok := strings.Cut(priorStash, " ")
	if !ok || !strings.HasSuffix(priorSubject, "pre-existing") || priorSHA == "" {
		t.Fatalf("pre-existing stash was not created: %q", priorStash)
	}
	writeFile(t, filepath.Join(f.work, "go.mod"), "module example.com/projectA\n\ngo 1.26\n\nrequire example.com/akit v1.10.0\n")
	writeFile(t, filepath.Join(f.work, "go.sum"), "example.com/akit v1.10.0 h1:trunk\n")
	f.mustPlainCommit("feat: trunk module version")
	f.git("push", "-q", "origin", "HEAD")
	writeFile(t, filepath.Join(wt, "go.mod"), "module example.com/projectA\n\ngo 1.26\n\nrequire example.com/akit v1.9.0\n")
	writeFile(t, filepath.Join(wt, "go.sum"), "example.com/akit v1.9.0 h1:worktree\n")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	rebased := filepath.Join(shimDir, "rebased")
	injected := filepath.Join(shimDir, "injected")
	shim := "#!/bin/sh\n" +
		"if [ \"$1\" = rebase ]; then\n \"$GRAFT_TEST_REAL_GIT\" \"$@\"; rc=$?; : > \"$GRAFT_TEST_REBASED\"; exit $rc\nfi\n" +
		"if [ \"$1\" = stash ] && [ \"$2\" = list ] && [ -e \"$GRAFT_TEST_REBASED\" ] && [ ! -e \"$GRAFT_TEST_INJECTED\" ]; then\n" +
		": > \"$GRAFT_TEST_INJECTED\"\nprintf 'concurrent stash change\\n' > \"$GRAFT_TEST_STASH_WORKTREE/prior.txt\"\n" +
		"\"$GRAFT_TEST_REAL_GIT\" -C \"$GRAFT_TEST_STASH_WORKTREE\" stash push -q -m concurrent\nfi\n" +
		"exec \"$GRAFT_TEST_REAL_GIT\" \"$@\"\n"
	writeFile(t, filepath.Join(shimDir, "git"), shim)
	if err := os.Chmod(filepath.Join(shimDir, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env,
		"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GRAFT_TEST_REAL_GIT="+realGit,
		"GRAFT_TEST_REBASED="+rebased,
		"GRAFT_TEST_INJECTED="+injected,
		"GRAFT_TEST_STASH_WORKTREE="+f.work,
	)

	before := f.gitIn(wt, "stash", "list", "--format=%H %gs")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync")
	if code == 0 || !strings.Contains(out, "go.mod") || !strings.Contains(out, "go.sum") || strings.Contains(out, "usage: require") || strings.Contains(out, "worktree is as it was") {
		t.Fatalf("go.mod conflict: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "example.com/akit") || !strings.Contains(out, "v1.9.0") || !strings.Contains(out, "v1.10.0") || !strings.Contains(out, "keep the newer v1.10.0") || !strings.Contains(out, "go mod tidy") {
		t.Errorf("go.mod conflict lacks the precise version hint:\n%s", out)
	}
	var sha string
	for line := range strings.SplitSeq(f.gitIn(wt, "stash", "list", "--format=%H %gs"), "\n") {
		item, subject, ok := strings.Cut(line, " ")
		if ok && subject == "autostash" && !strings.Contains(before, item) {
			sha = item
		}
	}
	if sha == "" || !strings.Contains(out, "autostash "+sha+" is kept") {
		t.Fatalf("sync did not report the new autostash SHA %q:\n%s", sha, out)
	}
	stashAfter := f.gitIn(wt, "stash", "list", "--format=%H %gs")
	if sha == priorSHA || !strings.Contains(stashAfter, priorSHA) || !strings.Contains(stashAfter, "pre-existing") {
		t.Fatalf("sync confused the pre-existing stash %s with autostash %s", priorSHA, sha)
	}
	stashTopLine, _, _ := strings.Cut(f.gitIn(wt, "stash", "list", "--format=%H %gs"), "\n")
	stashTop, stashTopSubject, ok := strings.Cut(stashTopLine, " ")
	if !ok || stashTop == sha || !strings.HasSuffix(stashTopSubject, "concurrent") {
		t.Fatalf("test did not place a foreign stash above autostash %s: %q", sha, stashTopSubject)
	}
	if !strings.Contains(out, `git stash drop "$(git stash list --format='%gd %H' | awk`) {
		t.Fatalf("sync did not explain how to drop the identified stash entry:\n%s", out)
	}
	writeFile(t, filepath.Join(wt, "go.mod"), "module example.com/projectA\n\ngo 1.26\n\nrequire example.com/akit v1.69.6\n")
	writeFile(t, filepath.Join(wt, "go.sum"), "example.com/akit v1.69.6 h1:trunk\n")
	f.gitIn(wt, "add", "go.mod", "go.sum")
	dropCommand := `git stash drop "$(git stash list --format='%gd %H' | awk '$2 == "` + sha + `" {print $1; exit}')"`
	if drop, dropCode := f.exec(wt, "", "sh", "-c", dropCommand); dropCode != 0 || !strings.Contains(drop, "Dropped") {
		t.Fatalf("drop by looking up the reported SHA: exit %d\n%s", dropCode, drop)
	}
	if remaining := f.gitIn(wt, "stash", "list", "--format=%H %gs"); !strings.Contains(remaining, priorSHA) || !strings.Contains(remaining, "pre-existing") || !strings.Contains(remaining, stashTop) || !strings.Contains(remaining, "concurrent") {
		t.Fatalf("dropping autostash removed another stash entry: %s", remaining)
	}
}

func TestWorktreeSyncAutostashGoModAndTextConflictHasNoVersionHint(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
		"go.mod":      "module example.com/projectA\n\ngo 1.26\n\nrequire example.com/akit v1.8.0\n",
		"go.sum":      "example.com/akit v1.8.0 h1:base\n",
		"shared.txt":  "base\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	wt := filepath.Join(f.base, "wt-sync-go-mod-and-text")
	f.git("worktree", "add", "-q", "-b", "w/go-mod-and-text", wt, "main")
	writeFile(t, filepath.Join(f.work, "go.mod"), "module example.com/projectA\n\ngo 1.26\n\nrequire example.com/akit v1.10.0\n")
	writeFile(t, filepath.Join(f.work, "go.sum"), "example.com/akit v1.10.0 h1:trunk\n")
	writeFile(t, filepath.Join(f.work, "shared.txt"), "trunk\n")
	f.mustPlainCommit("feat: trunk changes")
	f.git("push", "-q", "origin", "HEAD")
	writeFile(t, filepath.Join(wt, "go.mod"), "module example.com/projectA\n\ngo 1.26\n\nrequire example.com/akit v1.9.0\n")
	writeFile(t, filepath.Join(wt, "go.sum"), "example.com/akit v1.9.0 h1:worktree\n")
	writeFile(t, filepath.Join(wt, "shared.txt"), "worktree\n")

	out, code := f.exec(wt, "", graftBin, "worktree", "sync")
	if code == 0 || !strings.Contains(out, "go.mod") || !strings.Contains(out, "go.sum") || !strings.Contains(out, "shared.txt") {
		t.Fatalf("go.mod, go.sum and shared.txt conflict: exit %d\n%s", code, out)
	}
	if strings.Contains(out, "keep the newer") || strings.Contains(out, "go mod tidy") {
		t.Errorf("mixed conflict received a Go version hint:\n%s", out)
	}
}

func worktreeSyncPushFixture(t *testing.T, setUpstream bool) (*fixture, string) {
	t.Helper()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	wt := filepath.Join(f.base, "wt-sync-push")
	f.git("worktree", "add", "-q", "-b", "feature", wt, "main")
	writeFile(t, filepath.Join(wt, "own.txt"), "own\n")
	if out, code := f.exec(wt, "", "git", "add", "-A"); code != 0 {
		t.Fatalf("stage branch commit: exit %d\n%s", code, out)
	}
	if out, code := f.exec(wt, "", "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feat: own work"); code != 0 {
		t.Fatalf("create branch commit: exit %d\n%s", code, out)
	}
	if setUpstream {
		if out, code := f.exec(wt, "", "git", "push", "-q", "-u", "origin", "HEAD"); code != 0 {
			t.Fatalf("publish branch: exit %d\n%s", code, out)
		}
	}
	return f, wt
}

func advanceWorktreeSyncTrunk(t *testing.T, f *fixture) string {
	t.Helper()
	f.write("trunk.txt", "trunk\n")
	f.mustPlainCommit("feat: trunk moves")
	f.git("push", "-q", "origin", "HEAD")
	return f.git("rev-parse", "HEAD")
}

func TestWorktreeSyncPushRebasesAndPushesBranch(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	trunk := advanceWorktreeSyncTrunk(t, f)
	mainBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code != 0 || !strings.Contains(out, "force-with-lease") {
		t.Fatalf("sync --push: exit %d\n%s", code, out)
	}
	head := f.gitIn(wt, "rev-parse", "HEAD")
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != head {
		t.Errorf("remote feature = %s, want local HEAD %s", got, head)
	}
	if got := f.gitIn(wt, "rev-parse", "HEAD^"); got != trunk {
		t.Errorf("HEAD^ = %s, want the new trunk %s", got, trunk)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != mainBefore || got != trunk {
		t.Errorf("remote main = %s, want unchanged trunk %s", got, mainBefore)
	}
}

func TestWorktreeSyncPushLeaseRejectsConcurrentPush(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	rival := filepath.Join(f.base, "rival")
	if out, code := f.exec(f.base, "", "git", "clone", "-q", "--branch", "feature", f.remote("origin"), rival); code != 0 {
		t.Fatalf("clone rival: exit %d\n%s", code, out)
	}
	writeFile(t, filepath.Join(rival, "rival.txt"), "rival\n")
	if out, code := f.exec(rival, "", "git", "add", "-A"); code != 0 {
		t.Fatalf("stage rival commit: exit %d\n%s", code, out)
	}
	if out, code := f.exec(rival, "", "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feat: rival work"); code != 0 {
		t.Fatalf("create rival commit: exit %d\n%s", code, out)
	}
	rivalHead := f.gitIn(rival, "rev-parse", "HEAD")
	trunk := advanceWorktreeSyncTrunk(t, f)
	mainBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	marker := filepath.Join(shimDir, "pushed-rival")
	shim := "#!/bin/sh\nif [ \"$1\" = push ] && [ ! -e \"$GRAFT_TEST_PUSH_MARKER\" ]; then\n : > \"$GRAFT_TEST_PUSH_MARKER\"\n \"$GRAFT_TEST_REAL_GIT\" -C \"$GRAFT_TEST_RIVAL\" push -q origin HEAD:refs/heads/feature || exit\nfi\nexec \"$GRAFT_TEST_REAL_GIT\" \"$@\"\n"
	writeFile(t, filepath.Join(shimDir, "git"), shim)
	if err := os.Chmod(filepath.Join(shimDir, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env,
		"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GRAFT_TEST_PUSH_MARKER="+marker,
		"GRAFT_TEST_REAL_GIT="+realGit,
		"GRAFT_TEST_RIVAL="+rival,
	)
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code == 0 || !strings.Contains(out, "force-with-lease") {
		t.Fatalf("sync should fail its lease: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("git shim did not publish the rival commit: %v", err)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != rivalHead {
		t.Errorf("remote feature = %s, want rival commit %s", got, rivalHead)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != mainBefore || got != trunk {
		t.Errorf("remote main = %s, want unchanged trunk %s", got, mainBefore)
	}
	if got := f.gitIn(wt, "rev-parse", "HEAD^"); got != trunk {
		t.Errorf("rebased HEAD^ = %s, want trunk %s", got, trunk)
	}
}

func TestWorktreeSyncPushRejectsUnincludedFetchedCommits(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	rival := filepath.Join(f.base, "rival")
	if out, code := f.exec(f.base, "", "git", "clone", "-q", "--branch", "feature", f.remote("origin"), rival); code != 0 {
		t.Fatalf("clone rival: exit %d\n%s", code, out)
	}
	writeFile(t, filepath.Join(rival, "rival.txt"), "rival\n")
	if out, code := f.exec(rival, "", "git", "add", "-A"); code != 0 {
		t.Fatalf("stage rival commit: exit %d\n%s", code, out)
	}
	if out, code := f.exec(rival, "", "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feat: rival work"); code != 0 {
		t.Fatalf("create rival commit: exit %d\n%s", code, out)
	}
	rivalHead := f.gitIn(rival, "rev-parse", "HEAD")
	rivalShort := f.gitIn(rival, "rev-parse", "--short", "HEAD")
	if out, code := f.exec(rival, "", "git", "push", "-q", "origin", "HEAD:refs/heads/feature"); code != 0 {
		t.Fatalf("publish rival commit: exit %d\n%s", code, out)
	}
	advanceWorktreeSyncTrunk(t, f)
	localBefore := f.gitIn(wt, "rev-parse", "HEAD")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code == 0 || !strings.Contains(out, rivalShort) || strings.Contains(out, rivalHead) || !strings.Contains(out, "git rebase") || !strings.Contains(out, "sync --push") {
		t.Fatalf("sync should identify the fetched rival commit with a short SHA and refuse before rebase: exit %d\n%s", code, out)
	}
	if got := f.gitIn(wt, "rev-parse", "HEAD"); got != localBefore {
		t.Errorf("HEAD changed before refusal: got %s, want %s", got, localBefore)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != rivalHead {
		t.Errorf("remote feature = %s, want rival commit %s", got, rivalHead)
	}

	// The tracking ref now contains the rival tip; a repeated invocation must
	// still refuse to overwrite it after the pre-fetch lease moves.
	out, code = f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code == 0 {
		t.Fatalf("repeated sync unexpectedly pushed over the rival commit:\n%s", out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != rivalHead {
		t.Errorf("repeated sync changed remote feature: got %s, want rival commit %s", got, rivalHead)
	}
}

func TestWorktreeSyncPushLeaseUsesValueBeforeFetch(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	leaseBefore := f.gitIn(wt, "rev-parse", "refs/remotes/origin/feature")
	rival := filepath.Join(f.base, "rival")
	if out, code := f.exec(f.base, "", "git", "clone", "-q", "--branch", "feature", f.remote("origin"), rival); code != 0 {
		t.Fatalf("clone rival: exit %d\n%s", code, out)
	}
	writeFile(t, filepath.Join(rival, "rival.txt"), "rival\n")
	f.run(rival, "git", "add", "-A")
	f.run(rival, "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feat: rival work")
	rivalHead := f.gitIn(rival, "rev-parse", "HEAD")
	f.run(rival, "git", "push", "-q", "origin", "HEAD:refs/heads/feature")
	// Bring the rival commit into the local branch without moving its tracking
	// ref. Fetch inside sync will then see it, while the lease remains stale.
	f.run(wt, "git", "fetch", "-q", f.remote("origin"), "refs/heads/feature:refs/tmp/rival")
	f.run(wt, "git", "merge", "--ff-only", "refs/tmp/rival")
	if got := f.gitIn(wt, "rev-parse", "refs/remotes/origin/feature"); got != leaseBefore {
		t.Fatalf("setup moved tracking ref: got %s, want %s", got, leaseBefore)
	}
	advanceWorktreeSyncTrunk(t, f)
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code == 0 || !strings.Contains(out, "force-with-lease") {
		t.Fatalf("sync should retain the pre-fetch lease: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != rivalHead {
		t.Errorf("remote feature = %s, want rival commit %s", got, rivalHead)
	}
}

func TestWorktreeSyncPushDoesNotPushAfterRebaseConflict(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	remoteBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature")
	f.write("own.txt", "trunk\n")
	f.mustPlainCommit("feat: trunk conflicts")
	f.git("push", "-q", "origin", "HEAD")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code == 0 || !strings.Contains(out, "conflicts") {
		t.Fatalf("sync --push should fail the rebase conflict: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != remoteBefore {
		t.Errorf("remote feature changed after rebase failure: got %s, want %s", got, remoteBefore)
	}
}

func TestWorktreeSyncPushNeedsUpstream(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, false)
	mainBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code == 0 || !strings.Contains(out, "git push -u origin feature") {
		t.Fatalf("sync without upstream: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Errorf("remote main changed: got %s, want %s", got, mainBefore)
	}
	if got, code := f.exec(wt, "", "git", "show-ref", "--verify", "refs/remotes/origin/feature"); code == 0 {
		t.Errorf("sync pushed without an upstream: %s", got)
	}
}

func TestWorktreeSyncPushRequiresSameUpstreamBranch(t *testing.T) {
	t.Parallel()
	for _, hasRemoteHead := range []bool{true, false} {
		name := "remote HEAD present"
		if !hasRemoteHead {
			name = "remote HEAD absent"
		}
		t.Run(name, func(t *testing.T) {
			f, wt := worktreeSyncPushFixture(t, true)
			if !hasRemoteHead {
				f.run(wt, "git", "remote", "set-head", "origin", "-d")
			}
			f.run(wt, "git", "branch", "--set-upstream-to=origin/main", "feature")
			branchBefore := f.gitIn(wt, "rev-parse", "HEAD")
			mainBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
			out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
			if code == 0 || !strings.Contains(out, "the upstream of feature is origin/main, not origin/feature") || !strings.Contains(out, "git push -u origin feature") {
				t.Fatalf("sync with a differently named upstream: exit %d\n%s", code, out)
			}
			if got := f.gitIn(wt, "rev-parse", "HEAD"); got != branchBefore {
				t.Errorf("HEAD changed before refusal: got %s, want %s", got, branchBefore)
			}
			if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != mainBefore {
				t.Errorf("remote main changed: got %s, want %s", got, mainBefore)
			}
		})
	}
}

func TestWorktreeSyncPushRejectsLocalUpstream(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	f.run(wt, "git", "config", "branch.feature.remote", ".")
	f.run(wt, "git", "config", "branch.feature.merge", "refs/heads/feature")
	mainBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code == 0 || !strings.Contains(out, "the upstream of feature is ./feature") || !strings.Contains(out, "git push -u origin feature") {
		t.Fatalf("sync with a local upstream: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Errorf("remote main changed: got %s, want %s", got, mainBefore)
	}
}

func worktreeSyncSlashRemoteFixture(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	f.addRemote("team/up", f.remote("origin"))
	f.run(f.work, "git", "fetch", "-q", "team/up")
	wt := filepath.Join(f.base, "wt-work")
	f.git("worktree", "add", "-q", "-b", "work", wt, "main")
	writeFile(t, filepath.Join(wt, "own.txt"), "own\n")
	f.run(wt, "git", "add", "-A")
	f.run(wt, "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feat: own work")
	f.run(wt, "git", "push", "-q", "-u", "team/up", "HEAD:work")
	return f, wt
}

func TestWorktreeSyncPushSupportsRemoteNameWithSlash(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncSlashRemoteFixture(t)
	f.write("trunk.txt", "trunk\n")
	f.mustPlainCommit("feat: trunk moves")
	trunk := f.git("rev-parse", "HEAD")
	f.git("push", "-q", "origin", "HEAD")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push", "--trunk", "origin/main")
	if code != 0 || !strings.Contains(out, "pushed to team/up/work") {
		t.Fatalf("sync --push to slash-named remote: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/work"); got != f.gitIn(wt, "rev-parse", "HEAD") {
		t.Errorf("remote work = %s, want local HEAD", got)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != trunk {
		t.Errorf("remote main = %s, want %s", got, trunk)
	}
}

func TestWorktreeSyncPushRejectsDifferentBranchOnSlashRemote(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncSlashRemoteFixture(t)
	f.run(wt, "git", "branch", "--set-upstream-to=team/up/main", "work")
	mainBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push", "--trunk", "origin/main")
	if code == 0 || !strings.Contains(out, "the upstream of work is team/up/main, not team/up/work") || !strings.Contains(out, "git push -u team/up work") {
		t.Fatalf("sync with different branch on slash-named remote: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Errorf("remote main changed: got %s, want %s", got, mainBefore)
	}
}

func TestWorktreeSyncPushRefusesLocalTrunkBranch(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	f.addRemote("mirror", f.remote("origin"))
	f.run(f.work, "git", "config", "remote.mirror.followRemoteHEAD", "never")
	f.run(f.work, "git", "fetch", "-q", "mirror")
	f.run(f.work, "git", "remote", "set-head", "mirror", "-d")
	f.run(f.work, "git", "branch", "--set-upstream-to=mirror/main", "main")
	mainBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	out, code := f.graft("", "worktree", "sync", "--push", "--trunk", "origin/main")
	if code == 0 || !strings.Contains(out, "trunk branch") {
		t.Fatalf("sync from local trunk branch: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Errorf("remote main changed: got %s, want %s", got, mainBefore)
	}
}

func TestWorktreeSyncPushRefusesRemoteDefaultBranch(t *testing.T) {
	t.Parallel()
	f, _ := worktreeSyncPushFixture(t, true)
	f.git("push", "-q", "origin", "HEAD:develop")
	f.run(f.work, "git", "fetch", "-q", "origin")
	mainBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	out, code := f.graft("", "worktree", "sync", "--push", "--trunk", "origin/develop")
	if code == 0 || !strings.Contains(out, "remote origin default branch") {
		t.Fatalf("sync targeting the known remote default branch: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Errorf("remote main changed: got %s, want %s", got, mainBefore)
	}
}

func TestWorktreeSyncPushRequiresBranchTrunkBeforeFetch(t *testing.T) {
	t.Parallel()
	for _, useTag := range []bool{true, false} {
		name := "tag"
		if !useTag {
			name = "commit ID"
		}
		t.Run(name, func(t *testing.T) {
			f, wt := worktreeSyncPushFixture(t, true)
			trunkSHA := f.gitIn(wt, "rev-parse", "refs/remotes/origin/main")
			if useTag {
				f.run(wt, "git", "tag", "v1", trunkSHA)
			}
			advanceWorktreeSyncTrunk(t, f)
			trackingBefore := f.gitIn(wt, "rev-parse", "refs/remotes/origin/main")
			branchBefore := f.gitIn(wt, "rev-parse", "HEAD")
			remoteBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature")
			trunk := trunkSHA
			if useTag {
				trunk = "v1"
			}
			out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push", "--trunk", trunk)
			if code == 0 || !strings.Contains(out, "--push needs the trunk to be a branch (got "+trunk+")") || !strings.Contains(out, "graft compares the worktree branch with it") {
				t.Fatalf("sync with %s trunk: exit %d\n%s", name, code, out)
			}
			if got := f.gitIn(wt, "rev-parse", "refs/remotes/origin/main"); got != trackingBefore {
				t.Errorf("fetch happened before trunk validation: tracking main = %s, want %s", got, trackingBefore)
			}
			if got := f.gitIn(wt, "rev-parse", "HEAD"); got != branchBefore {
				t.Errorf("HEAD changed before trunk refusal: got %s, want %s", got, branchBefore)
			}
			if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != remoteBefore {
				t.Errorf("remote feature changed: got %s, want %s", got, remoteBefore)
			}
		})
	}
}

func TestWorktreeSyncWithoutPushStillAcceptsTrunkTag(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	f.run(wt, "git", "tag", "v1", "refs/remotes/origin/main")
	advanceWorktreeSyncTrunk(t, f)
	remoteBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--trunk", "v1")
	if code != 0 || !strings.Contains(out, "nothing committed or pushed") {
		t.Fatalf("sync without push and trunk tag: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != remoteBefore {
		t.Errorf("remote feature changed: got %s, want %s", got, remoteBefore)
	}
}

func TestWorktreeSyncPushUsesServerDefaultBranch(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	f.git("push", "-q", "origin", "HEAD:develop")
	f.run(f.work, "git", "fetch", "-q", "origin")
	f.git("remote", "set-head", "origin", "develop")
	localHead := f.gitIn(f.work, "symbolic-ref", "refs/remotes/origin/HEAD")
	serverHead := f.gitIn(f.remote("origin"), "symbolic-ref", "HEAD")
	if localHead != "refs/remotes/origin/develop" || serverHead != "refs/heads/main" {
		t.Fatalf("setup got local HEAD %s and server HEAD %s", localHead, serverHead)
	}
	mainBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	branchBefore := f.gitIn(f.work, "rev-parse", "HEAD")
	out, code := f.graft("", "worktree", "sync", "--push")
	if code == 0 || !strings.Contains(out, "remote origin default branch") {
		t.Fatalf("sync with stale origin/HEAD: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.work, "rev-parse", "HEAD"); got != branchBefore {
		t.Errorf("HEAD changed before refusal: got %s, want %s", got, branchBefore)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Errorf("remote main changed: got %s, want %s", got, mainBefore)
	}
}

func TestWorktreeSyncPushRefusesNonBranchServerHead(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	f.run(wt, "git", "tag", "v1", "refs/remotes/origin/main")
	f.run(wt, "git", "push", "-q", "origin", "refs/tags/v1")
	f.run(f.remote("origin"), "git", "symbolic-ref", "HEAD", "refs/tags/v1")
	remoteBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push", "--trunk", "origin/main")
	if code == 0 || !strings.Contains(out, "remote origin HEAD points to refs/tags/v1, not a branch") {
		t.Fatalf("sync when server HEAD names a tag: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != remoteBefore {
		t.Errorf("remote feature changed: got %s, want %s", got, remoteBefore)
	}
}

// TestWorktreeSyncPushRefusesUnbornServerHead: a server whose HEAD names a
// branch it does not have (git init --bare gives master to a main project)
// advertises no default branch, so --push cannot tell it from the worktree
// branch and refuses.
func TestWorktreeSyncPushRefusesUnbornServerHead(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	f.run(f.remote("origin"), "git", "symbolic-ref", "HEAD", "refs/heads/nosuch")
	remoteBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push", "--trunk", "origin/main")
	if code == 0 || !strings.Contains(out, "remote origin does not advertise a branch for HEAD") {
		t.Fatalf("sync when server HEAD is unborn: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != remoteBefore {
		t.Errorf("remote feature changed: got %s, want %s", got, remoteBefore)
	}
}

func TestWorktreeSyncPushRefusesWhenServerHeadCannotBeRead(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	remoteBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	writeFile(t, filepath.Join(shimDir, "git"), "#!/bin/sh\nif [ \"$1\" = ls-remote ]; then echo 'simulated lookup failure' >&2; exit 2; fi\nexec \"$GRAFT_TEST_REAL_GIT\" \"$@\"\n")
	if err := os.Chmod(filepath.Join(shimDir, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env,
		"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GRAFT_TEST_REAL_GIT="+realGit,
	)
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push", "--trunk", "origin/main")
	if code == 0 || !strings.Contains(out, "git ls-remote --symref origin HEAD failed") {
		t.Fatalf("sync when server HEAD lookup fails: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != remoteBefore {
		t.Errorf("remote feature changed: got %s, want %s", got, remoteBefore)
	}
}

func TestWorktreeSyncPushUsesFullBranchNameWithMatchingTag(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	f.git("push", "-q", "origin", "HEAD:refs/heads/x", "HEAD:refs/heads/heads/x")
	f.run(f.work, "git", "fetch", "-q", "origin")
	f.git("tag", "x", "refs/remotes/origin/main")
	wt := filepath.Join(f.base, "wt-x")
	f.git("worktree", "add", "-q", "-b", "x", wt, "refs/remotes/origin/x")
	writeFile(t, filepath.Join(wt, "own.txt"), "own\n")
	f.run(wt, "git", "add", "-A")
	f.run(wt, "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feat: own x")
	f.run(wt, "git", "push", "-q", "-u", "origin", "HEAD:refs/heads/x")
	advanceWorktreeSyncTrunk(t, f)
	headsBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/heads/x")
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push", "--trunk", "origin/main")
	if code != 0 || !strings.Contains(out, "pushed to origin/x") {
		t.Fatalf("sync --push with matching branch and tag: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/x"); got != f.gitIn(wt, "rev-parse", "HEAD") {
		t.Errorf("origin/x = %s, want local HEAD", got)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/heads/x"); got != headsBefore {
		t.Errorf("origin/heads/x changed: got %s, want %s", got, headsBefore)
	}
}

func TestWorktreeSyncPushNeedsExistingTrackingRef(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, false)
	f.run(wt, "git", "config", "branch.feature.remote", "origin")
	f.run(wt, "git", "config", "branch.feature.merge", "refs/heads/feature")
	if got, code := f.exec(wt, "", "git", "show-ref", "--verify", "refs/remotes/origin/feature"); code == 0 {
		t.Fatalf("test setup unexpectedly has an upstream tracking ref: %s", got)
	}
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code == 0 || !strings.Contains(out, "unavailable before fetch") {
		t.Fatalf("sync without a pre-fetch tracking ref: exit %d\n%s", code, out)
	}
	if got, code := f.exec(wt, "", "git", "show-ref", "--verify", "refs/remotes/origin/feature"); code == 0 {
		t.Errorf("graft fetched before refusing missing tracking ref: %s", got)
	}
}

func TestWorktreeSyncPushAllowsUpstreamFromReflog(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	remoteBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature")
	advanceWorktreeSyncTrunk(t, f)
	if out, code := f.exec(wt, "", graftBin, "worktree", "sync"); code != 0 {
		t.Fatalf("sync before push: exit %d\n%s", code, out)
	}
	if got := f.gitIn(wt, "rev-parse", "HEAD"); got == remoteBefore {
		t.Fatalf("sync did not rewrite the branch tip %s", got)
	}
	if got := f.gitIn(wt, "reflog", "show", "--format=%H", "refs/heads/feature"); !strings.Contains(got, remoteBefore) {
		t.Fatalf("old upstream tip %s is not in the branch reflog:\n%s", remoteBefore, got)
	}
	out, code := f.exec(wt, "", graftBin, "worktree", "sync", "--push")
	if code != 0 {
		t.Fatalf("sync --push with upstream tip in reflog: exit %d\n%s", code, out)
	}
	if got, want := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"), f.gitIn(wt, "rev-parse", "HEAD"); got != want {
		t.Errorf("remote feature = %s, want local HEAD %s", got, want)
	}
}

func TestWorktreeSyncWithoutPushLeavesRemoteBranch(t *testing.T) {
	t.Parallel()
	f, wt := worktreeSyncPushFixture(t, true)
	branchBefore := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature")
	advanceWorktreeSyncTrunk(t, f)
	out, code := f.exec(wt, "", graftBin, "worktree", "sync")
	if code != 0 || !strings.Contains(out, "nothing committed or pushed") {
		t.Fatalf("sync without --push: exit %d\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/feature"); got != branchBefore {
		t.Errorf("remote feature changed: got %s, want %s", got, branchBefore)
	}
}

// TestWorktreeAddCopiesAndSetsUp: worktree.copy brings the main worktree's
// untracked local files into a new worktree with their permissions, and
// worktree.setup runs there after, so the gate finds what the main worktree
// has; a file missing in the main worktree, or one the checkout has, fails.
func TestWorktreeAddCopiesAndSetsUp(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nworktree:\n  copy: [.env, conf/local.yaml]\n  setup: [generate]\n" +
			"tasks:\n  generate:\n    run: [" + helperStep("touch", "generated.txt") + "]\n",
		".gitignore": ".env\nconf/\ngenerated.txt\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	writeFile(t, filepath.Join(f.work, ".env"), "SECRET=local\n")
	if err := os.Chmod(filepath.Join(f.work, ".env"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.work, "conf", "local.yaml"), "a: 1\n")
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)

	out := f.mustGraft("worktree", "add", "w/ready")
	dir := filepath.Join(cache, "worktrees", "work", "w-ready")
	if !strings.Contains(out, "copied .env from "+f.work) || !strings.Contains(out, "setup: generate") {
		t.Errorf("add:\n%s", out)
	}
	if got := readFile(t, filepath.Join(dir, ".env")); got != "SECRET=local\n" {
		t.Errorf(".env = %q", got)
	}
	if info, err := os.Stat(filepath.Join(dir, ".env")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf(".env: %v %v", info, err)
	}
	if got := readFile(t, filepath.Join(dir, "conf", "local.yaml")); got != "a: 1\n" {
		t.Errorf("conf/local.yaml = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "generated.txt")); err != nil {
		t.Errorf("setup did not run in the worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.work, "generated.txt")); err == nil {
		t.Error("setup ran in the main worktree")
	}

	if err := os.Remove(filepath.Join(f.work, "conf", "local.yaml")); err != nil {
		t.Fatal(err)
	}
	if out, code := f.graft("", "worktree", "add", "w/missing"); code == 0 || !strings.Contains(out, "worktree.copy conf/local.yaml: not in the main worktree "+f.work) {
		t.Errorf("a missing file: exit %d\n%s", code, out)
	}
	writeFile(t, filepath.Join(f.work, ".graft.yaml"), "schema: 1\nversion: {mode: none}\nworktree:\n  copy: [.gitignore]\n")
	f.mustPlainCommit("chore: copy a tracked file")
	if out, code := f.graft("", "worktree", "add", "w/tracked", "main"); code == 0 || !strings.Contains(out, "worktree.copy .gitignore: the checkout has it") {
		t.Errorf("a tracked file: exit %d\n%s", code, out)
	}
}

func TestWorktreeAddCopiesDirectoryAndCleanChecksItsFiles(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nworktree:\n  copy: [data/]\n",
		".gitignore":  "data/\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	writeFile(t, filepath.Join(f.work, "data", "a"), "a\n")
	writeFile(t, filepath.Join(f.work, "data", "sub", "b"), "b\n")
	if err := os.Chmod(filepath.Join(f.work, "data", "sub", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(f.work, "data", "l")); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("worktree", "add", "copydirs")
	worktree := filepath.Join(cache, "worktrees", "work", "copydirs")
	for _, name := range []string{"data/a", "data/sub/b"} {
		if got := readFile(t, filepath.Join(worktree, name)); got != string(filepath.Base(name)[0])+"\n" {
			t.Errorf("%s = %q", name, got)
		}
	}
	if info, err := os.Stat(filepath.Join(worktree, "data/sub/b")); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("copied mode = %v, error %v", info, err)
	}
	if target, err := os.Readlink(filepath.Join(worktree, "data/l")); err != nil || target != "a" {
		t.Errorf("copied symlink = %q, error %v", target, err)
	}
	clean := f.mustGraft("worktree", "clean", "--min-age", "0s")
	if !strings.Contains(clean, "would remove "+worktree+" (copydirs): clean, in origin/main") {
		t.Errorf("matching copied directory was not clean:\n%s", clean)
	}
	writeFile(t, filepath.Join(worktree, "data", "sub", "b"), "changed\n")
	clean = f.mustGraft("worktree", "clean", "--min-age", "0s")
	if !strings.Contains(clean, "check     "+worktree+" (copydirs): clean, in origin/main, but ignored data would go with it: data/ (1 file, ") {
		t.Errorf("changed copied file was not treated as tree data:\n%s", clean)
	}
}

func TestWorktreeAddRemovesPartialDirectoryCopyOnSpecialFile(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nworktree:\n  copy: [data/]\n",
		".gitignore":  "data/\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	f.git("remote", "set-head", "origin", "main")
	writeFile(t, filepath.Join(f.work, "data", "a"), "copied before the fifo\n")
	if err := os.MkdirAll(filepath.Join(f.work, "data", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(f.work, "data", "sub", "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	out, code := f.graft("", "worktree", "add", "fifo-copy")
	if code == 0 || !strings.Contains(out, pipe+" is a special file") {
		t.Fatalf("copying special file: exit %d\n%s", code, out)
	}
	partial := filepath.Join(cache, "worktrees", "work", "fifo-copy", "data")
	if _, err := os.Lstat(partial); !os.IsNotExist(err) {
		t.Errorf("partial directory copy remains at %s: %v", partial, err)
	}
}

// TestWorktreeCleanNoRemote: without a remote the trunk is a local branch:
// main or master when only one is there, else the branch of the main
// worktree; both there with the main worktree on another branch is
// ambiguous and asks for --trunk.
func TestWorktreeCleanNoRemote(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, base, other, on, want string
	}{
		{"main only", "main", "", "feature/x", "removed   branch b/done: in main"},
		{"master only", "master", "", "feature/x", "removed   branch b/done: in master"},
		{"neither", "trunk", "", "trunk", "removed   branch b/done: in trunk"},
		{"both, on master", "master", "main", "master", "removed   branch b/done: in master"},
		{"both, on a feature", "main", "master", "feature/x", "no remote, and the trunk is ambiguous: both main and master are there and the main worktree is on feature/x: pass --trunk <branch>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRepo(t, map[string]string{
				".graft.yaml": "schema: 1\nversion: {mode: file}\n",
				"VERSION":     "1.0.0\n",
			})
			f.git("checkout", "-q", "-b", tc.base)
			f.write("VERSION", "1.0.1\n")
			f.mustPlainCommit("feat: base")
			if tc.other != "" {
				f.git("branch", tc.other)
			}
			f.git("branch", "b/done")
			if tc.on != tc.base {
				f.git("switch", "-q", "-c", tc.on)
			}
			out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
			if !strings.Contains(out, tc.want) {
				t.Errorf("exit %d:\n%s\nwant %q", code, out, tc.want)
			}
		})
	}
}

// TestWorktreeCleanTrunkByUpstream: with several remotes and no
// deploy.remote, the trunk is the HEAD branch of the remote the local branch
// of that name tracks; none tracked, a branch tracking another branch of the
// remote, or branches tracking the HEADs of two remotes is ambiguous.
func TestWorktreeCleanTrunkByUpstream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(f *fixture)
		want  string
	}{
		{"main tracks the second remote", func(f *fixture) {
			f.git("branch", "-q", "--set-upstream-to", "origin/main", "main")
		}, "removed   branch b/done: in origin/main"},
		{"no upstream", func(*fixture) {},
			"remotes mirror, origin and no deploy.remote, and no local branch tracks a remote's HEAD branch (mirror/main, origin/main)"},
		{"upstream not the remote's HEAD", func(f *fixture) {
			f.git("push", "-q", "mirror", "main:dev")
			f.git("fetch", "-q", "mirror")
			f.git("branch", "-q", "--set-upstream-to", "mirror/dev", "main")
		}, "no local branch tracks a remote's HEAD branch (mirror/main, origin/main)"},
		{"two remotes' HEADs tracked", func(f *fixture) {
			f.git("push", "-q", "origin", "main:dev")
			f.git("fetch", "-q", "origin")
			f.git("remote", "set-head", "origin", "dev")
			f.git("branch", "-q", "--set-upstream-to", "mirror/main", "main")
			f.git("branch", "-q", "--track", "dev", "origin/dev")
		}, "local branches track the HEAD branches of several (mirror/main, origin/dev)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRepo(t, map[string]string{
				".graft.yaml": "schema: 1\nversion: {mode: file}\n",
				"VERSION":     "1.0.0\n",
			}, "mirror", "origin")
			f.git("checkout", "-q", "-b", "main")
			f.write("VERSION", "1.0.1\n")
			f.mustPlainCommit("feat: base")
			for _, r := range []string{"mirror", "origin"} {
				f.git("push", "-q", r, "main")
				f.git("fetch", "-q", r)
				f.git("remote", "set-head", r, "main")
			}
			f.git("branch", "b/done")
			tc.setup(f)
			out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
			if !strings.Contains(out, tc.want) {
				t.Errorf("exit %d:\n%s\nwant %q", code, out, tc.want)
			}
		})
	}
}

type cancelAfterCleanSummary struct {
	cancel context.CancelFunc
	output strings.Builder
}

func (w *cancelAfterCleanSummary) Write(p []byte) (int, error) {
	n, err := w.output.Write(p)
	if strings.Contains(w.output.String(), "dry run: graft worktree clean") {
		w.cancel()
	}
	return n, err
}

func TestWorktreeCleanCanceledBetweenRepositories(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	roots := make([]string, 3)
	for i, name := range []string{"projectA", "projectB", "projectC"} {
		f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: file}\n", "VERSION": "1.0.0\n"})
		dest := filepath.Join(parent, name)
		if err := os.Rename(f.work, dest); err != nil {
			t.Fatal(err)
		}
		f.work = dest
		f.git("checkout", "-q", "-b", "main")
		f.mustPlainCommit("feat: base")
		roots[i] = dest
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdout := &cancelAfterCleanSummary{cancel: cancel}
	var stderr strings.Builder
	a := &app.App{Dir: roots[0], Stdout: stdout, Stderr: &stderr}
	err := a.WorktreeClean(ctx, app.WorktreeCleanOptions{In: []string{parent}})
	var exitCode *app.ExitCodeError
	if !errors.As(err, &exitCode) || exitCode.Code == 0 || !strings.Contains(err.Error(), "interrupted by a signal, done 1 of 3 repositories") {
		t.Fatalf("error = %v, want interrupted after one repository", err)
	}
	if got := strings.Count(stdout.output.String(), "dry run: graft worktree clean"); got != 1 {
		t.Fatalf("cleaned %d repositories before interruption:\n%s", got, stdout.output.String())
	}
	for _, root := range roots[1:] {
		if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
			t.Errorf("repository %s was touched: %v", root, err)
		}
	}
}

// TestWorktreeCleanCanceledWhileGitFails: a signal that also stops the git
// graft runs (systemd stops the unit's whole group) makes that git fail; the
// repository it was in is interrupted, not counted done and listed failed.
func TestWorktreeCleanCanceledWhileGitFails(t *testing.T) {
	parent := t.TempDir()
	var roots []string
	for _, name := range []string{"projectA", "projectB", "projectC"} {
		f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: file}\n", "VERSION": "1.0.0\n"})
		dest := filepath.Join(parent, name)
		if err := os.Rename(f.work, dest); err != nil {
			t.Fatal(err)
		}
		f.work = dest
		f.git("checkout", "-q", "-b", "main")
		f.mustPlainCommit("feat: base")
		roots = append(roots, dest)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	started, release := filepath.Join(shimDir, "started"), filepath.Join(shimDir, "release")
	// The first git in the second repository waits for the test to cancel,
	// then fails as a git stopped by the signal would.
	shim := "#!/bin/sh\nif [ \"$PWD\" = \"" + roots[1] + "\" ] && [ ! -e \"" + started + "\" ]; then : > \"" + started + "\"; while [ ! -e \"" + release + "\" ]; do sleep 0.01; done; exit 143; fi\nexec \"" + realGit + "\" \"$@\"\n"
	writeFile(t, filepath.Join(shimDir, "git"), shim)
	if err := os.Chmod(filepath.Join(shimDir, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				break
			}
			if ctx.Err() != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		writeFile(t, release, "")
	}()
	var stdout, stderr strings.Builder
	a := &app.App{Dir: roots[0], Stdout: &stdout, Stderr: &stderr}
	err = a.WorktreeClean(ctx, app.WorktreeCleanOptions{In: []string{parent}})
	if err == nil || !strings.Contains(err.Error(), "interrupted by a signal, done 1 of 3 repositories") {
		t.Fatalf("error = %v, want the second repository interrupted\nstdout:\n%s", err, stdout.String())
	}
	if strings.Contains(stdout.String(), "failed") {
		t.Errorf("the interrupted repository is listed failed:\n%s", stdout.String())
	}
	if !strings.Contains(err.Error(), "the step under way: ") || !strings.Contains(err.Error(), "exit status 143") {
		t.Errorf("error = %v, want how the git under way ended", err)
	}
}

func TestWorktreeCleanStopsOnSIGTERM(t *testing.T) {
	skipWaitInShort(t)
	parent := t.TempDir()
	var first *fixture
	var slowRepo string
	for i, name := range []string{"projectA", "projectB", "projectC"} {
		f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: file}\n", "VERSION": "1.0.0\n"})
		dest := filepath.Join(parent, name)
		if err := os.Rename(f.work, dest); err != nil {
			t.Fatal(err)
		}
		f.work = dest
		f.git("checkout", "-q", "-b", "main")
		f.mustPlainCommit("feat: base")
		if i == 0 {
			first = f
		}
		if i == 1 {
			slowRepo = dest
		}
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	marker := filepath.Join(shimDir, "git-started")
	shim := "#!/bin/sh\nif [ \"$PWD\" = \"$GRAFT_TEST_SLOW_REPO\" ] && [ \"$1\" = ls-tree ]; then : > \"$GRAFT_TEST_MARKER\"; sleep 1.25; fi\nexec \"$GRAFT_TEST_REAL_GIT\" \"$@\"\n"
	writeFile(t, filepath.Join(shimDir, "git"), shim)
	if err := os.Chmod(filepath.Join(shimDir, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	setFixtureEnv(first,
		"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GRAFT_TEST_MARKER="+marker,
		"GRAFT_TEST_REAL_GIT="+realGit,
		"GRAFT_TEST_SLOW_REPO="+slowRepo,
	)
	cmd, out := first.start(parent, "worktree", "clean", "--in", parent)
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			stopTestChild(cmd)
			_ = cmd.Wait()
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("git shim did not start:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := akitproc.SignalCmd(cmd, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(out.String(), "graft: worktree clean: interrupted by a signal, done 1 of 3 repositories") {
			t.Fatalf("exit %v, output:\n%s", err, out.String())
		}
	case <-time.After(3 * time.Second):
		stopTestChild(cmd)
		t.Fatalf("graft did not stop within 3 seconds:\n%s", out.String())
	}
}

func TestWorktreeCleanInA(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	makeRepo := func(name string, remotes ...string) *fixture {
		t.Helper()
		f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: file}\n", "VERSION": "1.0.0\n"}, remotes...)
		dest := filepath.Join(parent, name)
		if err := os.Rename(f.work, dest); err != nil {
			t.Fatal(err)
		}
		f.work = dest
		return f
	}
	bad := makeRepo("projectA", "first", "second")
	bad.git("checkout", "-q", "-b", "main")
	bad.mustPlainCommit("feat: base")
	good := makeRepo("projectB", "origin")
	good.git("checkout", "-q", "-b", "main")
	good.mustPlainCommit("feat: base")
	good.git("push", "-q", "-u", "origin", "main")
	good.git("remote", "set-head", "origin", "main")
	good.write("landed.txt", "landed\n")
	good.mustPlainCommit("feat: landed")
	good.git("push", "-q", "origin", "main")
	good.git("worktree", "add", "-q", "-b", "b/merged", filepath.Join(good.base, "merged"), "main")
	out, code := good.graft("", "worktree", "clean", "--in", parent, "--min-age", "0s")
	if code != 1 || !strings.Contains(out, "repositories 2, would remove 1, kept 0, in work 0, unmerged 0, to check 0, failed 1") {
		t.Fatalf("dry run exit %d:\n%s", code, out)
	}
	for run := range 3 {
		out, code := good.graft("", "worktree", "clean", "--in", parent, "--apply", "--min-age", "0s")
		if code != 1 ||
			!strings.Contains(out, "failed    "+bad.work+": remotes first, second and no deploy.remote") ||
			!strings.Contains(out, "repositories 2,") ||
			!strings.Contains(out, "failed 1") {
			t.Fatalf("run %d: exit %d:\n%s", run+1, code, out)
		}
		if run == 0 && !strings.Contains(out, "removed   "+filepath.Join(good.base, "merged")) {
			t.Fatalf("run %d did not clean the neighboring repository:\n%s", run+1, out)
		}
	}
}

func TestWorktreeCleanInE(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "ordinary"), "file")
	writeFile(t, filepath.Join(root, "plain", "nested"), "no config")
	writeFile(t, filepath.Join(root, "worktree", ".graft.yaml"), "schema: 1\nversion: {mode: file}\n")
	writeFile(t, filepath.Join(root, "worktree", ".git"), "gitdir: elsewhere\n")
	if out, code := (&fixture{t: t, work: root}).graft("", "worktree", "clean", "--in", root); code == 0 || !strings.Contains(out, "no repositories found") {
		t.Fatalf("empty scan exit %d:\n%s", code, out)
	}
	if out, code := (&fixture{t: t, work: root}).graft("", "worktree", "clean", "--in", root, "--trunk", "main"); code != 2 || !strings.Contains(out, "cannot be used with --in") {
		t.Fatalf("trunk with in exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanInC(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: file}\n", "VERSION": "1.0.0\n"})
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("worktree", "add", "-q", "-b", "b/merge", filepath.Join(f.base, "merge"), "main")
	gitDir := strings.TrimSpace(f.git("-C", filepath.Join(f.base, "merge"), "rev-parse", "--path-format=absolute", "--git-dir"))
	writeFile(t, filepath.Join(gitDir, "MERGE_HEAD"), strings.TrimSpace(f.git("rev-parse", "HEAD"))+"\n")
	f.git("worktree", "add", "-q", "-b", "b/rebase", filepath.Join(f.base, "rebase"), "main")
	writeFile(t, filepath.Join(f.base, "rebase", "conflict.txt"), "work\n")
	f.git("-C", filepath.Join(f.base, "rebase"), "add", "conflict.txt")
	f.git("-C", filepath.Join(f.base, "rebase"), "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "feat: work")
	f.write("conflict.txt", "trunk\n")
	f.mustPlainCommit("feat: trunk conflict")
	// Rebase a commit that conflicts with the trunk and leave it stopped.
	if _, code := f.exec(filepath.Join(f.base, "rebase"), "", "git", "rebase", "main"); code == 0 {
		t.Fatal("rebase unexpectedly completed")
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, dir := range []string{gitDir, strings.TrimSpace(f.git("-C", filepath.Join(f.base, "rebase"), "rev-parse", "--path-format=absolute", "--git-dir"))} {
		ageHead(t, dir, old)
	}
	out := f.mustGraft("worktree", "clean", "--min-age", "1h")
	if !strings.Contains(out, "in work   "+filepath.Join(f.base, "merge")+" (b/merge): a merge in progress") {
		t.Fatalf("an interrupted merge was not kept:\n%s", out)
	}
	if !strings.Contains(out, "in work   "+filepath.Join(f.base, "rebase")+" (detached): a rebase in progress") {
		t.Fatalf("an interrupted rebase was not kept:\n%s", out)
	}
}

func TestWorktreeCleanInB(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	makeRepo := func(name string) *fixture {
		t.Helper()
		f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: file}\n", "VERSION": "1.0.0\n"})
		dest := filepath.Join(parent, name)
		if err := os.Rename(f.work, dest); err != nil {
			t.Fatal(err)
		}
		f.work = dest
		f.git("checkout", "-q", "-b", "main")
		f.mustPlainCommit("feat: base")
		return f
	}
	broken := makeRepo("projectA")
	broken.git("remote", "add", "broken", filepath.Join(parent, "missing-remote.git"))
	good := makeRepo("projectB")
	good.git("branch", "b/done", "main")
	if out, code := good.graft("", "worktree", "clean", "--in", parent, "--min-age", "0s", "--apply"); code != 1 ||
		!strings.Contains(out, "failed    "+broken.work+": git fetch broken failed") ||
		!strings.Contains(out, "removed   branch b/done") ||
		!strings.Contains(out, "repositories 2, removed 1, kept 0, in work 0, unmerged 0, to check 0, failed 1") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanInD(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	makeRepo := func(name string) *fixture {
		t.Helper()
		f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: file}\n", "VERSION": "1.0.0\n"})
		dest := filepath.Join(parent, name)
		if err := os.Rename(f.work, dest); err != nil {
			t.Fatal(err)
		}
		f.work = dest
		f.git("checkout", "-q", "-b", "main")
		f.mustPlainCommit("feat: base")
		return f
	}
	locked := makeRepo("projectA")
	other := makeRepo("projectB")
	lk, err := lock.TryAcquire(filepath.Join(locked.work, ".git", "graft-worktree-clean.lock"), "test")
	if err != nil || lk == nil {
		t.Fatalf("lock: %v", err)
	}
	defer lk.Release()
	if out, code := other.graft("", "worktree", "clean", "--in", parent, "--min-age", "0s"); code != 0 ||
		!strings.Contains(out, "skipped   "+locked.work+": another graft worktree clean runs in it") ||
		!strings.Contains(out, "repositories 2, would remove 0, kept 0, in work 0, unmerged 0, to check 0, failed 0") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// TestWorktreeCleanKeepsTheBranchOfARebase: a worktree stopped in a rebase
// has a detached HEAD, yet its branch is its own: with the work already in the
// trunk by a squash, --apply deletes the branch neither here nor on the
// remote, and the clean does not fail.
func TestWorktreeCleanKeepsTheBranchOfARebase(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: file}\n", "VERSION": "1.0.0\n"}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: base")
	f.git("push", "-q", "origin", "main")
	tree := filepath.Join(f.base, "reb")
	f.git("worktree", "add", "-q", "-b", "b/reb", tree, "main")
	for _, v := range []string{"1", "2"} {
		writeFile(t, filepath.Join(tree, "a.txt"), v+"\n")
		f.git("-C", tree, "add", "a.txt")
		f.git("-C", tree, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "feat: a "+v)
	}
	f.git("push", "-q", "origin", "b/reb")
	f.write("a.txt", "2\n")
	f.mustPlainCommit("feat: a, squashed")
	f.git("push", "-q", "origin", "main")
	f.git("fetch", "-q", "origin")
	f.git("remote", "set-head", "origin", "main")
	if _, code := f.exec(tree, "", "git", "rebase", "main"); code == 0 {
		t.Fatal("rebase unexpectedly completed")
	}
	old := time.Now().Add(-2 * time.Hour)
	common := strings.TrimSpace(f.git("rev-parse", "--path-format=absolute", "--git-common-dir"))
	gitDir := strings.TrimSpace(f.git("-C", tree, "rev-parse", "--path-format=absolute", "--git-dir"))
	ageHead(t, gitDir, old)
	ageReflog(t, filepath.Join(common, "logs", "refs", "heads", "b", "reb"), old)
	out, code := f.graft("", "worktree", "clean", "--min-age", "1h", "--apply")
	if code != 0 || !strings.Contains(out, "in work   "+tree+" (detached): a rebase in progress") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if _, code := f.tryGit("rev-parse", "--verify", "-q", "refs/heads/b/reb"); code != 0 {
		t.Errorf("the rebase's branch is gone here:\n%s", out)
	}
	if remote := f.git("ls-remote", "origin", "refs/heads/b/reb"); strings.TrimSpace(remote) == "" {
		t.Errorf("the rebase's branch is gone from the remote:\n%s", out)
	}
}

// worktreeCheckAnswer is the JSON of graft worktree check.
type worktreeCheckAnswer struct {
	Path            string   `json:"path"`
	Clear           bool     `json:"clear"`
	Operation       string   `json:"operation"`
	DetachedCommits int      `json:"detached_commits"`
	Changes         []string `json:"changes"`
	HiddenChanges   []string `json:"hidden_changes"`
	NestedWorktrees []string `json:"nested_worktrees"`
	Submodules      []string `json:"submodules"`
	MoreRoots       int      `json:"more_roots"`
	Roots           []struct {
		Name      string `json:"name"`
		Directory bool   `json:"directory"`
		Files     int    `json:"files"`
		Bytes     int64  `json:"bytes"`
		Partial   bool   `json:"partial"`
	} `json:"roots"`
	Files   int    `json:"files"`
	Bytes   int64  `json:"bytes"`
	Limited bool   `json:"limited"`
	Newest  string `json:"newest"`
}

func worktreeCheckJSON(t *testing.T, f *fixture, dir, path string) (worktreeCheckAnswer, int, string) {
	t.Helper()
	out, code := f.exec(dir, "", graftBin, "worktree", "check", "--json", path)
	var answer worktreeCheckAnswer
	if err := json.NewDecoder(strings.NewReader(out)).Decode(&answer); err != nil {
		t.Fatalf("no JSON answer: %v; exit %d:\n%s", err, code, out)
	}
	return answer, code, out
}

func TestWorktreeCheck(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\nworktree:\n  disposable: [bin/]\n",
		".gitignore":  "out/\nbin/\nnode_modules/\n", "VERSION": "1.0.0\n",
	})
	path := add("check")
	elsewhere := t.TempDir()

	answer, code, out := worktreeCheckJSON(t, f, elsewhere, path)
	if code != 0 || !answer.Clear || answer.Files != 0 || answer.Newest != "" {
		t.Fatalf("an empty tree is not clear; exit %d:\n%s", code, out)
	}

	writeFile(t, filepath.Join(path, "bin", "tool"), "x")
	writeFile(t, filepath.Join(path, "node_modules", "dep", "index.js"), "x")
	if answer, code, out = worktreeCheckJSON(t, f, elsewhere, path); code != 0 || !answer.Clear {
		t.Fatalf("regenerable files are not clear; exit %d:\n%s", code, out)
	}

	writeFile(t, filepath.Join(path, "out", "trace.bin"), "0123456789")
	answer, code, out = worktreeCheckJSON(t, f, elsewhere, path)
	if code != app.ExitWorktreeHolds || answer.Clear || len(answer.Roots) != 1 || answer.Roots[0].Name != "out" ||
		!answer.Roots[0].Directory || answer.Roots[0].Files != 1 || answer.Roots[0].Bytes != 10 ||
		answer.Files != 1 || answer.Bytes != 10 || answer.Limited || answer.Newest == "" {
		t.Fatalf("data is not named; exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(path, "out", "trace.bin")); err != nil {
		t.Fatalf("the check touched the data: %v", err)
	}
	text, code := f.exec(elsewhere, "", graftBin, "worktree", "check", path)
	if code != app.ExitWorktreeHolds || !strings.Contains(text, "holds") || !strings.Contains(text, "out/ (1 file, 10 B)") {
		t.Fatalf("the plain answer does not name the data; exit %d:\n%s", code, text)
	}
}

func TestWorktreeCheckRefuses(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "out/\n", "VERSION": "1.0.0\n",
		"sub/keep": "x\n",
	})
	path := add("refuse")
	for name, target := range map[string]string{
		"the main worktree": f.work,
		"a folder inside":   filepath.Join(path, "sub"),
		"no repository":     t.TempDir(),
		"no such folder":    filepath.Join(path, "gone"),
	} {
		out, code := f.exec(t.TempDir(), "", graftBin, "worktree", "check", "--json", target)
		if code == 0 || code == app.ExitWorktreeHolds {
			t.Errorf("%s: exit %d, a caller could read that as an answer:\n%s", name, code, out)
		}
	}
	if out, code := f.graft("", "worktree", "check"); code == 0 || code == app.ExitWorktreeHolds {
		t.Errorf("no path: exit %d:\n%s", code, out)
	}
}

func TestWorktreeCheckRulesFromTrunk(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "out/\n", "VERSION": "1.0.0\n",
	})
	path := add("rules")
	writeFile(t, filepath.Join(path, "out", "trace.bin"), "x")
	writeFile(t, filepath.Join(path, ".graft.yaml"), "schema: 1\nversion: {mode: file}\nworktree:\n  disposable: [out/]\n")
	treeCommit(f, path, "chore: release out")
	if answer, code, out := worktreeCheckJSON(t, f, f.work, path); code != app.ExitWorktreeHolds || answer.Clear {
		t.Fatalf("the tree's own config released its data; exit %d:\n%s", code, out)
	}
	if err := os.Remove(filepath.Join(path, ".graft.yaml")); err != nil {
		t.Fatal(err)
	}
	treeCommit(f, path, "chore: no config")
	if answer, code, out := worktreeCheckJSON(t, f, f.work, path); code != app.ExitWorktreeHolds || answer.Clear {
		t.Fatalf("a tree without a config got no answer; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCheckOffline(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "out/\n", "VERSION": "1.0.0\n",
	})
	path := add("offline")
	f.git("remote", "set-url", "origin", filepath.Join(f.base, "no-such-remote"))
	if answer, code, out := worktreeCheckJSON(t, f, f.work, path); code != 0 || !answer.Clear {
		t.Fatalf("the check needed the remote; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCheckSubmoduleAndLimit(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "out/\n", "VERSION": "1.0.0\n",
	})
	sub := add("submodule")
	head := strings.TrimSpace(f.git("rev-parse", "HEAD"))
	if out, err := gitx.InOther(sub, nil, "update-index", "--add", "--cacheinfo", "160000,"+head+",mod"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	writeFile(t, filepath.Join(sub, "mod", "file"), "x")
	answer, code, out := worktreeCheckJSON(t, f, f.work, sub)
	if code != app.ExitWorktreeHolds || answer.Clear || len(answer.Submodules) != 1 || answer.Submodules[0] != "mod" {
		t.Fatalf("the submodule is not named; exit %d:\n%s", code, out)
	}

	many := add("limit")
	for i := range 1001 {
		writeFile(t, filepath.Join(many, "out", strconv.Itoa(i)), "x")
	}
	answer, code, out = worktreeCheckJSON(t, f, f.work, many)
	if code != app.ExitWorktreeHolds || !answer.Limited || answer.Files != 1000 || len(answer.Roots) != 1 || !answer.Roots[0].Partial {
		t.Fatalf("the limit is not said; exit %d:\n%s", code, out)
	}
}

func TestWorktreeCheckUnreadable(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("needs a folder this user cannot read")
	}
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\n", ".gitignore": "out/\n", "VERSION": "1.0.0\n",
	})
	path := add("unreadable")
	locked := filepath.Join(path, "out", "locked")
	writeFile(t, filepath.Join(locked, "file"), "x")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	out, code := f.exec(f.work, "", graftBin, "worktree", "check", "--json", path)
	if code == 0 || code == app.ExitWorktreeHolds || !strings.Contains(out, "not read") {
		t.Fatalf("an unread folder must be neither clear nor an answer; exit %d:\n%s", code, out)
	}
}
