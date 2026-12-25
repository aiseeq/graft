package tasks

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func (p *pcFirst) callCount(t *testing.T) int {
	t.Helper()
	return strings.Count(p.sent(t), "\n")
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func setPCFirstRemoteRun(t *testing.T, run []string) {
	t.Helper()
	quoted := make([]string, len(run))
	for i, arg := range run {
		quoted[i] = strconv.Quote(arg)
	}
	data := "remote_heavy:\n  host: hostA\n  up: [/bin/true]\n  run: [" + strings.Join(quoted, ", ") + "]\n  threads: 4\n  when: always\n"
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
	writeTestFile(t, path, data)
}

// setPCFirstLinkedSnapshotRun returns the host copy through a root or parent
// symlink, like a transfer script that switches a current directory.
func setPCFirstLinkedSnapshotRun(t *testing.T, p *pcFirst, link string, withGit bool) {
	t.Helper()
	script := filepath.Join(filepath.Dir(p.snapshotRun), "linked-snapshot.sh")
	writeTestFile(t, script, `set -e
with_git=
if [ "$1" = --with-git ]; then with_git=1; shift; fi
root=$2
shift 3
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'
real=$(mktemp -d)
link_root=
link_parent=
trap 'rm -rf "$real" "$link_parent" "$link_root"' EXIT
cp -a "$root/." "$real/"
[ -n "$with_git" ] || rm -rf "$real/.git"
`)
	data := readTestFile(t, script)
	if link == "root" {
		data += `link_root=$real.link
ln -s "$real" "$link_root"
host_root=$link_root
`
	} else if link == "parent" {
		data += `link_parent=$(mktemp -d).link
rmdir "${link_parent%.link}"
ln -s "$(dirname "$real")" "$link_parent"
host_root=$link_parent/$(basename "$real")
`
	} else {
		t.Fatalf("unknown linked snapshot mode %q", link)
	}
	data += `args=("$@")
for i in "${!args[@]}"; do
  if [ "${args[$i]}" = "$root" ]; then args[$i]="$host_root"; fi
done
cd "$host_root"
"${args[@]}"
`
	writeTestFile(t, script, data)
	run := []string{"bash", script, "--tree", "{root}", "--"}
	if withGit {
		run = []string{"bash", script, "--with-git", "--tree", "{root}", "--"}
	}
	setPCFirstRemoteRun(t, run)
}

// stepRecords are the step records of the stats.
func stepRecords(t *testing.T) []stats.Record {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	recs, _, err := stats.LoadTail(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var steps []stats.Record
	for _, rec := range recs {
		if rec.Kind == stats.KindStep {
			steps = append(steps, rec)
		}
	}
	return steps
}

// TestExecHeavyWritingOnHostRunsHere: an exec that writes a file of the tree
// in a way graft does not read from its text (a variable's file, cp) runs on
// the host, whose wrapper lists the file; graft says so with the host's exit
// and runs it here, admitted, and the stats keep both runs. A second exec of
// it goes here at once.
func TestExecHeavyWritingOnHostRunsHere(t *testing.T) {
	for name, c := range map[string]struct {
		argv []string
		file string
	}{
		"printf to a variable's file":              {argv: []string{"sh", "-c", `out=result.txt; printf x >> "$out"`}, file: "result.txt"},
		"cp keeping the time":                      {argv: []string{"cp", "-p", "input.txt", "copy.txt"}, file: "copy.txt"},
		"go build of a tree with one main package": {argv: []string{"go", "build", "-buildvcs=false", "./..."}, file: "sample"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			writeTestFile(t, filepath.Join(p.root, "input.txt"), "x")
			writeTestFile(t, filepath.Join(p.root, "go.mod"), "module example.com/sample\n\ngo 1.26\n")
			writeTestFile(t, filepath.Join(p.root, "main.go"), "package main\n\nfunc main() {}\n")
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			if err := r.Exec(context.Background(), p.root, c.argv, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, stderr.String())
			}
			if p.callCount(t) != 1 || p.admitted != 1 {
				t.Fatalf("sent %d times, admitted here %d; want once each\n%s", p.callCount(t), p.admitted, stderr.String())
			}
			if want := "graft: exec: hostA exited 0 and wrote files there: " + c.file + ", running here"; !strings.Contains(stderr.String(), want) {
				t.Fatalf("no line %q:\n%s", want, stderr.String())
			}
			if strings.Contains(stderr.String(), hostWroteMarker) {
				t.Errorf("the wrapper's lines were not taken out:\n%q", stderr.String())
			}
			if strings.Contains(c.argv[2], "printf") && readTestFile(t, filepath.Join(p.root, c.file)) != "xx" {
				t.Errorf("%s = %q, want a run on the host and one here", c.file, readTestFile(t, filepath.Join(p.root, c.file)))
			}
			var host, here bool
			for _, rec := range stepRecords(t) {
				host = host || rec.Host == "hostA" && rec.Exit == 0
				here = here || rec.Host == "" && rec.Here == WhyHostWrote+c.file
			}
			if !host || !here {
				t.Fatalf("stats: host run %v, run here for the file %v; want both\n%+v", host, here, stepRecords(t))
			}

			// A later exec, by the same graft or by another, goes here at once.
			for i, next := range []*Runner{r, p.runner(&config.Config{}, io.Discard, &stderr)} {
				stderr.Reset()
				if err := next.Exec(context.Background(), p.root, c.argv, true, false); err != nil {
					t.Fatalf("exec %d: %v\n%s", i+2, err, stderr.String())
				}
				if p.callCount(t) != 1 || p.admitted != i+2 || !strings.Contains(stderr.String(), WhyHostWrote+c.file) {
					t.Fatalf("exec %d: sent %d times, admitted %d; want it here at once for the file\n%s", i+2, p.callCount(t), p.admitted, stderr.String())
				}
			}
		})
	}
}

func setPCFirstStatusOKRun(t *testing.T, p *pcFirst) {
	t.Helper()
	state := t.TempDir()
	script := filepath.Join(state, "status-ok-run.sh")
	writeTestFile(t, script, `status=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --tree) shift 2 ;;
    --status-file) status=$2; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'
"$@"
code=$?
printf '{"reason":"ok","stage":"run","queue_wait_ms":0,"started":true,"exit":%s}\n' "$code" > "$status"
exit "$code"
`)
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", config.RootPlaceholder, "--status-file", config.StatusPlaceholder, "--"})
}

func TestRemoteStatusOKExecHostWriteRunsHere(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstStatusOKRun(t, p)
	var stderr bytes.Buffer
	argv := []string{"sh", "-c", `out=result.txt; printf x >> "$out"`}
	err := p.runner(&config.Config{}, io.Discard, &stderr).Exec(context.Background(), p.root, argv, true, false)
	if err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 1 || readTestFile(t, filepath.Join(p.root, "result.txt")) != "xx" {
		t.Fatalf("host calls=%d admissions=%d result=%q; want host run and local rerun\n%s", p.callCount(t), p.admitted, readTestFile(t, filepath.Join(p.root, "result.txt")), stderr.String())
	}
	if !strings.Contains(stderr.String(), "graft: exec: hostA exited 0 and wrote files there: result.txt, running here\n") || strings.Contains(stderr.String(), "a task of its own") {
		t.Fatalf("missing host-write retry line:\n%s", stderr.String())
	}
}

func TestRemoteStatusOKTaskHostWriteRunsHere(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstStatusOKRun(t, p)
	cfg := &config.Config{Tasks: map[string]*config.Task{"gen": {Heavy: true, Run: []config.Step{
		{Argv: []string{"sh", "-c", `out=task.txt; printf t >> "$out"`}, Source: "task writer"},
	}}}}
	var stderr bytes.Buffer
	if err := p.runner(cfg, io.Discard, &stderr).Run(context.Background(), "gen", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 1 || readTestFile(t, filepath.Join(p.root, "task.txt")) != "tt" {
		t.Fatalf("host calls=%d admissions=%d task.txt=%q; want host run and local rerun\n%s", p.callCount(t), p.admitted, readTestFile(t, filepath.Join(p.root, "task.txt")), stderr.String())
	}
	if !strings.Contains(stderr.String(), "graft: gen: hostA exited 0 and wrote files there: task.txt, running here\ngraft: gen: if only a part of it writes, a task of its own with remote: false for that part keeps the rest on hostA\n") {
		t.Fatalf("missing host-write retry line:\n%s", stderr.String())
	}
}

func TestRemoteStatusOKGateStepHostWriteRunsHere(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstStatusOKRun(t, p)
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate:  []config.Step{{Task: "gen"}},
		Tasks: map[string]*config.Task{"gen": {Heavy: true, Run: []config.Step{
			{Argv: []string{"sh", "-c", `out=gate.txt; printf g >> "$out"`}, Source: "gate writer"},
		}}},
	}
	var stderr bytes.Buffer
	if err := p.runner(cfg, io.Discard, &stderr).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 1 || readTestFile(t, filepath.Join(p.root, "gate.txt")) != "gg" {
		t.Fatalf("host calls=%d admissions=%d gate.txt=%q; want host run and local rerun\n%s", p.callCount(t), p.admitted, readTestFile(t, filepath.Join(p.root, "gate.txt")), stderr.String())
	}
	if !strings.Contains(stderr.String(), "graft: gen: hostA exited 0 and wrote files there: gate.txt, running here") {
		t.Fatalf("missing host-write retry line:\n%s", stderr.String())
	}
}

// TestGateHostWriteRerunAdmittedBetweenHostSteps: pre's admission is given
// back before writer goes to the host; writer's rerun here after it wrote
// files there waits for this machine again, gives that admission back before
// tail goes to the host, and post waits once more.
func TestGateHostWriteRerunAdmittedBetweenHostSteps(t *testing.T) {
	p := newPCFirst(t)
	remote := true
	here := false
	configTask := func(argv []string, source string, remote *bool) *config.Task {
		return &config.Task{Heavy: true, Remote: remote, Run: []config.Step{{Argv: argv, Source: source}}}
	}
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate:  []config.Step{{Task: "pre"}, {Task: "writer"}, {Task: "tail"}, {Task: "post"}},
		Tasks: map[string]*config.Task{
			"pre":    configTask([]string{"sh", "-c", "echo PRE"}, "pre", &here),
			"writer": configTask([]string{"sh", "-c", `out=host.txt; printf x >> "$out"`}, "write file", nil),
			"tail":   configTask([]string{"sh", "-c", "echo TAIL"}, "tail", &remote),
			"post":   configTask([]string{"sh", "-c", "echo POST"}, "post", &here),
		},
	}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	if err := r.Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 2 || p.admitted != 3 || readTestFile(t, filepath.Join(p.root, "host.txt")) != "xx" {
		t.Fatalf("host calls=%d admissions=%d host.txt=%q; want writer and tail on PC, three local admissions: pre, writer's rerun, post\n%s", p.callCount(t), p.admitted, readTestFile(t, filepath.Join(p.root, "host.txt")), stderr.String())
	}
}

