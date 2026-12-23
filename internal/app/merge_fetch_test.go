package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// mergeFetchFixture is a repository on main with a feature branch and bare
// remotes. The git graft runs is a script that logs each fetch and sources
// before and after, shell files a test may write, around the real one.
type mergeFetchFixture struct {
	t                  *testing.T
	base, root, script string
	stderr             bytes.Buffer
}

func newMergeFetchFixture(t *testing.T, cfg string, remotes ...string) *mergeFetchFixture {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	f := &mergeFetchFixture{t: t, base: base, root: filepath.Join(base, "work"), script: filepath.Join(base, "script")}
	gittest.Run(t, base, "init", "-q", "-b", "main", f.root)
	gittest.Run(t, f.root, "config", "user.name", "Reviewer")
	gittest.Run(t, f.root, "config", "user.email", "review@example.com")
	writeTestFile(t, filepath.Join(f.root, config.FileName), "schema: 1\nversion: {mode: none, reason: synthetic}\n"+cfg)
	gittest.Run(t, f.root, "add", "-A")
	gittest.Run(t, f.root, "commit", "-qm", "chore: base")
	for _, remote := range remotes {
		gittest.Run(t, base, "init", "-q", "--bare", "-b", "main", f.remote(remote))
		gittest.Run(t, f.root, "remote", "add", remote, f.remote(remote))
		gittest.Run(t, f.root, "push", "-q", remote, "main")
		gittest.Run(t, f.root, "fetch", "-q", remote)
		gittest.Run(t, f.root, "remote", "set-head", remote, "main")
	}
	gittest.Run(t, f.root, "branch", "-q", "--set-upstream-to", remotes[0]+"/main", "main")
	gittest.Run(t, f.root, "switch", "-q", "-c", "feature/PROJ-123")
	writeTestFile(t, filepath.Join(f.root, "feature.txt"), "feature\n")
	gittest.Run(t, f.root, "add", "-A")
	gittest.Run(t, f.root, "commit", "-qm", "feat: feature")
	gittest.Run(t, f.root, "switch", "-q", "main")

	writeTestFile(t, filepath.Join(f.script, "git"), fmt.Sprintf(`#!/bin/sh
dir=%q real=%q
case "$1 $2" in 'fetch --quiet') echo "$3" >> "$dir/fetches";; esac
n=$(cat "$dir/fetches" 2>/dev/null | wc -l)
[ ! -e "$dir/before" ] || . "$dir/before"
"$real" "$@"
code=$?
[ ! -e "$dir/after" ] || . "$dir/after"
exit $code
`, f.script, git))
	if err := os.Chmod(filepath.Join(f.script, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", f.script+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

func (f *mergeFetchFixture) remote(name string) string {
	return filepath.Join(f.base, name+".git")
}

// fetches are the remotes fetched so far, in order.
func (f *mergeFetchFixture) fetches() []string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.script, "fetches"))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return strings.Fields(string(data))
}

