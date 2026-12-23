package tasks

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// An install that ends after the install of a later commit leaves everything
// of that commit, the files its other steps put there too.
func TestInstallOvertakenByALaterCommitStopsItsSteps(t *testing.T) {
	const (
		build = `  build: {run: [[go, build, -o, bin/tool, .], [go, build, -o, bin/other, ./other]]}
  hold: {run: [{sh: "if mkdir 'HOLD' 2>/dev/null; then while [ ! -e 'HOLD/go' ]; do sleep 0.02; done; fi"}]}
`
		unit = `{sh: "cp unit 'DEST/unit'; echo run >> 'DEST/runs'"}`
	)
	for name, tc := range map[string]struct {
		tasks  string
		during string // the install of C2, install by default
		err    string
		runs   int  // of the unit step, of both installs
		verify bool // the check cut short is not taken for a passed one
	}{
		"before its install step": {tasks: `  install:
    deps: [build, hold]
    run: [{install: bin/tool, to: 'DEST'}, ` + unit + `]
`, runs: 1},
		"between its steps": {tasks: `  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}, {task: hold}, ` + unit + `]
`, runs: 1},
		"in a nested install": {tasks: `  inner: {deps: [build, hold], run: [{install: bin/tool, to: 'DEST'}]}
  install:
    run: [{task: inner}, {install: unit, to: 'DEST'}, ` + unit + `]
`, runs: 1},
		"in a dep": {tasks: `  inner: {deps: [build, hold], run: [{install: bin/tool, to: 'DEST'}]}
  install:
    deps: [inner]
    run: [{install: unit, to: 'DEST'}, ` + unit + `]
`, runs: 1},
		"by a part of it": {tasks: `  part: {deps: [build], run: [{install: bin/other, to: 'DEST'}]}
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}, {task: hold}, {install: bin/other, to: 'DEST'}, ` + unit + `]
`, during: "part", err: "run the install again"},
		"by a part of it, its later steps left out": {tasks: `  part: {deps: [build], run: [{install: bin/tool, to: 'DEST'}]}
  install:
    deps: [build, hold]
    run: [{install: bin/tool, to: 'DEST'}, {install: bin/other, to: 'DEST'}, ` + unit + `]
`, during: "part", err: "other: run the install again"},
		"by a part of it, a nested install left out": {tasks: `  part: {deps: [build], run: [{install: bin/tool, to: 'DEST'}]}
  rest: {deps: [build], run: [{install: bin/other, to: 'DEST'}]}
  install:
    deps: [build, hold]
    run: [{install: bin/tool, to: 'DEST'}, {task: rest}, ` + unit + `]
`, during: "part", err: "other: run the install again"},
		"in a recorded check": {tasks: `  part: {deps: [build], run: [{install: bin/tool, to: 'DEST'}]}
  verify: {tests: go, cache: {}, run: [{task: hold}, {sh: "exit 7"}]}
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}, {task: verify}]
`, during: "part", verify: true},
	} {
		t.Run(name, func(t *testing.T) {
			root, dest, _, _ := snapshotProject(t, nil)
			hold := filepath.Join(t.TempDir(), "hold")
			text := "schema: 1\nversion: {mode: none}\ntasks:\n" + build + tc.tasks
			writeFile(t, filepath.Join(root, ".graft.yaml"), strings.NewReplacer("HOLD", hold, "DEST", dest).Replace(text))
			writeFile(t, filepath.Join(root, "other", "main.go"), "package main\n\nfunc main() {}\n")
			writeFile(t, filepath.Join(root, "unit"), "C1\n")
			gittest.Run(t, root, "add", "-A")
			gittest.Run(t, root, "commit", "-q", "--amend", "-m", "C1")

			var late bytes.Buffer
			r := snapshotRunner(t, root, &late)
			done := make(chan error, 1)
			go func() { done <- r.Run(context.Background(), "install", nil) }()
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(hold); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("the first install ended before its hold: %v\n%s", err, late.String())
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("the first install did not reach its hold")
				}
			}
			writeFile(t, filepath.Join(root, "unit"), "C2\n")
			gittest.Run(t, root, "commit", "-q", "-am", "C2")
			c2 := gittest.Run(t, root, "rev-parse", "HEAD")
			during := tc.during
			if during == "" {
				during = "install"
			}
			var out bytes.Buffer
			later := snapshotRunner(t, root, &out)
			err := later.Run(context.Background(), during, nil)
			if goErr := os.WriteFile(filepath.Join(hold, "go"), nil, 0o600); goErr != nil {
				t.Error(goErr)
			}
			lateErr := <-done
			if err != nil {
				t.Fatalf("install of C2: %v\n%s", err, out.String())
			}
			for _, run := range []*Runner{later, r} {
				if err := run.Close(); err != nil {
					t.Error(err)
				}
			}
			if tc.err != "" {
				if lateErr == nil || !strings.Contains(lateErr.Error(), tc.err) {
					t.Errorf("the late install: %v, want %q\n%s", lateErr, tc.err, late.String())
				}
			} else {
				if lateErr != nil {
					t.Errorf("the late install: %v\n%s", lateErr, late.String())
				}
				if revision, _ := installedRevision(t, dest); revision != c2 {
					t.Errorf("installed revision %s, want C2 %s", revision, c2)
				}
				if data, err := os.ReadFile(filepath.Join(dest, "unit")); !tc.verify && (err != nil || string(data) != "C2\n") {
					t.Errorf("unit %q, %v; want C2's", data, err)
				}
				if !strings.Contains(late.String(), "a later commit is installed, not run: ") {
					t.Errorf("the late install did not name the steps it left out:\n%s", late.String())
				}
			}
			if tc.verify {
				gittest.Run(t, root, "checkout", "-q", "--detach", "HEAD~1")
				var out bytes.Buffer
				again := snapshotRunner(t, root, &out)
				if err := again.Run(t.Context(), "verify", nil); err == nil {
					t.Errorf("the check cut short at C1 counts as passed there\n%s", out.String())
				}
			}
			data, err := os.ReadFile(filepath.Join(dest, "runs"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if got := strings.Count(string(data), "run\n"); got != tc.runs {
				t.Errorf("the unit step ran %d times, want %d\n%s", got, tc.runs, late.String())
			}
		})
	}
}

