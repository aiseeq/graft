package tasks

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

var goCheckSources = []string{"go vet ./...", "go vet ./... (sub)", "go fix -diff ./...", "go fix -diff ./... (sub)"}

// goCheckGate is a pcFirst tree of two modules whose go vet and go fix are a
// stand-in: it logs where it ran, prints "<verb> <module> output", fails for
// the check named in red, and for the one named in git asks Git first.
type goCheckGate struct {
	*pcFirst
	log, red, git string
	cfg           *config.Config
}

func newGoCheckGate(t *testing.T) *goCheckGate {
	t.Helper()
	p := newPCFirst(t)
	writeTestFile(t, filepath.Join(p.root, "sub", "go.mod"), "module projectA/sub\n\ngo 1.26\n")
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	g := &goCheckGate{pcFirst: p, log: filepath.Join(dir, "log"), red: filepath.Join(dir, "red"), git: filepath.Join(dir, "git"),
		cfg: &config.Config{GoFix: config.GoFix{Enabled: true}, GoFmt: config.GoFmt{Enabled: new(false)}}}
	writeTestFile(t, filepath.Join(dir, "bin", "go"), `#!/bin/sh
case "$1" in vet|fix) ;; *) exec '`+realGo+`' "$@";; esac
module=sub
[ ! -f sub/go.mod ] || module=root
check="$1 $module"
echo "$check" >> '`+g.log+`'
if [ "$(cat '`+g.git+`' 2>/dev/null)" = "$check" ]; then git rev-parse HEAD >/dev/null || exit; fi
if [ "$1" = fix ]; then echo "$check output"; else echo "$check output" >&2; fi
[ "$(cat '`+g.red+`' 2>/dev/null)" != "$check" ]
`)
	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	return g
}

