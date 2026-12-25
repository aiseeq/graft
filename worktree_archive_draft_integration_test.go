package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const ideaDraft = "refs/graft/archive/idea-draft"

// ideaRepo is a contentRepo with the branch idea, of one commit of the user,
// pushed and checked out in a worktree.
func ideaRepo(t *testing.T, authors string) (*fixture, string) {
	t.Helper()
	f := contentRepo(t, authors)
	path := filepath.Join(f.base, "idea-tree")
	f.git("worktree", "add", "-q", "-b", "idea", path, "main")
	f.commitIn(path, ownEmail, "idea.txt", "idea\n")
	f.git("push", "-q", "origin", "idea")
	return f, path
}

func (f *fixture) commitIn(dir, email, file, content string) {
	f.t.Helper()
	writeFile(f.t, filepath.Join(dir, file), content)
	f.gitIn(dir, "add", "-A")
	f.gitIn(dir, "-c", "core.hooksPath=/dev/null", "-c", "user.email="+ownEmail, "commit", "-q", "--author=A <"+email+">", "-m", "change "+file)
}

func (f *fixture) archive(branch string) (string, int) {
	f.t.Helper()
	return f.graft("", "worktree", "archive", "--reason", "superseded", branch)
}

// hook makes the remote run script on a push.
func (f *fixture) hook(remote, name, script string) string {
	f.t.Helper()
	path := filepath.Join(f.remote(remote), "hooks", name)
	writeFile(f.t, path, "#!/bin/sh\n"+script+"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		f.t.Fatal(err)
	}
	return path
}

// twoPushURLs makes a push to origin go to a second repository too.
func (f *fixture) twoPushURLs() {
	f.t.Helper()
	second := filepath.Join(f.base, "second.git")
	if err := os.CopyFS(second, os.DirFS(bareTemplate)); err != nil {
		f.t.Fatal(err)
	}
	f.git("remote", "set-url", "--add", "--push", "origin", f.remote("origin"))
	f.git("remote", "set-url", "--add", "--push", "origin", second)
}

func (f *fixture) ref(name string) string {
	f.t.Helper()
	out, code := f.tryGit("rev-parse", "--verify", "--quiet", name)
	if code != 0 {
		return ""
	}
	return strings.TrimSpace(out)
}

// nothingLost checks that the branch, its worktree and its copy on origin are
// where they were.
func (f *fixture) nothingLost(branch, path string) {
	f.t.Helper()
	if f.ref("refs/heads/"+branch) == "" {
		f.t.Error("the branch is gone")
	}
	if _, err := os.Stat(path); err != nil {
		f.t.Errorf("the worktree is gone: %v", err)
	}
	if !f.onOrigin(branch) {
		f.t.Error("the branch is gone from origin")
	}
}

func (f *fixture) noTag(branch string) {
	f.t.Helper()
	if f.ref("refs/tags/archive/"+branch) != "" {
		f.t.Error("there is a local tag")
	}
	if out, _ := f.tryGit("ls-remote", f.remote("origin"), "refs/tags/*"); strings.Contains(out, "archive/") {
		f.t.Errorf("there is a tag on origin: %s", out)
	}
}

