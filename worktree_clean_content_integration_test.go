package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const ownEmail = "own@example.com"

// contentRepo is a repository whose remote holds a branch for each case and
// whose user config names ownEmail as the user's own.
func contentRepo(t *testing.T, authors string) *fixture {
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
	cfgHome := filepath.Join(f.base, "user-config")
	writeUserConfig(t, cfgHome, "worktree_clean:\n  authors: ["+authors+"]\n  open_prs:\n    - {host: example.org, run: [open-prs, '{owner}', '{repo}']}\n")
	bin := filepath.Join(f.base, "fake-bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgHome, "APPDATA="+cfgHome, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

// fake puts a shell script in the PATH of graft.
func (f *fixture) fake(name, script string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.base, "fake-bin", name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// commitTime is the time of the last commit of commitAs: two of the same
// content, author and parent are still two commits.
var commitTime atomic.Int64

// commitAs commits the whole tree by an author.
func (f *fixture) commitAs(email, message string) {
	f.t.Helper()
	f.git("add", "-A")
	date := fmt.Sprintf("GIT_COMMITTER_DATE=@%d +0000", 1767225600+commitTime.Add(1))
	f.run(f.work, "env", date, "git", "-c", "core.hooksPath=/dev/null", "-c", "user.email="+ownEmail, "commit", "-q", "--allow-empty", "--author=A <"+email+">", "-m", message)
}

// pushBranch makes a branch of main, pushes it and leaves it on origin only.
func (f *fixture) pushBranch(name string, edit func()) {
	f.t.Helper()
	f.git("switch", "-q", "-c", name, "main")
	edit()
	f.git("push", "-q", "origin", name)
	f.git("switch", "-q", "main")
	f.git("branch", "-q", "-D", name)
}

func (f *fixture) onOrigin(name string) bool {
	f.t.Helper()
	_, code := f.tryGit("ls-remote", "--exit-code", f.remote("origin"), "refs/heads/"+name)
	return code == 0
}

// own commits a change of one file by the user.
func (f *fixture) own(file, content string) {
	f.t.Helper()
	f.write(file, content)
	f.commitAs(ownEmail, fmt.Sprintf("change %s %q", file, content))
}

func TestWorktreeCleanRemoteBranchByContent(t *testing.T) {
	t.Parallel()
	f := contentRepo(t, "OWN@example.com, second@example.com")
	lines := func(marker string) string { return "1\n2\n3\n4\n5\n" + marker + "\n6\n7\n8\n9\n10\n" }
	for _, name := range []string{"later.txt", "space.txt", "outside.txt", "mode.sh", "reverted.txt", "before.txt"} {
		f.write(name, lines("old"))
	}
	f.write("binary", "\x00old")
	f.write("go.mod", "module example.com/m\n")
	f.write("sub/go.sum", "old\n")
	f.commitAs(ownEmail, "files")
	f.own("before.txt", lines("again"))
	f.own("before.txt", lines("old"))
	f.git("push", "-q", "origin", "main")

	cases := []struct {
		name string
		// branch and trunk commit the branch's work and what the trunk gets.
		branch, trunk func()
		// why is part of the line of a branch that stays, "" for one that goes.
		why string
	}{
		{"rebased", func() { f.own("rebased.txt", "x\n") }, func() { f.own("rebased.txt", "x\n") }, ""},
		{"squashed", func() { f.own("squashed.txt", "x\n"); f.own("squashed.txt", "x\ny\n") }, func() { f.own("squashed.txt", "x\ny\n") }, ""},
		{"second-author", func() { f.write("second.txt", "x\n"); f.commitAs("Second@Example.com", "second") }, func() { f.own("second.txt", "x\n") }, ""},
		{"later-edit", func() { f.own("later.txt", lines("new")) }, func() { f.own("later.txt", lines("new")); f.own("later.txt", lines("newer")) }, ""},
		{"sides-aside", func() {
			f.write("VERSION", "1.9.0\n")
			f.write("go.mod", "module example.com/m\n\ngo 1.22\n")
			f.write("sub/go.sum", "new\n")
			f.own("aside.txt", "x\n")
		}, func() { f.own("aside.txt", "x\n"); f.own("aside.txt", "y\n") }, "branch changes the go directive in go.mod"},
		// The trunk had it and took it back: its history keeps the content.
		{"reverted", func() { f.own("reverted.txt", lines("new")) }, func() { f.own("reverted.txt", lines("new")); f.own("reverted.txt", lines("old")) }, ""},
		{"foreign", func() { f.write("foreign.txt", "x\n"); f.commitAs("other@example.com", "foreign") }, func() { f.own("foreign.txt", "x\n") }, "not by an author of worktree_clean.authors"},
		{"mixed", func() {
			f.own("mixed.txt", "x\n")
			f.write("mixed2.txt", "x\n")
			f.commitAs("other@example.com", "mixed")
		}, func() { f.own("mixed.txt", "x\n"); f.own("mixed2.txt", "x\n") }, "not by an author of worktree_clean.authors"},
		{"outside", func() { f.own("outside.txt", lines("branch")) }, func() { f.own("outside.txt", lines("trunk")) }, "not there as a patch"},
		{"half", func() { f.own("half.txt", "x\n"); f.own("half2.txt", "x\n") }, func() { f.own("half.txt", "x\n") }, "1 commit not there as a patch"},
		{"empty", func() { f.own("empty.txt", "x\n"); f.commitAs(ownEmail, "a decision to read") }, func() { f.own("empty.txt", "x\n") }, "changes nothing but version files"},
		{"version-only", func() { f.own("vonly.txt", "x\n"); f.own("VERSION", "7.0.0\n") }, func() { f.own("vonly.txt", "x\n") }, "changes nothing but version files"},
		{"space", func() { f.own("space.txt", lines("\tcode")) }, func() { f.own("space.txt", lines("code")); f.own("space.txt", lines("later")) }, "not there as a patch"},
		{"mode", func() {
			if err := os.Chmod(filepath.Join(f.work, "mode.sh"), 0o755); err != nil {
				t.Fatal(err)
			}
			f.own("mode.sh", lines("new"))
		}, func() { f.own("mode.sh", lines("new")); f.own("mode.sh", lines("newer")) }, "not there as a patch"},
		{"binary", func() { f.own("binary", "\x00branch") }, func() { f.own("binary", "\x00trunk") }, "not there as a patch"},
		{"merge", func() {
			f.git("switch", "-q", "-c", "side", "main")
			f.own("merge1.txt", "x\n")
			f.git("switch", "-q", "merge")
			f.own("merge2.txt", "x\n")
			f.run(f.work, "git", "-c", "core.hooksPath=/dev/null", "-c", "user.email="+ownEmail, "merge", "-q", "--no-ff", "-m", "merge", "side")
			f.git("branch", "-q", "-D", "side")
		}, func() { f.own("merge1.txt", "x\n"); f.own("merge2.txt", "x\n") }, "is not in origin/main"},
		{"release/x", func() { f.own("release.txt", "x\n") }, func() { f.own("release.txt", "x\n") }, "release and hotfix branches"},
		{"hotfix/x", func() { f.own("hotfix.txt", "x\n") }, func() { f.own("hotfix.txt", "x\n") }, "release and hotfix branches"},
		// The trunk had the patch before the merge base and took it back: the
		// branch makes it again.
		{"before-base", func() { f.own("before.txt", lines("again")) }, func() { f.own("before.txt", lines("other")) }, "not there as a patch"},
	}
	for _, c := range cases {
		f.pushBranch(c.name, c.branch)
	}
	// A local branch graft leaves keeps its copy on the remote.
	f.git("switch", "-q", "-c", "local-stays", "main")
	f.own("local.txt", "x\n")
	f.git("push", "-q", "origin", "local-stays")
	f.own("local-more.txt", "x\n")
	f.git("switch", "-q", "main")
	for _, c := range cases {
		c.trunk()
	}
	f.own("local.txt", "x\n")
	f.git("push", "-q", "origin", "main")

	dry := f.mustGraft("worktree", "clean", "--min-age", "0s")
	for _, c := range cases {
		if gone := strings.Contains(dry, "would remove branch origin/"+c.name+": by content in origin/main"); gone != (c.why == "") {
			t.Errorf("%s: dry run would remove it = %v, want %v", c.name, gone, c.why == "")
		}
		if !f.onOrigin(c.name) {
			t.Errorf("%s: the dry run removed it", c.name)
		}
	}
	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	for _, c := range cases {
		if f.onOrigin(c.name) != (c.why != "") {
			t.Errorf("%s: on origin = %v, want %v", c.name, f.onOrigin(c.name), c.why != "")
		}
		want := "removed   branch origin/" + c.name + ": by content in origin/main"
		if c.why != "" {
			want = c.why
		}
		line := ""
		for l := range strings.SplitSeq(out, "\n") {
			if strings.Contains(l, "origin/"+c.name+":") {
				line = l
			}
		}
		if !strings.Contains(line, want) {
			t.Errorf("%s: line %q lacks %q", c.name, line, want)
		}
	}
	if !f.onOrigin("local-stays") || !strings.Contains(out, "the local branch local-stays is still here") {
		t.Errorf("the copy of a local branch that stays went:\n%s", out)
	}
	if t.Failed() {
		t.Log(out)
	}
}

// A merged branch that is only on the remote is not the user's to remove when
// another person made its last commit; the copy of a local branch goes with it.
func TestWorktreeCleanKeepsMergedBranchOfAnotherAuthor(t *testing.T) {
	t.Parallel()
	f := contentRepo(t, ownEmail)
	other := func(file string) func() {
		return func() { f.write(file, "x\n"); f.commitAs("other@example.com", file) }
	}
	f.pushBranch("theirs", other("theirs.txt"))
	f.pushBranch("mine", func() { f.own("mine.txt", "x\n") })
	f.pushBranch("review", other("review.txt"))
	f.git("branch", "-q", "review", "origin/review")
	f.git("-c", "user.email="+ownEmail, "merge", "-q", "--no-edit", "origin/theirs", "origin/mine", "origin/review")
	f.git("push", "-q", "origin", "main")
	dry := f.mustGraft("worktree", "clean", "--min-age", "0s")
	for _, want := range []string{"kept      branch origin/theirs:", "would remove branch origin/mine:", "would remove branch origin/review:"} {
		if !strings.Contains(dry, want) {
			t.Errorf("the dry run lacks %q:\n%s", want, dry)
		}
	}
	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	for name, stays := range map[string]bool{"theirs": true, "mine": false, "review": false} {
		if f.onOrigin(name) != stays {
			t.Errorf("%s on origin = %v, want %v", name, !stays, stays)
		}
	}
	if !strings.Contains(out, "kept      branch origin/theirs: in origin/main, but its last commit") {
		t.Errorf("no line says why theirs stays")
	}
	if t.Failed() {
		t.Log(out)
	}
}

func TestWorktreeCleanVersionTargetsCompareNonVersionContent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, config, target, base, changed, versionOnly string
	}{
		{
			name:        "json key",
			config:      "version: {mode: file, file: VERSION, sync: [{path: package.json, format: json, key: [version]}]}\n",
			target:      "package.json",
			base:        "{\"version\":\"1.0.0\",\"dependencies\":{}}\n",
			changed:     "{\"version\":\"1.0.1\",\"dependencies\":{\"projectA\":\"2.0.0\"}}\n",
			versionOnly: "{\"version\":\"1.0.1\",\"dependencies\":{}}\n",
		},
		{
			name:        "regex capture",
			config:      "version: {mode: file, file: VERSION, sync: [{path: monitoring.yaml, format: regex, pattern: 'version: ([0-9.]+)'}]}\n",
			target:      "monitoring.yaml",
			base:        "version: 1.0.0\nchecks: [one]\n",
			changed:     "version: 1.0.1\nchecks: [two]\n",
			versionOnly: "version: 1.0.1\nchecks: [one]\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+" dependency remains", func(t *testing.T) {
			f := contentRepo(t, ownEmail)
			f.write(".graft.yaml", "schema: 1\n"+tc.config)
			f.write(tc.target, tc.base)
			f.mustPlainCommit("chore: configure version sync")
			f.git("push", "-q", "origin", "main")
			f.pushBranch("PROJ-123/version-dependency", func() {
				f.write("projectA.txt", "shared code\n")
				f.write(tc.target, tc.changed)
				f.commitAs(ownEmail, "PROJ-123: code and dependency")
			})
			f.own("projectA.txt", "shared code\n")
			f.git("push", "-q", "origin", "main")
			out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
			if !f.onOrigin("PROJ-123/version-dependency") || !strings.Contains(out, "PROJ-123/version-dependency:") || !strings.Contains(out, tc.target) {
				t.Errorf("branch with an unmerged dependency was removed or not reported; on origin=%v:\n%s", f.onOrigin("PROJ-123/version-dependency"), out)
			}
		})
		t.Run(tc.name+" version bump is ignored", func(t *testing.T) {
			f := contentRepo(t, ownEmail)
			f.write(".graft.yaml", "schema: 1\n"+tc.config)
			f.write(tc.target, tc.base)
			f.mustPlainCommit("chore: configure version sync")
			f.git("push", "-q", "origin", "main")
			f.pushBranch("PROJ-123/version-only", func() {
				f.write("projectA.txt", "shared code\n")
				f.write("VERSION", "1.0.1\n")
				f.write(tc.target, tc.versionOnly)
				f.commitAs(ownEmail, "PROJ-123: code and version")
			})
			f.own("projectA.txt", "shared code\n")
			f.git("push", "-q", "origin", "main")
			out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
			if f.onOrigin("PROJ-123/version-only") || !strings.Contains(out, "removed   branch origin/PROJ-123/version-only") {
				t.Errorf("branch with only a version difference was kept; on origin=%v:\n%s", f.onOrigin("PROJ-123/version-only"), out)
			}
		})
	}
}