// worker is a run that tells its queue wait and its outcome by a status file.
func (g *goCheckGate) worker(t *testing.T, refuse bool) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "worker.sh")
	refusal := ""
	if refuse {
		refusal = `printf '{"reason":"queue_timeout","stage":"queue","queue_wait_ms":200,"started":false,"exit":125}\n' > "$status"; exit 125`
	}
	writeTestFile(t, script, `status=$4
shift 5
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+g.calls+`'
sleep 0.2
`+refusal+`
"$@"
code=$?
printf '{"reason":"ok","stage":"run","queue_wait_ms":200,"started":true,"exit":%s}\n' "$code" > "$status"
exit "$code"
`)
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", config.RootPlaceholder, "--status-file", config.StatusPlaceholder, "--"})
}

func (g *goCheckGate) ran(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(g.log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

var goChecksInOrder = []string{"vet root", "vet sub", "fix root", "fix sub"}

// inOrder fails unless each of want is in text once, after the one before it.
func inOrder(t *testing.T, text string, want ...string) {
	t.Helper()
	at := 0
	for _, w := range want {
		i := strings.Index(text[at:], w)
		if i < 0 || strings.Count(text, w) != 1 {
			t.Fatalf("%q is not once after the lines before it:\n%s", w, text)
		}
		at += i + len(w)
	}
}

// TestGateGoChecksGoAsOneCommand: the gate's go vet and go fix of both
// modules wait for the host once; each still has its line when it starts and
// its stats record, the wait in the first.
func TestGateGoChecksGoAsOneCommand(t *testing.T) {
	g := newGoCheckGate(t)
	g.worker(t, false)
	var out bytes.Buffer
	if err := g.runner(g.cfg, &out, &out).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, out.String())
	}
	if g.callCount(t) != 1 || g.admitted != 0 || !slices.Equal(g.ran(t), goChecksInOrder) {
		t.Fatalf("host calls %d, admitted here %d, ran %q; want one call, all four on the host\n%s", g.callCount(t), g.admitted, g.ran(t), out.String())
	}
	inOrder(t, out.String(),
		"graft: gate 1/4: go vet ./...\n", "vet root output\n", "graft: gate 2/4: go vet ./... (sub)\n", "vet sub output\n",
		"graft: gate 3/4: go fix -diff ./...\n", "fix root output\n", "graft: gate 4/4: go fix -diff ./... (sub)\n", "fix sub output\n")
	if strings.Contains(out.String(), "\x1e") {
		t.Fatalf("a marker is in the output: %q", out.String())
	}
	steps := stepRecords(t)
	if len(steps) != len(goCheckSources) {
		t.Fatalf("%d step records, want 4: %+v", len(steps), steps)
	}
	var wall float64
	for i, rec := range steps {
		if rec.Step != goCheckSources[i] || rec.Host != "hostA" || rec.Exit != 0 || rec.Here != "" || rec.WallS < 0 {
			t.Errorf("record %d: %+v", i, rec)
		}
		if first := i == 0; (rec.WaitS >= 0.2) != first || (rec.WaitS != 0) != first || (rec.StepID != "") != first || (rec.WorkerStatus != nil) != first {
			t.Errorf("record %d: wait %v, ticket %q, worker status %v: want them in the first only", i, rec.WaitS, rec.StepID, rec.WorkerStatus)
		}
		wall += rec.WallS
	}
	gate := readGateRecord(t)
	if steps[0].WallS < 0.2 || wall > gate.WallS || gate.Steps != 4 || gate.PCSteps != 4 || gate.WaitWhy[WhyHost] != steps[0].WaitS {
		t.Errorf("gate %+v over steps of %vs", gate, wall)
	}
}

// TestGateGoChecksStopAtFirstRed: the first check that fails ends the group;
// the gate names it, with its own output and hint.
func TestGateGoChecksStopAtFirstRed(t *testing.T) {
	for _, c := range []struct {
		red  string
		last int
	}{{"vet root", 0}, {"vet sub", 1}, {"fix root", 2}, {"fix sub", 3}} {
		t.Run(c.red, func(t *testing.T) {
			g := newGoCheckGate(t)
			g.worker(t, false)
			writeTestFile(t, g.red, c.red)
			var out, log bytes.Buffer
			err := g.runner(g.cfg, &out, &log).Gate(context.Background())
			if err == nil || !strings.Contains(err.Error(), `gate failed at "`+goCheckSources[c.last]+`" (`) ||
				strings.Contains(err.Error(), goFixHint) != strings.HasPrefix(c.red, "fix") {
				t.Fatalf("gate: %v, want it failed at %s\n%s", err, goCheckSources[c.last], log.String())
			}
			if g.callCount(t) != 1 || g.admitted != 0 || !slices.Equal(g.ran(t), goChecksInOrder[:c.last+1]) {
				t.Fatalf("host calls %d, admitted here %d, ran %q\n%s", g.callCount(t), g.admitted, g.ran(t), log.String())
			}
			if strings.Count(out.String(), "graft: gate ") != c.last+1 || !strings.Contains(log.String(), c.red+" output\n") {
				t.Fatalf("output:\n%s%s", out.String(), log.String())
			}
			steps := stepRecords(t)
			if len(steps) != c.last+1 {
				t.Fatalf("records: %+v", steps)
			}
			for i, rec := range steps {
				want, reason := 0, ""
				if i == c.last {
					want, reason = 1, c.red+" output"
				}
				if rec.Exit != want || rec.Reason != reason || rec.Step != goCheckSources[i] {
					t.Errorf("record %d: step %q exit %d reason %q, want %d %q", i, rec.Step, rec.Exit, rec.Reason, want, reason)
				}
			}
		})
	}
}

// TestGateGoChecksRunHereWhenHostRefuses: a host that does not start the
// group leaves every step of it here, under one admission.
func TestGateGoChecksRunHereWhenHostRefuses(t *testing.T) {
	for name, why := range map[string]string{
		"busy":   "hostA busy: queue_timeout",
		"broken": "hostA path broken: run exited 125: hostA queue longer than 3m",
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoCheckGate(t)
			if name == "busy" {
				g.worker(t, true)
			} else {
				writeTestFile(t, g.broken, "")
			}
			writeTestFile(t, g.red, "fix sub")
			var out, log bytes.Buffer
			err := g.runner(g.cfg, &out, &log).Gate(context.Background())
			if err == nil || !strings.Contains(err.Error(), `gate failed at "go fix -diff ./... (sub)"`) || !strings.Contains(err.Error(), goFixHint) {
				t.Fatalf("gate: %v\n%s", err, log.String())
			}
			// A check that prints runs here twice: first with -trimpath.
			if ran := slices.Compact(g.ran(t)); g.callCount(t) != 1 || g.admitted != 1 || !slices.Equal(ran, goChecksInOrder) {
				t.Fatalf("host calls %d, admitted here %d, ran %q\n%s", g.callCount(t), g.admitted, ran, log.String())
			}
			inOrder(t, out.String(), "gate 1/4: go vet ./...\n", "gate 2/4: go vet ./... (sub)\n", "gate 3/4: go fix -diff ./...\n", "gate 4/4: go fix -diff ./... (sub)\n")
			inOrder(t, log.String(), why+", running here\n")
			steps := stepRecords(t)
			if len(steps) != 5 || steps[0].Host != "hostA" || steps[0].Exit != 125 || steps[0].Step != goCheckSources[0] {
				t.Fatalf("records: %+v", steps)
			}
			for i, rec := range steps[1:] {
				if rec.Step != goCheckSources[i] || rec.Host != "" || rec.Here != why {
					t.Errorf("record here %d: %+v", i, rec)
				}
			}
		})
	}
}

// TestGateGoChecksUseGit: a check of the group that needs Git sends all of
// it again through run_git, or here without one, and each step is remembered.
func TestGateGoChecksUseGit(t *testing.T) {
	for _, runGit := range []bool{true, false} {
		name := "run_git"
		if !runGit {
			name = "here"
		}
		t.Run(name, func(t *testing.T) {
			g := newGoCheckGate(t)
			seedGitHEAD(t, g.root)
			writeTestFile(t, g.git, "fix root")
			commands := setPCFirstRunGit(t, g.pcFirst)
			if !runGit {
				setPCFirstRemoteRun(t, []string{"bash", g.snapshotRun, "--tree", config.RootPlaceholder, "--"})
			}
			var out bytes.Buffer
			gate := func() string {
				t.Helper()
				var log bytes.Buffer
				out.Reset()
				if err := g.runner(g.cfg, &out, &log).Gate(context.Background()); err != nil {
					t.Fatalf("gate: %v\n%s", err, log.String())
				}
				return log.String()
			}
			log := gate()
			if runGit {
				if got := strings.Fields(readTestFile(t, commands)); !slices.Equal(got, []string{"run", "run_git"}) || g.admitted != 0 {
					t.Fatalf("commands %q, admitted here %d\n%s", got, g.admitted, log)
				}
			} else if g.callCount(t) != 1 || g.admitted != 1 {
				t.Fatalf("host calls %d, admitted here %d\n%s", g.callCount(t), g.admitted, log)
			}
			// The first run stops at fix root. Each check has its line in each
			// run, but for the first: its only line is before the group goes.
			for i, want := range []int{1, 2, 2, 1} {
				if n := strings.Count(out.String(), ": "+goCheckSources[i]+"\n"); n != want {
					t.Errorf("%d lines of %s, want %d:\n%s", n, goCheckSources[i], want, out.String())
				}
			}
			steps := stepRecords(t)
			if len(steps) != 7 {
				t.Fatalf("records of two runs: %+v", steps)
			}
			steps = steps[3:]
			for i, rec := range steps {
				if rec.Step != goCheckSources[i] || rec.HostGitRule != hostGitRule || rec.HostWroteKey == "" || (rec.Host != "") != runGit || rec.Exit != 0 {
					t.Errorf("record %d: %+v", i, rec)
				}
			}
			if steps[0].HostWroteKey != steps[1].HostWroteKey || steps[0].HostWroteKey == steps[2].HostWroteKey {
				t.Errorf("keys: %q %q %q", steps[0].HostWroteKey, steps[1].HostWroteKey, steps[2].HostWroteKey)
			}
			calls := g.callCount(t)
			log = gate()
			if runGit {
				if got := strings.Fields(readTestFile(t, commands)); !slices.Equal(got, []string{"run", "run_git", "run_git"}) || g.admitted != 0 {
					t.Fatalf("second gate: commands %q\n%s", got, log)
				}
			} else if g.callCount(t) != calls || g.admitted != 2 {
				t.Fatalf("second gate: host calls %d after %d, admitted here %d\n%s", g.callCount(t), calls, g.admitted, log)
			}
		})
	}
}

// TestGateGoChecksGoWithGitForOne: one check of the group known to use Git
// is enough for all of it to go through run_git at once.
func TestGateGoChecksGoWithGitForOne(t *testing.T) {
	g := newGoCheckGate(t)
	commands := setPCFirstRunGit(t, g.pcFirst)
	seedPrices(t, g.root, []stats.Record{{Kind: stats.KindStep, Task: stats.GateTask, Step: "go fix -diff ./...", Project: g.root, Host: "hostA", HostGitRule: hostGitRule}})
	var log bytes.Buffer
	if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if got := strings.Fields(readTestFile(t, commands)); !slices.Equal(got, []string{"run_git"}) || !slices.Equal(g.ran(t), goChecksInOrder) {
		t.Fatalf("commands %q, ran %q\n%s", got, g.ran(t), log.String())
	}
}

// TestGateGoChecksStopOnCancel: cancelling the gate asks the one worker to
// stop, and nothing of the group runs here.
func TestGateGoChecksStopOnCancel(t *testing.T) {
	g := newGoCheckGate(t)
	dir := queueWorker(t, g.pcFirst, "stop")
	var log bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	go cancelOnMarker(ctx, cancel, filepath.Join(dir, "running"))
	err := g.runner(g.cfg, io.Discard, &log).Gate(ctx)
	if err == nil || readTestFile(t, filepath.Join(dir, "signals")) != "TERM\n" || g.admitted != 0 {
		t.Fatalf("gate: %v, admitted here %d\n%s", err, g.admitted, log.String())
	}
	if _, err := os.Stat(g.log); !os.IsNotExist(err) {
		t.Fatalf("checks ran after the cancel: %q\n%s", g.ran(t), log.String())
	}
}

// TestGateGoChecksSkipStepKeptHere: a go vet that wrote files on the host
// before runs here, and the checks after it go as one command.
func TestGateGoChecksSkipStepKeptHere(t *testing.T) {
	g := newGoCheckGate(t)
	seedPrices(t, g.root, []stats.Record{{Kind: stats.KindStep, Task: stats.GateTask, Step: "go vet ./...", Project: g.root, Here: WhyHostWrote + "a.txt"}})
	var log bytes.Buffer
	if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	sent := g.sent(t)
	if g.callCount(t) != 1 || g.admitted != 1 ||
		!strings.HasSuffix(sent, "graft-go-checks sub go vet ./... . go fix -diff ./... sub go fix -diff ./...\n") {
		t.Fatalf("host calls %d, admitted here %d, sent %q\n%s", g.callCount(t), g.admitted, sent, log.String())
	}
}

// TestGoCheckGroupSize: only the go checks in a row that go to the host
// under when: always make a group.
func TestGoCheckGroupSize(t *testing.T) {
	g := newGoCheckGate(t)
	r := g.runner(g.cfg, io.Discard, io.Discard)
	r.gateSplit, r.userRemote = true, true
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", Run: []string{"sh", g.run, "--tree", config.RootPlaceholder, "--"}, When: "always"}
	defer r.end(r.begin(context.Background(), stats.GateTask), nil)
	checks, err := r.gateSteps(context.Background())
	if err != nil || len(checks) != 4 {
		t.Fatalf("gate steps: %v, %v", checks, err)
	}
	own := gateStep{step: config.Step{Argv: []string{"go", "vet", "./..."}, Source: "own"}, task: &config.Task{}}
	size := func(want int, steps ...gateStep) {
		t.Helper()
		if got, err := r.goCheckGroupSize(steps); err != nil || got != want {
			t.Errorf("group of %d, %v, want %d", got, err, want)
		}
	}
	size(4, checks...)
	size(2, checks[0], checks[1], own, checks[2], checks[3])
	size(0, own, checks[0], checks[1])
	r.remoteDown = "broken"
	size(0, checks...)
	r.remoteDown = ""
	r.remoteHeavy.When = "busy"
	size(0, checks...)
	r.remoteHeavy.When = "always"
	t.Setenv(HeavyEnv, "bogus")
	if _, err := r.goCheckGroupSize(checks); err == nil || !strings.Contains(err.Error(), `gate failed at "go vet ./..."`) || !strings.Contains(err.Error(), "bogus") {
		t.Errorf("placement error: %v, want it with its step", err)
	}
	t.Setenv(HeavyEnv, "")
	r.gateSplit = false
	size(0, checks...)
}

// TestGateSingleGoCheckGoesAsBefore: one go check alone is its own command.
func TestGateSingleGoCheckGoesAsBefore(t *testing.T) {
	g := newGoCheckGate(t)
	if err := os.Remove(filepath.Join(g.root, "sub", "go.mod")); err != nil {
		t.Fatal(err)
	}
	g.cfg.GoFix.Enabled = false
	var log bytes.Buffer
	if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if sent := g.sent(t); g.callCount(t) != 1 || strings.Contains(sent, "gate-step") || !strings.Contains(sent, "go vet ./...") {
		t.Fatalf("sent %q\n%s", sent, log.String())
	}
}
