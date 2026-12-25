package main

import (
	"strings"
	"testing"
)

func sparseCommitRepo(t *testing.T, gate string) *fixture {
	t.Helper()
	f := newRepo(t, map[string]string{
		".graft.yaml":     "schema: 1\nversion: {mode: none}\ngate:\n" + gate,
		".gitignore":      "other/*.log\n",
		"keep/inside.txt": "base\n",
		"other/o.txt":     "outside sparse checkout\n",
	})
	f.git("-c", "core.hooksPath=/dev/null", "add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "chore: base")
	f.git("sparse-checkout", "set", "--cone", "keep")
	return f
}

func checkSparseIndex(t *testing.T, f *fixture) {
	t.Helper()
	if got := f.git("status", "--short"); got != "" {
		t.Errorf("sparse checkout has work-tree changes after commit:\n%s", got)
	}
	if got := f.git("ls-files", "-t", "other/o.txt"); got != "S other/o.txt" {
		t.Errorf("other/o.txt index flag = %q, want S", got)
	}
	if _, code := f.tryGit("cat-file", "-e", "HEAD:other/o.txt"); code != 0 {
		t.Errorf("other/o.txt is missing from HEAD")
	}
}

func TestCommitKeepsSparseIndexFlagsAcrossCommits(t *testing.T) {
	t.Parallel()
	f := sparseCommitRepo(t, "  - [sh, -c, 'true']\n")
	if got := f.git("ls-files", "-t", "other/o.txt"); got != "S other/o.txt" {
		t.Fatalf("test setup did not mark other/o.txt skipped: %q", got)
	}
	if got := f.git("ls-files", "--error-unmatch", "keep/inside.txt"); strings.TrimSpace(got) == "" {
		t.Fatal("test setup did not keep the in-scope file")
	}

	f.write("keep/inside.txt", "first change\n")
	f.mustGraft("commit", "-m", "feat: first")
	checkSparseIndex(t, f)

	f.write("keep/inside.txt", "second change\n")
	f.mustGraft("commit", "-m", "feat: second")
	checkSparseIndex(t, f)
}

func TestRestageOverMovedHeadKeepsSparseIndexFlags(t *testing.T) {
	t.Parallel()
	f := sparseCommitRepo(t, "")
	branch := f.git("symbolic-ref", "--short", "HEAD")
	f.git("switch", "-q", "-c", "side")
	f.write("side.txt", "side\n")
	f.mustPlainCommit("feat: side")
	f.git("switch", "-q", branch)
	f.write("keep/inside.txt", "changed\n")
	moveHeadBeforeGit(t, f, "diff --cached", "merge -q --ff-only side")
	out, code := f.graft("", "commit", "-m", "feat: moved")
	if code == 0 || !strings.Contains(out, "HEAD moved from") {
		t.Fatalf("commit did not refuse moved HEAD (exit %d):\n%s", code, out)
	}
	if got := f.git("ls-files", "-t", "other/o.txt"); got != "S other/o.txt" {
		t.Errorf("sparse flag after refusal = %q, want S", got)
	}
}

func TestRestageOverMovedHeadKeepsManualSkipWorktreeChangeOut(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
		"keep.txt":    "base\n", "other/p.txt": "committed\n",
	})
	f.git("-c", "core.hooksPath=/dev/null", "add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "chore: base")
	branch := f.git("symbolic-ref", "--short", "HEAD")
	f.git("switch", "-q", "-c", "side")
	f.write("side.txt", "side\n")
	f.mustPlainCommit("feat: side")
	f.git("switch", "-q", branch)
	f.git("update-index", "--skip-worktree", "other/p.txt")
	f.write("other/p.txt", "local hidden change\n")
	f.write("keep.txt", "changed\n")
	moveHeadBeforeGit(t, f, "diff --cached", "merge -q --ff-only side")
	out, code := f.graft("", "commit", "-m", "feat: moved")
	if code == 0 || !strings.Contains(out, "HEAD moved from") {
		t.Fatalf("commit did not refuse moved HEAD (exit %d):\n%s", code, out)
	}
	if got := f.git("show", ":other/p.txt"); got != "committed" {
		t.Errorf("index retained hidden content %q", got)
	}
	if got := f.git("ls-files", "-t", "other/p.txt"); got != "S other/p.txt" {
		t.Errorf("manual skip-worktree flag = %q, want S", got)
	}
}

func TestCommitKeepsIgnoredFileOutsideSparseCone(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml":     "schema: 1\nversion: {mode: none}\n",
		".gitignore":      "other/*.log\n",
		"keep/inside.txt": "base\n",
		"other/o.txt":     "tracked outside sparse checkout\n",
	})
	f.git("-c", "core.hooksPath=/dev/null", "add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "chore: base")
	f.git("sparse-checkout", "set", "--cone", "keep")
	f.write("other/local.log", "keep this ignored file\n")
	f.write("keep/inside.txt", "changed\n")
	f.mustGraft("commit", "-m", "feat: change")
	if got := f.read("other/local.log"); got != "keep this ignored file\n" {
		t.Errorf("ignored file outside the cone = %q, want its contents preserved", got)
	}
}

func TestCommitKeepsManualSkipWorktreeAcrossCommits(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml":     "schema: 1\nversion: {mode: none}\n",
		"keep/inside.txt": "base\n",
		"other/p.txt":     "committed content\n",
	})
	f.git("-c", "core.hooksPath=/dev/null", "add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "chore: base")
	f.git("update-index", "--skip-worktree", "other/p.txt")
	f.write("other/p.txt", "local hidden change\n")
	f.write("keep/inside.txt", "first change\n")
	f.mustGraft("commit", "-m", "feat: first")

	f.write("keep/inside.txt", "second change\n")
	f.mustGraft("commit", "-m", "feat: second")
	if got := f.git("ls-files", "-t", "other/p.txt"); got != "S other/p.txt" {
		t.Errorf("manual skip-worktree flag = %q, want S", got)
	}
	if got := f.git("show", "HEAD:other/p.txt"); got != "committed content" {
		t.Errorf("HEAD:other/p.txt = %q, want the original committed content", got)
	}
}