func TestExecHeavyMissingPassedTMPDIRStopsWithoutRemoteBroken(t *testing.T) {
	p := newPCFirst(t)
	tmp := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", tmp)
	t.Setenv(PassEnvEnv, "TMPDIR")
	var stdout, stderr bytes.Buffer
	err := p.runner(&config.Config{}, &stdout, &stderr).Exec(context.Background(), p.root, []string{"sh", "-c", "echo STEP_RAN"}, true, false)
	if err == nil {
		t.Fatal("exec succeeded; want the host to refuse a missing passed TMPDIR")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 123 {
		t.Fatalf("missing TMPDIR exit = %v; want 123 (distinct from timeout 124 and broken_exit 125)", err)
	}
	if p.callCount(t) != 1 || strings.Contains(stdout.String(), "STEP_RAN") {
		t.Fatalf("host calls=%d stdout=%q; want one host wrapper call and no step run", p.callCount(t), stdout.String())
	}
	if !strings.Contains(stderr.String(), "TMPDIR "+tmp+" passed with --env does not exist on hostA") {
		t.Fatalf("missing TMPDIR reason absent from stderr:\n%s", stderr.String())
	}
	journal := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "remote-broken.jsonl")
	if _, statErr := os.Stat(journal); !os.IsNotExist(statErr) {
		t.Fatalf("remote-broken journal stat = %v; want no journal", statErr)
	}
}

func TestExecHeavyEmptyPassedTMPDIRUsesDefault(t *testing.T) {
	p := newPCFirst(t)
	t.Setenv("TMPDIR", "")
	t.Setenv(PassEnvEnv, "TMPDIR")
	var stdout, stderr bytes.Buffer
	err := p.runner(&config.Config{}, &stdout, &stderr).Exec(context.Background(), p.root, []string{"sh", "-c", `d=$(mktemp -d) && rmdir "$d" && echo STEP_RAN`}, true, false)
	if err != nil || !strings.Contains(stdout.String(), "STEP_RAN") {
		t.Fatalf("empty TMPDIR should use the default: err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
}

func TestExecHeavyHostTempFallsBackToHostsTMPDIR(t *testing.T) {
	p := newPCFirst(t)
	badTmpDirMakesMktempFail(t)
	hostTmp, passedTmp := t.TempDir(), t.TempDir()
	setRemoteHostTMPDIR(t, p.run, hostTmp)
	t.Setenv("HOST_T", hostTmp)
	t.Setenv("TMPDIR", passedTmp)
	t.Setenv(PassEnvEnv, "TMPDIR")
	writeTestFile(t, filepath.Join(p.root, "probe.sh"), "#!/bin/sh\n"+
		"p=${PATH%%:*}; case \"$p/\" in \"$HOST_T/\"*) echo UNDER_HOST;; esac\n"+
		"[ -z \"${GRAFT_HOST_TMPDIR+x}\" ] && [ -z \"${GRAFT_TMPDIR_PASSED+x}\" ] && [ -z \"${GRAFT_REMOTE_HOST+x}\" ] && echo NO_WRAPPER_VARS\n"+
		"echo \"TMPDIR=$TMPDIR\"\n")
	var stdout, stderr bytes.Buffer
	err := p.runner(&config.Config{}, &stdout, &stderr).Exec(context.Background(), p.root, []string{"sh", "probe.sh"}, true, false)
	out := stdout.String()
	if err != nil || p.callCount(t) != 1 || p.admitted != 0 || !strings.Contains(out, "UNDER_HOST") || !strings.Contains(out, "NO_WRAPPER_VARS") || !strings.Contains(out, "TMPDIR="+passedTmp+"\n") {
		t.Fatalf("err=%v calls=%d admitted=%d stdout=%q stderr=%q", err, p.callCount(t), p.admitted, out, stderr.String())
	}
}

func TestExecHeavyUnwrappedSendsNoWrapperVars(t *testing.T) {
	p := newPCFirst(t)
	yes := true
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(PassEnvEnv, "TMPDIR")
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"projectA": {Heavy: true, Remote: &yes, Run: []config.Step{{Argv: []string{"sh", "-c", "echo ON_HOST"}, Source: "echo ON_HOST"}}},
	}}
	var stderr bytes.Buffer
	if err := p.runner(cfg, io.Discard, &stderr).Run(context.Background(), "projectA", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if s := p.sent(t); p.callCount(t) != 1 || strings.Contains(s, "GRAFT_TMPDIR_PASSED") || strings.Contains(s, "GRAFT_REMOTE_HOST") || strings.Contains(s, "graft-host-env") {
		t.Fatalf("sent %q", s)
	}
}

func TestExecHeavyGitOnlyRefusesMissingTMPDIR(t *testing.T) {
	p := newPCFirst(t)
	setNoRootRemote(t, p)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	t.Setenv(PassEnvEnv, "TMPDIR")
	var stderr bytes.Buffer
	err := p.runner(&config.Config{}, io.Discard, &stderr).Exec(context.Background(), p.root, []string{"go", "vet", "-h"}, true, false)
	if testExitCode(err) != 123 || !strings.Contains(stderr.String(), "passed with --env does not exist on hostA") {
		t.Fatalf("err=%v stderr=%q", err, stderr.String())
	}
}

func TestExecHeavyPassedTMPDIRFileHasAccurateReason(t *testing.T) {
	p := newPCFirst(t)
	file := filepath.Join(t.TempDir(), "tmp-file")
	writeTestFile(t, file, "x")
	t.Setenv("TMPDIR", file)
	t.Setenv(PassEnvEnv, "TMPDIR")
	var stderr bytes.Buffer
	err := p.runner(&config.Config{}, io.Discard, &stderr).Exec(context.Background(), p.root, []string{"sh", "-c", "echo STEP_RAN"}, true, false)
	if testExitCode(err) != 123 || !strings.Contains(stderr.String(), "passed with --env is not a directory on hostA") {
		t.Fatalf("err=%v stderr=%q", err, stderr.String())
	}
}

func badTmpDirMakesMktempFail(t *testing.T) {
	t.Helper()
	realMktemp, err := exec.LookPath("mktemp")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "mktemp"), "#!/bin/sh\nif [ \"${TMPDIR:-}\" = /tmp ]; then exit 1; fi\nexec \""+realMktemp+"\" \"$@\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func setRemoteHostTMPDIR(t *testing.T, run, hostTmp string) {
	t.Helper()
	data, err := os.ReadFile(run)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, run, "export TMPDIR='"+hostTmp+"'\n"+string(data))
}

func setNoRootRemote(t *testing.T, p *pcFirst) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
	writeTestFile(t, path, "remote_heavy: {host: hostA, up: [/bin/true], run: [sh, '"+p.noRootRun+"'], threads: 4, when: always}\n")
}

func testExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func TestExecHeavyTaskTMPDIRIsNotMarkedAsPassed(t *testing.T) {
	p := newPCFirst(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(PassEnvEnv, "TMPDIR")
	missing := filepath.Join(t.TempDir(), "task-tmp")
	var stdout, stderr bytes.Buffer
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"projectA": {Heavy: true, Env: map[string]string{"TMPDIR": missing}, Run: []config.Step{{Argv: []string{"sh", "-c", "printf '%s' \"$TMPDIR\""}}}},
	}}
	if err := p.runner(cfg, &stdout, &stderr).Run(context.Background(), "projectA", nil); err != nil {
		t.Fatalf("task TMPDIR run: %v\n%s", err, stderr.String())
	}
	if stdout.String() != missing || strings.Contains(p.sent(t), "GRAFT_TMPDIR_PASSED=yes") {
		t.Fatalf("task TMPDIR=%q sent=%q; task value should remain unmarked as caller-passed", stdout.String(), p.sent(t))
	}
}

func TestExecHeavyStepMarkerDoesNotHideBrokenExit(t *testing.T) {
	p := newPCFirst(t)
	var stderr bytes.Buffer
	err := p.runner(&config.Config{}, io.Discard, &stderr).Exec(context.Background(), p.root,
		[]string{"sh", "-c", `echo 'graft: remote TMPDIR unavailable: step output' >&2; exit 125`}, true, false)
	if err == nil || p.admitted != 1 || !strings.Contains(stderr.String(), "path broken: run exited 125") {
		t.Fatalf("step marker changed broken_exit handling: err=%v admitted=%d stderr=%q", err, p.admitted, stderr.String())
	}
}

func TestExecHeavyPassedTMPDIRReachesHostStepUnchanged(t *testing.T) {
	p := newPCFirst(t)
	tmp := filepath.Join(t.TempDir(), "existing")
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	t.Setenv(PassEnvEnv, "TMPDIR")
	var stdout, stderr bytes.Buffer
	err := p.runner(&config.Config{}, &stdout, &stderr).Exec(context.Background(), p.root, []string{"sh", "-c", "printf '%s' \"$TMPDIR\""}, true, false)
	if err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if stdout.String() != tmp {
		t.Fatalf("step TMPDIR = %q; want unchanged %q", stdout.String(), tmp)
	}
	if p.callCount(t) != 1 {
		t.Fatalf("host calls=%d; want one", p.callCount(t))
	}
}

func TestExecHeavyHostRootSymlinkWriteRunsHere(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstLinkedSnapshotRun(t, p, "root", false)
	var stderr bytes.Buffer
	argv := []string{"sh", "-c", `a=to; b=uch; "$a$b" newfile`}
	if err := p.runner(&config.Config{}, io.Discard, &stderr).Exec(context.Background(), p.root, argv, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 1 || !strings.Contains(stderr.String(), "wrote files there:") || !strings.Contains(stderr.String(), "newfile") {
		t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, stderr.String())
	}
	if got := readTestFile(t, filepath.Join(p.root, "newfile")); got != "" {
		t.Fatalf("host write was not repeated here: newfile=%q", got)
	}
}

