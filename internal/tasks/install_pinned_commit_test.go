package tasks

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/gittest"
)

// advanceScript is a script that commits C2 to root once, as another
// session merging into the branch does while install runs.
func advanceScript(t *testing.T, root string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "advance.sh")
	writeFile(t, script, `unset $(git rev-parse --local-env-vars)
cd '`+root+`' || exit 1
[ "$(git rev-list --count HEAD)" = 1 ] || exit 0
printf 'package main\n\nfunc main() { println("two") }\n' > main.go
git -c user.name=Test -c user.email=test@example.invalid commit -q -m C2 main.go
`)
	return script
}

// HEAD of the main tree moves to C2 while install of a clean tree runs: the
// commit install took at its start is gated, built and installed.
func TestInstallKeepsItsCommitWhenHeadMoves(t *testing.T) {
	for name, place := range map[string]string{
		"during the gate":         "gate: [{sh: 'sh ADVANCE'}]\n",
		"during deps":             "",
		"before the install step": "",
	} {
		t.Run(name, func(t *testing.T) {
			text := `schema: 1
version: {mode: none}
go_vet: {enabled: false, reason: synthetic fixture}
go_fmt: {enabled: false, reason: synthetic fixture}
` + place + `tasks:
  move: {run: [{sh: 'DEPS'}]}
  build: {run: [[go, build, -o, bin/tool, .]]}
  install:
    deps: [move, build]
    run: [{sh: 'STEP'}, {install: bin/tool, to: 'DEST'}]
`
			root, dest, tmp, _ := snapshotProject(t, nil)
			script := advanceScript(t, root)
			deps, step := "true", "true"
			switch name {
			case "during deps":
				deps = "sh " + script
			case "before the install step":
				step = "sh " + script
			}
			writeFile(t, filepath.Join(root, ".graft.yaml"),
				strings.NewReplacer("ADVANCE", script, "DEPS", deps, "STEP", step, "DEST", dest).Replace(text))
			gittest.Run(t, root, "add", "-A")
			gittest.Run(t, root, "commit", "-q", "--amend", "-m", "C1")
			c1 := gittest.Run(t, root, "rev-parse", "HEAD")
			out, err := runInstall(t, root)
			if now := gittest.Run(t, root, "rev-parse", "HEAD"); now == c1 {
				t.Fatalf("HEAD did not move during install:\n%s", out)
			}
			if err != nil {
				t.Fatalf("install: %v\n%s", err, out)
			}
			if revision, modified := installedRevision(t, dest); revision != c1 || modified != "false" {
				t.Errorf("installed revision %s modified %s, want C1 %s false\n%s", revision, modified, c1, out)
			}
			ran, err := exec.Command(filepath.Join(dest, "tool")).CombinedOutput()
			if err != nil || strings.TrimSpace(string(ran)) != "one" {
				t.Errorf("the installed binary is not C1's: %v %q", err, ran)
			}
			if _, err := os.Stat(filepath.Join(root, "bin", "tool")); !os.IsNotExist(err) {
				t.Errorf("the build ran in the tree, not in the clone: %v", err)
			}
			noClone(t, root, tmp)
		})
	}
}

// Two install tasks of one run take one clone and one commit, though HEAD
// moves between them.
func TestInstallTasksOfOneRunShareTheCommit(t *testing.T) {
	root, dest, tmp, _ := snapshotProject(t, nil)
	where := filepath.Join(t.TempDir(), "where")
	text := `schema: 1
version: {mode: none}
tasks:
  build: {run: [{sh: "pwd >> 'WHERE'; go build -o bin/tool ."}]}
  build-two: {run: [{sh: "pwd >> 'WHERE'; go build -o bin/tool ."}]}
  move: {run: [{sh: "sh 'ADVANCE'"}]}
  install-one:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
  install-two:
    deps: [build-two]
    run: [{install: bin/tool, to: 'DEST/two'}]
  install:
    run: [{task: install-one}, {task: move}, {task: install-two}]
`
	writeFile(t, filepath.Join(root, ".graft.yaml"), strings.NewReplacer("WHERE", where, "ADVANCE", advanceScript(t, root), "DEST", dest).Replace(text))
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "--amend", "-m", "C1")
	c1 := gittest.Run(t, root, "rev-parse", "HEAD")
	out, err := runInstall(t, root)
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if now := gittest.Run(t, root, "rev-parse", "HEAD"); now == c1 {
		t.Fatalf("HEAD did not move between the installs:\n%s", out)
	}
	for _, dir := range []string{dest, filepath.Join(dest, "two")} {
		if revision, _ := installedRevision(t, dir); revision != c1 {
			t.Errorf("%s has revision %s, want C1 %s", dir, revision, c1)
		}
	}
	data, err := os.ReadFile(where)
	if err != nil {
		t.Fatal(err)
	}
	if roots := strings.Fields(string(data)); len(roots) != 2 || roots[0] != roots[1] || !strings.HasPrefix(roots[0], tmp) {
		t.Errorf("the two builds ran in %q, want one clone", roots)
	}
	noClone(t, root, tmp)
}