// The binary of another commit than the one being installed is refused.
func TestPrepareInstallRefusesTheBinaryOfAnotherCommit(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, nil)
	if out, err := runInstall(t, root); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "C2")
	c2 := gittest.Run(t, root, "rev-parse", "HEAD")
	if _, err := prepareInstall(t.Context(), repo, c2, filepath.Join(dest, "tool"), t.TempDir()); err == nil || !strings.Contains(err.Error(), "does not match HEAD") {
		t.Errorf("prepareInstall = %v, want a refusal", err)
	}
}

// A task whose steps a later install left out runs for the next install task
// of the run.
func TestOvertakenInstallLeavesItsTasksUndone(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	var out bytes.Buffer
	r := snapshotRunner(t, root, &out)
	for _, overtaken := range []bool{true, false} {
		r.installRun = &installRun{overtaken: overtaken}
		if err := r.run(t.Context(), "build", nil); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		if r.done["build"] == overtaken {
			t.Errorf("overtaken %t: done %t", overtaken, r.done["build"])
		}
	}
}

// A graft started by a step would take the clean clone for the main tree: the
// install runs in the main tree.
func TestInstallThatStartsAnInstallRunsInTheMainTree(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, nil)
	writeFile(t, filepath.Join(root, ".graft.yaml"), strings.ReplaceAll(`schema: 1
version: {mode: none}
tasks:
  inner: {run: [{install: main.go, to: 'DEST'}]}
  starter: {run: [{sh: "graft inner"}]}
  install: {run: [{sh: "pwd > 'DEST/pwd'"}, {install: main.go, to: 'DEST'}]}
  outer: {deps: [starter], run: [{sh: "pwd > 'DEST/pwd'"}, {install: main.go, to: 'DEST'}]}
`, "DEST", dest))
	gittest.Run(t, root, "commit", "-q", "-am", "tasks")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "graft"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for task, inTree := range map[string]bool{"install": false, "outer": true} {
		var out bytes.Buffer
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		r := snapshotRunner(t, root, &out)
		if err := r.Run(t.Context(), task, nil); err != nil {
			t.Fatalf("%s: %v\n%s", task, err, out.String())
		}
		if err := r.Close(); err != nil {
			t.Error(err)
		}
		pwd, err := os.ReadFile(filepath.Join(dest, "pwd"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(pwd)) == root; got != inTree {
			t.Errorf("%s ran in %s, in the main tree: want %t\n%s", task, pwd, inTree, out.String())
		}
	}
}