func TestWorktreeArchiveBranchWithoutWorktree(t *testing.T) {
	t.Parallel()
	t.Run("local", func(t *testing.T) {
		f, path := ideaRepo(t, ownEmail)
		tip := f.ref("refs/heads/idea")
		f.git("worktree", "remove", path)
		out, code := f.archive("idea")
		if code != 0 || f.ref("refs/heads/idea") != "" || f.onOrigin("idea") || !strings.Contains(out, "remote branch idea removed from origin") {
			t.Errorf("the branch was not archived, exit %d:\n%s", code, out)
		}
		if got := strings.TrimSpace(f.gitIn(f.remote("origin"), "rev-parse", "refs/tags/archive/idea^{}")); got != tip {
			t.Errorf("the tag on origin is at %s, want %s", got, tip)
		}
	})
	t.Run("local, moved meanwhile", func(t *testing.T) {
		f, path := ideaRepo(t, ownEmail)
		f.git("worktree", "remove", path)
		f.hook("origin", "post-receive", "env -i PATH=\"$PATH\" git -C "+f.work+" update-ref refs/heads/idea main")
		out, code := f.archive("idea")
		if code == 0 || !strings.Contains(out, "moved meanwhile and remains") || f.ref("refs/heads/idea") == "" || !f.onOrigin("idea") {
			t.Errorf("a moved branch went, exit %d:\n%s", code, out)
		}
	})
	t.Run("local, checked out meanwhile", func(t *testing.T) {
		f, path := ideaRepo(t, ownEmail)
		f.git("worktree", "remove", path)
		f.hook("origin", "post-receive", "env -i PATH=\"$PATH\" HOME=\"$HOME\" git -C "+f.work+" -c core.hooksPath=/dev/null worktree add -q "+path+" idea")
		out, code := f.archive("idea")
		if code == 0 || !strings.Contains(out, "it is checked out in "+path) {
			t.Errorf("a branch checked out meanwhile went, exit %d:\n%s", code, out)
		}
		f.nothingLost("idea", path)
	})
	t.Run("local, with settings", func(t *testing.T) {
		f, path := ideaRepo(t, ownEmail)
		f.git("worktree", "remove", path)
		f.git("branch", "-q", "--set-upstream-to=origin/idea", "idea")
		if out, code := f.archive("idea"); code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		if out, code := f.tryGit("config", "--get-regexp", "^branch\\.idea\\."); code == 0 {
			t.Errorf("the settings of the branch stay: %s", out)
		}
	})
	t.Run("only on the remotes", func(t *testing.T) {
		f := contentRepo(t, ownEmail)
		f.addRemote("second", filepath.Join(f.base, "second.git"))
		if err := os.CopyFS(f.remote("second"), os.DirFS(bareTemplate)); err != nil {
			t.Fatal(err)
		}
		f.git("push", "-q", "second", "main")
		f.git("--git-dir="+f.remote("second"), "symbolic-ref", "HEAD", "refs/heads/main")
		f.pushBranch("idea", func() { f.own("idea.txt", "idea\n"); f.git("push", "-q", "second", "idea") })
		f.git("update-ref", "-d", "refs/remotes/origin/idea")
		f.git("update-ref", "-d", "refs/remotes/second/idea")
		tip := strings.Fields(f.git("ls-remote", "origin", "refs/heads/idea"))[0]
		out, code := f.graft("", "worktree", "archive", "--trunk", "", "--reason", "superseded", "idea")
		if code != 0 {
			// Two remotes: the trunk is told by the upstream of the main branch.
			t.Fatalf("exit %d:\n%s", code, out)
		}
		for _, r := range []string{"origin", "second"} {
			if got := strings.TrimSpace(f.gitIn(f.remote(r), "rev-parse", "refs/tags/archive/idea^{}")); got != tip {
				t.Errorf("the tag on %s is at %s, want %s", r, got, tip)
			}
			if !strings.Contains(out, "remote branch idea removed from "+r) {
				t.Errorf("the branch stays on %s:\n%s", r, out)
			}
		}
	})
	t.Run("at two commits on the remotes", func(t *testing.T) {
		f := contentRepo(t, ownEmail)
		f.addRemote("second", filepath.Join(f.base, "second.git"))
		if err := os.CopyFS(f.remote("second"), os.DirFS(bareTemplate)); err != nil {
			t.Fatal(err)
		}
		f.pushBranch("idea", func() { f.own("idea.txt", "idea\n"); f.git("push", "-q", "second", "main:refs/heads/idea") })
		out, code := f.archive("idea")
		if code == 0 || !strings.Contains(out, "on origin but at") || !f.onOrigin("idea") {
			t.Errorf("one of two branches was archived, exit %d:\n%s", code, out)
		}
		f.noTag("idea")
	})
	t.Run("only on origin, two push URLs", func(t *testing.T) {
		f := contentRepo(t, ownEmail)
		f.pushBranch("idea", func() { f.own("idea.txt", "idea\n") })
		f.twoPushURLs()
		out, code := f.archive("idea")
		if code == 0 || !strings.Contains(out, "origin pushes to another URL than it reads") || !f.onOrigin("idea") {
			t.Errorf("a branch of one of two push URLs was archived, exit %d:\n%s", code, out)
		}
		f.noTag("idea")
	})
	t.Run("only on origin, no authors", func(t *testing.T) {
		f := contentRepo(t, "")
		f.pushBranch("idea", func() { f.own("idea.txt", "idea\n") })
		out, code := f.archive("idea")
		if code == 0 || !strings.Contains(out, "worktree_clean.authors") || !f.onOrigin("idea") {
			t.Errorf("a branch of unknown authors was archived, exit %d:\n%s", code, out)
		}
		f.noTag("idea")
	})
	t.Run("only on origin, by another author", func(t *testing.T) {
		f := contentRepo(t, ownEmail)
		f.pushBranch("idea", func() { f.own("own.txt", "x\n"); f.write("a.txt", "x\n"); f.commitAs("other@example.com", "foreign") })
		out, code := f.archive("idea")
		if code == 0 || !strings.Contains(out, "is not by an author of worktree_clean.authors") || !f.onOrigin("idea") {
			t.Errorf("a branch of another author was archived, exit %d:\n%s", code, out)
		}
		f.noTag("idea")
	})
	t.Run("nowhere", func(t *testing.T) {
		f := contentRepo(t, ownEmail)
		if out, code := f.archive("idea"); code == 0 || !strings.Contains(out, "neither here nor on a push remote") {
			t.Errorf("exit %d:\n%s", code, out)
		}
	})
}