// TestExecHeavyGitInNestedScriptRunsHere: the host copy has no .git, so a
// dynamically named git command in a child script is caught by the wrapper
// even though static text inspection cannot see it.
func TestExecHeavyGitInNestedScriptRunsHere(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
	writeTestFile(t, filepath.Join(p.root, "outer.sh"), "#!/bin/sh\nsh child.sh\n")
	writeTestFile(t, filepath.Join(p.root, "child.sh"), "#!/bin/sh\na=gi; b=t; \"$a$b\" status | head -1\n")
	var stdout, stderr bytes.Buffer
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"probe": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "outer.sh"}, Source: "sh outer.sh"}}},
	}}
	r := p.runner(cfg, &stdout, &stderr)
	r.userRemote = true
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"bash", p.snapshotRun, "--tree", "{root}", "--"}}
	if err := r.Run(context.Background(), "probe", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 1 {
		t.Fatalf("host calls=%d local admissions=%d; want one host try and one local replay\nstdout:\n%s\nstderr:\n%s", p.callCount(t), p.admitted, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "used git on the host: status") || strings.Contains(stderr.String(), hostGitMarker) || strings.Contains(stderr.String(), hostWroteMarker) {
		t.Fatalf("git reason or marker filtering wrong:\n%s", stderr.String())
	}
	var host, here bool
	for _, rec := range stepRecords(t) {
		host = host || rec.Host == "hostA" && rec.Exit == 0
		here = here || rec.Host == "" && strings.Contains(rec.Here, WhyHostGit) && rec.HostGitRule == hostGitRule
	}
	if !host || !here {
		t.Fatalf("stats lack host success and local git fallback: host=%v here=%v\n%+v", host, here, stepRecords(t))
	}
	// A new Runner reads the stats memory before it can send the step again.
	stderr.Reset()
	next := p.runner(cfg, &stdout, &stderr)
	next.userRemote = true
	next.remoteHeavy = r.remoteHeavy
	if err := next.Run(context.Background(), "probe", nil); err != nil {
		t.Fatalf("remembered run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 2 {
		t.Fatalf("remembered git step was sent to host again (%d calls)\n%s", p.callCount(t), stderr.String())
	}
}

// TestExecHeavyGitWithoutRootPlaceholderRunsHere: eligible go tests may use a
// host run with no {root}; git is still intercepted and the successful host
// step is repeated here, then remembered.
func TestExecHeavyGitWithoutRootPlaceholderRunsHere(t *testing.T) {
	p := newPCFirst(t)
	writeTestFile(t, filepath.Join(p.root, "probe_test.go"), `package probe
import (
	"os"
	"os/exec"
	"testing"
)
func TestMain(m *testing.M) {
	cmd := exec.Command("sh", "-c", "a=gi; b=t; \"$a$b\" status | head -1")
	if err := cmd.Run(); err != nil { os.Exit(1) }
	os.Exit(m.Run())
}
func TestProbe(t *testing.T) {}
`)
	noRootSnapshot := filepath.Join(filepath.Dir(p.snapshotRun), "no-root-snapshot.sh")
	writeTestFile(t, noRootSnapshot, `{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'; root=$PWD; snapshot=$(mktemp -d); trap 'rm -rf "$snapshot"' EXIT; cp -a "$root/." "$snapshot/"; rm -rf "$snapshot/.git"; cd "$snapshot"; "$@"; exit $?`+"\n")
	setPCFirstRemoteRun(t, []string{"bash", noRootSnapshot})
	var stdout, stderr bytes.Buffer
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"probe": {Heavy: true, Run: []config.Step{{Argv: []string{"go", "test", "./..."}, Source: "go test ./..."}}},
	}}
	r := p.runner(cfg, &stdout, &stderr)
	r.userRemote = true
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"bash", noRootSnapshot}}
	if r.runNamesRoot() {
		t.Fatal("test run unexpectedly names {root}")
	}
	if err := r.Run(context.Background(), "probe", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 1 {
		t.Fatalf("host calls=%d local admissions=%d; want host success then local replay\nstdout:\n%s\nstderr:\n%s", p.callCount(t), p.admitted, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "used git on the host: status") || strings.Contains(stderr.String(), hostGitMarker) {
		t.Fatalf("git reason or marker filtering wrong:\n%s", stderr.String())
	}
	var host, here bool
	for _, rec := range stepRecords(t) {
		host = host || rec.Host == "hostA" && rec.Exit == 0
		here = here || rec.Host == "" && strings.Contains(rec.Here, WhyHostGit)
	}
	if !host || !here {
		t.Fatalf("stats lack host success and local git fallback: host=%v here=%v\n%+v", host, here, stepRecords(t))
	}
}

// Git commands in a temporary repository on the host remain ordinary git
// commands. Only a failed repository lookup in the tree requests a local run.
func TestExecHeavyGitInTemporaryRepositoryStaysOnHost(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
	var stdout, stderr bytes.Buffer
	r := p.runner(&config.Config{}, &stdout, &stderr)
	r.userRemote = true
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"bash", p.snapshotRun, "--tree", "{root}", "--"}}
	cmd := `a=gi; b=t; d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; "$a$b" -C "$d" init -q; echo temporary >"$d/file"; "$a$b" -C "$d" add file; "$a$b" -C "$d" -c user.name=Probe -c user.email=probe@example.invalid commit -qm initial; (cd "$d" && GIT_DIR="$d/missing" "$a$b" rev-parse --local-env-vars >/dev/null); "$a$b" -C "$d" rev-parse --verify >/dev/null 2>&1 || test "$?" -eq 128`
	if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", cmd}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 0 {
		t.Fatalf("host calls=%d local admissions=%d; want one host run, no replay\n%s", p.callCount(t), p.admitted, stderr.String())
	}
	if strings.Contains(stderr.String(), "used git on the host") || strings.Contains(stderr.String(), hostGitMarker) {
		t.Fatalf("temporary repository git was mistaken for a missing tree repository:\n%s", stderr.String())
	}
}

func TestExecHeavyPythonGitProbesStayHere(t *testing.T) {
	for _, tc := range []struct{ name, source string }{
		{"checks .git", "import os\nassert os.path.isdir('.git')\n"},
		{"absolute git path", "import subprocess\nsubprocess.run(['/usr/bin/git', 'status'], check=True)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPCFirst(t)
			writeTestFile(t, filepath.Join(p.root, "probe.py"), tc.source)
			var stderr bytes.Buffer
			cfg := &config.Config{Tasks: map[string]*config.Task{
				"probe": {Heavy: true, Run: []config.Step{{Argv: []string{"python3", "probe.py"}, Source: "python3 probe.py"}}},
			}}
			r := p.runner(cfg, io.Discard, &stderr)
			r.userRemote = true
			r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"bash", p.snapshotRun, "--tree", "{root}", "--"}}
			if err := r.Run(context.Background(), "probe", nil); err != nil {
				t.Fatalf("run: %v\n%s", err, stderr.String())
			}
			if p.callCount(t) != 0 || p.admitted != 1 {
				t.Fatalf("host calls=%d local admissions=%d; want it held here by script text\n%s", p.callCount(t), p.admitted, stderr.String())
			}
		})
	}
}

func TestExecHeavyHostWrapperWithoutGitCallIsTransparent(t *testing.T) {
	p := newPCFirst(t)
	var stdout, stderr bytes.Buffer
	r := p.runner(&config.Config{}, &stdout, &stderr)
	r.userRemote = true
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"bash", p.snapshotRun, "--tree", "{root}", "--"}}
	if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "printf clean"}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 0 || stdout.String() != "clean" || strings.Contains(stderr.String(), "graft-host-git") {
		t.Fatalf("ordinary host step changed behavior: calls=%d admissions=%d stdout=%q stderr=%q", p.callCount(t), p.admitted, stdout.String(), stderr.String())
	}
}

func TestExecHeavyHostDeletionAndEmptyDirectoryRunHere(t *testing.T) {
	for _, tc := range []struct{ name, script, path string }{
		{"deleted file", "rm -f gone.txt", "gone.txt"},
		{"deleted directory", "rm -rf gone-dir", "gone-dir"},
		{"empty directory", "mkdir -p empty-dir", "empty-dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPCFirst(t)
			for _, path := range []string{"gone.txt", "gone-dir/inside"} {
				writeTestFile(t, filepath.Join(p.root, path), "x")
			}
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", tc.script}, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, stderr.String())
			}
			if p.admitted != 1 || !strings.Contains(stderr.String(), "wrote files there:") || !strings.Contains(stderr.String(), tc.path) {
				t.Fatalf("deletion/creation not reported and run here (admitted %d):\n%s", p.admitted, stderr.String())
			}
		})
	}
}

func TestExecHeavyGitFalseCountsGitDirectoryWrite(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	if err := os.RemoveAll(filepath.Join(p.root, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", `a=.; b=gi; c=t; mkdir "$a$b$c"`}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 1 || !strings.Contains(stderr.String(), "wrote files there:") || !strings.Contains(stderr.String(), ".git") {
		t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, stderr.String())
	}
}

