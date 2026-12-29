package tasks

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
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

var goCheckSources = []string{"go vet ./...", "go vet ./... (sub)", "go fix -diff ./...", "go fix -diff ./... (sub)"}

// goCheckGate is a pcFirst tree of two modules whose go vet and go fix are a
// stand-in: it logs where it ran, prints "<verb> <module> output", fails for
// the check named in red, and for the one named in git asks Git first; the go
// fixes print a diff and exit 1 when the file diff exists. The shell lines in hook, when it exists, run before that and know $check.
type goCheckGate struct {
	*pcFirst
	log, red, git, hook, diff string
	cfg                       *config.Config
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
	g := &goCheckGate{pcFirst: p, log: filepath.Join(dir, "log"), red: filepath.Join(dir, "red"), git: filepath.Join(dir, "git"), hook: filepath.Join(dir, "hook"), diff: filepath.Join(dir, "diff"),
		cfg: &config.Config{GoFix: config.GoFix{Enabled: true}, GoFmt: config.GoFmt{Enabled: new(false)}}}
	writeTestFile(t, filepath.Join(dir, "bin", "go"), `#!/bin/sh
case "$1" in vet|fix) ;; *) exec '`+realGo+`' "$@";; esac
module=$(basename "$PWD")
[ ! -f sub/go.mod ] || module=root
check="$1 $module"
echo "$check" >> '`+g.log+`'
[ ! -f '`+g.hook+`' ] || . '`+g.hook+`'
if [ "$(cat '`+g.git+`' 2>/dev/null)" = "$check" ]; then git rev-parse HEAD >/dev/null || exit; fi
if [ "$1" = fix ] && [ -f '`+g.diff+`' ]; then echo "go: downloading example.com/m v1.0.0" >&2; printf '%s\n' "--- $module.go (old)" "+++ $module.go (new)" '@@ -1 +1 @@' '-old' "+new $module"; exit 1; fi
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
// the gate names it, with its own output. A go fix that exits 1 without a
// diff failed itself: that is no finding.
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
				strings.Contains(err.Error()+log.String(), goFixHint) {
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

// TestGateGoFixFindingsDoNotStopTheGate: rewrites go fix would make are
// printed whole, on the host and here, the checks after them run, and the
// gate keeps what it found for its saved pass.
func TestGateGoFixFindingsDoNotStopTheGate(t *testing.T) {
	for _, place := range []string{"hostA", "here"} {
		t.Run(place, func(t *testing.T) {
			g := newGoCheckGate(t)
			if place == "here" {
				writeTestFile(t, g.broken, "")
			} else {
				g.worker(t, false)
			}
			writeTestFile(t, g.diff, "")
			var out bytes.Buffer
			r := g.runner(g.cfg, &out, &out)
			if err := r.Gate(context.Background()); err != nil {
				t.Fatalf("a finding failed the gate: %v\n%s", err, out.String())
			}
			if ran := slices.Compact(g.ran(t)); !slices.Equal(ran, goChecksInOrder) {
				t.Fatalf("ran %q\n%s", ran, out.String())
			}
			for _, module := range []string{"root", "sub"} {
				diff := "--- " + module + ".go (old)\n+++ " + module + ".go (new)\n@@ -1 +1 @@\n-old\n+new " + module + "\n" + goFixHint + "\n"
				inOrder(t, out.String(), diff)
				if n := strings.Count(r.GateFindings(), diff); n != 1 {
					t.Errorf("the gate kept the diff of %s %d times:\n%s", module, n, r.GateFindings())
				}
			}
			for _, rec := range stepRecords(t) {
				if rec.Exit != 0 && rec.Exit != 125 || rec.Exit == 0 && (rec.Host == "") != (place == "here") {
					t.Errorf("record %+v", rec)
				}
			}
			if gate := readGateRecord(t); gate.Exit != 0 {
				t.Errorf("gate record %+v", gate)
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
			if err == nil || !strings.Contains(err.Error(), `gate failed at "go fix -diff ./... (sub)"`) {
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
// it again through run_git, and at once in the next gate.
func TestGateGoChecksUseGit(t *testing.T) {
	g := newGoCheckGate(t)
	seedGitHEAD(t, g.root)
	writeTestFile(t, g.git, "fix root")
	commands := setPCFirstRunGit(t, g.pcFirst)
	for i, want := range [][]string{{"run", "run_git"}, {"run", "run_git", "run_git"}} {
		var out, log bytes.Buffer
		if err := g.runner(g.cfg, &out, &log).Gate(context.Background()); err != nil {
			t.Fatalf("gate %d: %v\n%s", i+1, err, log.String())
		}
		if got := strings.Fields(readTestFile(t, commands)); !slices.Equal(got, want) || g.admitted != 0 {
			t.Fatalf("gate %d: commands %q, want %q, admitted here %d\n%s", i+1, got, want, g.admitted, log.String())
		}
		if i > 0 {
			break
		}
		// The first run stops at fix root. Each check has its line in each
		// run, but for the first: its only line is before the group goes.
		for j, want := range []int{1, 2, 2, 1} {
			if n := strings.Count(out.String(), ": "+goCheckSources[j]+"\n"); n != want {
				t.Errorf("%d lines of %s, want %d:\n%s", n, goCheckSources[j], want, out.String())
			}
		}
		// The run without Git is one record, the one with it a record each.
		steps := stepRecords(t)
		if len(steps) != 5 || steps[0].Step != strings.Join(goCheckSources, ", ") || steps[0].HostWroteKey != "" {
			t.Fatalf("records of two runs: %+v", steps)
		}
		steps = steps[1:]
		for j, rec := range steps {
			if rec.Step != goCheckSources[j] || rec.HostGitRule != hostGitRule || rec.HostWroteKey == "" || rec.Host == "" || rec.Exit != 0 {
				t.Errorf("record %d: %+v", j, rec)
			}
		}
		if steps[0].HostWroteKey != steps[1].HostWroteKey || steps[0].HostWroteKey == steps[2].HostWroteKey {
			t.Errorf("keys: %q %q %q", steps[0].HostWroteKey, steps[1].HostWroteKey, steps[2].HostWroteKey)
		}
	}
}

// TestGateGoChecksFindTheOneThatMustStay: after a check of the group wrote a
// file on the host, or used Git with no run_git, each goes again on its own.
// Only the command that does it again stays here, and the next gate sends
// the rest as one command. go vet of all modules is one command to this
// memory, as outside a group.
func TestGateGoChecksFindTheOneThatMustStay(t *testing.T) {
	type record struct {
		step int
		here bool
	}
	for name, c := range map[string]struct {
		hook, git  string
		copied     bool // the host has a copy of the tree, with a file kept.txt to write over
		code       int  // the host's exit of the group
		why        string
		calls      int
		records    []record
		next       string // what the second gate sends
		nextOnHost int
	}{
		"wrote": {
			// A new file each time: the host here has this very tree, so one
			// written again there would count as changed here too.
			hook: `[ "$check" != "vet sub" ] || { [ ! -e made.txt ] || n=.2; ln -sf go.mod made.txt$n; }`, why: "wrote files there: sub/made.txt (symbolic link)",
			calls: 5, records: []record{{0, false}, {1, false}, {1, true}, {2, false}, {3, false}},
			next: " ./. go fix -diff ./... ./sub go fix -diff ./...\n", nextOnHost: 2,
		},
		"wrote over a file": {
			copied: true,
			hook:   `[ "$check" != "vet root" ] || { f=kept.txt; rm -f "$f"; ln -s go.mod "$f"; }`, why: "wrote files there: kept.txt (symbolic link)",
			calls: 4, records: []record{{0, false}, {0, true}, {1, true}, {2, false}, {3, false}},
			next: " ./. go fix -diff ./... ./sub go fix -diff ./...\n", nextOnHost: 2,
		},
		"wrote once": {
			hook: `if [ "$check" = "vet sub" ] && [ ! -f made.txt ]; then ln -s go.mod made.txt; fi`, why: "wrote files there: sub/made.txt (symbolic link)",
			calls: 5, records: []record{{0, false}, {1, false}, {2, false}, {3, false}},
			next: " ./. go vet ./... ./sub go vet ./... ./. go fix -diff ./... ./sub go fix -diff ./...\n", nextOnHost: 4,
		},
		"git": {
			git: "fix root", code: 128, why: "used git on the host: rev-parse HEAD",
			calls: 4, records: []record{{0, false}, {1, false}, {2, false}, {2, true}, {3, true}},
			next: " ./. go vet ./... ./sub go vet ./...\n", nextOnHost: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoCheckGate(t)
			writeTestFile(t, g.hook, c.hook)
			if c.copied {
				writeTestFile(t, filepath.Join(g.root, "kept.txt"), "kept")
				time.Sleep(2 * hostSentTick) // it did not change after it was sent
				setPCFirstRemoteRun(t, []string{"bash", g.snapshotRun, "--tree", config.RootPlaceholder, "--"})
			}
			if c.git != "" {
				seedGitHEAD(t, g.root)
				writeTestFile(t, g.git, c.git)
				setPCFirstRunGit(t, g.pcFirst) // its run has no Git
				setPCFirstRemoteRun(t, []string{"bash", g.snapshotRun, "--tree", config.RootPlaceholder, "--"})
			}
			var out, log bytes.Buffer
			if err := g.runner(g.cfg, &out, &log).Gate(context.Background()); err != nil {
				t.Fatalf("gate: %v\n%s", err, log.String())
			}
			if n := g.callCount(t); n != c.calls {
				t.Fatalf("host calls %d, want %d\n%s", n, c.calls, log.String())
			}
			inOrder(t, log.String(), fmt.Sprintf("graft: gate: hostA exited %d and %s, running its go checks again one by one\n", c.code, c.why))
			again := out.String()[strings.LastIndex(out.String(), "graft: gate 1/4: "):]
			inOrder(t, again, "gate 1/4: go vet ./...\n", "gate 2/4: go vet ./... (sub)\n", "gate 3/4: go fix -diff ./...\n", "gate 4/4: go fix -diff ./... (sub)\n")
			steps := stepRecords(t)
			if len(steps) != len(c.records)+1 || steps[0].Step != strings.Join(goCheckSources, ", ") || steps[0].Host != "hostA" || steps[0].Exit != c.code {
				t.Fatalf("records: %+v", steps)
			}
			for i, want := range c.records {
				rec := steps[i+1]
				if rec.Step != goCheckSources[want.step] || (rec.Host == "") != want.here || rememberedHostReason(rec.Here) != want.here {
					t.Errorf("record %d: %+v, want %+v", i+1, rec, want)
				}
			}
			if gate := readGateRecord(t); gate.Steps != len(steps) || gate.Exit != 0 {
				t.Errorf("gate record: %+v", gate)
			}

			log.Reset()
			if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
				t.Fatalf("second gate: %v\n%s", err, log.String())
			}
			onHost := 0
			for _, rec := range stepRecords(t)[len(steps):] {
				if rec.Host != "" {
					onHost++
				}
			}
			if sent := g.sent(t); g.callCount(t) != c.calls+1 || !strings.HasSuffix(sent, c.next) || onHost != c.nextOnHost {
				t.Fatalf("second gate: host calls %d after %d, %d checks there, sent %q\n%s", g.callCount(t), c.calls, onHost, sent, log.String())
			}
		})
	}
}

func TestGateGoChecksBringBackWrites(t *testing.T) {
	g := newGoCheckGate(t)
	setPCFirstRemoteRun(t, []string{"bash", g.snapshotRun, "--tree", config.RootPlaceholder, "--"})
	writeTestFile(t, g.hook, `[ "$check" != "vet sub" ] || echo x >> made.txt`)
	var log bytes.Buffer
	if err := g.runner(g.cfg, io.Discard, &log).Gate(t.Context()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if g.callCount(t) != 1 || g.admitted != 0 || readTestFile(t, filepath.Join(g.root, "sub/made.txt")) != "x\n" || len(stepRecords(t)) != 4 || strings.Count(log.String(), "returned 1 path: sub/made.txt") != 1 {
		t.Fatalf("calls %d, admissions %d\n%s", g.callCount(t), g.admitted, log.String())
	}
}

// TestGateGoChecksFailByTheRepeat: what the run that does not stand failed
// with is not the reason of the gate's later failure.
func TestGateGoChecksFailByTheRepeat(t *testing.T) {
	g := newGoCheckGate(t)
	writeTestFile(t, g.hook, `if [ "$check" = "vet sub" ] && [ ! -f made.txt ]; then ln -s go.mod made.txt; echo "of the first run" >&2; exit 1; fi`)
	writeTestFile(t, g.red, "fix sub")
	var log bytes.Buffer
	err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background())
	if err == nil || !strings.Contains(err.Error(), `gate failed at "go fix -diff ./... (sub)" (`) {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if gate := readGateRecord(t); gate.Exit != 1 || gate.Reason != "fix sub output" {
		t.Errorf("gate record: %+v", gate)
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
	seedPrices(t, g.root, []stats.Record{{Kind: stats.KindStep, Task: stats.GateTask, Step: "go vet ./...", Project: g.root, Here: WhyHostWrote + "a.txt", HostWroteRule: hostWroteRule}})
	var log bytes.Buffer
	if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	sent := g.sent(t)
	if g.callCount(t) != 1 || g.admitted != 1 ||
		!strings.HasSuffix(sent, " ./sub go vet ./... ./. go fix -diff ./... ./sub go fix -diff ./...\n") {
		t.Fatalf("host calls %d, admitted here %d, sent %q\n%s", g.callCount(t), g.admitted, sent, log.String())
	}
}

// TestGateGoChecksOfOddDirectories: a module is checked in its own directory
// whatever its name, and a directory named git is no use of Git.
func TestGateGoChecksOfOddDirectories(t *testing.T) {
	for _, dir := range []string{"-", "-x", "a b", "tools/git", "x${NOPE_X}"} {
		t.Run(dir, func(t *testing.T) {
			g := newGoCheckGate(t)
			writeTestFile(t, filepath.Join(g.root, filepath.FromSlash(dir), "go.mod"), "module projectA/odd\n\ngo 1.26\n")
			t.Setenv("OLDPWD", filepath.Join(g.root, "sub"))
			commands := setPCFirstRunGit(t, g.pcFirst)
			var log bytes.Buffer
			if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
				t.Fatalf("gate: %v\n%s", err, log.String())
			}
			name := filepath.Base(dir)
			want := append([]string{"vet " + name, "fix " + name}, goChecksInOrder...)
			got := g.ran(t)
			slices.Sort(want)
			slices.Sort(got)
			if run := strings.Fields(readTestFile(t, commands)); !slices.Equal(run, []string{"run"}) || !slices.Equal(got, want) || g.admitted != 0 {
				t.Fatalf("commands %q, ran %q, want %q\n%s", run, got, want, log.String())
			}
		})
	}
}

// TestGateGoChecksNotAllStarted: exit 0 of a command that did not tell of
// the start of each check is no success.
func TestGateGoChecksNotAllStarted(t *testing.T) {
	for name, c := range map[string]struct {
		run         string
		last, first int // the check the gate fails at and the first not started
	}{
		"nothing ran": {"exit 0", 0, 0},
		"stderr lost": {`"$@" 2>/dev/null`, 0, 0},
		"two of four": {`"$@" 2>&1 | awk '/graft-gate-step/ && ++n > 2 { next } { print }' >&2`, 1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoCheckGate(t)
			script := filepath.Join(t.TempDir(), "run.sh")
			writeTestFile(t, script, "shift 3\n"+c.run+"\n")
			setPCFirstRemoteRun(t, []string{"sh", script, "--tree", config.RootPlaceholder, "--"})
			var log bytes.Buffer
			err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background())
			if err == nil || !strings.Contains(err.Error(), `gate failed at "`+goCheckSources[c.last]+`" (`) ||
				!strings.Contains(err.Error(), `"`+goCheckSources[c.first]+`" is not checked`) {
				t.Fatalf("gate: %v\n%s", err, log.String())
			}
			steps := stepRecords(t)
			if len(steps) != c.last+1 || g.admitted != 0 {
				t.Fatalf("admitted here %d, records %+v", g.admitted, steps)
			}
			if rec := steps[c.last]; rec.Exit != 1 || !strings.Contains(rec.Reason, "is not checked") {
				t.Errorf("last record: %+v", rec)
			}
		})
	}
}

// TestGateGoChecksForgedMarker: a check that prints the start line of a step
// does not pass for the next one.
func TestGateGoChecksForgedMarker(t *testing.T) {
	g := newGoCheckGate(t)
	writeTestFile(t, g.hook, `if [ "$check" = "vet root" ]; then printf 'a.go:1: \036graft-gate-step:\nreal reason\n' >&2; exit 1; fi`)
	var out, log bytes.Buffer
	err := g.runner(g.cfg, &out, &log).Gate(context.Background())
	if err == nil || !strings.Contains(err.Error(), `gate failed at "go vet ./..." (`) {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if steps := stepRecords(t); len(steps) != 1 || steps[0].Exit != 1 || strings.Count(out.String(), "graft: gate ") != 1 {
		t.Fatalf("records %+v, output:\n%s", steps, out.String())
	}
}

// TestGoCheckMarkerInPieces: a step's line is known however its bytes come,
// also behind output without a newline, and only with the group's own id.
func TestGoCheckMarkerInPieces(t *testing.T) {
	var dst, out bytes.Buffer
	g := &goCheckGroup{number: 1, total: 2, marker: gateStepMarker + "ID\n", stdout: &out}
	for _, source := range []string{"one", "two"} {
		g.steps = append(g.steps, gateStep{step: config.Step{Source: source}})
	}
	w := &hostWrites{dst: &dst, checks: g, detectGit: true}
	in := g.marker + "a" + g.marker + gateStepMarker + "IE\n" + hostWroteMarker + "f\n" + gateStepMarker + "I"
	for i := range len(in) {
		if _, err := w.Write([]byte{in[i]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	if want := "a" + gateStepMarker + "IE\n" + gateStepMarker + "I"; dst.String() != want || len(g.starts) != 2 ||
		!slices.Equal(w.files, []string{"f"}) || out.String() != "graft: gate 2/2: two\n" {
		t.Fatalf("passed on %q, want %q; %d starts, files %q, lines %q", dst.String(), want, len(g.starts), w.files, out.String())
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