// TestWorktreeArchiveContinuesOnRemote: an archive whose remote deletion failed
// goes on when nothing is left here, also from a copy older than the tag.
func TestWorktreeArchiveContinuesOnRemote(t *testing.T) {
	t.Parallel()
	f, path := ideaRepo(t, ownEmail)
	f.commitIn(path, ownEmail, "more.txt", "more\n")
	hook := f.hook("origin", "update", `case "$3" in 0000*) echo no deletion; exit 1;; esac`)
	out, code := f.archive("idea")
	if code == 0 || !strings.Contains(out, "remote branch idea on origin is not removed") || !strings.Contains(out, "continue with: graft worktree archive --reason 'superseded' 'idea'") || !f.onOrigin("idea") {
		t.Fatalf("a failed deletion was not reported, exit %d:\n%s", code, out)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	out, code = f.archive("idea")
	if code != 0 || f.onOrigin("idea") {
		t.Errorf("the archive did not go on, exit %d:\n%s", code, out)
	}
}

// TestWorktreeArchiveTagIsOlder: a tag of this archive at an older commit does
// not keep the branch.
func TestWorktreeArchiveTagIsOlder(t *testing.T) {
	t.Parallel()
	f, path := ideaRepo(t, ownEmail)
	f.git("tag", "-a", "archive/idea", "-m", "superseded", "-m", "Archived-by: graft worktree archive", "main")
	out, code := f.archive("idea")
	if code == 0 || !strings.Contains(out, "does not point to the current tip") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	f.nothingLost("idea", path)
}

func TestWorktreeArchiveDraft(t *testing.T) {
	t.Parallel()
	f, path := ideaRepo(t, ownEmail)
	tip := f.ref("refs/heads/idea")
	writeFile(t, filepath.Join(path, "idea.txt"), "staged\n")
	f.gitIn(path, "add", "idea.txt")
	writeFile(t, filepath.Join(path, "idea.txt"), "in work\n")
	writeFile(t, filepath.Join(path, "new.txt"), "untracked\n")
	if err := os.Symlink("nowhere", filepath.Join(path, "link")); err != nil {
		t.Fatal(err)
	}
	out, code := f.archive("idea")
	if code != 0 || f.ref("refs/heads/idea") != "" || f.onOrigin("idea") || !strings.Contains(out, ideaDraft) {
		t.Fatalf("the branch was not archived, exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the worktree is still there: %v", err)
	}
	for rev, want := range map[string]string{ideaDraft + ":idea.txt": "in work\n", ideaDraft + "^2:idea.txt": "staged\n", ideaDraft + ":new.txt": "untracked\n", ideaDraft + ":link": "nowhere", ideaDraft + "^1:idea.txt": "idea\n"} {
		if got, _ := f.tryGit("show", rev); got != want {
			t.Errorf("%s = %q, want %q", rev, got, want)
		}
	}
	if got := f.ref("refs/tags/archive/idea^{}"); got != tip {
		t.Errorf("the tag is at %s, want %s", got, tip)
	}
	if remote := f.gitIn(f.remote("origin"), "for-each-ref"); strings.Contains(remote, "draft") {
		t.Errorf("the draft went to origin:\n%s", remote)
	}
	if list := f.mustGraft("worktree", "archive", "--list", "superseded"); !strings.Contains(list, ideaDraft+": superseded (local draft, on no remote: git show --first-parent "+ideaDraft+")") {
		t.Errorf("the list lacks the draft:\n%s", list)
	}
	if list := f.mustGraft("worktree", "archive", "--list", "no match"); strings.Contains(list, "draft") {
		t.Errorf("the list shows a draft that does not match:\n%s", list)
	}
}

// TestWorktreeArchiveDraftIsKept: a push that fails leaves everything with the
// draft; the next run goes on from the same content and refuses another.
func TestWorktreeArchiveDraftIsKept(t *testing.T) {
	t.Parallel()
	edits := map[string]func(f *fixture, path string){
		"same content":  func(*fixture, string) {},
		"another file":  func(f *fixture, path string) { writeFile(f.t, filepath.Join(path, "new.txt"), "other\n") },
		"another index": func(f *fixture, path string) { f.gitIn(path, "add", "new.txt") },
		"another HEAD": func(f *fixture, path string) {
			f.gitIn(path, "-c", "core.hooksPath=/dev/null", "-c", "user.email="+ownEmail, "commit", "-q", "--allow-empty", "--author=A <"+ownEmail+">", "-m", "empty")
		},
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			f, path := ideaRepo(t, ownEmail)
			writeFile(t, filepath.Join(path, "new.txt"), "draft\n")
			hook := f.hook("origin", "pre-receive", "exit 1")
			out, code := f.archive("idea")
			draft := f.ref(ideaDraft)
			if code == 0 || draft == "" || !strings.Contains(out, "its uncommitted changes also in "+ideaDraft) {
				t.Fatalf("a failed push, exit %d, draft %q:\n%s", code, draft, out)
			}
			f.nothingLost("idea", path)
			f.noTag("idea")
			if err := os.Remove(hook); err != nil {
				t.Fatal(err)
			}
			edit(f, path)
			out, code = f.archive("idea")
			if f.ref(ideaDraft) != draft {
				t.Error("the draft was overwritten")
			}
			if name == "same content" {
				if _, err := os.Stat(path); code != 0 || !os.IsNotExist(err) {
					t.Errorf("the archive did not go on, exit %d:\n%s", code, out)
				}
				return
			}
			if code == 0 || !strings.Contains(out, "choose a different --name") {
				t.Errorf("another draft was taken for the saved one, exit %d:\n%s", code, out)
			}
			f.nothingLost("idea", path)
			f.noTag("idea")
		})
	}
}

