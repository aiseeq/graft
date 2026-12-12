package tasks

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestReviewFailedRetryRemembered(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	markers := setPCFirstRunGit(t, p)
	argv := []string{"sh", "-c", `a=gi; b=t; "$a$b" status --short; exit 7`}
	for range 2 {
		r := p.runner(&config.Config{}, io.Discard, io.Discard)
		if err := r.Exec(context.Background(), p.root, argv, true, false); err == nil {
			t.Fatal("expected step failure")
		}
	}
	got := strings.Join(strings.Fields(readTestFile(t, markers)), ",")
	if got != "run,run_git,run_git" {
		t.Errorf("commands=%s; want run,run_git,run_git", got)
	}
}

func TestReviewLegacyMemory(t *testing.T) {
	p := newPCFirst(t)
	markers := setPCFirstRunGit(t, p)
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
	seedPrices(t, p.root, []stats.Record{{Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root, Here: WhyHostGit + "status", HostGitRule: hostGitRule, Time: time.Now()}})
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	if err := r.Exec(context.Background(), p.root, step.Argv, true, false); err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(readTestFile(t, markers))
	if got != "run_git" {
		t.Errorf("legacy commands=%s; want run_git", got)
	}
}

func TestReviewWriteAndGitMarker(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	markers := setPCFirstRunGit(t, p)
	argv := []string{"sh", "-c", `out=result.txt; if [ ! -d .g""it ]; then echo host > "$out"; else echo x > "$out"; fi; a=gi; b=t; "$a$b" status --short`}
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(readTestFile(t, filepath.Join(p.root, "result.txt"))); got != "x" {
		t.Errorf("local output=%q; commands=%q; stderr=%s", got, readTestFile(t, markers), stderr.String())
	}
	if got := strings.TrimSpace(readTestFile(t, markers)); got != "run" {
		t.Errorf("write-and-Git command ran through %q; want host run followed by local retry", got)
	}
}

func TestReviewRetryStats(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	setPCFirstRunGit(t, p)
	argv := []string{"sh", "-c", `a=gi; b=t; "$a$b" status --short`}
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
		t.Fatal(err)
	}
	for _, rec := range stepRecords(t) {
		if rec.Host != "" && rec.Here != "" {
			t.Errorf("host and here both set on step record: %+v", rec)
		}
	}
}

func TestReviewGitEnvFalsePositives(t *testing.T) {
	r := &Runner{remoteHeavy: &config.RemoteHeavy{RunGit: []string{"git-transport"}}}
	for _, source := range []string{`echo ' GIT_DIR=/tmp/example'`, `echo ok # GIT_DIR=/tmp/example`, `echo " GIT_DIR=/tmp/example"`, `printf '%s' ' GIT_CONFIG_COUNT=0'`} {
		if r.shouldRunGit([]string{"sh", "-c", source}, nil) {
			t.Errorf("non-assignment selected run_git: %s", source)
		}
	}
}

func TestReviewGitEnvAssignmentsSelectRunGit(t *testing.T) {
	r := &Runner{remoteHeavy: &config.RemoteHeavy{RunGit: []string{"git-transport"}}}
	for _, argv := range [][]string{
		{"sh", "-c", `GIT_DIR=/tmp/example cmd`},
		{"sh", "-c", `export GIT_DIR='/tmp/example'; cmd`},
		{"sh", "-c", `env GIT_DIR=/tmp/example cmd`},
		{"env", "GIT_DIR=/tmp/example", "cmd"},
	} {
		if !r.shouldRunGit(argv, nil) {
			t.Errorf("Git environment assignment did not select run_git: %q", argv)
		}
	}
}

func TestReviewRetryPreservesEarlierFailure(t *testing.T) {
	r := &Runner{remoteHeavy: &config.RemoteHeavy{RunGit: []string{"x"}}, Stderr: io.Discard, frames: []*frame{{exit: 42, reason: "earlier failed step"}, {exit: 128, reason: "missing repo"}}, hostWrote: hostWrote{why: WhyHostGit + "status"}}
	prior := r.snapshotFrameResults()
	_, err := r.retryHostGit("step", errHostWrote, prior, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if r.frames[0].exit != 42 || r.frames[0].reason != "earlier failed step" {
		t.Errorf("earlier failure lost: exit=%d reason=%q", r.frames[0].exit, r.frames[0].reason)
	}
}

func TestReviewRetryBrokenReasonIgnoresFirstAttempt(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	markers := setPCFirstRunGit(t, p)
	run := filepath.Join(filepath.Dir(p.snapshotRun), "run-only.sh")
	writeTestFile(t, run, "printf 'run\\n' >> '"+markers+"'\nprintf 'FIRST-ATTEMPT-STDERR\\n' >&2\nexec bash '"+p.snapshotRun+"' \"$@\"\n")
	runGit := filepath.Join(filepath.Dir(p.snapshotRun), "run-git.sh")
	writeTestFile(t, runGit, "printf 'run_git\\n' >> '"+markers+"'\nexit 125\n")
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	argv := []string{"sh", "-c", `a=gi; b=t; "$a$b" status --short`}
	if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "path broken: run exited 125") {
		t.Fatalf("retry did not report its broken-exit reason: %s", stderr.String())
	}
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.Contains(line, "path broken: run exited 125:") {
			t.Errorf("retry reason uses first attempt stderr: %s", line)
		}
	}
}

func TestReviewRunGitRootWrapsWritesWhenRunDoesNotNameRoot(t *testing.T) {
	r := &Runner{Root: t.TempDir(), userRemote: true, remoteHeavy: &config.RemoteHeavy{When: "always", Run: []string{"run"}, RunGit: []string{"run_git", "{root}"}}}
	cmd := exec.Command("go", "test", "./git")
	remote := r.remoteCmd(context.Background(), cmd, nil, nil, "")
	if r.hostLists[remote] == nil {
		t.Error("run_git names root but host write detection is not installed")
	}
}

func TestReviewWriteAndGitMarkerRunsHereCorrected(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	markers := setPCFirstRunGit(t, p)
	argv := []string{"sh", "-c", `out=result.txt; if [ ! -d .g""it ]; then echo host > "$out"; else echo local > "$out"; fi; a=gi; b=t; "$a$b" status --short`}
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
		t.Fatalf("exec %v: %s", err, stderr.String())
	}
	if got := strings.TrimSpace(readTestFile(t, filepath.Join(p.root, "result.txt"))); got != "local" {
		t.Errorf("local output=%q", got)
	}
	if got := strings.TrimSpace(readTestFile(t, markers)); got != "run" || p.admitted != 1 {
		t.Errorf("commands=%q admissions=%d stderr=%s", got, p.admitted, stderr.String())
	}
}
