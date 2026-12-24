package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gitRunsOf counts the runs of a git command while do works.
func gitRunsOf(t *testing.T, command string, do func()) int {
	t.Helper()
	trace := filepath.Join(t.TempDir(), "trace")
	t.Setenv("GIT_TRACE", trace)
	do()
	t.Setenv("GIT_TRACE", "0")
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "trace: built-in: git "+command+" ")
}

// TestReplaysReadATreeAndABlobOnce: a release asks about the same port and the
// same deployed commit once per candidate, and a tree or a blob does not change
// under its hash.
func TestReplaysReadATreeAndABlobOnce(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	r := newEmptyWithheldRepo(t)
	r.writePath("VERSION", new("1\n"))
	r.writePath("work.txt", new("before\n"))
	base := r.commitAll("base")
	r.git("checkout", "-q", "-b", "source", base)
	r.writePath("VERSION", new("2\n"))
	r.writePath("work.txt", new("fixed\n"))
	source := r.commitAll("fix: PROJ-123 work")
	r.git("checkout", "-q", "-b", "release", base)
	r.writePath("VERSION", new("9\n"))
	r.writePath("work.txt", new("fixed\n"))
	port := r.commitAll("fix: PROJ-123 port")
	replay := func() {
		t.Helper()
		same, err := replayVersionPortGroup(r.repo, port, []deliveredCommit{{sha: source}}, versionPortTargets("VERSION"))
		if err != nil || !same {
			t.Fatalf("the replay is %t, %v; want the port to have the work", same, err)
		}
	}
	replay()
	// The tree of its own merge is asked of the repository, then of the
	// objects of the replay.
	if n := gitRunsOf(t, "ls-tree", replay); n > 2 {
		t.Errorf("a second replay ran git ls-tree %d times, want only the 2 for the tree of its own merge", n)
	}
	if n := gitRunsOf(t, "cat-file", replay); n > 0 {
		t.Errorf("a second replay read %d blobs again, want none", n)
	}
}

// TestVersionBlobTreeFollowsAMovingName: only a full hash names the same tree
// forever.
func TestVersionBlobTreeFollowsAMovingName(t *testing.T) {
	r := newEmptyWithheldRepo(t)
	r.writePath("a.txt", new("a\n"))
	r.commitAll("a")
	if _, err := versionBlobTree(r.repo, "HEAD"); err != nil {
		t.Fatal(err)
	}
	r.writePath("b.txt", new("b\n"))
	r.commitAll("b")
	tree, err := versionBlobTree(r.repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tree["b.txt"]; !ok {
		t.Errorf("the tree of HEAD is that of an earlier HEAD: %v", tree)
	}
}

func TestObjectMemoIsBoundedAndKeepsNoFailure(t *testing.T) {
	m := objectMemo[int]{size: 2}
	asked := 0
	ask := func(key string, err error) {
		t.Helper()
		if _, got := m.get(key, func() (int, error) { asked++; return asked, err }); got != nil && err == nil {
			t.Fatal(got)
		}
	}
	ask("a", errors.New("no such object"))
	ask("a", nil)
	ask("b", nil)
	ask("a", nil) // Kept, and used later than b.
	ask("c", nil) // Puts b out.
	if ask("a", nil); asked != 4 {
		t.Errorf("git was asked %d times, want 4: the failure, a, b and c", asked)
	}
	if ask("b", nil); asked != 5 || len(m.values) != 2 || len(m.keys) != 2 {
		t.Errorf("git was asked %d times and %d answers are kept, want b asked again and 2 kept", asked, len(m.values))
	}
}
