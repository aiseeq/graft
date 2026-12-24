package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// pinnedApp is projectA with a tagged v1.0.0 and a commit after it. Its gate
// is the given step and install copies source.txt into dest.
func pinnedApp(t *testing.T, gate string) (a *gatePassTestApp, repo *gitx.Repo, tagged, dest string) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dest = t.TempDir()
	a, repo = newGatePassAppFixture(t, gatePassShellConfig(gate)+fmt.Sprintf(`tasks:
  install:
    run: [{install: source.txt, to: %q}]
`, dest))
	writeTestFile(t, filepath.Join(repo.Root, "go.mod"), "module example.test/projecta\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(repo.Root, ".gitignore"), "ignored.go\nout/\n")
	gittest.Run(t, repo.Root, "add", ".gitignore", "go.mod")
	gittest.Run(t, repo.Root, "commit", "-m", "module")
	gittest.Run(t, repo.Root, "tag", "v1.0.0")
	tagged = gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "after the tag\n")
	gittest.Run(t, repo.Root, "commit", "-a", "-m", "after the tag")
	return a, repo, tagged, dest
}

// The gate of the clone gets the base the gate of the main tree gets: the
// highest reachable version tag, not the commit being installed.
func TestInstallCloneGateBaseIsTheMainTrees(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		t.Run(fmt.Sprintf("dirty=%t", dirty), func(t *testing.T) {
			record := filepath.Join(t.TempDir(), "gate")
			a, repo, tagged, _ := pinnedApp(t, `printf '%s %s\n' "$GRAFT_GATE_BASE" "$PWD" >> '`+record+`'`)
			if dirty {
				writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "uncommitted\n")
			}
			if err := a.Run(t.Context(), nil, "install", nil); err != nil {
				t.Fatalf("install: %v\n%s", err, a.stderr.String())
			}
			data, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			base, root, _ := strings.Cut(strings.TrimSpace(string(data)), " ")
			if base != tagged {
				t.Errorf("GRAFT_GATE_BASE = %s, want the tag's commit %s", base, tagged)
			}
			if root == repo.Root {
				t.Errorf("the gate ran in the main tree, want the clone")
			}
		})
	}
}

// On a branch the base is the branch point, though the clone has a detached
// HEAD.
func TestInstallCloneGateBaseIsTheBranchPoint(t *testing.T) {
	record := filepath.Join(t.TempDir(), "gate")
	a, repo, _, _ := pinnedApp(t, `printf '%s %s\n' "$GRAFT_GATE_BASE" "$PWD" >> '`+record+`'`)
	point := gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	gittest.Run(t, repo.Root, "switch", "-q", "-c", "work")
	writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "on the branch\n")
	gittest.Run(t, repo.Root, "commit", "-a", "-m", "branch")
	if err := a.Run(t.Context(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, a.stderr.String())
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if base, root, _ := strings.Cut(strings.TrimSpace(string(data)), " "); base != point || root == repo.Root {
		t.Errorf("gate base %s in %s, want the branch point %s in a clone", base, root, point)
	}
}

// A staticcheck finding committed between the last tag and HEAD fails an
// install of a clean tree.
func TestInstallCloneGateSeesFindingsSinceTheTag(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dest := t.TempDir()
	a, repo := newGatePassAppFixture(t, fmt.Sprintf(`schema: 1
version: {mode: none}
go_vet: {enabled: false, reason: synthetic}
go_fmt: {enabled: false, reason: synthetic}
staticcheck: {enabled: true}
tasks:
  install:
    run: [{install: source.txt, to: %q}]
`, dest))
	bin := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = -version ]; then echo 'staticcheck test-version'; exit 0; fi
echo '{"code":"SA4006","message":"synthetic finding","location":{"file":"bad.go","line":4}}'
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeTestFile(t, filepath.Join(repo.Root, "go.mod"), "module example.test/projecta\n\ngo 1.24\n")
	gittest.Run(t, repo.Root, "add", "go.mod")
	gittest.Run(t, repo.Root, "commit", "-m", "module")
	gittest.Run(t, repo.Root, "tag", "v1.0.0")
	writeTestFile(t, filepath.Join(repo.Root, "bad.go"), "package projecta\n\nfunc bad() {\n\t_ = 1\n}\n")
	gittest.Run(t, repo.Root, "add", "bad.go")
	gittest.Run(t, repo.Root, "commit", "-m", "finding after the tag")
	err := a.Run(t.Context(), nil, "install", nil)
	if err == nil || !strings.Contains(a.stdout.String()+a.stderr.String(), "bad.go:4: SA4006") {
		t.Fatalf("install = %v, want the staticcheck finding\n%s%s", err, a.stdout.String(), a.stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dest, "source.txt")); !os.IsNotExist(err) {
		t.Fatalf("installed with a finding since the tag: %v", err)
	}
}

