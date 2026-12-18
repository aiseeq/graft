package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// depsPassFixture is a published project whose deploy target stage has the
// dep build and confirm: sudo; the dep and the script each append a line to
// their own log outside the repository.
type depsPassFixture struct {
	*syncPushFixture
	depsLog, scriptLog string
	confirms           int
	refuse             bool
}

func newDepsPassFixture(t *testing.T) *depsPassFixture {
	t.Helper()
	f := &depsPassFixture{syncPushFixture: newSyncPushFixture(t, false)}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	logs := t.TempDir()
	f.depsLog, f.scriptLog = filepath.Join(logs, "deps.log"), filepath.Join(logs, "script.log")
	config := "schema: 1\nversion: {mode: none}\nenvs:\n  local: {}\n" +
		"tasks:\n  build:\n    run:\n      - {sh: " + strconv.Quote("echo build >> "+f.depsLog) + "}\n" +
		"deploy:\n  remote: origin\n  untracked: [src]\n  targets:\n" +
		"    stage: {env: local, deps: [build], confirm: sudo, run: [sh, deploy.sh]}\n"
	files := map[string]string{
		".graft.yaml": config,
		"deploy.sh":   "#!/bin/sh\necho deployed >> " + strconv.Quote(f.scriptLog) + "\n",
	}
	for path, contents := range files {
		if err := os.WriteFile(filepath.Join(f.work, path), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.git(f.work, "add", ".")
	f.git(f.work, "commit", "-q", "-m", "deploy fixture")
	f.git(f.work, "push", "-q", "origin", "HEAD")
	return f
}

// deploy runs graft deploy stage; the confirmation fails as 10 refusals of
// the fingerprint reader end it while f.refuse is set.
func (f *depsPassFixture) deploy(args ...string) (string, error) {
	var out bytes.Buffer
	a := &App{Dir: f.work, Stdout: &out, Stderr: &out}
	a.refuseSudo = func() error { return nil }
	a.confirmDeploy = func(context.Context, string, io.Writer) error {
		f.confirms++
		if f.refuse {
			return errors.New("deploying to stage was not confirmed: the fingerprint reader refused 10 requests")
		}
		return nil
	}
	err := a.Deploy(context.Background(), DeployOptions{Target: "stage", Args: args})
	return out.String(), err
}

func (f *depsPassFixture) lines(path string) int {
	f.t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// refusedOnce deploys with the confirmation refused: the dep ran, the script
// did not.
func (f *depsPassFixture) refusedOnce() {
	f.t.Helper()
	f.refuse = true
	out, err := f.deploy()
	if err == nil || !strings.Contains(err.Error(), "refused 10 requests") {
		f.t.Fatalf("deploy with a refused confirmation: %v\n%s", err, out)
	}
	if got := f.lines(f.depsLog); got != 1 {
		f.t.Fatalf("deps ran %d times, want 1\n%s", got, out)
	}
	if got := f.lines(f.scriptLog); got != 0 {
		f.t.Fatalf("the script ran after a refused confirmation\n%s", out)
	}
	f.refuse = false
}

// TestDeployKeepsPassedDepsAfterRefusedConfirmation: deps passed and the
// confirmation was refused 10 times; the same commit on the same tree goes
// straight to the confirmation, and a new commit runs the deps again.
func TestDeployKeepsPassedDepsAfterRefusedConfirmation(t *testing.T) {
	f := newDepsPassFixture(t)
	f.refusedOnce()
	out, err := f.deploy()
	if err != nil {
		t.Fatalf("repeated deploy: %v\n%s", err, out)
	}
	if got := f.lines(f.depsLog); got != 1 {
		t.Fatalf("the repeated deploy of the same commit ran the deps again (%d runs)\n%s", got, out)
	}
	if !strings.Contains(out, "deploy stage: build passed on this commit and tree") {
		t.Fatalf("the skipped deps are not reported\n%s", out)
	}
	if f.confirms != 2 || f.lines(f.scriptLog) != 1 {
		t.Fatalf("confirmations %d, script runs %d; want 2 and 1\n%s", f.confirms, f.lines(f.scriptLog), out)
	}

	if err := os.WriteFile(filepath.Join(f.work, "base"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "commit", "-q", "-am", "another commit")
	f.git(f.work, "push", "-q", "origin", "HEAD")
	if out, err := f.deploy(); err != nil {
		t.Fatalf("deploy of a new commit: %v\n%s", err, out)
	}
	if got := f.lines(f.depsLog); got != 2 {
		t.Fatalf("a new commit did not run the deps (%d runs, want 2)", got)
	}
}

// TestDeployRunsDepsAgainOnChangedTree: the same commit with an untracked
// file the deploy allows is another tree, and the deps run again.
func TestDeployRunsDepsAgainOnChangedTree(t *testing.T) {
	f := newDepsPassFixture(t)
	f.refusedOnce()
	if err := os.WriteFile(filepath.Join(f.work, "notes.txt"), []byte("synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := f.deploy(); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	if got := f.lines(f.depsLog); got != 2 {
		t.Fatalf("a changed tree did not run the deps (%d runs, want 2)", got)
	}
}

// TestDeployRunsDepsAgainAfterHeadMoved: HEAD left the commit and came back;
// what the deps built (ignored files the tree does not show) may be another
// commit's, so they run again.
func TestDeployRunsDepsAgainAfterHeadMoved(t *testing.T) {
	f := newDepsPassFixture(t)
	f.refusedOnce()
	f.git(f.work, "checkout", "-q", "HEAD~1")
	f.git(f.work, "checkout", "-q", "main")
	if out, err := f.deploy(); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	if got := f.lines(f.depsLog); got != 2 {
		t.Fatalf("deps were skipped after HEAD moved away and back (%d runs, want 2)", got)
	}
}

// TestDeployRunsDepsAgainWhenPassIsOld: a pass older than deployDepsPassAge
// no longer stands, and --no-cache runs the deps over a fresh one.
func TestDeployRunsDepsAgainWhenPassIsOld(t *testing.T) {
	f := newDepsPassFixture(t)
	f.refusedOnce()
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	passes, err := filepath.Glob(filepath.Join(cache, "graft", "passed", "*.json"))
	if err != nil || len(passes) != 1 {
		t.Fatalf("passes %v (%v), want one", passes, err)
	}
	data, err := os.ReadFile(passes[0])
	if err != nil {
		t.Fatal(err)
	}
	var entry map[string]any
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatal(err)
	}
	entry["time"] = time.Now().Add(-deployDepsPassAge - time.Minute)
	if data, err = json.Marshal(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(passes[0], data, 0o600); err != nil {
		t.Fatal(err)
	}
	f.refuse = true
	if out, err := f.deploy(); err == nil {
		t.Fatalf("deploy was confirmed\n%s", out)
	}
	if got := f.lines(f.depsLog); got != 2 {
		t.Fatalf("an old pass skipped the deps (%d runs, want 2)", got)
	}
	f.refuse = false
	var out bytes.Buffer
	a := &App{Dir: f.work, Stdout: &out, Stderr: &out, NoCache: true}
	a.refuseSudo = func() error { return nil }
	a.confirmDeploy = func(context.Context, string, io.Writer) error { return nil }
	if err := a.Deploy(context.Background(), DeployOptions{Target: "stage"}); err != nil {
		t.Fatalf("deploy --no-cache: %v\n%s", err, out.String())
	}
	if got := f.lines(f.depsLog); got != 3 {
		t.Fatalf("--no-cache skipped the deps (%d runs, want 3)", got)
	}
}