// Install of C1 ends after an install of C2, made meanwhile, has: C2 stays,
// here and on the hosts, and the late install says so and passes.
func TestInstallKeepsALaterCommitInstalledMeanwhile(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, nil)
	hold := filepath.Join(t.TempDir(), "hold")
	text := `schema: 1
version: {mode: none}
tasks:
  build: {run: [[go, build, -o, bin/tool, .]]}
  hold: {run: [{sh: "if mkdir 'HOLD' 2>/dev/null; then while [ ! -e 'HOLD/go' ]; do sleep 0.02; done; fi"}]}
  install:
    deps: [build, hold]
    run: [{install: bin/tool, to: 'DEST'}]
`
	writeFile(t, filepath.Join(root, ".graft.yaml"), strings.NewReplacer("HOLD", hold, "DEST", dest).Replace(text))
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "--amend", "-m", "C1")
	c1 := gittest.Run(t, root, "rev-parse", "HEAD")
	bin, copies := t.TempDir(), filepath.Join(t.TempDir(), "copies")
	if err := os.WriteFile(filepath.Join(bin, "rsync"), []byte("#!/bin/sh\necho copy >> '"+copies+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml"), "install:\n  hosts: [projectA-host]\n")

	var late bytes.Buffer
	r := snapshotRunner(t, root, &late)
	done := make(chan error, 1)
	go func() { done <- r.Run(context.Background(), "install", nil) }()
	letGo := func() {
		if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	deadline := time.Now().Add(time.Minute)
	for {
		if _, err := os.Stat(hold); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first install did not reach its dep")
		}
		time.Sleep(10 * time.Millisecond)
	}
	writeFile(t, filepath.Join(root, "main.go"), "package main\n\nfunc main() { println(\"two\") }\n")
	gittest.Run(t, root, "commit", "-q", "-am", "C2")
	c2 := gittest.Run(t, root, "rev-parse", "HEAD")
	out, err := runInstall(t, root)
	letGo()
	lateErr := <-done
	if err != nil {
		t.Fatalf("install of C2: %v\n%s", err, out)
	}
	if lateErr != nil {
		t.Fatalf("the late install of C1: %v\n%s", lateErr, late.String())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if revision, _ := installedRevision(t, dest); revision != c2 {
		t.Errorf("installed revision %s, want C2 %s to stay\n%s", revision, c2, late.String())
	}
	if want := "tool " + shortRevision(c1) + " not installed: " + filepath.Join(dest, "tool") + " has the later commit " + shortRevision(c2); strings.Count(late.String(), want) != 1 {
		t.Errorf("the late install did not say once %q:\n%s", want, late.String())
	}
	if data, err := os.ReadFile(copies); err != nil || string(data) != "copy\n" {
		t.Errorf("host copies %q, %v; want the one of C2", data, err)
	}

	// HEAD moved back to C1 asks for C1.
	gittest.Run(t, root, "checkout", "-q", "--detach", c1)
	if out, err := runInstall(t, root); err != nil {
		t.Fatalf("install of the older commit: %v\n%s", err, out)
	}
	if revision, _ := installedRevision(t, dest); revision != c1 {
		t.Errorf("installed revision %s after a move back, want C1 %s", revision, c1)
	}
}

// An install that waits for a deploy does not hold its destination: a step of
// that deploy may install there.
func TestInstallWaitingForADeployLeavesTheDestinationFree(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, nil)
	release, err := deploystate.Register(filepath.Join(t.TempDir(), "projectB"), "test")
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(root, cfg, io.Discard, writer)
	done := make(chan error, 1)
	go func() {
		err := errors.Join(r.Run(context.Background(), "install", nil), r.Close())
		done <- errors.Join(err, writer.Close())
	}()
	waiting := make(chan struct{})
	go func() {
		seen := false
		for lines := bufio.NewScanner(reader); lines.Scan(); {
			if !seen && strings.Contains(lines.Text(), "waiting for deploy") {
				seen = true
				close(waiting)
			}
		}
	}()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("install did not wait for the deploy: %v", err)
	}
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	lk, lockErr := snapshotRunner(t, root, &out).lockDestination(ctx, filepath.Join(dest, "tool"))
	if lockErr == nil {
		lockErr = lk.Release()
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("install after the deploy: %v", err)
	}
	if lockErr != nil {
		t.Errorf("the waiting install holds %s: %v", dest, lockErr)
	}
}

