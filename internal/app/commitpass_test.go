package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// mergeApp is projectA at the tag v1.0.0, whose gate counts its runs in the
// file returned and then does step.
func mergeApp(t *testing.T, step string) (*gatePassTestApp, *gitx.Repo, string) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	a, repo := newGatePassAppFixture(t, gatePassShellConfig(`printf 'run\n' >> '`+counter+`'; `+step)+fmt.Sprintf(`tasks:
  install:
    run: [{install: source.txt, to: %q}]
`, t.TempDir()))
	writeTestFile(t, filepath.Join(repo.Root, "go.mod"), "module example.test/projecta\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(repo.Root, ".gitignore"), "ignored.go\nlocal.conf\nout/\n")
	gittest.Run(t, repo.Root, "add", ".gitignore", "go.mod")
	gittest.Run(t, repo.Root, "commit", "-m", "module")
	gittest.Run(t, repo.Root, "tag", "v1.0.0")
	return a, repo, counter
}

// mergeChange merges a branch that writes text to source.txt.
func mergeChange(t *testing.T, a *gatePassTestApp, repo *gitx.Repo, text string) {
	t.Helper()
	gittest.Run(t, repo.Root, "checkout", "-qb", "work-"+text)
	writeTestFile(t, filepath.Join(repo.Root, "source.txt"), text+"\n")
	gittest.Run(t, repo.Root, "commit", "-am", "feat: "+text)
	gittest.Run(t, repo.Root, "checkout", "-q", "main")
	if err := a.Merge(t.Context(), MergeOptions{Branch: "work-" + text}); err != nil {
		t.Fatalf("merge: %v\n%s", err, a.stderr.String())
	}
}

func commitUngated(t *testing.T, repo *gitx.Repo) {
	t.Helper()
	writeTestFile(t, filepath.Join(repo.Root, "by-hand.txt"), "by hand\n")
	gittest.Run(t, repo.Root, "add", "by-hand.txt")
	gittest.Run(t, repo.Root, "commit", "-m", "chore: by hand")
}

// A release and an install from a clone take the gate of the merge that made
// the commit, as long as gates looked at all that changed since the tag.
// graft gate asks about the checkout and runs.
func TestReleaseAndInstallTakeTheGateOfTheMerge(t *testing.T) {
	release := func(t *testing.T, a *gatePassTestApp) error { return a.gate(t.Context(), gateOfRelease) }
	install := func(t *testing.T, a *gatePassTestApp) error { return a.Run(t.Context(), nil, "install", nil) }
	onDemand := func(t *testing.T, a *gatePassTestApp) error { return a.Gate(t.Context()) }
	for name, tc := range map[string]struct {
		step   string // what the gate does besides
		before func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo)
		after  func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo)
		next   func(t *testing.T, a *gatePassTestApp) error
		runs   int // of the gate, the merges included
	}{
		"release": {next: release, runs: 1},
		"install": {next: install, runs: 1},
		"release after two merges": {next: release, runs: 2, before: func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo) {
			mergeChange(t, a, repo, "first")
		}},
		"install after two merges": {next: install, runs: 2, before: func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo) {
			mergeChange(t, a, repo, "first")
		}},
		"no gate saw a commit since the tag": {next: release, runs: 2, before: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			commitUngated(t, repo)
		}},
		"no gate saw a commit between two merges": {next: release, runs: 3, before: func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo) {
			mergeChange(t, a, repo, "first")
			commitUngated(t, repo)
		}},
		"no gate saw the last commit": {next: release, runs: 2, after: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			commitUngated(t, repo)
		}},
		"graft gate minds an ignored file": {next: onDemand, runs: 2, step: "test ! -f local.conf || test ! -d .git", after: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			writeTestFile(t, filepath.Join(repo.Root, "local.conf"), "of this checkout\n")
		}},
		"install without what the gate makes": {next: install, runs: 2, step: "mkdir -p out; echo made > out/file"},
		"release without what the gate makes": {next: release, runs: 1, step: "mkdir -p out; echo made > out/file"},
		"the gate made an ignored source":     {next: release, runs: 2, step: "echo package projecta > ignored.go"},
		"the gate reads the message":          {next: release, runs: 2, step: `: "$GRAFT_COMMIT_MESSAGE_FILE"`},
		"another input": {next: release, runs: 2, after: func(t *testing.T, _ *gatePassTestApp, _ *gitx.Repo) {
			t.Setenv("CGO_CFLAGS", "-O1 -DPROJECTA")
		}},
		"another graft": {next: release, runs: 2, after: func(_ *testing.T, a *gatePassTestApp, _ *gitx.Repo) {
			a.ToolVersion = "9.9.9"
		}},
		"no cache": {next: release, runs: 2, after: func(_ *testing.T, a *gatePassTestApp, _ *gitx.Repo) { a.NoCache = true }},
	} {
		t.Run(name, func(t *testing.T) {
			a, repo, counter := mergeApp(t, tc.step)
			if tc.before != nil {
				tc.before(t, a, repo)
			}
			mergeChange(t, a, repo, "last")
			if tc.after != nil {
				tc.after(t, a, repo)
			}
			err := tc.next(t, a)
			if got := countGatePassRuns(t, counter); got != tc.runs {
				t.Errorf("gate ran %d times, want %d; then %v\n%s", got, tc.runs, err, a.stderr.String())
			}
			if name != "graft gate minds an ignored file" && err != nil {
				t.Errorf("after the merge: %v\n%s", err, a.stderr.String())
			}
		})
	}
}

