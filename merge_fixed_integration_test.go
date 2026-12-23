package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixedMergeRepo is a repository with merge.tree: fixed and branches b1 to b4.
// Its gate writes the path of the merge tree and then runs while hold exists.
func fixedMergeRepo(t *testing.T) (f *fixture, log, hold string) {
	t.Helper()
	f = mergeRepo(t, "origin")
	log, hold = filepath.Join(f.base, "trees"), filepath.Join(f.base, "hold")
	f.env = append(f.env, "XDG_CACHE_HOME="+t.TempDir())
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none, reason: test}\nmerge: {tree: fixed}\ngate:\n  - sh: 'pwd >> "+log+"; while test -e "+hold+"; do echo x > ignored; sleep 0.05; done; test ! -e left'\n")
	f.write(".gitignore", "ignored\nleft\n")
	f.mustPlainCommit("chore: gate")
	f.git("push", "-q", "origin", "main")
	for _, branch := range []string{"b1", "b2", "b3", "b4"} {
		f.git("switch", "-q", "-c", branch, "main")
		f.write(branch, branch)
		f.mustPlainCommit("feat: " + branch)
	}
	f.git("switch", "-q", "main")
	return f, log, hold
}

func mergeTrees(log string) []string {
	data, err := os.ReadFile(log)
	if err != nil {
		return nil
	}
	return strings.Fields(string(data))
}

// TestMergeFixedTreeKilled: while a gate of a killed merge still runs in the
// fixed tree, the next merge goes to a temporary one; then the leftover goes.
func TestMergeFixedTreeKilled(t *testing.T) {
	f, log, hold := fixedMergeRepo(t)
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(hold) })
	killed := startGraft(t, f, "merge", "b1")
	waitFor(t, func() bool { return len(mergeTrees(log)) == 1 })
	fixed := mergeTrees(log)[0]
	//nolint:raw-process-kill the gate must outlive the graft that started it.
	if err := killed.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-killed.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the killed graft did not end")
	}
	next := startGraft(t, f, "merge", "b2")
	waitFor(t, func() bool { return len(mergeTrees(log)) == 2 })
	if second := mergeTrees(log)[1]; second == fixed || !strings.Contains(next.out.String(), "using a temporary tree: a process works in "+filepath.Dir(fixed)) {
		t.Errorf("the second tree is %s, the first %s\n%s", second, fixed, next.out)
	}
	if err := os.WriteFile(filepath.Join(fixed, "left"), nil, 0o600); err != nil {
		t.Errorf("the tree in use is gone: %v", err)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	next.end(t)
	waitFor(t, func() bool {
		procs, _ := filepath.Glob("/proc/[0-9]*/cwd")
		for _, p := range procs {
			if dir, err := os.Readlink(p); err == nil && strings.HasPrefix(dir, fixed) {
				return false
			}
		}
		return true
	})
	got := f.mustGraft("merge", "b3")
	if third := mergeTrees(log)[2]; third != fixed || strings.Contains(got, "warning") {
		t.Errorf("the third tree is %s, want %s\n%s", third, fixed, got)
	}
	if list := f.git("worktree", "list"); strings.Contains(list, "\n") {
		t.Errorf("worktrees left:\n%s", list)
	}
}

// TestMergeFixedTreeTwoAtOnce: merges of one repository take turns in the
// fixed tree, and a clean run meanwhile leaves it alone.
func TestMergeFixedTreeTwoAtOnce(t *testing.T) {
	f, log, hold := fixedMergeRepo(t)
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(hold) })
	first := startGraft(t, f, "merge", "b1")
	waitFor(t, func() bool { return len(mergeTrees(log)) == 1 })
	second := startGraft(t, f, "merge", "b2")
	waitFor(t, func() bool { return strings.Contains(second.out.String(), "waiting") })
	if out := f.mustGraft("worktree", "clean", "--apply", "--min-age", "0s"); !strings.Contains(out, "(merge.tree: fixed): the repository lock is held") {
		t.Errorf("clean:\n%s", out)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	first.end(t)
	second.end(t)
	if trees := mergeTrees(log); len(trees) != 2 || trees[0] != trees[1] {
		t.Errorf("trees %v", trees)
	}
	for _, file := range []string{"b1", "b2"} {
		if f.read(file) != file {
			t.Errorf("%s is not merged", file)
		}
	}
}