func TestWorktreeCleanVersionTargetsCompareAfterTrunkBump(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config, target, base, branchVersion, trunkVersion, dependency string
	}{
		{"json", "version: {mode: file, file: VERSION, sync: [{path: package.json, format: json, key: [version]}]}\n", "package.json",
			"{\n  \"name\": \"projectA\",\n  \"version\": \"1.0.0\",\n  \"dependencies\": {}\n}\n", "1.0.1", "1.0.5", "\"example.org/dep\": \"2.0.0\""},
		{"regex", "version: {mode: file, file: VERSION, sync: [{path: monitoring.yaml, format: regex, pattern: 'version: ([0-9.]+)'}]}\n", "monitoring.yaml",
			"version: 1.0.0\nchecks:\n  - one\n", "1.0.1", "1.0.5", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, dependency := range []bool{false, true} {
				label := "version-only"
				if dependency {
					label = "dependency-change"
				}
				t.Run(label, func(t *testing.T) {
					f := contentRepo(t, ownEmail)
					f.write(".graft.yaml", "schema: 1\n"+tc.config)
					f.write(tc.target, tc.base)
					f.mustPlainCommit("chore: configure version sync")
					f.git("push", "-q", "origin", "main")
					branchContent := tc.base
					trunkContent := tc.base
					if tc.target == "package.json" {
						branchContent = strings.ReplaceAll(branchContent, "1.0.0", tc.branchVersion)
						trunkContent = strings.ReplaceAll(trunkContent, "1.0.0", tc.trunkVersion)
						if dependency {
							branchContent = strings.Replace(branchContent, "\"dependencies\": {}", "\"dependencies\": {\"example.org/dep\": \"2.0.0\"}", 1)
						}
					} else {
						branchContent = strings.Replace(branchContent, "1.0.0", tc.branchVersion, 1)
						trunkContent = strings.Replace(trunkContent, "1.0.0", tc.trunkVersion, 1)
						if dependency {
							branchContent = strings.Replace(branchContent, "  - one", "  - two", 1)
						}
					}
					branch := "PROJ-123/" + label
					f.pushBranch(branch, func() {
						f.write("projectA.txt", "shared code\n")
						f.write("VERSION", tc.branchVersion+"\n")
						f.write(tc.target, branchContent)
						f.commitAs(ownEmail, "PROJ-123: code and version data")
					})
					f.own("projectA.txt", "shared code\n")
					f.write("VERSION", tc.trunkVersion+"\n")
					f.write(tc.target, trunkContent)
					f.commitAs(ownEmail, "PROJ-123: trunk version")
					f.git("push", "-q", "origin", "main")
					out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
					wantKept := dependency
					if f.onOrigin(branch) != wantKept {
						t.Errorf("branch kept=%v, want %v:\n%s", f.onOrigin(branch), wantKept, out)
					}
				})
			}
		})
	}
}