// snapshot runs a merge up to the end of resolveTrunkSnapshot.
func (f *mergeFetchFixture) snapshot() (*mergeState, bool, error) {
	f.t.Helper()
	repo, err := gitx.Open(f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	cfg, err := config.Load(f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	a := &App{Dir: f.root, Stdout: io.Discard, Stderr: &f.stderr}
	s := &mergeState{a: a, ctx: f.t.Context(), repo: repo, cfg: cfg, opts: MergeOptions{Branch: "feature/PROJ-123"}}
	if err := s.checkBeforeStart(); err != nil {
		f.t.Fatal(err)
	}
	stable, err := s.resolveTrunkSnapshot()
	return s, stable, err
}

func TestMergeSnapshotFetchesEachRemoteOnce(t *testing.T) {
	f := newMergeFetchFixture(t, "push: {remotes: [origin, mirror]}\n", "origin", "mirror")
	_, stable, err := f.snapshot()
	if err != nil || !stable {
		t.Fatalf("snapshot of a still trunk: stable %v, %v", stable, err)
	}
	if got := f.fetches(); !slices.Equal(got, []string{"origin", "mirror"}) {
		t.Errorf("fetches = %v, want each remote once", got)
	}
}

// TestMergeSnapshotFetchesARemoteOnlyTheTrunkNames: the first fetches go by
// the config of the work tree; a push remote only the trunk's config names
// has had none and gets it.
func TestMergeSnapshotFetchesARemoteOnlyTheTrunkNames(t *testing.T) {
	f := newMergeFetchFixture(t, "push: {remotes: [origin, mirror]}\n", "origin", "mirror")
	writeTestFile(t, filepath.Join(f.root, config.FileName), "schema: 1\nversion: {mode: none, reason: synthetic}\npush: {remotes: [origin]}\n")
	s, stable, err := f.snapshot()
	if err != nil || !stable {
		t.Fatalf("snapshot: stable %v, %v", stable, err)
	}
	if got := f.fetches(); !slices.Equal(got, []string{"origin", "mirror"}) || !slices.Equal(s.pushTo, []string{"origin", "mirror"}) {
		t.Errorf("fetches = %v, push remotes %v, want the mirror fetched too", got, s.pushTo)
	}
}

func TestMergeSnapshotRepeatsAFailedFetch(t *testing.T) {
	const fail = `case "$1" in fetch) [ $n -gt %d ] || { echo 'no route to the remote' >&2; exit 128; };; esac` + "\n"
	t.Run("second succeeds", func(t *testing.T) {
		f := newMergeFetchFixture(t, "", "origin")
		writeTestFile(t, filepath.Join(f.script, "before"), fmt.Sprintf(fail, 1))
		_, stable, err := f.snapshot()
		if err != nil || !stable {
			t.Fatalf("snapshot after a repeated fetch: stable %v, %v", stable, err)
		}
		if got := f.fetches(); !slices.Equal(got, []string{"origin", "origin"}) {
			t.Errorf("fetches = %v, want the failed one repeated", got)
		}
		if !strings.Contains(f.stderr.String(), "initial fetch origin failed while resolving trunk") {
			t.Errorf("the failed first fetch is not reported: %s", f.stderr.String())
		}
	})
	t.Run("second fails", func(t *testing.T) {
		f := newMergeFetchFixture(t, "", "origin")
		writeTestFile(t, filepath.Join(f.script, "before"), fmt.Sprintf(fail, 2))
		if _, _, err := f.snapshot(); err == nil || !strings.Contains(err.Error(), "git fetch origin: ") {
			t.Fatalf("snapshot after two failed fetches: %v, want a refusal", err)
		}
		if got := f.fetches(); len(got) != 2 {
			t.Errorf("fetches = %v, want two", got)
		}
	})
}

// TestMergeSnapshotFetchesAgainWhenTheTrunkMoved: a trunk ref that moves
// after its config was read is seen, and the next pass fetches.
func TestMergeSnapshotFetchesAgainWhenTheTrunkMoved(t *testing.T) {
	f := newMergeFetchFixture(t, "", "origin")
	rival := gittest.Run(t, f.root, "commit-tree", "main^{tree}", "-p", "main", "-m", "rival")
	writeTestFile(t, filepath.Join(f.script, "after"), fmt.Sprintf(`case "$1 $2" in show\ *:.graft.yaml)
	[ -e "$dir/moved" ] || { : > "$dir/moved"; "$real" push -q origin %s:refs/heads/main; };; esac
`, rival))
	s, stable, err := f.snapshot()
	if err != nil || !stable {
		t.Fatalf("snapshot: stable %v, %v", stable, err)
	}
	if s.A != rival {
		t.Errorf("snapshot A = %s, want the moved trunk %s", s.A, rival)
	}
	if got := f.fetches(); !slices.Equal(got, []string{"origin", "origin"}) {
		t.Errorf("fetches = %v, want one before the snapshot and one of the second pass", got)
	}
}

// TestMergeRefusesATrunkMovedAfterTheFirstFetch: what the skipped fetch would
// have seen is seen by the fetch before publishing.
func TestMergeRefusesATrunkMovedAfterTheFirstFetch(t *testing.T) {
	f := newMergeFetchFixture(t, "", "origin")
	rival := gittest.Run(t, f.root, "commit-tree", "main^{tree}", "-p", "main", "-m", "rival")
	gittest.Run(t, f.root, "push", "-q", "origin", rival+":refs/heads/rival")
	// Moved on the remote alone: a push would move the remote-tracking ref too.
	writeTestFile(t, filepath.Join(f.script, "after"), fmt.Sprintf(`case "$1:$n" in fetch:1)
	"$real" --git-dir=%q update-ref refs/heads/main %s;; esac
`, f.remote("origin"), rival))
	before := gittest.Run(t, f.root, "rev-parse", "main")
	a := &App{Dir: f.root, Stdout: io.Discard, Stderr: &f.stderr}
	a.runCommitGate = func(context.Context, *gitx.Repo, *config.Config, string, string) error { return nil }
	err := a.Merge(t.Context(), MergeOptions{Branch: "feature/PROJ-123"})
	if err == nil || !strings.Contains(err.Error(), "remote origin trunk is not an ancestor of merge result") {
		t.Fatalf("Merge = %v, want a refusal before publishing\n%s", err, f.stderr.String())
	}
	if got := gittest.Run(t, f.remote("origin"), "rev-parse", "main"); got != rival {
		t.Errorf("remote trunk = %s, want the rival %s", got, rival)
	}
	if got := gittest.Run(t, f.root, "rev-parse", "main"); got != before {
		t.Errorf("local trunk moved to %s", got)
	}
}
