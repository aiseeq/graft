package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mainWorktreeLayout is a repository of a tool with a linked worktree beside
// it, whose shared git directory is not .git in the main checkout.
type mainWorktreeLayout struct {
	name string
	// checkout: git knows the main checkout; without one the main worktree is
	// the folder git lists first.
	checkout bool
	// make lays the repository out under f.base and returns its main worktree
	// and the linked one.
	make func(f *fixture, bin string) (main, linked string)
}

func mainWorktreeLayouts() []mainWorktreeLayout {
	separate := func(f *fixture, bin string) (tree, gitDir, linked string) {
		tree, gitDir = filepath.Join(f.base, "separate-tree"), filepath.Join(f.base, "git-metadata")
		linkedToolRepo(f, tree, bin, "--separate-git-dir", gitDir)
		return tree, gitDir, addLinkedTree(f, tree)
	}
	bare := func(f *fixture, bin, gitDir string) string {
		source := filepath.Join(f.base, "source")
		linkedToolRepo(f, source, bin)
		f.run(f.base, "git", "clone", "-q", "--bare", source, gitDir)
		return addLinkedTree(f, gitDir)
	}
	return []mainWorktreeLayout{
		{"submodule", true, func(f *fixture, bin string) (string, string) {
			source, tree := filepath.Join(f.base, "source"), filepath.Join(f.work, "nested")
			linkedToolRepo(f, source, bin)
			f.run(f.work, "git", "-c", "protocol.file.allow=always", "submodule", "add", "-q", source, "nested")
			return tree, addLinkedTree(f, tree)
		}},
		{"separate git dir", true, func(f *fixture, bin string) (string, string) {
			tree, _, linked := separate(f, bin)
			f.run(tree, "git", "config", "core.worktree", tree)
			return tree, linked
		}},
		{"separate git dir without core.worktree", false, func(f *fixture, bin string) (string, string) {
			_, gitDir, linked := separate(f, bin)
			return gitDir, linked
		}},
		{"bare", false, func(f *fixture, bin string) (string, string) {
			gitDir := filepath.Join(f.base, "bare-metadata")
			return gitDir, bare(f, bin, gitDir)
		}},
		{"bare in .git", false, func(f *fixture, bin string) (string, string) {
			hub := filepath.Join(f.base, "hub")
			return hub, bare(f, bin, filepath.Join(hub, ".git"))
		}},
	}
}

// linkedToolRepo makes a repository in dir whose untracked deps/ new worktrees
// link to the main one's, with the task deps that installs it and the task
// install that puts a Go binary into bin.
func linkedToolRepo(f *fixture, dir, bin string, initArgs ...string) {
	f.t.Helper()
	for name, content := range map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nworktree:\n  link:\n    - {key: [deps.lock], paths: [deps], setup: deps}\n" +
			"tasks:\n  deps:\n    run: [[sh, -c, 'mkdir -p deps && echo own > deps/mod.txt']]\n" +
			"  install:\n    run:\n      - {sh: 'mkdir -p bin; cp \"$BUILT_TOOL\" bin/tool || { go build -o bin/tool . && cp bin/tool \"$BUILT_TOOL\"; }'}\n      - {install: bin/tool, to: " + yamlQuote(bin) + "}\n",
		".gitignore": "deps\nbin/\n",
		"deps.lock":  "a 1\n",
		"go.mod":     "module example.com/tool\n\ngo 1.22\n",
		"main.go":    "package main\n\nfunc main() {}\n",
	} {
		writeFile(f.t, filepath.Join(dir, name), content)
	}
	f.run(dir, "git", append([]string{"init", "-q", "-b", "main"}, initArgs...)...)
	f.run(dir, "git", "add", "-A")
	f.run(dir, "git", "commit", "-q", "-m", "initial")
}

// addLinkedTree adds a worktree of the repository at repo on a branch of its
// own.
func addLinkedTree(f *fixture, repo string) string {
	f.t.Helper()
	linked := filepath.Join(f.base, "linked-tree")
	f.run(repo, "git", "worktree", "add", "-q", "-b", "side", linked)
	return linked
}