func TestWorktreeCleanMalformedVersionFileDoesNotStopOtherBranches(t *testing.T) {
	f := contentRepo(t, ownEmail)
	f.write(".graft.yaml", "schema: 1\nversion: {mode: file, file: VERSION, sync: [{path: package.json, format: json, key: [version]}]}\n")
	f.write("package.json", "{\n  \"version\": \"1.0.0\",\n  \"dependencies\": {}\n}\n")
	f.mustPlainCommit("chore: configure version sync")
	f.git("push", "-q", "origin", "main")
	f.pushBranch("PROJ-123/broken-version", func() {
		f.write("projectA.txt", "shared code\n")
		f.write("VERSION", "1.0.1\n")
		f.write("package.json", "{\"version\": \"1.0.1\",\n")
		f.commitAs(ownEmail, "PROJ-123: trunk version bump")
	})
	f.pushBranch("PROJ-123/merged-version", func() {
		f.write("projectA.txt", "shared code\n")
		f.write("VERSION", "1.0.1\n")
		f.write("package.json", "{\n  \"version\": \"1.0.1\",\n  \"dependencies\": {}\n}\n")
		f.commitAs(ownEmail, "PROJ-123: version bump")
	})
	f.own("projectA.txt", "shared code\n")
	f.write("VERSION", "1.0.5\n")
	f.write("package.json", "{\n  \"version\": \"1.0.5\",\n  \"dependencies\": {}\n}\n")
	f.commitAs(ownEmail, "PROJ-123: trunk version bump")
	f.git("push", "-q", "origin", "main")
	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if code != 0 || f.onOrigin("PROJ-123/broken-version") == false || f.onOrigin("PROJ-123/merged-version") || !strings.Contains(out, "cannot compare version file content") {
		t.Fatalf("malformed branch should be kept while the adjacent merged branch is removed, exit %d:\n%s", code, out)
	}
}

func TestWorktreeCleanGitTagRemoteBranchByContent(t *testing.T) {
	t.Parallel()
	f := contentRepo(t, ownEmail)
	f.write(".graft.yaml", "schema: 1\nversion: {mode: git-tag}\n")
	f.mustPlainCommit("chore: use git tags for versions")
	f.git("push", "-q", "origin", "main")
	f.pushBranch("PROJ-123/git-tag", func() {
		f.write("projectA.txt", "shared code\n")
		f.commitAs(ownEmail, "PROJ-123: code")
	})
	f.own("projectA.txt", "shared code\n")
	f.git("push", "-q", "origin", "main")
	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	if f.onOrigin("PROJ-123/git-tag") || !strings.Contains(out, "removed   branch origin/PROJ-123/git-tag: by content in origin/main") {
		t.Fatalf("remote git-tag branch with merged code was kept:\n%s", out)
	}
}