func TestHostWrapperCacheDirectoriesStayOnHost(t *testing.T) {
	p := newPCFirst(t)
	if err := os.Mkdir(filepath.Join(p.root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	script := `p=__py; c=cache__; q=.pytest; u=_cache; e=.eslint; x=cache; z=.pyc
d="pkg/$p$c"; f="$d/x$z"; qd="$q$u/v"; qf="$qd/x"; ef="$e$x"
mkdir -p "$d" "$qd"
: >"$f"; : >"$qf"; : >"$ef"`
	if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", script}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 0 || strings.Contains(stderr.String(), "running here") {
		t.Fatalf("cache-only writes caused a local rerun (host calls %d, admitted %d):\n%s", p.callCount(t), p.admitted, stderr.String())
	}
}

func TestHostWrapperUtilityFailuresRunHere(t *testing.T) {
	for utility, script := range map[string]string{
		"find": "echo clean",
		// Listings that are the same are not sorted.
		"sort": `f=made; : >"$f"`,
		"comm": `f=made; : >"$f"`,
	} {
		t.Run(utility, func(t *testing.T) {
			p := newPCFirst(t)
			bin := t.TempDir()
			writeTestFile(t, filepath.Join(bin, utility), "#!/bin/sh\nexit 1\n")
			if err := os.Chmod(filepath.Join(bin, utility), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", script}, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, stderr.String())
			}
			if p.admitted != 1 || !strings.Contains(stderr.String(), "listing failed") {
				t.Fatalf("%s failure was not reported and run here (admitted %d):\n%s", utility, p.admitted, stderr.String())
			}
		})
	}
}

func TestHostWrapperExcludesItsTemporaryFiles(t *testing.T) {
	p := newPCFirst(t)
	t.Setenv("TMPDIR", filepath.Join(p.root, "tmp"))
	if err := os.MkdirAll(filepath.Join(p.root, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "echo clean"}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.admitted != 0 || strings.Contains(stderr.String(), "running here") {
		t.Fatalf("wrapper temporary files were counted as writes (admitted %d):\n%s", p.admitted, stderr.String())
	}
}

func TestHostWrapperExcludesTemporaryFilesInPatternPath(t *testing.T) {
	p := newPCFirst(t)
	t.Setenv("TMPDIR", filepath.Join(p.root, "temp[abc]"))
	if err := os.MkdirAll(os.Getenv("TMPDIR"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "echo clean"}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.admitted != 0 || strings.Contains(stderr.String(), "running here") {
		t.Fatalf("wrapper temporary files were counted as writes (admitted %d):\n%s", p.admitted, stderr.String())
	}
}

// TestExecHeavyWritingNothingStaysOnHost: an exec that writes no file of the
// tree, or only caches no run here needs, runs on the host alone, not again
// here, its stderr passed on as it came.
func TestExecHeavyWritingNothingStaysOnHost(t *testing.T) {
	p := newPCFirst(t)
	var stdout, stderr bytes.Buffer
	r := p.runner(&config.Config{}, &stdout, &stderr)
	script := `echo clean; d=__pycache__; mkdir -p "$d"; echo > "$d/m.pyc"; f=.eslintcache; echo > "$f"; printf 'note\036' >&2`
	if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", script}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 0 || stdout.String() != "clean\n" || strings.Contains(stderr.String(), "running here") {
		t.Fatalf("sent %d, admitted %d, output %q; want one run on the host\n%s", p.callCount(t), p.admitted, stdout.String(), stderr.String())
	}
	if !strings.HasSuffix(stderr.String(), "note\x1e") {
		t.Errorf("the step's stderr is not passed on as it was:\n%q", stderr.String())
	}
}

// TestExecHeavyWritingOnHostSaysTheExit: the host's exit and the count of
// files past those named stay in the line; the run here decides.
func TestExecHeavyWritingOnHostSaysTheExit(t *testing.T) {
	p := newPCFirst(t)
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	script := `for i in $(seq 21); do f=f$i.txt; echo > "$f"; done; exit 3`
	err := r.Exec(context.Background(), p.root, []string{"sh", "-c", script}, true, false)
	if err == nil {
		t.Fatalf("exec passed, want the run here's exit 3\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "graft: exec: hostA exited 3 and wrote files there: ") || !strings.Contains(stderr.String(), ", and 1 more, running here") {
		t.Fatalf("the line does not say the host's exit and the files past twenty:\n%s", stderr.String())
	}
	foundHostExit := false
	for _, rec := range stepRecords(t) {
		foundHostExit = foundHostExit || rec.Host == "hostA" && rec.Exit == 3
	}
	if !foundHostExit {
		t.Errorf("stats omit the host's exit code 3: %+v", stepRecords(t))
	}
}

// TestExecHeavyUnlistableTreeRunsHere: a listing that fails names its error,
// so the step runs here.
func TestExecHeavyUnlistableTreeRunsHere(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder of mode 000")
	}
	p := newPCFirst(t)
	locked := filepath.Join(p.root, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "echo clean"}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if p.admitted != 1 || !strings.Contains(stderr.String(), "Permission denied") || !strings.Contains(stderr.String(), "running here") {
		t.Fatalf("admitted %d; want the failed listing named and the run here\n%s", p.admitted, stderr.String())
	}
}

// TestWrapsHostWrites: only the user's host under when: always, for a step
// without remote:, with run naming the tree's root, is wrapped.
func TestWrapsHostWrites(t *testing.T) {
	yes := true
	run := []string{"worker", "pc", "--tree", config.RootPlaceholder, "--"}
	for name, c := range map[string]struct {
		user bool
		rh   config.RemoteHeavy
		task *config.Task
		want bool
	}{
		"always":           {user: true, rh: config.RemoteHeavy{When: "always", Run: run}, task: &config.Task{}, want: true},
		"exec":             {user: true, rh: config.RemoteHeavy{When: "always", Run: run}, want: true},
		"busy":             {user: true, rh: config.RemoteHeavy{When: "busy", Run: run}, task: &config.Task{}},
		"project's host":   {rh: config.RemoteHeavy{When: "always", Run: run}, task: &config.Task{}},
		"remote: true":     {user: true, rh: config.RemoteHeavy{When: "always", Run: run}, task: &config.Task{Remote: &yes}},
		"run with no root": {user: true, rh: config.RemoteHeavy{When: "always", Run: []string{"worker", "pc", "--"}}, task: &config.Task{}},
	} {
		r := &Runner{userRemote: c.user, remoteHeavy: &c.rh}
		if got := r.wrapsHostWrites(c.task); got != c.want {
			t.Errorf("%s: wrapsHostWrites = %v, want %v", name, got, c.want)
		}
		wantGit := c.user && c.rh.When != "busy" && (c.task == nil || c.task.Remote == nil)
		if got := r.wrapsHostGit(c.task); got != wantGit {
			t.Errorf("%s: wrapsHostGit = %v, want %v", name, got, wantGit)
		}
	}
}

func TestUserRemoteWithoutRootKeepsUnobservableStepsHere(t *testing.T) {
	r := &Runner{Root: t.TempDir(), Config: &config.Config{}, userRemote: true, remoteHeavy: &config.RemoteHeavy{When: "always", Run: []string{"worker", "pc"}}}
	if why := r.userHostStays(&config.Task{Run: []config.Step{{Argv: []string{"sh", "-c", "echo x"}}}}, t.TempDir(), nil); why != "remote_heavy.run names no {root}, so graft cannot see what the step writes on the host" {
		t.Fatalf("unobservable step reason = %q", why)
	}
	if why := r.userHostStays(&config.Task{Run: []config.Step{{Argv: []string{"go", "test", "./..."}}}}, t.TempDir(), nil); why != "" {
		t.Fatalf("go test without output should remain eligible: %q", why)
	}
	if why := r.userHostStays(&config.Task{Run: []config.Step{{Argv: []string{"go", "vet", "./..."}}}}, t.TempDir(), nil); why != "" {
		t.Fatalf("go vet without output should remain eligible: %q", why)
	}
	if why := r.userHostStays(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check"}}}}, t.TempDir(), nil); why == "" {
		t.Fatal("glint without {root} unexpectedly went to the host")
	}
}

func TestRemoteWorkerStatusControlsFallback(t *testing.T) {
	for _, tc := range []struct {
		name, status, behavior, wantReason string
		fallback                           bool
	}{
		{"not started queue timeout", `{"reason":"queue_timeout","stage":"queue","queue_wait_ms":37,"started":false,"exit":125}`, "refuse", "queue_timeout", true},
		{"not started new stage", `{"reason":"queue_timeout","stage":"heal","queue_wait_ms":37,"started":false,"exit":125}`, "refuse", "queue_timeout", true},
		{"not started unknown reason", `{"reason":"future_reason","stage":"queue","queue_wait_ms":37,"started":false,"exit":125}`, "refuse", "future_reason", true},
		{"not started with the worker's text", `{"reason":"usage","stage":"usage","queue_wait_ms":37,"started":false,"exit":2,"error":"go.work names ../libA,\n  no such directory"}`, "refuse", "usage (go.work names ../libA, no such directory)", true},
		{"queue timeout with a text stays busy", `{"reason":"queue_timeout","stage":"queue","queue_wait_ms":37,"started":false,"exit":125,"error":"waited 3m"}`, "refuse", "queue_timeout", true},
		{"started ok exit 125", `{"reason":"ok","stage":"run","queue_wait_ms":0,"started":true,"exit":125}`, "started", "", false},
		{"started transfer failure", `{"reason":"transfer","stage":"send","queue_wait_ms":0,"started":true,"exit":125}`, "started", "исход на PC: transfer", false},
		{"started queue wait", `{"reason":"ok","stage":"run","queue_wait_ms":37,"started":true,"exit":0}`, "started", "", false},
		{"started with stages", `{"reason":"ok","stage":"run","queue_wait_ms":0,"started":true,"exit":0,"stages_ms":{"tree":5200,"heal":412000}}`, "started", "", false},
		{"started with stages graft cannot read", `{"reason":"ok","stage":"run","queue_wait_ms":0,"started":true,"exit":0,"stages_ms":["later"]}`, "started", "", false},
		{"missing started is unknown", `{"reason":"queue_timeout","stage":"queue","queue_wait_ms":37,"exit":125}`, "refuse", "исход на PC неизвестен", false},
		{"missing status", "", "run", "исход на PC неизвестен", false},
		{"unreadable status", "", "unreadable", "исход на PC неизвестен", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPCFirst(t)
			state := t.TempDir()
			script := filepath.Join(state, "status-run.sh")
			statusAction := `"$@"
code=$?
exit "$code"`
			switch tc.behavior {
			case "refuse":
				statusAction = `printf '%s\n' '` + tc.status + `' > "$status"
exit 125`
			case "unreadable":
				statusAction = `mkdir "$status"
exit 125`
			case "started":
				statusAction = `printf '%s\n' '` + tc.status + `' > "$status"
"$@"
code=$?
exit "$code"`
			}
			writeTestFile(t, script, `status=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --tree) shift 2 ;;
    --status-file) status=$2; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'
`+statusAction+`
`)
			run := []string{"sh", script, "--tree", config.RootPlaceholder, "--status-file", config.StatusPlaceholder, "--"}
			setPCFirstRemoteRun(t, run)
			var stdout, stderr bytes.Buffer
			r := p.runner(&config.Config{}, &stdout, &stderr)
			command := "echo here"
			if tc.behavior == "run" || tc.behavior == "started" {
				command += "; exit 125"
			}
			argv := []string{"sh", "-c", command}
			err := r.Exec(context.Background(), p.root, argv, true, false)
			if tc.fallback {
				label := "path broken"
				if tc.wantReason == "queue_timeout" {
					label = "busy"
				}
				if err != nil {
					t.Fatalf("Exec: %v\n%s", err, stderr.String())
				}
				if p.admitted != 1 || stdout.String() != "here\n" || !strings.Contains(stderr.String(), label+": "+tc.wantReason+", running here") {
					t.Fatalf("fallback admission=%d stdout=%q stderr=%q", p.admitted, stdout.String(), stderr.String())
				}
			} else {
				wantOutput := ""
				if tc.behavior == "started" || tc.behavior == "run" {
					wantOutput = "here\n"
				}
				if err == nil || p.admitted != 0 || stdout.String() != wantOutput {
					t.Fatalf("Exec err=%v admission=%d stdout=%q; want no local retry and stdout %q\n%s", err, p.admitted, stdout.String(), wantOutput, stderr.String())
				}
				if tc.wantReason != "" && !strings.Contains(err.Error(), tc.wantReason) && !strings.Contains(stderr.String(), tc.wantReason) {
					t.Fatalf("missing status reason %q: err=%v stderr=%s", tc.wantReason, err, stderr.String())
				}
			}
			if p.callCount(t) != 1 {
				t.Fatalf("remote call count=%d, want 1", p.callCount(t))
			}
			if tc.fallback {
				foundWait := false
				foundReason := false
				for _, rec := range stepRecords(t) {
					foundReason = foundReason || rec.Host == "hostA" && rec.Reason == tc.wantReason
					if rec.Host == "hostA" && rec.WaitS >= 0.037 && rec.WaitWhy[WhyHost] >= 0.037 {
						foundWait = true
					}
				}
				if !foundWait || !foundReason {
					t.Fatalf("remote stats omitted queue_wait_ms or reason %q: %+v", tc.wantReason, stepRecords(t))
				}
			}
			_, stages, _ := strings.Cut(strings.TrimSuffix(tc.status, "}"), `"stages_ms":`)
			for _, rec := range stepRecords(t) {
				if rec.WorkerStatus != nil && string(rec.WorkerStatus.StagesMS) != stages {
					t.Fatalf("recorded stages = %s, want %s", rec.WorkerStatus.StagesMS, stages)
				}
			}
			if stages != "" && !slices.ContainsFunc(stepRecords(t), func(rec stats.Record) bool { return rec.WorkerStatus != nil }) {
				t.Fatalf("no record has the host's status: %+v", stepRecords(t))
			}
			if tc.name == "started queue wait" {
				foundWait := false
				for _, rec := range stepRecords(t) {
					foundWait = foundWait || rec.Host == "hostA" && rec.WaitS >= 0.037 && rec.WaitWhy[WhyHost] >= 0.037
				}
				if !foundWait {
					t.Fatalf("started status omitted queue_wait_ms: %+v", stepRecords(t))
				}
			}
		})
	}
}

func TestRemoteWorkerStatusAbsentKeepsLegacyBrokenExitFallback(t *testing.T) {
	p := newPCFirst(t)
	state := t.TempDir()
	localRuns := filepath.Join(state, "local-runs")
	script := filepath.Join(state, "legacy-run.sh")
	writeTestFile(t, script, `shift 3
echo 'worker: очередь PC дольше 1s' >&2
exit 125
`)
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", config.RootPlaceholder, "--"})
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "echo here >> '" + localRuns + "'"}, true, false)
	if err != nil || p.admitted != 1 || readTestFile(t, localRuns) != "here\n" {
		t.Fatalf("Exec=%v admission=%d local=%q stderr=%s", err, p.admitted, readTestFile(t, localRuns), stderr.String())
	}
}