// TestMainWorktreeOutsideItsGitDirectory: where the shared git directory is
// not .git in the main checkout, the commands run in a linked worktree still
// take for the main worktree the checkout, or, when git knows none, the folder
// it lists first.
func TestMainWorktreeOutsideItsGitDirectory(t *testing.T) {
	t.Parallel()
	// Built in the linked worktree of the first layout, taken by the others.
	built := filepath.Join(t.TempDir(), "tool")
	for _, layout := range mainWorktreeLayouts() {
		t.Run(layout.name, func(t *testing.T) {
			f := newRepo(t, nil)
			base, err := filepath.EvalSymlinks(f.base)
			if err != nil {
				t.Fatal(err)
			}
			f.base, f.work = base, filepath.Join(base, "work")
			bin := filepath.Join(t.TempDir(), "bin")
			main, linked := layout.make(f, bin)
			writeFile(t, filepath.Join(main, "deps", "mod.txt"), "main\n")
			cache := t.TempDir()
			f.env = append(f.env, "XDG_CACHE_HOME="+cache, "BUILT_TOOL="+built)

			t.Run("setup unlinks", func(t *testing.T) {
				if err := os.Symlink(filepath.Join(main, "deps"), filepath.Join(linked, "deps")); err != nil {
					t.Fatal(err)
				}
				out, code := f.exec(linked, "", graftBin, "deps")
				if code != 0 {
					t.Fatalf("setup in the linked worktree: exit %d\n%s", code, out)
				}
				if got := readFile(t, filepath.Join(main, "deps", "mod.txt")); got != "main\n" {
					t.Errorf("setup wrote through the link into the main worktree: %q\n%s", got, out)
				}
				if got := readFile(t, filepath.Join(linked, "deps", "mod.txt")); got != "own\n" {
					t.Errorf("setup installed %q into the linked worktree\n%s", got, out)
				}
			})

			t.Run("install refuses", func(t *testing.T) {
				out, code := f.exec(linked, "", graftBin, "install")
				want := fmt.Sprintf("install tool: refusing Go binary without vcs.revision from linked worktree; go build does not embed VCS metadata there, install from the main worktree (%s) after merging\n", main)
				if code == 0 || !strings.Contains(out, want) {
					t.Errorf("install from the linked worktree: exit %d, want a refusal with %q\n%s", code, want, out)
				}
			})

			t.Run("worktree add links", func(t *testing.T) {
				out, code := f.exec(linked, "", graftBin, "worktree", "add", "added", "side")
				if code != 0 {
					t.Fatalf("worktree add: exit %d\n%s", code, out)
				}
				added := filepath.Join(cache, "worktrees", filepath.Base(main), "added")
				to, err := os.Readlink(filepath.Join(added, "deps"))
				if !layout.checkout {
					// The folder has no deps.lock to compare: the setup ran.
					if err == nil || readFile(t, filepath.Join(added, "deps", "mod.txt")) != "own\n" {
						t.Errorf("deps of the new worktree is a link to %q, want its own\n%s", to, out)
					}
					return
				}
				if err != nil || to != filepath.Join(main, "deps") {
					t.Fatalf("deps of the new worktree links to %q (%v), want the main worktree's\n%s", to, err, out)
				}
				writeFile(t, filepath.Join(added, "deps.lock"), "a 2\n")
				if out, _ := f.exec(added, "", graftBin, "gate"); !strings.Contains(out, "worktree.link deps: a link to the main worktree, but deps.lock differs from it: run graft deps") {
					t.Errorf("the gate does not warn of the stale link:\n%s", out)
				}
			})

			t.Run("worktree archive", func(t *testing.T) {
				out, code := f.exec(linked, "", graftBin, "worktree", "archive", "--list")
				if layout.checkout {
					if code != 0 {
						t.Errorf("worktree archive --list: exit %d\n%s", code, out)
					}
				} else if code == 0 || !strings.Contains(out, "open main worktree "+main+": ") {
					t.Errorf("worktree archive --list: exit %d, want a failure to open %s\n%s", code, main, out)
				}
			})
		})
	}
}
