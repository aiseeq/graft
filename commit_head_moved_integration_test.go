package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// headMovesRepo is a repository whose gate runs steps, with a branch side one
// commit ahead of the current one for a step to merge while the gate runs.
// checkHeadMovedRefusal checks that a command the merge overtook says so and
// nothing else, and leaves the merge in HEAD and the work on top of it.
// TestCommitRefusesHeadMovedDuringTheGate: a merge another session makes while
// the gate runs is named as such, and the commit made again goes on top of it.
// TestCommitGateFailureOverMovedHeadKeepsTheMerge: a gate that fails after the
// merge must not put back the index of the old HEAD, which would stage the
// merge's undoing.
// TestAmendRefusesHeadMovedDuringTheGate: amending would replace the merged
// commit, not the one the gate ran for.
// moveHeadBeforeGit runs a git command once, right before the first git call
// of graft whose arguments hold call: a move no gate step could make. The
// move is another writer's: it runs on the repository's own index, not on an
// index graft points its git at.
func moveHeadBeforeGit(t *testing.T, f *fixture, call, move string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	flag := filepath.Join(dir, "moved")
	script := "#!/bin/sh\ncase \"$*\" in *'" + call + "'*)\n  if [ ! -e '" + flag + "' ]; then : > '" + flag + "'; env -u GIT_INDEX_FILE '" + git + "' " + move + " >&2; fi;;\nesac\nexec '" + git + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestHeadMovedAfterTheGateSteps keeps the HEAD snapshot guard around content checks.
// TestCommitRefusesAnotherBranchDuringTheGate: the commit would go on a branch
// other than the one it names.
// TestCommitRefusesHeadBornDuringTheGate: an unborn branch has no commit for
// the refusal to name, and it says so.
// versionedHeadMoves is a file mode repository at 1.2.4, a commit above 1.2.3,
// whose gate moves HEAD; side, a commit ahead, raises the version to
// sideVersion when that is given.
func versionedHeadMoves(t *testing.T, gate, sideVersion string) *fixture {
	t.Helper()

	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\ngate:\n" + gate,
		"VERSION":     "1.2.3\n",
	}, "origin")
	f.mustPlainCommit("feat: base")
	f.write("VERSION", "1.2.4\n")
	f.mustPlainCommit("fix: second")
	f.git("push", "-q", "-u", "origin", "HEAD")
	branch := f.git("symbolic-ref", "--short", "HEAD")
	f.git("checkout", "-q", "-b", "side")
	f.write("side.txt", "side\n")
	if sideVersion != "" {
		f.write("VERSION", sideVersion+"\n")
	}
	f.mustPlainCommit("feat: side")
	f.git("checkout", "-q", branch)
	return f
}

func TestHeadMovedAfterTheGateSteps(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"commit", "-m", "feat: mine"}, {"amend"}} {
		t.Run(args[0], func(t *testing.T) {
			f := versionedHeadMoves(t, "  - [sh, -c, 'true']\n", "")
			if args[0] == "amend" {
				f.write("local.txt", "local\n")
				f.mustPlainCommit("fix: local only")
				branch := f.git("symbolic-ref", "--short", "HEAD")
				f.git("checkout", "-q", "-b", "side-amend")
				f.write("side.txt", "side\n")
				f.mustPlainCommit("feat: side")
				f.git("checkout", "-q", branch)
			}
			before := f.git("rev-parse", "HEAD")
			side := "side"
			if args[0] == "amend" {
				side = "side-amend"
			}
			moveHeadBeforeGit(t, f, "diff HEAD", "merge -q --ff-only "+side)
			f.write("mine.txt", "mine\n")
			out, code := f.graft("", args...)
			if code == 0 || !strings.Contains(out, "HEAD moved from ") {
				t.Fatalf("%s continued over moved HEAD %s (exit %d):\n%s", args[0], before, code, out)
			}
			if got := f.git("rev-parse", "HEAD"); got == before {
				t.Fatalf("HEAD did not move during checks:\n%s", out)
			}
		})
	}
}