func TestUserRemoteTrueWithoutRootStillRunsOnHost(t *testing.T) {
	p := newPCFirst(t)
	yes := true
	var stdout, stderr bytes.Buffer
	r := p.runner(&config.Config{Tasks: map[string]*config.Task{
		"remote": {Heavy: true, Remote: &yes, Run: []config.Step{{Argv: []string{"sh", "-c", "echo ON_HOST"}, Source: "echo ON_HOST"}}},
	}}, &stdout, &stderr)
	r.userRemote = true
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"sh", p.noRootRun}}
	if why := r.userHostStays(r.Config.Tasks["remote"], p.root, nil); why != "" {
		t.Fatalf("remote: true task was kept here: %s", why)
	}
	if err := r.Run(context.Background(), "remote", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || !strings.Contains(p.sent(t), "echo ON_HOST") || stdout.String() != "ON_HOST\n" {
		t.Fatalf("sent %q, output %q; remote: true should run on host without {root}\n%s", p.sent(t), stdout.String(), stderr.String())
	}
}

func TestRememberedHostWriteKeepsOnlyItsStepHere(t *testing.T) {
	p := newPCFirst(t)
	steps := []config.Step{
		{Argv: []string{"sh", "-c", "echo FIRST"}, Source: "first"},
		{Argv: []string{"sh", "-c", "echo SECOND"}, Source: "second"},
	}
	cfg := &config.Config{Tasks: map[string]*config.Task{"two": {Heavy: true, Run: steps}}}
	var stdout, stderr bytes.Buffer
	r := p.runner(cfg, &stdout, &stderr)
	task := cfg.Tasks["two"]
	r.hostWroteMemory = map[string]string{r.hostWroteKey(steps[0], task): WhyHostWrote + "first.out"}
	if err := r.Run(context.Background(), "two", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || !strings.Contains(p.sent(t), "echo SECOND") || strings.Contains(p.sent(t), "echo FIRST") || stdout.String() != "FIRST\nSECOND\n" {
		t.Fatalf("sent %q, local output %q; want only remembered first step here and second on host\n%s", p.sent(t), stdout.String(), stderr.String())
	}
}

func TestRememberedHostWriteWithThreadsIsReusedAcrossRuns(t *testing.T) {
	p := newPCFirst(t)
	cfg := &config.Config{Tasks: map[string]*config.Task{"writer": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "out=thread-count; echo {threads} > \"$out\""}, Source: "write {threads}"}}}}}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", Threads: 4}
	task, step := cfg.Tasks["writer"], cfg.Tasks["writer"].Run[0]
	pcStep, _, err := r.threadsForLocation(step, task, true)
	if err != nil {
		t.Fatal(err)
	}
	laptopStep, _, err := r.threadsForLocation(step, task, false)
	if err != nil {
		t.Fatal(err)
	}
	if pcStep.Source == laptopStep.Source || r.hostWroteKey(step, task) == "" {
		t.Fatalf("PC step %q and laptop step %q must differ while the raw template has a remembered key", pcStep.Source, laptopStep.Source)
	}
	for i := range 2 {
		if err := r.Run(context.Background(), "writer", nil); err != nil {
			t.Fatalf("run %d: %v\n%s", i+1, err, stderr.String())
		}
	}
	if p.callCount(t) != 1 || strings.Count(stderr.String(), "hostA exited 0 and wrote files there:") != 1 || strings.Count(stderr.String(), "graft: writer: write 4") < 2 {
		t.Fatalf("host calls=%d; want first run on host and second immediately here\n%s", p.callCount(t), stderr.String())
	}
	var remembered bool
	for _, rec := range stepRecords(t) {
		if rec.Host == "" && strings.HasPrefix(rec.Here, WhyHostWrote) {
			remembered = rec.HostWroteKey == r.hostWroteKey(step, task)
		}
	}
	if !remembered {
		t.Fatalf("local replay stats do not carry the unfilled write-step key: %+v", stepRecords(t))
	}
}

// TestRememberedHostWriteSeparatesThreadTemplateFromLiteral: the filled text
// of `echo {threads}` can equal another step's literal text; its stats key
// must still identify only the template that wrote.
func TestRememberedHostWriteSeparatesThreadTemplateFromLiteral(t *testing.T) {
	p := newPCFirst(t)
	steps := []config.Step{
		{Argv: []string{"echo", "{threads}"}, Source: "echo {threads}"},
		{Argv: []string{"echo", "1"}, Source: "echo 1"},
	}
	cfg := &config.Config{Tasks: map[string]*config.Task{"two": {Heavy: true, Run: steps}}}
	r := p.runner(cfg, io.Discard, io.Discard)
	seedPrices(t, p.root, []stats.Record{{
		Kind: stats.KindStep, Task: "two", Step: "echo 1", Project: p.root,
		Here: WhyHostWrote + "generated.out", HostWroteRule: hostWroteRule, HostWroteKey: r.hostWroteKey(steps[0], cfg.Tasks["two"]),
	}})
	if err := r.Run(context.Background(), "two", nil); err != nil {
		t.Fatal(err)
	}
	sent := p.sent(t)
	if p.callCount(t) != 1 || strings.Contains(sent, "echo 1") == false || strings.Contains(sent, "echo {threads}") {
		t.Fatalf("host got %q; the literal step should go there while the template stays here", sent)
	}
}

func TestRememberedWriteFromAnotherTaskDoesNotOverrideRemoteTrue(t *testing.T) {
	p := newPCFirst(t)
	yes := true
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "echo clean"}
	cfg := &config.Config{Tasks: map[string]*config.Task{"vouched": {Heavy: true, Remote: &yes, Run: []config.Step{step}}}}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	r.hostWroteMemory = map[string]string{r.project() + "\x00other-task\x00echo clean": WhyHostWrote + "old.out"}
	if err := r.Run(context.Background(), "vouched", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || !strings.Contains(p.sent(t), "echo clean") {
		t.Fatalf("sent %q; explicit remote: true should still run on host\n%s", p.sent(t), stderr.String())
	}
}

func TestRememberedHostWriteIsScopedToTask(t *testing.T) {
	p := newPCFirst(t)
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "echo clean"}
	cfg := &config.Config{Tasks: map[string]*config.Task{"current": {Heavy: true, Run: []config.Step{step}}}}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	if r.hostWroteKey(step, cfg.Tasks["current"]) == r.hostWroteMemoryKey(step, "other-task") {
		t.Fatal("the same step text in another task must have a different remembered key")
	}
	r.hostWroteMemory = map[string]string{r.project() + "\x00other-task\x00echo clean": WhyHostWrote + "old.out"}
	if err := r.Run(context.Background(), "current", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || !strings.Contains(p.sent(t), "echo clean") {
		t.Fatalf("sent %q; another task's remembered write must not move this step here\n%s", p.sent(t), stderr.String())
	}
}

func TestRememberedHostWriteUsesFullShellScript(t *testing.T) {
	p := newPCFirst(t)
	first := "out=result.txt; printf x > \"$out\"\nprintf FIRST\n"
	second := "out=result.txt; printf SECOND\n"
	steps := []config.Step{
		{Shell: first, Source: "out=result.txt ..."},
		{Shell: second, Source: "out=result.txt ..."},
	}
	cfg := &config.Config{Tasks: map[string]*config.Task{"scripts": {Heavy: true, Run: steps}}}
	var stdout, stderr bytes.Buffer
	r := p.runner(cfg, &stdout, &stderr)
	if r.hostWroteKey(steps[0], cfg.Tasks["scripts"]) == r.hostWroteKey(steps[1], cfg.Tasks["scripts"]) {
		t.Fatal("different scripts with the same shell label share a remembered key")
	}
	if err := r.Run(context.Background(), "scripts", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(p.sent(t), "printf SECOND") {
		t.Fatalf("second distinct script was held here; host output omitted it\n%s", stderr.String())
	}
}

func TestRememberedHostWriteUsesFullLongStep(t *testing.T) {
	p := newPCFirst(t)
	shared := "out=result.txt; " + strings.Repeat("#", 230)
	first := shared + "\nprintf x > \"$out\""
	second := shared + "\nprintf SECOND"
	steps := []config.Step{
		{Shell: first, Source: first},
		{Shell: second, Source: second},
	}
	cfg := &config.Config{Tasks: map[string]*config.Task{"long": {Heavy: true, Run: steps}}}
	var stdout, stderr bytes.Buffer
	r := p.runner(cfg, &stdout, &stderr)
	if len([]rune(stats.StepText(first))) != 200 || r.hostWroteKey(steps[0], cfg.Tasks["long"]) == r.hostWroteKey(steps[1], cfg.Tasks["long"]) {
		t.Fatal("long steps must share stats text but have distinct remembered keys")
	}
	if err := r.Run(context.Background(), "long", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(p.sent(t), "printf SECOND") {
		t.Fatalf("second distinct long step was held here; host output omitted it\n%s", stderr.String())
	}
}

func TestRememberedWriteDoesNotOverrideExplicitRemoteTrue(t *testing.T) {
	p := newPCFirst(t)
	yes := true
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "echo clean"}
	cfg := &config.Config{Tasks: map[string]*config.Task{"vouched": {Heavy: true, Remote: &yes, Run: []config.Step{step}}}}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	r.hostWroteMemory = map[string]string{r.project() + "\x00vouched\x00echo clean": WhyHostWrote + "old.out"}
	if err := r.Run(context.Background(), "vouched", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || !strings.Contains(p.sent(t), "echo clean") {
		t.Fatalf("sent %q; explicit remote: true should still run on host\n%s", p.sent(t), stderr.String())
	}
}

func TestRememberedHostWritePrecedesGoCheckGatePlacement(t *testing.T) {
	p := newPCFirst(t)
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	r.userRemote = true
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"worker", "pc", "--tree", "{root}"}}
	task := &config.Task{Run: []config.Step{{Argv: []string{"go", "test", "./..."}, Source: "go test ./..."}}}
	r.hostWroteMemory = map[string]string{r.hostWroteKey(task.Run[0], task): WhyHostWrote + "report.out"}
	if got := r.gateTaskStepHere(task.Run[0], task, "tests"); got != WhyHostWrote+"report.out" {
		t.Fatalf("gate go test placement reason = %q, want remembered write", got)
	}
}