// TestWorktreeArchiveRefusesBeforeTag: what a tag and a draft do not keep stops
// the archive with nothing made.
func TestWorktreeArchiveRefusesBeforeTag(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		prep func(t *testing.T, f *fixture, path string)
		want string
	}{
		{"ignored data", func(t *testing.T, _ *fixture, path string) {
			writeFile(t, filepath.Join(path, ".gitignore"), "*.dat\n")
			writeFile(t, filepath.Join(path, "kept.dat"), "data\n")
		}, "kept.dat"},
		{"a repository inside", func(t *testing.T, f *fixture, path string) {
			inner := filepath.Join(path, "inner")
			f.run(f.base, "git", "init", "-q", inner)
			f.commitIn(inner, ownEmail, "a.txt", "x\n")
		}, "a repository or submodule inside it changed"},
		{"a file stored with other bytes", func(t *testing.T, f *fixture, path string) {
			f.git("config", "core.autocrlf", "input")
			writeFile(t, filepath.Join(path, "a.txt"), "a\n")
			writeFile(t, filepath.Join(path, "dos.txt"), "dos\r\n")
		}, "git stores dos.txt with other bytes than the file has"},
		{"an index in conflict", func(_ *testing.T, f *fixture, path string) {
			blob := strings.TrimSpace(f.gitIn(path, "rev-parse", "HEAD:idea.txt"))
			f.exec(path, fmt.Sprintf("100644 %s 2\tidea.txt\n100644 %s 3\tidea.txt\n", blob, blob), "git", "update-index", "--index-info")
		}, "idea.txt: unmerged"},
		{"a locked worktree", func(_ *testing.T, f *fixture, path string) {
			f.git("worktree", "lock", "--reason", "on a stick", path)
		}, "it is locked: on a stick"},
		{"a process in it", func(t *testing.T, _ *fixture, path string) {
			cat := exec.Command("cat")
			cat.Dir = path
			in, err := cat.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cat.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				in.Close()
				if err := cat.Wait(); err != nil {
					t.Error(err)
				}
			})
		}, "in use by cat, pid "},
		{"a commit of another author", func(_ *testing.T, f *fixture, path string) {
			f.commitIn(path, "other@example.com", "foreign.txt", "x\n")
		}, "is not by an author of worktree_clean.authors"},
		{"changes and a commit of another author", func(t *testing.T, f *fixture, path string) {
			f.commitIn(path, "other@example.com", "foreign.txt", "x\n")
			writeFile(t, filepath.Join(path, "new.txt"), "x\n")
		}, "is not by an author of worktree_clean.authors"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, path := ideaRepo(t, ownEmail)
			c.prep(t, f, path)
			out, code := f.archive("idea")
			if code == 0 || !strings.Contains(out, c.want) {
				t.Errorf("exit %d, the output lacks %q:\n%s", code, c.want, out)
			}
			f.nothingLost("idea", path)
			f.noTag("idea")
			if f.ref(ideaDraft) != "" {
				t.Error("a draft was made")
			}
		})
	}
}