func TestWorktreeCleanGoModRequireMustBeInTrunk(t *testing.T) {
	t.Parallel()
	for _, remote := range []bool{false, true} {
		for _, trunkVersion := range []string{"", "v1.2.0", "v1.3.0"} {
			name := "local"
			if remote {
				name = "remote"
			}
			switch trunkVersion {
			case "v1.2.0":
				name += " trunk-same"
			case "v1.3.0":
				name += " trunk-higher"
			}
			t.Run(name, func(t *testing.T) {
				f := contentRepo(t, ownEmail)
				f.write("go.mod", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n")
				f.mustPlainCommit("chore: configure module")
				f.git("push", "-q", "origin", "main")
				branch := "PROJ-123/module"
				makeBranch := func() {
					f.write("projectA.txt", "shared code\n")
					f.write("go.mod", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.2.0\n")
					f.commitAs(ownEmail, "PROJ-123: code and dependency")
				}
				if remote {
					f.pushBranch(branch, makeBranch)
				} else {
					f.git("switch", "-q", "-c", branch, "main")
					makeBranch()
					f.git("switch", "-q", "main")
				}
				f.write("projectA.txt", "shared code\n")
				f.commitAs(ownEmail, "PROJ-123: code and dependency")
				if trunkVersion != "" {
					f.write("go.mod", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep "+trunkVersion+"\n")
					f.commitAs(ownEmail, "chore: upgrade dependency")
				}
				f.git("push", "-q", "origin", "main")
				out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
				wantKept := trunkVersion == ""
				kept := f.onOrigin(branch)
				if !remote {
					_, code := f.tryGit("show-ref", "--verify", "--quiet", "refs/heads/"+branch)
					kept = code == 0
				}
				if kept != wantKept {
					t.Errorf("branch kept=%v, want %v:\n%s", kept, wantKept, out)
				}
			})
		}
	}
}

func TestWorktreeCleanVersionDifferenceReasonNamesFile(t *testing.T) {
	t.Parallel()
	f := contentRepo(t, ownEmail)
	f.write(".graft.yaml", "schema: 1\nversion: {mode: file, file: VERSION, sync: [{path: package.json, format: json, key: [version]}]}\n")
	f.write("VERSION", "1.0.0\n")
	f.write("package.json", "{\"version\":\"1.0.0\",\"dependencies\":{}}\n")
	f.mustPlainCommit("chore: configure version target")
	f.git("push", "-q", "origin", "main")
	f.pushBranch("PROJ-123/version-content", func() {
		f.write("projectA.txt", "shared code\n")
		f.write("VERSION", "1.0.1\n")
		f.write("package.json", "{\"version\":\"1.0.1\",\"dependencies\":{\"example.org/dep\":\"1.0.0\"}}\n")
		f.commitAs(ownEmail, "PROJ-123: shared code and package update")
	})
	f.own("projectA.txt", "shared code\n")
	f.own("VERSION", "1.0.2\n")
	f.own("package.json", "{\"version\":\"1.0.2\",\"dependencies\":{}}\n")
	f.commitAs(ownEmail, "PROJ-123: shared code and package update")
	f.git("push", "-q", "origin", "main")
	out := f.mustGraft("worktree", "clean", "--min-age", "0s")
	if !strings.Contains(out, "its commits are all in origin/main by subject, but its version files differ: package.json") {
		t.Fatalf("version content reason is not grammatical or does not name the file:\n%s", out)
	}
}

func TestWorktreeCleanAddedOrRemovedVersionTargetRemains(t *testing.T) {
	t.Parallel()
	for _, removed := range []bool{false, true} {
		name := "added"
		if removed {
			name = "removed"
		}
		t.Run(name, func(t *testing.T) {
			f := contentRepo(t, ownEmail)
			f.write(".graft.yaml", "schema: 1\nversion: {mode: file, file: VERSION, sync: [{path: package.json, format: json, key: [version]}]}\n")
			if removed {
				f.write("package.json", "{\"version\":\"1.0.0\"}\n")
			}
			f.mustPlainCommit("chore: configure version target")
			f.git("push", "-q", "origin", "main")
			f.pushBranch("PROJ-123/version-target", func() {
				f.write("projectA.txt", "shared code\n")
				if removed {
					if err := os.Remove(filepath.Join(f.work, "package.json")); err != nil {
						t.Fatal(err)
					}
				} else {
					f.write("package.json", "{\"version\":\"1.0.1\"}\n")
				}
				f.commitAs(ownEmail, "PROJ-123: code and target change")
			})
			f.own("projectA.txt", "shared code\n")
			f.git("push", "-q", "origin", "main")
			out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
			if !f.onOrigin("PROJ-123/version-target") {
				t.Fatalf("branch with an added or removed version target was lost:\n%s", out)
			}
		})
	}
}

func TestWorktreeCleanUncomparableVersionFilesKeepRemoteBranch(t *testing.T) {
	t.Parallel()
	for _, local := range []bool{false, true} {
		for _, scenario := range []string{"broken-json", "one-conflict", "two-conflicts"} {
			t.Run(fmt.Sprintf("%s/local-%v", scenario, local), func(t *testing.T) {
				f := contentRepo(t, ownEmail)
				f.write(".graft.yaml", "schema: 1\nversion: {mode: file, file: VERSION, sync: [{path: package.json, format: json, key: [version]}]}\n")
				base := "{\n  \"version\": \"1.0.0\",\n  \"a\": \"1\",\n  \"f1\": \"1\",\n  \"f2\": \"2\",\n  \"f3\": \"3\",\n  \"f4\": \"4\",\n  \"f5\": \"5\",\n  \"f6\": \"6\",\n  \"f7\": \"7\",\n  \"f8\": \"8\",\n  \"b\": \"1\"\n}\n"
				f.write("package.json", base)
				f.mustPlainCommit("chore: configure version sync")
				f.git("push", "-q", "origin", "main")
				name := "PROJ-123/version-compare"
				branchFile := base
				trunkFile := base
				switch scenario {
				case "broken-json":
					branchFile = "{\"version\": \"1.0.1\", \"dependencies\": {\n"
				case "one-conflict":
					branchFile = strings.Replace(base, "\"a\": \"1\"", "\"a\": \"2\"", 1)
					trunkFile = strings.Replace(base, "\"a\": \"1\"", "\"a\": \"3\"", 1)
				case "two-conflicts":
					branchFile = strings.ReplaceAll(strings.Replace(base, "\"a\": \"1\"", "\"a\": \"2\"", 1), "\"b\": \"1\"", "\"b\": \"2\"")
					trunkFile = strings.ReplaceAll(strings.Replace(base, "\"a\": \"1\"", "\"a\": \"3\"", 1), "\"b\": \"1\"", "\"b\": \"3\"")
				}
				edit := func() {
					f.write("projectA.txt", "shared code\n")
					f.write("package.json", branchFile)
					f.commitAs(ownEmail, "PROJ-123: shared code and package change")
				}
				if local {
					f.git("switch", "-q", "-c", name, "main")
					edit()
					f.git("switch", "-q", "main")
				} else {
					f.pushBranch(name, edit)
				}
				f.write("projectA.txt", "shared code\n")
				f.write("package.json", trunkFile)
				f.commitAs(ownEmail, "PROJ-123: shared code and package change")
				f.git("push", "-q", "origin", "main")
				out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
				kept := f.onOrigin(name)
				if local {
					_, rc := f.tryGit("show-ref", "--verify", "--quiet", "refs/heads/"+name)
					kept = rc == 0
				}
				if code != 0 || !kept || !strings.Contains(out, "cannot compare version file content") && scenario == "broken-json" {
					t.Fatalf("uncomparable version file branch was not conservatively kept, exit %d kept=%v:\n%s", code, kept, out)
				}
			})
		}
	}
}

func TestWorktreeCleanGoModChangesMustReachTrunk(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, path, base, branch string
	}{
		{"replace", "go.mod", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n\nreplace example.org/dep => example.org/fork v1.0.0\n"},
		{"exclude", "go.mod", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n\nexclude example.org/dep v1.1.0\n"},
		{"remove-require", "go.mod", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n", "module example.com/projectA\n\ngo 1.22\n"},
		{"downgrade-require", "go.mod", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.2.0\n", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.1.0\n"},
		{"go-directive", "go.mod", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.23\n"},
		{"nested-module", "sub/go.mod", "module example.com/projectA/sub\n\ngo 1.22\n", "module example.com/projectA/sub\n\ngo 1.22\n\nrequire example.org/dep v1.2.0\n"},
	}
	for _, tc := range cases {
		for _, local := range []bool{false, true} {
			for _, trunkReflects := range []bool{false, true} {
				label := "missing-from-trunk"
				if trunkReflects {
					label = "same-change-in-trunk"
				}
				t.Run(fmt.Sprintf("%s/%s/local-%v", tc.name, label, local), func(t *testing.T) {
					f := contentRepo(t, ownEmail)
					base := tc.base
					branchMod := tc.branch
					if tc.name == "remove-require" {
						base += "\nrequire example.org/other v1.0.0\n"
						branchMod += "\nrequire example.org/other v1.0.0\n"
					}
					f.write("go.mod", "module example.com/projectA\n\ngo 1.22\n")
					f.write(tc.path, base)
					f.mustPlainCommit("chore: configure module")
					f.git("push", "-q", "origin", "main")
					name := "PROJ-123/module-change"
					edit := func() {
						f.write("projectA.txt", "shared code\n")
						f.write(tc.path, branchMod)
						f.commitAs(ownEmail, "PROJ-123: shared code and module change")
					}
					if local {
						f.git("switch", "-q", "-c", name, "main")
						edit()
						f.git("switch", "-q", "main")
					} else {
						f.pushBranch(name, edit)
					}
					f.write("projectA.txt", "shared code\n")
					if trunkReflects {
						f.write(tc.path, branchMod)
					}
					f.commitAs(ownEmail, "PROJ-123: shared code and module change")
					f.git("push", "-q", "origin", "main")
					out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
					kept := f.onOrigin(name)
					if local {
						_, rc := f.tryGit("show-ref", "--verify", "--quiet", "refs/heads/"+name)
						kept = rc == 0
					}
					if kept != !trunkReflects {
						t.Errorf("kept=%v, want %v:\n%s", kept, !trunkReflects, out)
					}
					if !trunkReflects && !strings.Contains(out, "go.mod") && !strings.Contains(out, "sub/go.mod") {
						t.Errorf("missing module change reason:\n%s", out)
					}
				})
			}
		}
	}
}

func TestWorktreeCleanGoModDirectiveVersions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, base, branch, trunk string
		wantKept                  bool
	}{
		{"trunk-higher-go", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.23\n", "module example.com/projectA\n\ngo 1.24\n", false},
		{"same-go", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.23\n", "module example.com/projectA\n\ngo 1.23\n", false},
		{"branch-removes-go", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n", "module example.com/projectA\n\ngo 1.22\n", true},
		{"go-rc-trunk-unchanged", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.24rc1\n", "module example.com/projectA\n\ngo 1.22\n", true},
		{"go-rc-vs-rc", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.24rc1\n", "module example.com/projectA\n\ngo 1.23rc2\n", true},
		{"go-rc-covered-by-release", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.24rc1\n", "module example.com/projectA\n\ngo 1.24.0\n", false},
		{"toolchain-missing", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.23.4\n", "module example.com/projectA\n\ngo 1.22\n", true},
		{"toolchain-same", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.23.4\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.23.4\n", false},
		{"toolchain-higher", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.23.4\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.24.1\n", false},
		{"toolchain-lower", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.23.4\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.23.3\n", true},
		{"branch-removes-toolchain", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.22.1\n", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.22.1\n", true},
		{"toolchain-rc-vs-release", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.24rc1\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.23.4\n", true},
		{"toolchain-rc-vs-rc", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.24rc1\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.23rc2\n", true},
		{"toolchain-rc-covered-by-release", "module example.com/projectA\n\ngo 1.22\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.24rc1\n", "module example.com/projectA\n\ngo 1.22\n\ntoolchain go1.24.0\n", false},
		{"require-trunk-lower", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.3.0\n", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.2.0\n", true},
		{"different-replace", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n\nreplace example.org/dep => example.org/fork v1.0.1\n", "module example.com/projectA\n\ngo 1.22\n\nrequire example.org/dep v1.0.0\n\nreplace example.org/dep => example.org/fork v1.0.2\n", true},
	}
	for _, tc := range cases {
		for _, local := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/local-%v", tc.name, local), func(t *testing.T) {
				f := contentRepo(t, ownEmail)
				f.write("go.mod", tc.base)
				f.mustPlainCommit("chore: configure module")
				f.git("push", "-q", "origin", "main")
				branch := "PROJ-123/module-directive"
				edit := func() {
					f.write("projectA.txt", "shared code\n")
					f.write("go.mod", tc.branch)
					f.commitAs(ownEmail, "PROJ-123: shared code and module change")
				}
				if local {
					f.git("switch", "-q", "-c", branch, "main")
					edit()
					f.git("switch", "-q", "main")
				} else {
					f.pushBranch(branch, edit)
				}
				f.write("projectA.txt", "shared code\n")
				f.write("go.mod", tc.trunk)
				f.commitAs(ownEmail, "PROJ-123: shared code and module change")
				f.git("push", "-q", "origin", "main")
				out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
				kept := f.onOrigin(branch)
				if local {
					_, rc := f.tryGit("show-ref", "--verify", "--quiet", "refs/heads/"+branch)
					kept = rc == 0
				}
				if kept != tc.wantKept {
					t.Errorf("kept=%v, want %v:\n%s", kept, tc.wantKept, out)
				}
			})
		}
	}
}

func TestWorktreeCleanTimingFortyBranches(t *testing.T) {
	t.Parallel()
	for _, local := range []bool{false, true} {
		name := "remote"
		if local {
			name = "local"
		}
		t.Run(name, func(t *testing.T) {
			f := contentRepo(t, ownEmail)
			f.write(".graft.yaml", "schema: 1\nversion: {mode: file, file: VERSION, sync: [{path: package.json, format: json, key: [version]}]}\n")
			f.write("package.json", "{\"version\":\"1.0.0\"}\n")
			f.mustPlainCommit("chore: configure package version")
			f.git("push", "-q", "origin", "main")
			for i := range 40 {
				branch := fmt.Sprintf("PROJ-123/b%02d", i)
				edit := func() {
					f.write(fmt.Sprintf("f%02d.txt", i), "shared\n")
					f.write("VERSION", "1.0.1\n")
					f.write("package.json", "{\"version\":\"1.0.1\"}\n")
					f.commitAs(ownEmail, fmt.Sprintf("PROJ-123: b%02d", i))
				}
				if local {
					f.git("switch", "-q", "-c", branch, "main")
					edit()
					f.git("switch", "-q", "main")
				} else {
					f.pushBranch(branch, edit)
				}
			}
			for i := range 40 {
				f.write(fmt.Sprintf("f%02d.txt", i), "shared\n")
				f.commitAs(ownEmail, fmt.Sprintf("PROJ-123: b%02d", i))
			}
			f.write("f00.txt", "later\n")
			f.write("VERSION", "1.0.9\n")
			f.write("package.json", "{\"version\":\"1.0.9\"}\n")
			f.commitAs(ownEmail, "chore: version")
			f.git("push", "-q", "origin", "main")
			start := time.Now()
			out, code := f.graft("", "worktree", "clean", "--min-age", "0s")
			elapsed := time.Since(start)
			if code != 0 {
				t.Fatalf("clean failed with exit %d:\n%s", code, out)
			}
			t.Logf("clean timing local=%v branches=40 elapsed=%s would-remove=%d", local, elapsed.Round(time.Millisecond), strings.Count(out, "would remove"))
		})
	}
}

func TestWorktreeCleanLocalPatchMatchKeepsVersionFileContentChange(t *testing.T) {
	t.Parallel()
	f := contentRepo(t, ownEmail)
	f.write(".graft.yaml", "schema: 1\nversion: {mode: file, file: VERSION, sync: [{path: package.json, format: json, key: [version]}]}\n")
	f.write("package.json", "{\n  \"version\": \"1.0.0\",\n  \"dependencies\": {}\n}\n")
	f.mustPlainCommit("chore: configure version target")
	f.git("push", "-q", "origin", "main")
	f.git("switch", "-q", "-c", "PROJ-123/local-version")
	f.write("projectA.txt", "shared code\n")
	f.write("VERSION", "1.0.1\n")
	f.write("package.json", "{\n  \"version\": \"1.0.1\",\n  \"dependencies\": {\"example.org/dep\": \"2.0.0\"}\n}\n")
	f.commitAs(ownEmail, "PROJ-123: shared code and package update")
	f.git("switch", "-q", "main")
	f.write("projectA.txt", "shared code\n")
	f.write("VERSION", "1.0.5\n")
	f.write("package.json", "{\n  \"version\": \"1.0.5\",\n  \"dependencies\": {}\n}\n")
	f.commitAs(ownEmail, "PROJ-123: shared code and package update")
	f.git("push", "-q", "origin", "main")
	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	if _, code := f.tryGit("show-ref", "--verify", "--quiet", "refs/heads/PROJ-123/local-version"); code != 0 || !strings.Contains(out, "package.json") {
		t.Fatalf("local patch-equivalent branch with package content change was removed or unnamed:\n%s", out)
	}
}

func TestWorktreeCleanLocalPatchIDs(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml":  "schema: 1\nversion: {mode: file}\n",
		"VERSION":      "1.0.0\n",
		"projectA.txt": "base\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.commitAs(ownEmail, "PROJ-123: base")
	f.git("push", "-q", "-u", "origin", "main")
	f.git("remote", "set-head", "origin", "main")

	wt := filepath.Join(f.base, "projectA-tree")
	f.git("worktree", "add", "-q", "-b", "PROJ-123/tree", wt, "main")
	writeFile(t, filepath.Join(wt, "projectA.txt"), "feature\n")
	f.gitIn(wt, "add", "-A")
	f.run(wt, "git", "-c", "core.hooksPath=/dev/null", "-c", "user.email="+ownEmail, "commit", "-q", "-m", "PROJ-123: cherry-picked change")
	feature := f.gitIn(wt, "rev-parse", "HEAD")
	f.git("branch", "PROJ-123/local", feature)
	dirtyWT := filepath.Join(f.base, "projectA-dirty")
	f.git("worktree", "add", "-q", "-b", "PROJ-123/dirty", dirtyWT, feature)
	f.git("switch", "-q", "main")
	f.git("cherry-pick", feature)
	f.write("projectA.txt", "later trunk edit\n")
	f.commitAs(ownEmail, "PROJ-123: later trunk edit")
	// The dirty worktree has the cherry-picked commit plus a separate edit.
	writeFile(t, filepath.Join(dirtyWT, "projectA.txt"), "uncommitted overlay\n")

	// The same subject does not make a different indentation patch equivalent.
	f.git("switch", "-q", "-c", "PROJ-123/indent", "main")
	f.write("indent.txt", "\tvalue\n")
	f.commitAs(ownEmail, "PROJ-123: indentation")
	indent := f.git("rev-parse", "HEAD")
	f.git("branch", "-m", "PROJ-123/indent-work")
	f.git("switch", "-q", "main")
	f.write("indent.txt", "  value\n")
	f.commitAs(ownEmail, "PROJ-123: indentation")
	f.git("branch", "PROJ-123/indent", indent)

	// A commit empty after excluding VERSION cannot match, even another empty
	// commit with the same subject in the trunk.
	f.git("switch", "-q", "-c", "PROJ-123/version", "main")
	f.write("VERSION", "2.0.0\n")
	f.commitAs(ownEmail, "PROJ-123: empty version patch")
	f.write("version-content.txt", "branch\n")
	f.commitAs(ownEmail, "PROJ-123: version content")
	versionOnly := f.git("rev-parse", "HEAD")
	f.git("branch", "-m", "PROJ-123/version-work")
	f.git("switch", "-q", "main")
	f.write("VERSION", "3.0.0\n")
	f.commitAs(ownEmail, "PROJ-123: empty version patch")
	f.write("version-content.txt", "branch\n")
	f.commitAs(ownEmail, "PROJ-123: version content")
	f.write("version-content.txt", "later trunk edit\n")
	f.commitAs(ownEmail, "PROJ-123: later version content edit")
	f.git("branch", "PROJ-123/version", versionOnly)

	// Matching subjects on one of two commits cannot hide the missing patch.
	f.git("switch", "-q", "-c", "PROJ-123/two", "main")
	f.write("first.txt", "first feature\n")
	f.commitAs(ownEmail, "PROJ-123: first")
	f.write("second.txt", "second feature\n")
	f.commitAs(ownEmail, "PROJ-123: second")
	two := f.git("rev-parse", "HEAD")
	f.git("branch", "-m", "PROJ-123/two-work")
	f.git("switch", "-q", "main")
	f.write("first.txt", "first feature\n")
	f.commitAs(ownEmail, "PROJ-123: first")
	f.write("first.txt", "later first edit\n")
	f.commitAs(ownEmail, "PROJ-123: later first edit")
	f.write("second.txt", "different content\n")
	f.commitAs(ownEmail, "PROJ-123: second")
	f.git("branch", "PROJ-123/two", two)

	// A merge commit outside the trunk remains a manual check.
	f.git("switch", "-q", "-c", "PROJ-123/side", "main")
	f.write("merge-side.txt", "side\n")
	f.commitAs(ownEmail, "PROJ-123: side")
	side := f.git("rev-parse", "HEAD")
	f.git("switch", "-q", "main")
	f.write("merge-main.txt", "main\n")
	f.commitAs(ownEmail, "PROJ-123: main")
	f.git("switch", "-q", "-c", "PROJ-123/merge", "main")
	f.git("merge", "-q", "--no-commit", "--no-ff", side)
	f.write("merge-resolution.txt", "merge resolution\n")
	f.git("add", "-A")
	f.git("commit", "-q", "-m", "PROJ-123: merge")
	f.git("switch", "-q", "main")
	f.write("merge-side.txt", "side\n")
	f.commitAs(ownEmail, "PROJ-123: side")
	f.git("branch", "-D", "PROJ-123/side")
	f.git("push", "-q", "origin", "main")

	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	for _, gone := range []string{"PROJ-123/local", "PROJ-123/tree"} {
		if _, code := f.tryGit("show-ref", "--verify", "--quiet", "refs/heads/"+gone); code == 0 {
			t.Errorf("patch-equivalent branch %s remains:\n%s", gone, out)
		}
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Errorf("patch-equivalent worktree remains: %v\n%s", err, out)
	}
	for _, kept := range []string{"PROJ-123/indent", "PROJ-123/version", "PROJ-123/two", "PROJ-123/merge", "PROJ-123/dirty"} {
		if _, code := f.tryGit("show-ref", "--verify", "--quiet", "refs/heads/"+kept); code != 0 {
			t.Errorf("unsafe branch %s was removed:\n%s", kept, out)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dirtyWT, "projectA.txt")); err != nil || string(data) != "uncommitted overlay\n" {
		t.Errorf("the uncommitted overlay was removed or changed: %q, %v", data, err)
	}
}

func TestWorktreeCleanUnrelatedHistoryDoesNotStopRepository(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml":  "schema: 1\nversion: {mode: file}\n",
		"VERSION":      "1.0.0\n",
		"projectA.txt": "base\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustVersionedCommit(f.work, "PROJ-123: base", false)
	f.git("push", "-q", "-u", "origin", "main")
	f.git("remote", "set-head", "origin", "main")

	merged := filepath.Join(f.base, "projectA-merged")
	f.git("worktree", "add", "-q", "-b", "PROJ-123/merged", merged, "main")
	writeFile(t, filepath.Join(merged, "projectA.txt"), "merged feature\n")
	treeCommit(f, merged, "PROJ-123: merged")
	f.git("merge", "-q", "--no-ff", "-m", "PROJ-123: merge feature", "PROJ-123/merged")
	f.git("push", "-q", "origin", "main")

	orphan := filepath.Join(f.base, "projectA-orphan")
	f.git("worktree", "add", "-q", "--detach", orphan, "main")
	f.gitIn(orphan, "checkout", "-q", "--orphan", "PROJ-123/orphan")
	f.gitIn(orphan, "rm", "-q", "-rf", ".")
	writeFile(t, filepath.Join(orphan, "projectA.txt"), "orphan feature\n")
	treeCommit(f, orphan, "PROJ-123: orphan")
	// A second unrelated worktree with uncommitted work: no merge to list
	// files of, so its line names the missing history.
	dirtyOrphan := filepath.Join(f.base, "projectA-dirty-orphan")
	f.git("worktree", "add", "-q", "-b", "PROJ-123/dirty-orphan", dirtyOrphan, "PROJ-123/orphan")
	writeFile(t, filepath.Join(dirtyOrphan, "projectA.txt"), "uncommitted\n")

	out, code := f.graft("", "worktree", "clean", "--min-age", "0s", "--apply")
	if !strings.Contains(out, "in work   "+dirtyOrphan+" (PROJ-123/dirty-orphan): 1 uncommitted change, HEAD not in origin/main: has no history in common with origin/main") {
		t.Errorf("clean should keep the dirty unrelated tree with its reason:\n%s", out)
	}
	if code != 0 || !strings.Contains(out, "removed   "+merged+" (PROJ-123/merged)") || !strings.Contains(out, "unmerged  "+orphan+" (PROJ-123/orphan): has no history in common with origin/main") {
		t.Fatalf("clean should remove merged work and keep the unrelated tree, exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(merged); !os.IsNotExist(err) {
		t.Errorf("merged worktree remains: %v", err)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Errorf("orphan worktree was removed: %v", err)
	}
	check, checkCode := f.graft("", "worktree", "check", orphan)
	if checkCode != 3 || !strings.Contains(check, "HEAD is not in origin/main: has no history in common with origin/main") {
		t.Errorf("check should return the unrelated-history verdict, exit %d:\n%s", checkCode, check)
	}
	stale, staleCode := f.graft("", "worktree", "stale", "--unmerged", "0s")
	if staleCode != 1 || !strings.Contains(stale, "has no history in common with origin/main") {
		t.Errorf("stale should report the unrelated history and continue, exit %d:\n%s", staleCode, stale)
	}
}

// TestWorktreeCleanSnapshotNotByPatch: the commits clean makes of uncommitted
// work go by their tree only. Their subjects are graft's own, so a trunk that
// once had their patch under those subjects and changed the lines later does
// not let a dirty worktree go.
func TestWorktreeCleanSnapshotNotByPatch(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml":  "schema: 1\nversion: {mode: file}\n",
		"VERSION":      "1.0.0\n",
		"projectA.txt": "base\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.commitAs(ownEmail, "PROJ-123: base")
	wt := filepath.Join(f.base, "projectA-staged")
	f.git("worktree", "add", "-q", "-b", "PROJ-123/staged", wt, "main")
	writeFile(t, filepath.Join(wt, "projectA.txt"), "staged\n")
	f.gitIn(wt, "add", "-A")
	f.write("projectA.txt", "staged\n")
	f.commitAs(ownEmail, "worktree clean: index")
	f.write("projectA.txt", "base\n")
	f.commitAs(ownEmail, "PROJ-123: back")
	f.write("projectA.txt", "staged\n")
	f.commitAs(ownEmail, "worktree clean: working tree")
	f.write("projectA.txt", "later\n")
	f.commitAs(ownEmail, "PROJ-123: later")
	// A worktree whose HEAD is in the trunk only by patch, its files brought
	// to the trunk's by uncommitted changes, goes by trees as before.
	picked := filepath.Join(f.base, "projectA-picked")
	f.git("worktree", "add", "-q", "-b", "PROJ-123/picked", picked, "main")
	writeFile(t, filepath.Join(picked, "picked.txt"), "picked\n")
	f.gitIn(picked, "add", "-A")
	// Distinct committer dates keep the fixture commits distinct even when the
	// inherited committer identity is the same and both commands run in one second.
	f.run(picked, "env", "GIT_COMMITTER_DATE=@1767225700 +0000", "git", "-c", "core.hooksPath=/dev/null", "-c", "user.email="+ownEmail, "commit", "-q", "-m", "PROJ-123: picked")
	f.run(f.work, "env", "GIT_COMMITTER_DATE=@1767225800 +0000", "git", "cherry-pick", f.gitIn(picked, "rev-parse", "HEAD"))
	f.write("picked.txt", "later\n")
	f.commitAs(ownEmail, "PROJ-123: later picked")
	f.git("push", "-q", "-u", "origin", "main")
	f.git("remote", "set-head", "origin", "main")
	for name, content := range map[string]string{"projectA.txt": "later\n", "picked.txt": "later\n"} {
		writeFile(t, filepath.Join(picked, name), content)
	}
	f.gitIn(picked, "add", "-A")

	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	if data, err := os.ReadFile(filepath.Join(wt, "projectA.txt")); err != nil || string(data) != "staged\n" {
		t.Fatalf("the worktree with a staged change was removed or changed: %q, %v\n%s", data, err, out)
	}
	if _, err := os.Stat(picked); err != nil {
		t.Fatalf("the dirty worktree whose HEAD is in the trunk by patch only was removed: %v\n%s", err, out)
	}
}

// TestWorktreeCleanRemoteContentNeedsAuthors: with no authors in the user
// config a branch goes only as an ancestor of the trunk.
func TestWorktreeCleanRemoteContentNeedsAuthors(t *testing.T) {
	t.Parallel()
	f := contentRepo(t, "")
	f.pushBranch("rebased", func() { f.own("rebased.txt", "x\n") })
	f.own("other.txt", "x\n")
	f.own("rebased.txt", "x\n")
	f.git("push", "-q", "origin", "main")
	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	if !f.onOrigin("rebased") || !strings.Contains(out, "branch origin/rebased: not an ancestor of origin/main; kept on origin") {
		t.Errorf("a branch went by content without authors:\n%s", out)
	}
}

// TestWorktreeCleanRemoteContentUserSettings: the user's git settings change
// no verdict.
func TestWorktreeCleanRemoteContentUserSettings(t *testing.T) {
	t.Parallel()
	f := contentRepo(t, ownEmail)
	f.write("a.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
	f.write("ю.txt", "1\n")
	f.commitAs(ownEmail, "files")
	f.git("push", "-q", "origin", "main")
	f.pushBranch("goes", func() {
		f.git("mv", "a.txt", "b.txt")
		f.own("b.txt", "1\n2\n3\n4\n5 new\n6\n7\n8\n9\n")
	})
	f.pushBranch("stays", func() { f.own("ю.txt", "\t1\n") })
	f.git("mv", "a.txt", "b.txt")
	f.own("b.txt", "1\n2\n3\n4\n5 new\n6\n7\n8\n9\n")
	f.own("b.txt", "1\n2\n3\n4\n5 newer\n6\n7\n8\n9\n")
	f.own("ю.txt", "  1\n")
	f.own("ю.txt", "2\n")
	f.git("push", "-q", "origin", "main")
	f.fake("broken-diff", "exit 1")
	f.write(".git/info/attributes", "*.txt diff=broken\n")
	for _, kv := range [][2]string{{"diff.noprefix", "true"}, {"diff.mnemonicPrefix", "true"}, {"diff.renames", "copies"}, {"diff.context", "0"}, {"diff.external", "broken-diff"}, {"diff.broken.command", "broken-diff"}, {"diff.broken.textconv", "broken-diff"}, {"core.quotePath", "false"}, {"color.ui", "always"}, {"log.showRoot", "false"}, {"log.showSignature", "true"}, {"patchid.verbatim", "false"}} {
		f.git("config", kv[0], kv[1])
	}
	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	if f.onOrigin("goes") || !f.onOrigin("stays") {
		t.Errorf("goes on origin = %v, stays = %v:\n%s", f.onOrigin("goes"), f.onOrigin("stays"), out)
	}
}

// TestWorktreeCleanRemoteContentOpenPRs: a branch of an open pull request
// stays, and so does one of a host that could not be asked; the host is asked
// once a run. The remote is reached by ssh, whose command runs here.
func TestWorktreeCleanRemoteContentOpenPRs(t *testing.T) {
	t.Parallel()
	gh := func(fork, list string) string {
		return `echo "$*" >> "$GH_CALLS"
case "$1" in
repo) echo '{"isFork":` + fork + `}' ;;
pr) ` + list + ` ;;
esac`
	}
	thousand := `i=0; printf '['; while [ $i -lt 999 ]; do printf '{"headRefName":"h","baseRefName":"b"},'; i=$((i+1)); done; printf '{"headRefName":"h","baseRefName":"b"}]'`
	for _, c := range []struct {
		name, host, gh, command string
		// gone are the branches of one, two and three that go; why is in the
		// line of two when it stays.
		gone []string
		why  string
	}{
		{"github", "github.com", gh("false", `echo '[{"headRefName":"two","baseRefName":"three"}]'`), "", []string{"one"}, "open pull request comes from it or goes to it"},
		{"gh fails", "github.com", gh("false", `echo no login >&2; exit 4`), "", nil, "are not known: gh: exit status 4: no login"},
		{"a cut list", "github.com", gh("false", thousand), "", nil, "the list may be cut"},
		{"no JSON", "github.com", gh("false", `echo oops`), "", nil, "are not known"},
		{"a fork", "github.com", gh("true", `echo '[]'`), "", nil, "is a fork"},
		{"configured", "example.org", "", `test "$2" = origin || exit 1; printf 'two\nthree\n'`, []string{"one"}, "open pull request comes from it or goes to it"},
		{"command fails", "example.org", "", `exit 3`, nil, "are not known: open-prs: exit status 3"},
		{"no command", "example.net", "", "", nil, "no worktree_clean.open_prs command for example.net"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := contentRepo(t, ownEmail)
			names := []string{"one", "two", "three"}
			for _, n := range names {
				f.pushBranch(n, func() { f.own(n+".txt", "x\n") })
			}
			f.own("other.txt", "x\n")
			for _, n := range names {
				f.own(n+".txt", "x\n")
			}
			f.git("push", "-q", "origin", "main")
			calls := filepath.Join(f.base, "gh-calls")
			f.fake("gh", c.gh)
			f.fake("open-prs", c.command)
			f.fake("here-ssh", `for last; do :; done; exec sh -c "$last"`)
			f.env = append(f.env, "GH_CALLS="+calls, "GIT_SSH_COMMAND="+filepath.Join(f.base, "fake-bin", "here-ssh"), "GIT_SSH_VARIANT=simple")
			f.git("remote", "set-url", "origin", "ssh://git@"+c.host+f.remote("origin"))
			out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
			for _, n := range names {
				want := true
				for _, g := range c.gone {
					want = want && g != n
				}
				if f.onOrigin(n) != want {
					t.Errorf("%s on origin = %v, want %v", n, f.onOrigin(n), want)
				}
			}
			if !strings.Contains(out, c.why) {
				t.Errorf("the output lacks %q", c.why)
			}
			if c.name == "github" {
				data, err := os.ReadFile(calls)
				if err != nil || strings.Count(string(data), "\n") != 2 || !strings.Contains(string(data), fmt.Sprintf("--repo github.com%s ", strings.TrimSuffix(f.remote("origin"), ".git"))) {
					t.Errorf("gh calls = %q, %v; want one view and one list of the repository", data, err)
				}
			}
			if t.Failed() {
				t.Log(out)
			}
		})
	}
}

// TestWorktreeCleanRemoteContentTrunkMoved: a trunk force-pushed back while
// the pull requests are asked no longer has the branch's work.
func TestWorktreeCleanRemoteContentTrunkMoved(t *testing.T) {
	t.Parallel()
	f := contentRepo(t, ownEmail)
	base := strings.TrimSpace(f.git("rev-parse", "main"))
	f.pushBranch("one", func() { f.own("one.txt", "x\n") })
	f.own("other.txt", "x\n")
	f.own("one.txt", "x\n")
	f.git("push", "-q", "origin", "main")
	f.fake("open-prs", "git -C "+f.remote("origin")+" update-ref refs/heads/main "+base)
	f.fake("here-ssh", `for last; do :; done; exec sh -c "$last"`)
	f.env = append(f.env, "GIT_SSH_COMMAND="+filepath.Join(f.base, "fake-bin", "here-ssh"), "GIT_SSH_VARIANT=simple")
	f.git("remote", "set-url", "origin", "ssh://git@example.org"+f.remote("origin"))
	out := f.mustGraft("worktree", "clean", "--min-age", "0s", "--apply")
	if !f.onOrigin("one") || !strings.Contains(out, "it or origin/main moved during the check") {
		t.Errorf("a branch went whose work left the trunk during the check:\n%s", out)
	}
}