func TestRememberedHostWriteKeepsBuiltinGateStepHere(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.userRemote = true
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"worker", "pc", "--tree", "{root}"}}
	step := config.Step{Argv: []string{"go", "vet", "./..."}, Source: "go vet ./..."}
	task := &config.Task{}
	r.hostWroteMemory = map[string]string{r.hostWroteKey(step, task): WhyHostWrote + "vet.out"}
	remote, why, err := r.gateStepPlacement(step, task, stats.GateTask, true)
	if err != nil || remote || why != WhyHostWrote+"vet.out" {
		t.Fatalf("builtin gate placement = (%v, %q, %v), want remembered write here", remote, why, err)
	}
}

func TestRememberedBuiltinGateStepKeepsStatsMemoryTerm(t *testing.T) {
	p := newPCFirst(t)
	step := config.Step{Argv: []string{"go", "vet", "./..."}, Source: "go vet ./..."}
	remote := &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"worker", "pc", "--tree", "{root}"}}
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.userRemote, r.remoteHeavy = true, remote
	seedPrices(t, p.root, []stats.Record{{
		Kind: stats.KindStep, Task: stats.GateTask, Step: step.Source, Project: p.root,
		Here: WhyHostWrote + "vet.out", HostWroteRule: hostWroteRule, HostWroteKey: r.hostWroteMemoryKey(step, stats.GateTask),
	}})
	frame := r.begin(context.Background(), stats.GateTask)
	defer r.end(frame, nil)
	gate := []gateStep{{step: step, task: &config.Task{}, builtin: true}}
	if eligible, err := r.gateHasEligible(gate); err != nil || eligible {
		t.Fatalf("gate eligibility = (%v, %v), want the remembered built-in step kept here", eligible, err)
	}
	_, clear, err := r.gateStepLine(&gate[0], step, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	r.recordStep(step.Source, stats.Usage{}, 0, "", true)
	clear()

	var replay *stats.Record
	for _, rec := range stepRecords(t) {
		if rec.Kind == stats.KindStep && rec.Task == stats.GateTask && rec.Step == step.Source && rec.Time.After(frame.start) {
			copy := rec
			replay = &copy
		}
	}
	if replay == nil || replay.Here != WhyHostWrote+"vet.out" || replay.HostWroteKey != r.hostWroteMemoryKey(step, stats.GateTask) || !replay.HostRemembered {
		t.Fatalf("remembered builtin replay stats = %+v; want its reason, full memory key and no new term", replay)
	}
	newRunner := p.runner(&config.Config{}, io.Discard, io.Discard)
	newFrame := newRunner.begin(context.Background(), stats.GateTask)
	defer newRunner.end(newFrame, nil)
	if got := newRunner.hostWroteBefore(step, &config.Task{}); got != WhyHostWrote+"vet.out" {
		t.Fatalf("new runner remembered reason = %q, want the gate memory still kept", got)
	}
}

func TestRememberedLightGateTaskKeepsStatsMemoryTerm(t *testing.T) {
	p := newPCFirst(t)
	step := config.Step{Argv: []string{"sh", "-c", `out=light.out; printf x >> "$out"`}, Source: "write light.out"}
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate:  []config.Step{{Task: "light"}},
		Tasks: map[string]*config.Task{"light": {Run: []config.Step{step}}},
	}
	newGateRunner := func() *Runner {
		r := p.runner(cfg, io.Discard, io.Discard)
		r.userRemote = true
		r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"bash", p.snapshotRun, "--tree", "{root}", "--"}}
		return r
	}
	first := newGateRunner()
	if err := first.Gate(context.Background()); err != nil {
		t.Fatalf("first gate: %v", err)
	}
	if p.callCount(t) != 1 || readTestFile(t, filepath.Join(p.root, "light.out")) != "xx" {
		t.Fatalf("first gate: host calls %d, light.out %q; want host run and rerun here", p.callCount(t), readTestFile(t, filepath.Join(p.root, "light.out")))
	}
	secondStart := time.Now()
	second := newGateRunner()
	if err := second.Gate(context.Background()); err != nil {
		t.Fatalf("second gate: %v", err)
	}
	if p.callCount(t) != 1 {
		t.Fatalf("second gate sent the remembered step to the host again: %q", p.sent(t))
	}

	var renewed *stats.Record
	for _, rec := range stepRecords(t) {
		if rec.Kind == stats.KindStep && rec.Task == "light" && rec.Step == step.Source && rec.Time.After(secondStart) {
			copy := rec
			renewed = &copy
		}
	}
	wantKey := second.hostWroteMemoryKey(step, "light")
	if renewed == nil || renewed.Here != WhyHostWrote+"light.out" || renewed.HostWroteKey != wantKey || !renewed.HostRemembered {
		t.Fatalf("remembered light gate task stats = %+v; want its reason, full memory key and no new term", renewed)
	}

	// Only the run after the one there keeps the step here: runs here do not.
	seedPrices(t, p.root, []stats.Record{*renewed})
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + ".host-memory.json"); err != nil {
		t.Fatal(err)
	}
	newRunner := p.runner(cfg, io.Discard, io.Discard)
	frame := newRunner.begin(context.Background(), stats.GateTask)
	defer newRunner.end(frame, nil)
	if got := newRunner.hostWroteBefore(step, cfg.Tasks["light"]); got != "" {
		t.Fatalf("new runner remembered reason = %q from a run here alone, want none", got)
	}
}

// TestTaskWritingOnHostRerunsOnlyThatStep: after the writing step is rerun
// here, the task continues without repeating earlier steps.
func TestTaskWritingOnHostRerunsOnlyThatStep(t *testing.T) {
	p := newPCFirst(t)
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"gen": {Heavy: true, KeepGoing: true, Run: []config.Step{
			{Argv: []string{"sh", "-c", "echo FIRST"}, Source: "first"},
			{Argv: []string{"cp", "input.txt", "gen.txt"}, Source: "cp input.txt gen.txt"},
			{Argv: []string{"sh", "-c", "test -f gen.txt && echo AFTER"}, Source: "verify gen.txt"},
		}},
	}}
	writeTestFile(t, filepath.Join(p.root, "input.txt"), "x")
	var stdout, stderr bytes.Buffer
	r := p.runner(cfg, &stdout, &stderr)
	r.userRemote = true
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", When: "always", Run: []string{"bash", p.snapshotRun, "--tree", "{root}", "--"}}
	if err := r.Run(context.Background(), "gen", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 3 || !strings.Contains(p.sent(t), "echo FIRST") || !strings.Contains(p.sent(t), "test -f gen.txt") || p.admitted != 1 || stdout.String() != "FIRST\nAFTER\n" {
		t.Fatalf("sent %q, admitted %d, output %q; want FIRST once, writing step replayed here, and next step on host seeing gen.txt\n%s", p.sent(t), p.admitted, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "graft: gen: hostA exited 0 and wrote files there: gen.txt, running here") {
		t.Errorf("no line for the written file:\n%s", stderr.String())
	}
}

// TestGateStepWritingOnHostRunsHere: a gate's task step that wrote files on
// the host runs again here, the gate's later steps still go to the host, and
// a second gate keeps that step here at once.
func TestGateStepWritingOnHostRunsHere(t *testing.T) {
	p := newPCFirst(t)
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate:  []config.Step{{Task: "gen"}, {Task: "check"}},
		Tasks: map[string]*config.Task{
			"gen":   {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", `out=gen.txt; printf g >> "$out"`}, Source: "gen"}}},
			"check": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo checked"}, Source: "check"}}},
		},
	}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	if err := r.Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 2 || !strings.Contains(p.sent(t), "echo checked") || readTestFile(t, filepath.Join(p.root, "gen.txt")) != "gg" {
		t.Fatalf("sent %q, gen.txt %q; want gen on the host and here, check on the host\n%s", p.sent(t), readTestFile(t, filepath.Join(p.root, "gen.txt")), stderr.String())
	}
	if !strings.Contains(stderr.String(), "graft: gen: hostA exited 0 and wrote files there: gen.txt, running here") {
		t.Errorf("no line for the written file:\n%s", stderr.String())
	}

	stderr.Reset()
	again := p.runner(cfg, io.Discard, &stderr)
	if err := again.Gate(context.Background()); err != nil {
		t.Fatalf("second gate: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 3 || readTestFile(t, filepath.Join(p.root, "gen.txt")) != "ggg" {
		t.Fatalf("second gate: sent %q, gen.txt %q; want only check sent\n%s", p.sent(t), readTestFile(t, filepath.Join(p.root, "gen.txt")), stderr.String())
	}
}

func TestGateHostWriteAnd125RerunsOnce(t *testing.T) {
	p := newPCFirst(t)
	command := `m=gate.marker; o=gate.out; c=local.calls; echo local >> "$c"; if [ -e "$m" ]; then exit 0; fi; touch "$m"; echo host > "$o"; exit 125`
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate:  []config.Step{{Task: "gen"}},
		Tasks: map[string]*config.Task{"gen": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", command}, Source: "writer and refusal"}}}},
	}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	if err := r.Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, stderr.String())
	}
	want := "graft: gen: hostA exited 125 and wrote files there:"
	if p.callCount(t) != 1 || strings.Count(stderr.String(), want) != 1 || readTestFile(t, filepath.Join(p.root, "gate.out")) != "host\n" || readTestFile(t, filepath.Join(p.root, "local.calls")) != "local\nlocal\n" {
		t.Fatalf("sent %d times, write message count %d, output %q, local calls %q:\n%s", p.callCount(t), strings.Count(stderr.String(), want), readTestFile(t, filepath.Join(p.root, "gate.out")), readTestFile(t, filepath.Join(p.root, "local.calls")), stderr.String())
	}
	if strings.Count(stderr.String(), "running here") != 1 {
		t.Errorf("got %d running-here messages, want one:\n%s", strings.Count(stderr.String(), "running here"), stderr.String())
	}
}