// TestWorktreeArchiveLooksAgain: what changes after the snapshot stops the
// removal.
func TestWorktreeArchiveLooksAgain(t *testing.T) {
	t.Parallel()
	inTree := func(path, script string) string { return "cd " + path + " && env -i PATH=\"$PATH\" " + script }
	for _, c := range []struct {
		name   string
		dirty  bool
		script func(f *fixture, path string) string
		want   string
	}{
		{"a file of a clean tree", false, func(_ *fixture, path string) string { return inTree(path, "touch late.txt") }, "changed meanwhile"},
		{"a file of a changed tree", true, func(_ *fixture, path string) string { return inTree(path, "touch late.txt") }, "changed meanwhile"},
		{"the index", true, func(_ *fixture, path string) string { return inTree(path, "git add new.txt") }, "changed meanwhile"},
		{"a tree made clean", true, func(_ *fixture, path string) string { return inTree(path, "git clean -q -f") }, "changed meanwhile"},
		{"HEAD of a clean tree", false, func(_ *fixture, path string) string {
			return inTree(path, "git -c core.hooksPath=/dev/null -c user.name=A -c user.email="+ownEmail+" commit -q --allow-empty -m late")
		}, "changed meanwhile"},
		{"ignored data", false, func(_ *fixture, path string) string {
			return inTree(path, "sh -c 'echo \"*.dat\" > .git-ignored; git config core.excludesFile "+path+"/../excluded; echo \"*.dat\" > ../excluded; rm .git-ignored; echo x > late.dat'")
		}, "late.dat"},
		{"a process", false, func(f *fixture, path string) string {
			return "(cd " + path + " && cat < " + filepath.Join(f.base, "fifo") + ") >/dev/null 2>&1 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&- &"
		}, "in use by "},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, path := ideaRepo(t, ownEmail)
			if c.dirty {
				writeFile(t, filepath.Join(path, "new.txt"), "draft\n")
			}
			if c.name == "a process" {
				fifo := filepath.Join(f.base, "fifo")
				f.run(f.base, "mkfifo", fifo)
				t.Cleanup(func() {
					w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
					if err != nil {
						t.Error(err)
						return
					}
					w.Close()
				})
			}
			f.hook("origin", "post-receive", c.script(f, path))
			out, code := f.archive("idea")
			if code == 0 || !strings.Contains(out, c.want) || !strings.Contains(out, `tag "archive/idea" is saved`) {
				t.Errorf("exit %d, the output lacks %q:\n%s", code, c.want, out)
			}
			f.nothingLost("idea", path)
		})
	}
}

