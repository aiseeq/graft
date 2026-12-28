package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/tasks"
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

// addWorktreeSetup makes every work tree run step first, from the tag on.
func addWorktreeSetup(t *testing.T, repo *gitx.Repo, step string) {
	t.Helper()
	path := filepath.Join(repo.Root, ".graft.yaml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(config)+fmt.Sprintf("  prepare:\n    run: [{sh: %q}]\nworktree: {setup: [prepare]}\n", step))
	gittest.Run(t, repo.Root, "commit", "-am", "chore: prepare work trees")
	gittest.Run(t, repo.Root, "tag", "-f", "v1.0.0")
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
		setup  string // what the merge runs in its tree first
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
		"tickets alone since the tag": {next: install, runs: 1, before: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			commitFiles(t, repo.Root, "docs: by hand", map[string]string{"docs/tasks/first.md": "text\n"})
		}},
		"tickets alone between two merges": {next: install, runs: 2, before: func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo) {
			mergeChange(t, a, repo, "first")
			commitFiles(t, repo.Root, "docs: by hand", map[string]string{"docs/tasks/first.md": "text\n", "docs/tasks-archive/second.md": "text\n"})
			gittest.Run(t, repo.Root, "mv", "docs/tasks/first.md", "docs/tasks-archive/first.md")
			gittest.Run(t, repo.Root, "commit", "-m", "docs: close")
		}},
		"a ticket and another file between two merges": {next: install, runs: 3, before: func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo) {
			mergeChange(t, a, repo, "first")
			commitFiles(t, repo.Root, "docs: by hand", map[string]string{"docs/tasks/first.md": "text\n", "docs/guide.md": "text\n"})
		}},
		"code beside the tickets between two merges": {next: install, runs: 3, before: func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo) {
			mergeChange(t, a, repo, "first")
			commitFiles(t, repo.Root, "docs: by hand", map[string]string{"docs/tasks/probe.txt": "text\n"})
		}},
		"a file moved to the tickets between two merges": {next: install, runs: 3, before: func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo) {
			commitFiles(t, repo.Root, "docs: by hand", map[string]string{"guide.md": "text\n"})
			gittest.Run(t, repo.Root, "tag", "-f", "v1.0.0")
			mergeChange(t, a, repo, "first")
			if err := os.MkdirAll(filepath.Join(repo.Root, "docs", "tasks"), 0o755); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, repo.Root, "mv", "guide.md", "docs/tasks/guide.md")
			gittest.Run(t, repo.Root, "commit", "-m", "docs: move")
		}},
		"no gate saw the last commit": {next: release, runs: 2, after: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			commitUngated(t, repo)
		}},
		"graft gate minds an ignored file": {next: onDemand, runs: 2, step: "test ! -f local.conf || test ! -d .git", after: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			writeTestFile(t, filepath.Join(repo.Root, "local.conf"), "of this checkout\n")
		}},
		"install without what the gate makes in a directory there already": {next: install, runs: 2, step: "mkdir -p out; echo made > out/file", setup: "mkdir out"},
		"install without what the gate makes":                              {next: install, runs: 2, step: "mkdir -p out; echo made > out/file"},
		"release without what the gate makes":                              {next: release, runs: 1, step: "mkdir -p out; echo made > out/file"},
		"the gate made an ignored source":                                  {next: release, runs: 2, step: "echo package projecta > ignored.go"},
		"the gate reads the message":                                       {next: release, runs: 2, step: `: "$GRAFT_COMMIT_MESSAGE_FILE"`},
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
			if tc.setup != "" {
				addWorktreeSetup(t, repo, tc.setup)
			}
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

// The third try of a gate whose checkout keeps changing takes the pass of the
// commit back too when it is red.
func TestRedThirdTryDropsThePassOfTheMerge(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "broken")
	a, repo, counter := mergeApp(t, `test ! -e '`+broken+`'`)
	mergeChange(t, a, repo, "last")
	writeTestFile(t, broken, "")
	calls := 0
	gatePassKeyHook = func(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, configBytes []byte) (string, map[string]string, error) {
		hook := gatePassKeyHook
		gatePassKeyHook = nil
		defer func() { gatePassKeyHook = hook }()
		key, parts, err := gatePassKey(ctx, repo, cfg, r, base, configBytes)
		calls++
		return fmt.Sprintf("%s-%d", key, calls), parts, err
	}
	t.Cleanup(func() { gatePassKeyHook = nil })
	if err := a.Gate(t.Context()); err == nil {
		t.Fatal("the broken gate passed")
	}
	gatePassKeyHook = nil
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

// On a branch the gate of a module raise looks at what changed since the branch
// point, as the gate of the checkout does, not at the trunk since the tag.
func TestRaiseOnABranchIsGatedFromItsBranchPoint(t *testing.T) {
	record := filepath.Join(t.TempDir(), "bases")
	root, _, _ := installRaiseProject(t, "none", fmt.Sprintf("[{sh: %q}]", `printf '%s\n' "$GRAFT_GATE_BASE" >> '`+record+`'`))
	gittest.Run(t, root, "remote", "set-head", "origin", "main")
	point := gittest.Run(t, root, "rev-parse", "HEAD")
	gittest.Run(t, root, "switch", "-q", "-c", "work")
	writeTestFile(t, filepath.Join(root, "note.md"), "on the branch\n")
	gittest.Run(t, root, "add", "note.md")
	gittest.Run(t, root, "commit", "-m", "branch")
	a := newGatePassAppForRoot(root)
	if err := a.Run(t.Context(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, a.stderr.String())
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != point {
		t.Errorf("bases of the gates = %q, want the branch point %s once\n%s", got, point, a.stderr.String())
	}
}

// A long history of merges without a tag is searched in one go.
func TestCommitPassCoversALongChain(t *testing.T) {
	_, repo, _ := mergeApp(t, "")
	want := gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	base, tree := want, gittest.Run(t, repo.Root, "rev-parse", "HEAD^{tree}")
	var last gatePassEntry
	const links = 300
	for i := range links {
		head := gittest.Run(t, repo.Root, "commit-tree", "-p", base, "-m", fmt.Sprint(i), tree)
		last = gatePassEntry{Schema: 1, Kind: "full-gate", Head: head, Tree: tree, Base: base, Time: time.Now()}
		dir, err := commitPassesDir(head)
		if err != nil {
			t.Fatal(err)
		}
		if err := storeGatePass(dir, "pass", last); err != nil {
			t.Fatal(err)
		}
		base = head
	}
	if covers, err := commitPassCovers(repo, last, want); err != nil || !covers {
		t.Fatalf("a chain of %d passes covers = %v, %v", links, covers, err)
	}
	middle := strings.Fields(gittest.Run(t, repo.Root, "rev-list", last.Head))[links/2]
	dir, err := commitPassesDir(middle)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if covers, err := commitPassCovers(repo, last, want); err != nil || covers {
		t.Errorf("a chain with a gap covers = %v, %v", covers, err)
	}
}