// A gate that fails on the commit takes back what the merge proved.
func TestRedGateDropsThePassOfTheMerge(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "broken")
	a, repo, counter := mergeApp(t, `test ! -e '`+broken+`'`)
	mergeChange(t, a, repo, "last")
	writeTestFile(t, broken, "")
	if err := a.Gate(t.Context()); err == nil {
		t.Fatal("the broken gate passed")
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if err := a.gate(t.Context(), gateOfRelease); err != nil {
		t.Fatal(err)
	}
	if got := countGatePassRuns(t, counter); got != 3 {
		t.Errorf("gate ran %d times, want 3: the merge, the red one and the release\n%s", got, a.stderr.String())
	}
}

// A pass of a commit stands for a gate as long as one of a checkout does. As a
// link to an older base it stays longer, and goes at last.
func TestOldCommitPasses(t *testing.T) {
	a, repo, counter := mergeApp(t, "")
	mergeChange(t, a, repo, "first")
	first := gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	ageCommitPasses(t, first, 2*gatePassAge)
	mergeChange(t, a, repo, "second")
	if err := a.gate(t.Context(), gateOfRelease); err != nil {
		t.Fatal(err)
	}
	if got := countGatePassRuns(t, counter); got != 2 {
		t.Fatalf("gate ran %d times, want 2: the old pass leads to the tag\n%s", got, a.stderr.String())
	}
	ageCommitPasses(t, gittest.Run(t, repo.Root, "rev-parse", "HEAD"), 2*gatePassAge)
	if err := a.gate(t.Context(), gateOfRelease); err != nil {
		t.Fatal(err)
	}
	if got := countGatePassRuns(t, counter); got != 3 {
		t.Fatalf("gate ran %d times, want 3: the pass of the commit is old\n%s", got, a.stderr.String())
	}
	dir := ageCommitPasses(t, first, 2*commitPassAge)
	mergeChange(t, a, repo, "third")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the passes of a commit gated %s ago are still there: %v", 2*commitPassAge, err)
	}
}

// ageCommitPasses moves the passes of commit head back by age and returns their
// directory.
func ageCommitPasses(t *testing.T, head string, age time.Duration) string {
	t.Helper()
	dir, err := commitPassesDir(head)
	if err != nil {
		t.Fatal(err)
	}
	passes, err := readCommitPasses(head)
	if err != nil || len(passes) == 0 {
		t.Fatalf("passes of %s: %d, %v", head, len(passes), err)
	}
	then := time.Now().Add(-age)
	for _, p := range passes {
		p.Time = then
		if err := storeGatePass(dir, strings.Join([]string{p.Parts[commitPart], p.Base}, "-"), p); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(dir, then, then); err != nil {
		t.Fatal(err)
	}
	return dir
}