func TestGateStepWithoutRootStaysHere(t *testing.T) {
	r := &Runner{Root: t.TempDir(), Config: &config.Config{}, userRemote: true, remoteHeavy: &config.RemoteHeavy{When: "always", Run: []string{"worker", "pc"}}}
	task := &config.Task{Run: []config.Step{{Argv: []string{"sh", "-c", "touch result"}}}}
	if got := r.gateTaskStepHere(task.Run[0], task, "writer"); !strings.Contains(got, "run names no {root}") {
		t.Fatalf("gate step without {root} reason = %q, want the shared unobservable-run reason", got)
	}
}

func TestHostWriteFallbackReleasesAdmissionAtTaskEnd(t *testing.T) {
	p := newPCFirst(t)
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"writer": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "out=out; echo x > \"$out\""}, Source: "write out"}}},
	}}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	if err := r.Run(context.Background(), "writer", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 1 {
		t.Fatalf("host calls=%d local admissions=%d; want a host attempt and its local replay\n%s", p.callCount(t), p.admitted, stderr.String())
	}
	if r.splitLeave != nil || r.heavy != 0 {
		t.Fatalf("task left splitLeave=%v heavy=%d after completion", r.splitLeave != nil, r.heavy)
	}
}

func TestHostWriteRerunUsesLocalThreads(t *testing.T) {
	p := newPCFirst(t)
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"writer": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "out=thread-count; echo {threads} > \"$out\""}, Source: "write {threads}"}}},
	}}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	if err := r.Run(context.Background(), "writer", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 1 || p.admitted != 1 {
		t.Fatalf("host calls=%d local admissions=%d; want the command to run on both locations\n%s", p.callCount(t), p.admitted, stderr.String())
	}
	if got := readTestFile(t, filepath.Join(p.root, "thread-count")); got != "1\n" {
		t.Fatalf("local replay wrote %q, want local thread count 1; host command was %q", got, p.sent(t))
	}
}

// TestGateHostRefusalMidGate: the host takes the gate's first step and
// refuses the second (125): the second runs here, the later ones too, not
// sent, and the gate's verdict is that of the runs.
func TestGateHostRefusalMidGate(t *testing.T) {
	for name, last := range map[string]string{"passes": "echo three", "fails": "echo three; exit 3"} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			writeTestFile(t, p.refuseAt, "2")
			cfg := &config.Config{
				GoFmt: config.GoFmt{Enabled: new(false)},
				GoVet: config.GoVet{Enabled: new(false)},
				Gate:  []config.Step{{Task: "one"}, {Task: "two"}, {Task: "three"}},
				Tasks: map[string]*config.Task{
					"one":   {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo one"}, Source: "one"}}},
					"two":   {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo two"}, Source: "two"}}},
					"three": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", last}, Source: "three"}}},
				},
			}
			var stdout, stderr bytes.Buffer
			r := p.runner(cfg, &stdout, &stderr)
			err := r.Gate(context.Background())
			sent := p.sent(t)
			if p.callCount(t) != 2 || !strings.Contains(sent, "echo one") || !strings.Contains(sent, "echo two") || strings.Contains(sent, "echo three") {
				t.Fatalf("sent %q: want one and two asked of the host, three not\n%s", sent, stderr.String())
			}
			for _, out := range []string{"one\n", "two\n", "three\n"} {
				if !strings.Contains(stdout.String(), out) {
					t.Fatalf("output %q lacks %q\n%s", stdout.String(), out, stderr.String())
				}
			}
			if !strings.Contains(stderr.String(), "hostA path broken: run exited 125") {
				t.Errorf("refusal not said:\n%s", stderr.String())
			}
			if fails := strings.Contains(last, "exit"); fails != (err != nil) || fails && !strings.Contains(err.Error(), `task three failed at "three"`) {
				t.Fatalf("gate: %v, want it failed only when three fails here\n%s", err, stderr.String())
			}
			// A refusal is no write: the next gate sends the steps again.
			for _, f := range []string{p.refuseAt, p.broken} {
				if err := os.Remove(f); err != nil {
					t.Fatal(err)
				}
			}
			stderr.Reset()
			_ = p.runner(cfg, io.Discard, &stderr).Gate(context.Background())
			if p.callCount(t) != 5 {
				t.Fatalf("next gate: sent %q, want every step\n%s", p.sent(t), stderr.String())
			}
		})
	}
}

func TestGateQueueTimeoutRetriesPCForLaterStep(t *testing.T) {
	p := newPCFirst(t)
	script := filepath.Join(t.TempDir(), "queue-timeout-once.sh")
	writeTestFile(t, script, `status=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --tree) shift 2 ;;
    --status-file) status=$2; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'
if [ ! -e '`+filepath.Join(filepath.Dir(script), "refused")+`' ]; then
  touch '`+filepath.Join(filepath.Dir(script), "refused")+`'
  printf '%s\n' '{"reason":"queue_timeout","stage":"queue","queue_wait_ms":1,"started":false,"exit":125}' > "$status"
  exit 125
fi
"$@"
code=$?
printf '{"reason":"ok","stage":"run","queue_wait_ms":0,"started":true,"exit":%s}\n' "$code" > "$status"
exit "$code"
`)
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", config.RootPlaceholder, "--status-file", config.StatusPlaceholder, "--"})
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate:  []config.Step{{Task: "one"}, {Task: "two"}},
		Tasks: map[string]*config.Task{
			"one": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo FIRST"}, Source: "FIRST"}}},
			"two": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo SECOND"}, Source: "SECOND"}}},
		},
	}
	var stdout, stderr bytes.Buffer
	if err := p.runner(cfg, &stdout, &stderr).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, stderr.String())
	}
	if p.callCount(t) != 2 || !strings.Contains(p.sent(t), "FIRST") || !strings.Contains(p.sent(t), "SECOND") {
		t.Fatalf("PC calls=%d sent=%q; want both steps sent\n%s", p.callCount(t), p.sent(t), stderr.String())
	}
	if !strings.Contains(stdout.String(), "FIRST\n") || !strings.Contains(stdout.String(), "SECOND\n") || !strings.Contains(stderr.String(), "busy: queue_timeout, running here") {
		t.Fatalf("output=%q stderr=%s", stdout.String(), stderr.String())
	}
	if strings.Contains(stderr.String(), "path broken: queue_timeout") {
		t.Fatalf("queue timeout was reported as a broken path:\n%s", stderr.String())
	}
}