// An install holds the destination until its host copies are done: the next one
// then sees what this one left, here and on the hosts.
func TestInstallHoldsTheDestinationUntilTheHostsHaveIt(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, nil)
	bin, hold := t.TempDir(), t.TempDir()
	rsync := strings.ReplaceAll("#!/bin/sh\n: > 'HOLD/copying'\nwhile [ ! -e 'HOLD/go' ]; do sleep 0.02; done\n", "HOLD", hold)
	if err := os.WriteFile(filepath.Join(bin, "rsync"), []byte(rsync), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml"), "install:\n  hosts: [projectA-host]\n")
	var out, second bytes.Buffer
	r := snapshotRunner(t, root, &out)
	done := make(chan error, 1)
	go func() { done <- r.Run(context.Background(), "install", nil) }()
	deadline := time.Now().Add(time.Minute)
	for {
		if _, err := os.Stat(filepath.Join(hold, "copying")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the install did not reach its host copy")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	lk, lockErr := snapshotRunner(t, root, &second).lockDestination(ctx, filepath.Join(dest, "tool"))
	if lockErr == nil {
		t.Error("the destination is free while its host copy runs")
		if err := lk.Release(); err != nil {
			t.Error(err)
		}
	}
	if err := os.WriteFile(filepath.Join(hold, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(<-done, r.Close()); err != nil {
		t.Fatalf("install: %v\n%s", err, out.String())
	}
	lk, err := snapshotRunner(t, root, &second).lockDestination(t.Context(), filepath.Join(dest, "tool"))
	if err != nil {
		t.Fatalf("the destination after the install: %v", err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
}

// An install stopped while it copies to its hosts fails and names what each
// of them lacks: a host that is down is only a warning.
func TestStoppedInstallNamesWhatTheHostsLack(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "rsync"), []byte("#!/bin/sh\n: > '"+bin+"/copying'\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml"), "install:\n  hosts: [projectA-host, projectB-host]\n")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var out bytes.Buffer
	r := snapshotRunner(t, root, &out)
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, "install", nil) }()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(bin, "copying")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the install did not reach its host copy")
		}
	}
	stop()
	err := <-done
	if closeErr := r.Close(); closeErr != nil {
		t.Error(closeErr)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the stopped install returned %v\n%s", err, out.String())
	}
	for _, host := range []string{"projectA-host", "projectB-host"} {
		if want := "install to " + host + ": context canceled; not there: tool"; !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
}

// An install that runs graft release, itself or through a dep, stays in the
// main tree and refuses a HEAD the release moved.
func TestInstallWithReleaseRunsInTheMainTree(t *testing.T) {
	for name, tc := range map[string]struct{ tasks, script, want string }{
		"in a step": {`  install:
    deps: [build]
    run: [{sh: 'test -n "" || graft release'}, {install: bin/tool, to: 'DEST'}]
`, "true", ""},
		"in a dep": {`  publish: {run: [[graft, release]]}
  install:
    deps: [build, publish]
    run: [{install: bin/tool, to: 'DEST'}]
`, "true", ""},
		"in a nested task": {`  publish: {run: [{sh: 'graft release'}]}
  install:
    deps: [build]
    run: [{task: publish}, {install: bin/tool, to: 'DEST'}]
`, "true", ""},
		"release commits": {`  install:
    deps: [build]
    run: [{sh: 'graft release'}, {install: bin/tool, to: 'DEST'}]
`, "git -c user.name=Test -c user.email=test@example.invalid commit -q --allow-empty -m C2", "the tree changed after the gate"},
	} {
		t.Run(name, func(t *testing.T) {
			root, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": `schema: 1
version: {mode: none}
tasks:
  build: {run: [[go, build, -o, bin/tool, .]]}
` + tc.tasks})
			bin, where := t.TempDir(), filepath.Join(t.TempDir(), "where")
			if err := os.WriteFile(filepath.Join(bin, "graft"), []byte("#!/bin/sh\necho \"$1 $PWD hold=$GRAFT_MODULES_HOLD\" >> '"+where+"'\n"+tc.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GRAFT_MODULES_HOLD", "")
			out, err := runInstall(t, root)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("install = %v, want %q\n%s", err, tc.want, out)
			}
			if data, err := os.ReadFile(where); err != nil || string(data) != "release "+root+" hold=1\n" {
				t.Errorf("graft release ran as %q, %v; want once in %s with the modules held", data, err, root)
			}
			if !strings.Contains(out, "installs from the main tree, not from a clean clone: it runs graft release") || strings.Contains(out, snapshotLine) {
				t.Errorf("install did not say it stays in the main tree:\n%s", out)
			}
		})
	}
}

func TestRunsRelease(t *testing.T) {
	for step, want := range map[string]bool{
		"graft release":                         true,
		`[ -n "$x" ] || ~/bin/graft release;`:   true,
		`v="$(graft -C sub release --dry-run)"`: true,
		"graft --quiet release":                 true,
		"graft build && echo release":           false,
		"graft release-notes":                   false,
		"echo graft; release":                   false,
		"graft build\nrelease=1":                false,
		"# graft release is run by hand":        false,
		"graft \\\n  release":                   true,
		"release":                               false,
	} {
		if got := runsRelease(config.Step{Shell: step}); got != want {
			t.Errorf("runsRelease(%q) = %t, want %t", step, got, want)
		}
	}
	if !runsRelease(config.Step{Argv: []string{"graft", "release"}}) {
		t.Error("an argv step with graft release is not found")
	}
}

// firstWrite closes done at the first write.
type firstWrite struct {
	once sync.Once
	done chan struct{}
}

func (w *firstWrite) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.done) })
	return len(p), nil
}

// The host of remote_heavy gets the clone for its {root}, and the clone lives
// while the client of the step does, graft gone or not.
func TestInstallCloneLivesWhileTheHostClientDoes(t *testing.T) {
	t.Setenv(HeavyEnv, "")
	root, _, tmp, _ := snapshotProject(t, map[string]string{
		".graft.yaml": installConfig + `  heavy-check:
    heavy: true
    run: [[go, vet, ./...]]
remote_heavy:
  host: hostA
  up: ["true"]
  run: [sh, -c, 'printf "%s" "$1" > ROOT.host.tmp; mv ROOT.host.tmp ROOT.host; echo started; exec sleep 60', sh, '{root}']
`,
	})
	var out bytes.Buffer
	r := snapshotRunner(t, root, &out)
	if _, err := r.enterInstallSnapshot(context.Background(), "install"); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Dir(r.Root)
	// The client's own output says that it started: graft is then done with
	// the descriptors it passed on, which a file the client wrote does not say.
	started := &firstWrite{done: make(chan struct{})}
	r.Stdout = started
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.run(ctx, "heavy-check", nil) }()
	select {
	case <-started.done:
	case err := <-done:
		cancel()
		t.Fatalf("the check ended before its client started: %v\n%s", err, out.String())
	case <-time.After(30 * time.Second):
		cancel()
		t.Fatalf("the check did not reach the host: %v\n%s", <-done, out.String())
	}
	data, err := os.ReadFile(root + ".host")
	if err != nil {
		t.Error(err)
	}
	if string(data) != filepath.Join(clone, filepath.Base(root)) || !strings.HasPrefix(clone, tmp) {
		t.Errorf("the host got root %q, want the clone in %s", data, clone)
	}
	// graft dies: its own descriptor of the owner file goes.
	if err := r.snapshot.owner.Close(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(clone, cloneOwnerFile), old, old); err != nil {
		t.Fatal(err)
	}
	var swept bytes.Buffer
	sweepClones(&swept)
	_, stayed := os.Stat(clone)
	cancel()
	<-done
	if stayed != nil {
		t.Errorf("a sweep removed the clone of a living client: %v\n%s", stayed, swept.String())
	}
	sweepClones(&swept)
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Errorf("the clone stays after its last client ended: %v\n%s", err, swept.String())
	}
}

// An install task started by an install step's task stays in its clone and does
// not wait for the lock its parent holds.
func TestInstallNestedInstallReusesTheActiveClone(t *testing.T) {
	t.Setenv(HeavyEnv, "")
	root, dest, tmp, _ := snapshotProject(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
tasks:
  build:
    run:
      - sh: "mkdir -p bin; printf '%s' \"$PWD\" > bin/where; printf tool > bin/tool"
  nested:
    run: [{install: bin/where, to: 'DEST'}]
  install:
    deps: [build]
    run:
      - {install: bin/tool, to: 'DEST'}
      - {task: nested}
`,
	})
	var out bytes.Buffer
	r := snapshotRunner(t, root, &out)
	defer func() { _ = r.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, "install", nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("install with a nested install: %v\n%s", err, out.String())
		}
	case <-ctx.Done():
		t.Fatalf("nested install did not finish before the active-clone deadline; likely re-locked installSnapshots.mu")
	}

	got, err := os.ReadFile(filepath.Join(dest, "where"))
	if err != nil {
		t.Fatalf("nested install did not put its artifact in DEST: %v\n%s", err, out.String())
	}
	cloneRoot := strings.TrimSpace(string(got))
	if cloneRoot == root || !strings.HasPrefix(cloneRoot, tmp+string(os.PathSeparator)) {
		t.Fatalf("nested install used build root %q; want the clean clone under %q\n%s", cloneRoot, tmp, out.String())
	}
}