// checkVersionFollowsHead checks a release the moved HEAD stopped: the version
// is the new HEAD's in the tree and the index, nothing is left to commit.
func checkVersionFollowsHead(t *testing.T, f *fixture, out string, want string) {
	t.Helper()
	if !strings.Contains(out, "HEAD moved from ") {
		t.Errorf("output does not say HEAD moved:\n%s", out)
	}
	if got := strings.TrimSpace(f.read("VERSION")); got != want {
		t.Errorf("VERSION in the tree = %q, want the new HEAD's %q", got, want)
	}
	if got := f.git("status", "--porcelain"); got != "" {
		t.Errorf("the release left in the tree and the index:\n%s\n%s", got, out)
	}
}

func TestReleaseOverMovedHeadTakesItsVersion(t *testing.T) {
	t.Parallel()
	t.Run("the merge leaves the version alone, and the release run again goes", func(t *testing.T) {
		f := versionedHeadMoves(t, "  - [git, merge, -q, --ff-only, side]\n", "")
		out, code := f.graft("", "release", "--minor")
		if code == 0 {
			t.Fatalf("the release went on over a moved HEAD:\n%s", out)
		}
		checkVersionFollowsHead(t, f, out, "1.2.4")
		// The merged side was not pushed: release publishes only commits a
		// remote has, and its own version commit over them.
		f.git("push", "-q", "origin", "HEAD")
		f.mustGraft("release", "--minor")
		if got := strings.TrimSpace(f.git("show", "HEAD:VERSION")); got != "1.3.0" {
			t.Errorf("HEAD:VERSION = %q, want 1.3.0", got)
		}
	})
	t.Run("the merge raises the version to the same", func(t *testing.T) {
		f := versionedHeadMoves(t, "  - [git, merge, -q, --ff-only, side]\n", "1.3.0")
		out, code := f.graft("", "release", "--minor")
		if code == 0 {
			t.Fatalf("the release went on over a moved HEAD:\n%s", out)
		}
		checkVersionFollowsHead(t, f, out, "1.3.0")
	})
	t.Run("the gate resets HEAD back", func(t *testing.T) {
		f := versionedHeadMoves(t, "  - [git, reset, -q, --hard, HEAD~1]\n", "")
		out, code := f.graft("", "release", "--minor")
		if code == 0 {
			t.Fatalf("the release went on over a moved HEAD:\n%s", out)
		}
		checkVersionFollowsHead(t, f, out, "1.2.3")
	})
	t.Run("the tree holds the version in CRLF, the commits in LF", func(t *testing.T) {
		f := versionedHeadMoves(t, "  - [git, merge, -q, --ff-only, side]\n", "1.3.0")
		f.git("config", "core.autocrlf", "true")
		if err := os.Remove(filepath.Join(f.work, "VERSION")); err != nil {
			t.Fatal(err)
		}
		f.git("checkout", "-q", "--", "VERSION")
		out, code := f.graft("", "release", "--minor")
		if code == 0 {
			t.Fatalf("the release went on over a moved HEAD:\n%s", out)
		}
		checkVersionFollowsHead(t, f, out, "1.3.0")
		if got := f.read("VERSION"); got != "1.3.0\r\n" {
			t.Errorf("VERSION in the tree = %q, want the commit's through the filters", got)
		}
	})
	t.Run("a soft reset keeps the sync file the new HEAD has not", func(t *testing.T) {
		f := newRepo(t, map[string]string{
			".graft.yaml": "schema: 1\nversion:\n  mode: file\n  sync:\n    - {path: pkg.json, format: json, key: [version]}\ngate:\n  - [git, reset, -q, --soft, HEAD~1]\n",
			"VERSION":     "1.2.3\n",
		}, "origin")
		f.mustPlainCommit("feat: base")
		f.write("pkg.json", "{\"version\":\"1.2.3\"}\n")
		f.mustPlainCommit("feat: pkg")
		f.git("push", "-q", "-u", "origin", "HEAD")
		out, code := f.graft("", "release", "--minor")
		if code == 0 {
			t.Fatalf("the release went on over a moved HEAD:\n%s", out)
		}
		if got := f.read("pkg.json"); !strings.Contains(got, `"1.2.3"`) {
			t.Errorf("pkg.json = %q, want the reset's file with the bump taken back:\n%s", got, out)
		}
	})
	t.Run("the checks see a reset", func(t *testing.T) {
		f := versionedHeadMoves(t, "  - [sh, -c, 'true']\n", "")
		moveHeadBeforeGit(t, f, "diff --cached", "reset -q --hard HEAD~1")
		f.write("mine.txt", "mine\n")
		out, code := f.graft("", "commit", "-m", "feat: mine")
		if code == 0 {
			t.Fatalf("the commit went on over a moved HEAD:\n%s", out)
		}
		// A light commit stages in its own index: the reset meets mine.txt
		// untracked and leaves it, and the commit leaves it as it is.
		if !strings.Contains(out, "HEAD moved from ") {
			t.Errorf("output does not say HEAD moved:\n%s", out)
		}
		if got := strings.TrimSpace(f.read("VERSION")); got != "1.2.3" {
			t.Errorf("VERSION in the tree = %q, want the new HEAD's 1.2.3", got)
		}
		if got := f.git("status", "--porcelain"); got != "?? mine.txt" {
			t.Errorf("the commit left in the tree and the index:\n%s\n%s", got, out)
		}
	})
	t.Run("the new HEAD has no sync file", func(t *testing.T) {
		f := newRepo(t, map[string]string{
			".graft.yaml": "schema: 1\nversion:\n  mode: file\n  sync:\n    - {path: pkg.json, format: json, key: [version]}\ngate:\n  - [git, reset, -q, --hard, HEAD~1]\n",
			"VERSION":     "1.2.3\n",
		}, "origin")
		f.mustPlainCommit("feat: base")
		f.write("pkg.json", "{\"version\":\"1.2.3\"}\n")
		f.mustPlainCommit("feat: pkg")
		f.git("push", "-q", "-u", "origin", "HEAD")
		out, code := f.graft("", "release", "--minor")
		if code == 0 {
			t.Fatalf("the release went on over a moved HEAD:\n%s", out)
		}
		if strings.Contains(out, "restoring version files") {
			t.Errorf("the refusal has a second cause, for a file the new HEAD does not have:\n%s", out)
		}
		checkVersionFollowsHead(t, f, out, "1.2.3")
		if _, err := os.Stat(filepath.Join(f.work, "pkg.json")); !os.IsNotExist(err) {
			t.Errorf("pkg.json is back in the tree over a HEAD without it: %v", err)
		}
	})
	t.Run("a failed rebase still takes the bump back", func(t *testing.T) {
		f := versionedHeadMoves(t, "  - [git, merge, -q, --ff-only, side]\n  - [git, config, filter.stamp.clean, 'false']\n", "")
		f.git("config", "filter.stamp.clean", "cat")
		f.git("config", "filter.stamp.smudge", "cat")
		f.git("config", "filter.stamp.required", "true")
		f.write(".gitattributes", "VERSION filter=stamp\n")
		f.mustPlainCommit("chore: filter")
		f.git("push", "-q", "origin", "HEAD")
		f.git("branch", "-f", "side", "HEAD")
		branch := f.git("symbolic-ref", "--short", "HEAD")
		f.git("checkout", "-q", "side")
		f.write("side.txt", "side\n")
		f.mustPlainCommit("feat: side")
		tip := f.git("rev-parse", "HEAD")
		f.git("checkout", "-q", branch)
		out, code := f.graft("", "release", "--minor")
		if code == 0 {
			t.Fatalf("the release went on over a moved HEAD:\n%s", out)
		}
		if got := f.git("rev-parse", "HEAD"); got != tip {
			t.Fatalf("HEAD = %s, want the merged %s: the rebase never ran:\n%s", got, tip, out)
		}
		if got := strings.TrimSpace(f.read("VERSION")); got != "1.2.4" {
			t.Errorf("VERSION in the tree = %q, want the bump taken back:\n%s", got, out)
		}
	})
}