// TestWorktreeArchiveRemoteBranchStays: the branch goes from a remote only with
// its work in the tag there, by the user's own commits and out of any pull
// request.
func TestWorktreeArchiveRemoteBranchStays(t *testing.T) {
	t.Parallel()
	overSSH := func(f *fixture, script string) {
		f.fake("open-prs", script)
		f.fake("here-ssh", `for last; do :; done; exec sh -c "$last"`)
		f.env = append(f.env, "GIT_SSH_COMMAND="+filepath.Join(f.base, "fake-bin", "here-ssh"), "GIT_SSH_VARIANT=simple")
		f.git("remote", "set-url", "origin", "ssh://git@example.org"+f.remote("origin"))
	}
	for _, c := range []struct {
		name, authors string
		prep          func(f *fixture, path string)
		want          string
		gone          bool
	}{
		{"goes", ownEmail, func(*fixture, string) {}, "remote branch idea removed from origin", true},
		{"older than the tag", ownEmail, func(f *fixture, path string) { f.commitIn(path, ownEmail, "more.txt", "x\n") }, "remote branch idea removed from origin", true},
		{"newer than the tag", ownEmail, func(f *fixture, path string) { f.gitIn(path, "reset", "-q", "--hard", "HEAD^") }, "it has commits the tag does not keep", false},
		{"no authors", "", func(*fixture, string) {}, "worktree_clean.authors of the user config names no authors", false},
		{"a pull request", ownEmail, func(f *fixture, _ string) { overSSH(f, "echo idea") }, "an open pull request comes from it or goes to it", false},
		{"pull requests not known", ownEmail, func(f *fixture, _ string) { overSSH(f, "exit 3") }, "its open pull requests are not known: open-prs: exit status 3", false},
		{"no pull request", ownEmail, func(f *fixture, _ string) { overSSH(f, "echo other") }, "remote branch idea removed from origin", true},
		{"two push URLs", ownEmail, func(f *fixture, _ string) {
			f.twoPushURLs()
		}, "origin pushes to another URL than it reads", false},
		{"the default branch", ownEmail, func(f *fixture, _ string) {
			f.git("--git-dir="+f.remote("origin"), "symbolic-ref", "HEAD", "refs/heads/idea")
		}, "it is the default branch there", false},
		// The trunk here has a commit the trunk of origin lost: there it is the
		// branch's own, of another author.
		{"foreign on origin", ownEmail, func(f *fixture, path string) {
			f.write("foreign.txt", "x\n")
			f.commitAs("other@example.com", "foreign")
			f.git("push", "-q", "origin", "main")
			f.gitIn(path, "reset", "-q", "--hard", "main")
			f.commitIn(path, ownEmail, "idea.txt", "idea\n")
			f.git("push", "-q", "-f", "origin", "idea")
			f.hook("origin", "post-receive", "env -i PATH=\"$PATH\" git update-ref refs/heads/main main^")
		}, "is not by an author of worktree_clean.authors", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, path := ideaRepo(t, c.authors)
			c.prep(f, path)
			out, code := f.archive("idea")
			if code != 0 || !strings.Contains(out, c.want) {
				t.Errorf("exit %d, the output lacks %q:\n%s", code, c.want, out)
			}
			if f.onOrigin("idea") == c.gone {
				t.Errorf("idea on origin = %v:\n%s", f.onOrigin("idea"), out)
			}
			if f.ref("refs/heads/idea") != "" || f.ref("refs/tags/archive/idea") == "" {
				t.Errorf("the branch was not archived:\n%s", out)
			}
		})
	}
	t.Run("a release branch", func(t *testing.T) {
		f := contentRepo(t, ownEmail)
		f.pushBranch("release/x", func() { f.own("idea.txt", "idea\n") })
		out, code := f.archive("release/x")
		if code != 0 || !f.onOrigin("release/x") || !strings.Contains(out, "a release or hotfix branch goes only once it is in the trunk") {
			t.Errorf("exit %d:\n%s", code, out)
		}
	})
	t.Run("a remote without the tag", func(t *testing.T) {
		f, path := ideaRepo(t, ownEmail)
		f.addRemote("second", filepath.Join(f.base, "second.git"))
		if err := os.CopyFS(f.remote("second"), os.DirFS(bareTemplate)); err != nil {
			t.Fatal(err)
		}
		f.git("push", "-q", "second", "main", "idea")
		f.git("--git-dir="+f.remote("second"), "symbolic-ref", "HEAD", "refs/heads/main")
		f.write(".graft.yaml", "schema: 1\nversion: {mode: file}\npush: {remotes: [origin]}\n")
		f.commitAs(ownEmail, "push to origin")
		f.git("push", "-q", "origin", "main")
		out, code := f.archive("idea")
		if code != 0 || !strings.Contains(out, "remote branch idea removed from origin") || !strings.Contains(out, "remote branch idea remains on second: the tag is not there") {
			t.Errorf("exit %d:\n%s", code, out)
		}
		if _, code := f.tryGit("ls-remote", "--exit-code", f.remote("second"), "refs/heads/idea"); code != 0 {
			t.Error("the branch went from a remote without the tag")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("the worktree is still there: %v", err)
		}
	})
}