// TestHostWritesFilter: the wrapper's lines leave the stream wherever they
// start and however the stream is cut; other bytes pass as they came.
func TestHostWritesFilter(t *testing.T) {
	stream := "out\x1eother\nprogress" + hostWroteMarker + "/r/a.txt\n" + hostWroteMarker + "/r/b c.txt\n" + "\x1egraft-host-wro"
	for _, cut := range []int{1, 3, 7, len(stream)} {
		var out bytes.Buffer
		w := &hostWrites{dst: &out}
		for rest := stream; rest != ""; {
			n := min(cut, len(rest))
			if _, err := w.Write([]byte(rest[:n])); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if err := w.flush(); err != nil {
			t.Fatal(err)
		}
		if out.String() != "out\x1eother\nprogress\x1egraft-host-wro" || strings.Join(w.files, "|") != "/r/a.txt|/r/b c.txt" {
			t.Fatalf("cut %d: passed %q, files %q", cut, out.String(), w.files)
		}
	}
	var out bytes.Buffer
	w := &hostWrites{dst: &out}
	if _, err := w.Write([]byte("a\x1eb")); err != nil || out.String() != "a\x1eb" {
		t.Fatalf("bytes that start no marker were held: passed %q, %v", out.String(), err)
	}
	out.Reset()
	w = &hostWrites{dst: &out}
	if _, err := w.Write([]byte(hostWroteMarker + "cut")); err != nil {
		t.Fatal(err)
	}
	if err := w.flush(); err != nil || out.String() != "" || strings.Join(w.files, "|") != "cut" {
		t.Fatalf("a marker line cut short: passed %q, files %q, %v", out.String(), w.files, err)
	}
	stream = "before" + hostGitMarker + "status --short\ngraft: the host copy has no git repository\n"
	for _, cut := range []int{1, 4, len(stream)} {
		var out bytes.Buffer
		w := &hostWrites{dst: &out, detectGit: true}
		for rest := stream; rest != ""; {
			n := min(cut, len(rest))
			if _, err := w.Write([]byte(rest[:n])); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if err := w.flush(); err != nil {
			t.Fatal(err)
		}
		if out.String() != "beforegraft: the host copy has no git repository\n" || strings.Join(w.git, "|") != "status --short" {
			t.Fatalf("git marker cut %d: passed %q, git %q", cut, out.String(), w.git)
		}
	}
}

// TestHostWroteMemory: only a run here for files written on the host keeps
// a step here, not another here reason on a line that names such files.
func TestHostWroteMemory(t *testing.T) {
	p := newPCFirst(t)
	seedPrices(t, p.root, []stats.Record{
		{Kind: stats.KindStep, Task: "gen", Step: "gen", Project: p.root, Here: WhyHostWrote + "gen.txt", HostWroteRule: hostWroteRule},
		{Kind: stats.KindStep, Task: "other", Step: "other", Project: p.root, Here: "hostA path broken: run exited 125", Reason: WhyHostWrote + "x"},
	})
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.frames = []*frame{{task: "gen"}}
	task := &config.Task{}
	if why := r.hostWroteBefore(config.Step{Argv: []string{"gen"}, Source: "gen"}, task); why != WhyHostWrote+"gen.txt" {
		t.Errorf("gen: %q, want it here for gen.txt", why)
	}
	if why := r.hostWroteBefore(config.Step{Argv: []string{"other"}, Source: "other"}, task); why != "" {
		t.Errorf("other: %q, want no reason", why)
	}
}

func TestRemoteTaskFallbackDoesNotReplayEarlierStartedStep(t *testing.T) {
	p := newPCFirst(t)
	state := t.TempDir()
	script := filepath.Join(state, "task-status-run.sh")
	writeTestFile(t, script, `status=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --tree) shift 2 ;;
    --status-file) status=$2; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'
case "$*" in
  *FIRST*) printf '%s\n' '{"reason":"ok","stage":"run","queue_wait_ms":0,"started":true,"exit":0}' > "$status"; exec "$@" ;;
  *SECOND*) printf '%s\n' '{"reason":"queue_timeout","stage":"queue","queue_wait_ms":0,"started":false,"exit":125}' > "$status"; exit 125 ;;
esac
exit 9
`)
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", config.RootPlaceholder, "--status-file", config.StatusPlaceholder, "--"})
	remote := true
	cfg := &config.Config{Tasks: map[string]*config.Task{"two": {Heavy: true, Remote: &remote, Run: []config.Step{
		{Argv: []string{"sh", "-c", "echo FIRST"}, Source: "FIRST"},
		{Argv: []string{"sh", "-c", "echo SECOND"}, Source: "SECOND"},
	}}}}
	var stdout, stderr bytes.Buffer
	r := p.runner(cfg, &stdout, &stderr)
	err := r.Run(context.Background(), "two", nil)
	if err == nil || !strings.Contains(err.Error(), "PC отказал после начатых шагов: queue_timeout") {
		t.Fatalf("Run error=%v; want refusal after a started step\n%s", err, stderr.String())
	}
	var gotReason string
	for _, rec := range stepRecords(t) {
		if rec.Step == "SECOND" && rec.Host == "hostA" {
			gotReason = rec.Reason
		}
	}
	if gotReason != "queue_timeout" {
		t.Fatalf("stats reason=%q; want worker reason queue_timeout", gotReason)
	}
	if stdout.String() != "FIRST\n" || p.admitted != 0 || p.callCount(t) != 2 {
		t.Fatalf("stdout=%q local admissions=%d PC calls=%d; want FIRST once, no local task retry\n%s", stdout.String(), p.admitted, p.callCount(t), stderr.String())
	}
}

func TestRemoteQueueWaitSpanStartsAtStepStart(t *testing.T) {
	stepStart := time.Now().Add(-200 * time.Millisecond)
	nestedWaitStart := stepStart.Add(100 * time.Millisecond)
	nestedWaitEnd := nestedWaitStart.Add(100 * time.Millisecond)
	use := stats.Usage{
		Wall: 200 * time.Millisecond,
		WaitSpans: []stats.WaitSpan{
			stats.NewWaitSpan(nestedWaitStart, nestedWaitEnd, "child"),
		},
	}
	cmd := exec.Command("true")
	r := &Runner{remoteStatuses: map[*exec.Cmd]remoteWorkerStatusResult{
		cmd: {valid: true, status: remoteWorkerStatus{QueueWaitMS: 100}},
	}}
	code, reason := 0, ""
	var err error
	r.applyRemoteWorkerStatus(cmd, &use, stepStart, &code, &reason, &err)
	use.UnionWaits()
	if use.Wait != 200*time.Millisecond {
		t.Fatalf("union wait=%s; want 200ms from separate 100ms queue and child waits (spans: %+v)", use.Wait, use.WaitSpans)
	}
}

// The host's "admitted after" line and the worker status may report the same
// queue wait: the step counts it once, never more than its wall time.
func TestRemoteQueueWaitCountsOnceWithHostAdmissionLine(t *testing.T) {
	stepStart := time.Now().Add(-150 * time.Millisecond)
	hostWait := 100 * time.Millisecond
	use := stats.Usage{
		Wall:      150 * time.Millisecond,
		Wait:      hostWait,
		WaitWhy:   map[string]time.Duration{WhyHost: hostWait},
		WaitSpans: []stats.WaitSpan{stats.NewWaitSpan(stepStart, stepStart.Add(hostWait), WhyHost)},
	}
	cmd := exec.Command("true")
	r := &Runner{remoteStatuses: map[*exec.Cmd]remoteWorkerStatusResult{
		cmd: {valid: true, status: remoteWorkerStatus{Reason: "ok", Started: true, QueueWaitMS: 100}},
	}}
	code, reason := 0, ""
	var err error
	r.applyRemoteWorkerStatus(cmd, &use, stepStart, &code, &reason, &err)
	if use.Wait != hostWait || use.WaitWhy[WhyHost] != hostWait {
		t.Fatalf("wait=%s host=%s; want the shared 100ms queue wait counted once (spans: %+v)", use.Wait, use.WaitWhy[WhyHost], use.WaitSpans)
	}
}

func TestRemoteTaskFallbackReplaysWhenFirstStepWasRefused(t *testing.T) {
	p := newPCFirst(t)
	state := t.TempDir()
	script := filepath.Join(state, "task-status-run.sh")
	writeTestFile(t, script, `status=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --tree) shift 2 ;;
    --status-file) status=$2; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'
printf '%s\n' '{"reason":"queue_timeout","stage":"queue","queue_wait_ms":0,"started":false,"exit":125}' > "$status"
exit 125
`)
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", config.RootPlaceholder, "--status-file", config.StatusPlaceholder, "--"})
	remote := true
	cfg := &config.Config{Tasks: map[string]*config.Task{"two": {Heavy: true, Remote: &remote, Run: []config.Step{
		{Argv: []string{"sh", "-c", "echo FIRST"}, Source: "FIRST"},
		{Argv: []string{"sh", "-c", "echo SECOND"}, Source: "SECOND"},
	}}}}
	var stdout, stderr bytes.Buffer
	r := p.runner(cfg, &stdout, &stderr)
	if err := r.Run(context.Background(), "two", nil); err != nil {
		t.Fatalf("Run: %v\n%s", err, stderr.String())
	}
	if stdout.String() != "FIRST\nSECOND\n" || p.admitted != 1 || p.callCount(t) != 1 {
		t.Fatalf("stdout=%q local admissions=%d PC calls=%d; want full local replay after first-step refusal\n%s", stdout.String(), p.admitted, p.callCount(t), stderr.String())
	}
}

func TestRemoteTaskKeepGoingUnknownStatusNeverReplays(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		wantOutput          string
	}{
		{name: "unknown then refused", first: "run-missing", second: "refuse", wantOutput: "FIRST\n"},
		{name: "refused then partial", first: "refuse", second: "run-partial", wantOutput: "SECOND\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPCFirst(t)
			state := t.TempDir()
			script := filepath.Join(state, "task-status-run.sh")
			writeTestFile(t, script, `status=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --tree) shift 2 ;;
    --status-file) status=$2; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'
case "$*" in
  *FIRST*) behavior='`+tc.first+`' ;;
  *SECOND*) behavior='`+tc.second+`' ;;
  *) exit 9 ;;
esac
case "$behavior" in
  refuse) printf '%s\n' '{"reason":"queue_timeout","stage":"queue","queue_wait_ms":0,"started":false,"exit":125}' > "$status"; exit 125 ;;
  run-missing) "$@"; exit $? ;;
  run-partial) "$@"; code=$?; printf '%s\n' '{"reason":"ok"}' > "$status"; exit "$code" ;;
esac
`)
			setPCFirstRemoteRun(t, []string{"sh", script, "--tree", config.RootPlaceholder, "--status-file", config.StatusPlaceholder, "--"})
			remote := true
			cfg := &config.Config{Tasks: map[string]*config.Task{"two": {
				Heavy: true, Remote: &remote, KeepGoing: true,
				Run: []config.Step{
					{Argv: []string{"sh", "-c", "echo FIRST"}, Source: "FIRST"},
					{Argv: []string{"sh", "-c", "echo SECOND"}, Source: "SECOND"},
				},
			}}}
			var stdout, stderr bytes.Buffer
			r := p.runner(cfg, &stdout, &stderr)
			err := r.Run(context.Background(), "two", nil)
			if err == nil || !strings.Contains(err.Error()+stderr.String(), "исход на PC неизвестен") {
				t.Fatalf("Run error=%v; want task failure with unknown PC outcome\n%s", err, stderr.String())
			}
			if stdout.String() != tc.wantOutput || p.admitted != 0 || p.callCount(t) != 2 {
				t.Fatalf("stdout=%q local admissions=%d PC calls=%d; want %q, no local replay, and two PC calls\n%s", stdout.String(), p.admitted, p.callCount(t), tc.wantOutput, stderr.String())
			}
		})
	}
}

func TestRemoteStatusBlocksHostWriteAndRunGitRetries(t *testing.T) {
	r := &Runner{
		remoteHeavy:                &config.RemoteHeavy{RunGit: []string{"run_git"}},
		remoteStatusBlocksFallback: true,
		hostWrote:                  hostWrote{why: WhyHostGit + "status"},
		Stderr:                     io.Discard,
	}
	if r.remoteHostWriteRetryAllowed(errHostWrote) {
		t.Fatal("host write status allowed a local retry after an unknown or started PC outcome")
	}
	called := false
	if retried, _ := r.retryHostGit("git status", errHostWrote, nil, func() error { called = true; return nil }); retried || called {
		t.Fatalf("run_git retried after a blocking PC status: retried=%v callback=%v", retried, called)
	}
}

func TestRemoteStatusDirectoryErrorIsTheReason(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	t.Setenv("TMPDIR", missing)
	r := &Runner{Stderr: io.Discard, frames: []*frame{{remote: true}}}
	r.remoteHeavy = &config.RemoteHeavy{Host: "far", Run: []string{"run", config.StatusPlaceholder}}
	cmd := r.remoteCmd(t.Context(), exec.Command("true"), &config.Task{}, nil, "")
	_, err := r.measureCommand(t.Context(), cmd, "true", false, false, nil, nil, nil, false, nil)
	if err == nil {
		t.Fatal("a step without its status directory started")
	}
	for _, got := range []string{err.Error(), r.remoteBrokenReason} {
		if !strings.Contains(got, "creating remote status directory") || !strings.Contains(got, missing) || strings.Contains(got, "graft-status-path-unavailable") {
			t.Errorf("reason = %q; want the failed status directory and its path", got)
		}
	}
}

func TestRemoteStatusDirectoryIsRemovedWhenRunCannotStart(t *testing.T) {
	path, dir, err := newRemoteStatusPath([]string{config.StatusPlaceholder})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(t.TempDir(), "missing-runner"))
	r := &Runner{Stderr: io.Discard, frames: []*frame{{remote: true}}, remoteStatusPaths: map[*exec.Cmd]string{cmd: path}}
	_, err = r.measureCommand(context.Background(), cmd, "missing runner", false, false, nil, nil, nil, false, nil)
	if err == nil {
		t.Fatal("measureCommand unexpectedly started a missing executable")
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Fatalf("status directory still exists after cmd.Start failure: stat err=%v", statErr)
	}
	if r.remoteBrokenReason == "" {
		t.Fatal("cmd.Start failure was not recorded as a pre-send remote refusal")
	}
}