// The install in the clone takes the pass graft gate left for the commit, and
// only while nothing the gate reads differs. A later edit is not in the commit.
func TestInstallCloneGateTakesTheMainTreesPass(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, a *gatePassTestApp, repo *gitx.Repo)
		runs   int
		// ignored: the gate had a source git ignores.
		ignored bool
		step    string // what the gate does besides
	}{
		"same commit": {change: func(*testing.T, *gatePassTestApp, *gitx.Repo) {}, runs: 1},
		"later edits": {change: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "edited\n")
			writeTestFile(t, filepath.Join(repo.Root, "new.txt"), "new\n")
		}, runs: 1},
		"next commit": {change: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "next\n")
			gittest.Run(t, repo.Root, "commit", "-a", "-m", "next")
		}, runs: 2},
		"later ignored source": {change: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			writeTestFile(t, filepath.Join(repo.Root, "ignored.go"), "package projecta\n")
		}, runs: 1},
		"ignored source of the gate": {change: func(*testing.T, *gatePassTestApp, *gitx.Repo) {}, runs: 2, ignored: true},
		"ignored source of the gate, added since": {change: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			gittest.Run(t, repo.Root, "add", "-f", "ignored.go")
		}, runs: 2, ignored: true},
		"ignored source of the gate, removed since": {change: func(t *testing.T, _ *gatePassTestApp, repo *gitx.Repo) {
			if err := os.Remove(filepath.Join(repo.Root, "ignored.go")); err != nil {
				t.Fatal(err)
			}
		}, runs: 2, ignored: true},
		"ignored source of the gate, removed by it": {change: func(*testing.T, *gatePassTestApp, *gitx.Repo) {}, runs: 2, ignored: true, step: "rm -f ignored.go"},
		"ignored source of the gate, made by it":    {change: func(*testing.T, *gatePassTestApp, *gitx.Repo) {}, runs: 2, step: "echo package projecta > ignored.go"},
		"another input": {change: func(t *testing.T, _ *gatePassTestApp, _ *gitx.Repo) {
			t.Setenv("CGO_CFLAGS", "-O1 -DPROJECTA")
		}, runs: 2},
		"no cache": {change: func(_ *testing.T, a *gatePassTestApp, _ *gitx.Repo) { a.NoCache = true }, runs: 2},
	} {
		t.Run(name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "runs")
			a, repo, _, dest := pinnedApp(t, `printf 'run\n' >> '`+counter+`'; `+tc.step)
			if tc.ignored {
				writeTestFile(t, filepath.Join(repo.Root, "ignored.go"), "package projecta\n")
			}
			if err := a.Gate(t.Context()); err != nil {
				t.Fatal(err)
			}
			tc.change(t, a, repo)
			if err := a.Run(t.Context(), nil, "install", nil); err != nil {
				t.Fatalf("install: %v\n%s", err, a.stderr.String())
			}
			if got := countGatePassRuns(t, counter); got != tc.runs {
				t.Errorf("gate ran %d times, want %d\n%s", got, tc.runs, a.stderr.String())
			}
			if _, err := os.Stat(filepath.Join(dest, "source.txt")); err != nil {
				t.Errorf("not installed: %v", err)
			}
		})
	}
}

// An install that stays in the tree takes a pass only when neither its gate nor
// the tree now has a source git ignores. graft gate takes it all the same.
func TestInstallInTreeGateMindsIgnoredSources(t *testing.T) {
	for name, tc := range map[string]struct {
		during, now bool
		runs        int
	}{
		"none":            {runs: 1},
		"of the gate":     {during: true, runs: 2},
		"added since":     {now: true, runs: 2},
		"there all along": {during: true, now: true, runs: 2},
	} {
		t.Run(name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "runs")
			a, repo, _, dest := pinnedApp(t, `printf 'run\n' >> '`+counter+`'`)
			writeTestFile(t, filepath.Join(repo.Root, ".gitmodules"), "")
			gittest.Run(t, repo.Root, "add", ".gitmodules")
			gittest.Run(t, repo.Root, "commit", "-m", "not for a clone")
			set := func(there bool) {
				t.Helper()
				file := filepath.Join(repo.Root, "ignored.go")
				if there {
					writeTestFile(t, file, "package projecta\n")
				} else if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			set(tc.during)
			if err := a.Gate(t.Context()); err != nil {
				t.Fatal(err)
			}
			set(tc.now)
			if err := a.Gate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := countGatePassRuns(t, counter); got != 1 {
				t.Fatalf("graft gate ran %d times, want 1\n%s", got, a.stderr.String())
			}
			if err := a.Run(t.Context(), nil, "install", nil); err != nil {
				t.Fatalf("install: %v\n%s", err, a.stderr.String())
			}
			if !strings.Contains(a.stderr.String(), "installs from the main tree") {
				t.Fatalf("the fixture installed from a clone:\n%s", a.stderr.String())
			}
			if got := countGatePassRuns(t, counter); got != tc.runs {
				t.Errorf("gate ran %d times, want %d\n%s", got, tc.runs, a.stderr.String())
			}
			if _, err := os.Stat(filepath.Join(dest, "source.txt")); err != nil {
				t.Errorf("not installed: %v", err)
			}
		})
	}
}

// A red gate of the clone takes back the pass of the main tree: the next
// install gates the commit again.
func TestInstallRedCloneGateDropsTheMainTreesPass(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "broken")
	a, _, _, _ := pinnedApp(t, `test ! -e '`+broken+`'`)
	if err := a.Gate(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, broken, "")
	a.NoCache = true
	if err := a.Run(t.Context(), nil, "install", nil); err == nil {
		t.Fatalf("the install passed a red gate\n%s", a.stderr.String())
	}
	a.NoCache = false
	if err := a.Run(t.Context(), nil, "install", nil); err == nil {
		t.Errorf("the install took the pass a red gate had taken back\n%s", a.stderr.String())
	}
}

// graft release gates the commit it tags; the install after it does not gate
// it again.
func TestInstallCloneGateTakesTheReleasesPass(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "runs")
	root, _, dest := installRaiseProject(t, "git-tag", fmt.Sprintf("[{sh: %q}]", `printf 'run\n' >> '`+counter+`'`))
	a := newGatePassAppForRoot(root)
	if err := a.Release(t.Context(), ReleaseOptions{}); err != nil {
		t.Fatalf("release: %v\n%s", err, a.stderr.String())
	}
	released := countGatePassRuns(t, counter)
	if released != 2 {
		t.Fatalf("the gate ran %d times, want the module raise's and the release's\n%s", released, a.stderr.String())
	}
	if err := a.Run(t.Context(), nil, "install", nil); err != nil {
		t.Fatalf("install: %v\n%s", err, a.stderr.String())
	}
	if got := countGatePassRuns(t, counter); got != released {
		t.Errorf("the gate ran %d times by the end of the install, want the release's %d\n%s", got, released, a.stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); err != nil {
		t.Errorf("not installed: %v", err)
	}
}

// A green gate of a clone stands for the next install of the commit: one whose
// deps failed is repeated without the gate, from a clean tree and a dirty one.
func TestInstallCloneGateIsKeptWhenDepsFail(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		t.Run(fmt.Sprintf("dirty=%t", dirty), func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			counter, ready := filepath.Join(t.TempDir(), "runs"), filepath.Join(t.TempDir(), "ready")
			dest := t.TempDir()
			a, repo := newGatePassAppFixture(t, gatePassShellConfig(`printf 'run\n' >> '`+counter+`'`)+fmt.Sprintf(`tasks:
  ready:
    run: [{sh: %q}]
  install:
    deps: [ready]
    run: [{install: source.txt, to: %q}]
`, "test -e '"+ready+"'", dest))
			writeTestFile(t, filepath.Join(repo.Root, "go.mod"), "module example.test/projecta\n\ngo 1.24\n")
			gittest.Run(t, repo.Root, "add", "go.mod")
			gittest.Run(t, repo.Root, "commit", "-m", "module")
			if dirty {
				writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "uncommitted\n")
			}
			if err := a.Run(t.Context(), nil, "install", nil); err == nil {
				t.Fatal("install passed with a failed dep")
			}
			writeTestFile(t, ready, "")
			if err := a.Run(t.Context(), nil, "install", nil); err != nil {
				t.Fatalf("second install: %v\n%s", err, a.stderr.String())
			}
			if got := countGatePassRuns(t, counter); got != 1 {
				t.Errorf("gate ran %d times, want 1\n%s", got, a.stderr.String())
			}
			a.NoCache = true
			if err := a.Run(context.Background(), nil, "install", nil); err != nil {
				t.Fatalf("install --no-cache: %v\n%s", err, a.stderr.String())
			}
			if got := countGatePassRuns(t, counter); got != 2 {
				t.Errorf("gate ran %d times with --no-cache, want 2", got)
			}
		})
	}
}

// The clone of a dirty tree is HEAD, so what is built there carries HEAD's
// version, also when a step before the install read the dirty one.
func TestInstallCloneHasTheVersionOfHead(t *testing.T) {
	a, repo, _, _ := pinnedApp(t, "true")
	built := filepath.Join(t.TempDir(), "version")
	config := filepath.Join(repo.Root, ".graft.yaml")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(data), "version: {mode: none}", "version: {mode: git-tag}", 1)
	text = strings.Replace(text, "    run: [{install:", fmt.Sprintf("    run: [{sh: 'echo $GRAFT_VERSION > %s'}, {install:", built), 1)
	text += "  ship:\n    run: [{sh: 'echo outer $GRAFT_VERSION'}, {task: install}]\n"
	writeTestFile(t, config, text)
	gittest.Run(t, repo.Root, "commit", "-a", "-m", "version")
	gittest.Run(t, repo.Root, "tag", "v1.1.0")
	writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "uncommitted\n")
	if err := a.Run(t.Context(), nil, "ship", nil); err != nil {
		t.Fatalf("ship: %v\n%s", err, a.stderr.String())
	}
	if !strings.Contains(a.stdout.String(), "outer v1.1.0-dirty") {
		t.Errorf("the step before the install = %q, want v1.1.0-dirty", a.stdout.String())
	}
	if got, err := os.ReadFile(built); err != nil || strings.TrimSpace(string(got)) != "v1.1.0" {
		t.Errorf("version in the clone = %q, %v; want v1.1.0", got, err)
	}
}
