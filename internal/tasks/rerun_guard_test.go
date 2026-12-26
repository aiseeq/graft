//go:build linux

package tasks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

// Observe admissions directly so an unwanted wait in a dependency fails
// the test without relying on how fast the machine drains a queue.
func (p *recordProject) attemptRerun(want ...string) string {
	p.t.Helper()
	log, err := p.tryRerun(want...)
	if err != nil {
		p.t.Fatalf("rerun: %v\n%s", err, log)
	}
	return log
}

func (p *recordProject) tryRerun(want ...string) (string, error) { // graft:leak-ok a test type of this package
	t := p.t
	t.Helper()
	var log bytes.Buffer
	r := NewRunner(p.root, p.cfg, &log, &log)
	r.Stats = stats.NewRecorder(&log)
	var admissions []string
	r.admitTask = func(_ context.Context, name string) (loadgate.Admission, func() error, error) {
		place := r.frames[len(r.frames)-1].rerunPlace
		if place != nil {
			admissions = append(admissions, name+" priority")
			return loadgate.Admission{RerunPriority: true}, place.Release, nil
		}
		admissions = append(admissions, name)
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	runErr := errors.Join(r.Rerun(t.Context(), "e2e", "TestX"), r.Close())
	if !slices.Equal(admissions, want) {
		t.Fatalf("got admissions %q, want %q\n%s", admissions, want, log.String())
	}
	rec, ok := r.Stats.LastTask("e2e")
	if !ok || !rec.Rerun || rec.RerunPriority != slices.Contains(want, "e2e priority") {
		t.Fatalf("incorrect rerun stats: %+v", rec)
	}
	return log.String(), runErr
}

func guardMachine(t *testing.T) {
	t.Helper()
	finish := make(chan struct{})
	close(finish)
	rerunMachine(t, make(chan struct{}, 16), finish)
}

var failedX = taskcache.Test{"go", "projectA", "TestX"}

// replayGoTest puts first in PATH a go whose go test runs for real once for
// its arguments and is replayed after that: the reports are go's own, and the
// subtests that share the fixture's source pay for each only once.
func replayGoTest(t *testing.T) {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "go"), `#!/bin/bash
[ "$1" = test ] || exec '`+goBin+`' "$@"
said=$*
said='`+bin+`'/${said//\//%}
if [ ! -f "$said.code" ]; then
  '`+goBin+`' "$@" >"$said" 2>"$said.err"
  echo "$?" >"$said.code"
fi
cat "$said"; cat "$said.err" >&2
read -r code <"$said.code"
exit "$code"
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRerunWideStep(t *testing.T) {
	replayGoTest(t)
	for _, tc := range []struct{ name, step, args string }{
		{"bool", "[go, test, -json, -v, -count=1, -test.v, ./..., '{args}']", "'{package}', -run, '{test_re}'"},
		{"double", "[go, test, -json, -v, -count=1, '{args}', '--run=.']", "-run, '{test_re}', '{package}'"},
		{"shellvar", `{sh: 'go test -json -v -count=1 {args} --run="$FILTER"'}`, "-run, '{test_re}', '{package}'"},
		{"dotenv", `[go, test, -json, -v, -count=1, '{args}', '--run=${GRAFT_TEST_FILTER}']`, "-run, '{test_re}', '{package}'"},
		{"steps", "[go, test, -json, -count=1, -run, Neighbor], [go, test, -json, -count=1, '{args}']", "-run, '{test_re}', '{package}'"},
		{"loose", "[go, test, -json, -count=1, '{args}', ./...]", "-run, '{test_re}'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guardMachine(t)
			if tc.name == "shellvar" {
				t.Setenv("FILTER", ".")
			}
			p := newRecordProject(t, fmt.Sprintf(`verify: {full: [e2e]}
tasks:
  e2e:
    tests: go
    heavy: true
    remote: false
    rerun: {task: e2e, args: [%s]}
    run: [%s]
`, tc.args, tc.step))
			if tc.name == "dotenv" {
				p.write(".env", "GRAFT_TEST_FILTER=.\n")
			}
			p.write("go.mod", "module projectA\n\ngo 1.24\n")
			const source = "package projectA\nimport \"testing\"\nfunc TestX(t *testing.T) {}\n"
			p.write("x_test.go", source+"func TestXNeighbor(t *testing.T) {}\n")
			p.write("sub/x_test.go", source)
			p.record("e2e", time.Minute, stats.ResultFail, nil, failedX)
			if log := p.attemptRerun("e2e priority"); !strings.Contains(log, "than TestX: 2") {
				t.Fatalf("expected two tests: %s", log)
			}
			p.attemptRerun("e2e")
			if got := p.verify(false); strings.Contains(got, "passed alone") || !strings.Contains(got, "--rerun TestX") {
				t.Fatal(got)
			}
		})
	}
}

func TestRerunUnknownStepDisablesPriority(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps string
	}{
		{"plainstep", "[sh, .git/plain], [sh, .git/run, '{args}']"},
		{"plainlast", "[sh, .git/run, '{args}'], [sh, .git/plain]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guardMachine(t)
			p := newRecordProject(t, fmt.Sprintf(`verify: {full: [e2e]}
tasks:
  e2e:
    heavy: true
    remote: false
    tests: go
    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}
    run: [%s]
`, tc.steps))
			p.write("go.mod", "module projectA\n\ngo 1.24\n")
			p.write("x_test.go", "package projectA\nimport \"testing\"\nfunc TestX(t *testing.T) {}\n")
			p.write(".git/plain", "printf 'ok\\n'\n")
			p.write(".git/run", passX)
			p.record("e2e", time.Minute, stats.ResultFail, nil, failedX)
			if log := p.attemptRerun("e2e priority"); !strings.Contains(log, "missing or incomplete step report") {
				t.Fatalf("expected incomplete report diagnostic: %s", log)
			}
			if got := p.attemptRerun("e2e"); strings.Contains(got, "passed CPU load limit by rerun priority") {
				t.Fatalf("unknown step retained priority: %s", got)
			}
			if got := p.verify(false); strings.Contains(got, "passed alone") || !strings.Contains(got, "--rerun TestX") {
				t.Fatal(got)
			}
		})
	}
}

const passX = `printf '%s\n' '{"Action":"pass","Package":"projectA","Test":"TestX"}' '{"Action":"pass","Package":"projectA"}'
`

func TestRerunRecordFailure(t *testing.T) {
	for _, mode := range []string{"start", "finish", "unreadable", "exact"} {
		t.Run(mode, func(t *testing.T) {
			// Keep the deliberately corrupt record out of other tests' history.
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			guardMachine(t)
			p := newRecordProject(t, `verify: {full: [e2e]}
tasks:
  e2e:
    heavy: true
    remote: false
    tests: go
    cache: {commands: [[cat, .git/input]], skip: false}
    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}
    run: [[sh, .git/run, '{args}']]
`)
			p.write(".git/input", "ok")
			p.record("e2e", time.Minute, stats.ResultFail, nil, failedX)
			script := passX
			switch mode {
			case "start":
				if err := os.Remove(filepath.Join(p.root, ".git/input")); err != nil {
					t.Fatal(err)
				}
				script = `echo '{"Action":"pass","Package":"projectA","Test":"TestXNeighbor"}'
` + passX
			case "finish":
				script += "rm -f .git/input\n"
			}
			p.write(".git/run", script)
			log := p.attemptRerun("e2e priority")
			switch mode {
			case "start", "finish":
				if !strings.Contains(log, ".git/input") || len(p.records("e2e")) != 1 {
					t.Fatalf("failed to trigger %s failure: %s", mode, log)
				}
				p.write(".git/input", "ok")
			case "unreadable":
				dir, err := taskcache.Dir()
				if err != nil {
					t.Fatal(err)
				}
				key := p.records("e2e")[0].Key
				files, err := filepath.Glob(filepath.Join(dir, "run-*-"+key+"-*.json"))
				if err != nil || len(files) != 1 {
					t.Fatalf("%v %v", files, err)
				}
				if err := os.WriteFile(files[0], []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "exact":
				p.attemptRerun("e2e priority")
				if got := p.verify(false); !strings.Contains(got, "TestX passed alone") {
					t.Fatal(got)
				}
				return
			}
			p.attemptRerun("e2e")
		})
	}
}

func TestRerunClaimFailure(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "blocked")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Stderr: &bytes.Buffer{}}
	req := &rerunRequest{source: "e2e", block: filepath.Join(parent, "definition")}
	if req.claim(r) {
		t.Fatal("gave priority without a writable claim")
	}
	req.block = filepath.Join(dir, "definition")
	if !req.claim(r) {
		t.Fatal("can't reserve priority")
	}
	next := &rerunRequest{source: "e2e", block: req.block}
	if next.claim(r) {
		t.Fatal("granted priority with an unconfirmed result")
	}
	next.releaseClaim(r)
	if next.claim(r) {
		t.Fatal("non-owner released priority")
	}
	req.releaseClaim(r)
	if !next.claim(r) {
		t.Fatal("verified result didn't release priority")
	}
}

func TestRerunDependencies(t *testing.T) {
	for _, inline := range []bool{false, true} {
		t.Run(fmt.Sprintf("inline=%t", inline), func(t *testing.T) {
			guardMachine(t)
			deps, steps := "deps: [unit]", ""
			order := []string{"unit", "e2e priority"}
			if inline {
				deps, steps = "", "{task: unit}, "
				order = []string{"e2e priority", "unit"}
			}
			p := newRecordProject(t, fmt.Sprintf(`verify: {full: [unit,e2e]}
tasks:
  unit:
    heavy: true
    remote: false
    tests: go
    cache: {paths: ['**'], skip: false}
    run: [[sh, .git/unit]]
  e2e:
    %s
    heavy: true
    remote: false
    tests: go
    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}
    run: [%s[sh, .git/run, '{args}']]
`, deps, steps))
			p.write(".git/unit", strings.ReplaceAll(passX, "TestX", "TestXNeighbor"))
			p.write(".git/run", passX)
			p.record("e2e", time.Minute, stats.ResultFail, nil, failedX)
			if log := p.attemptRerun(order...); !strings.Contains(log, "dependency or nested tests") {
				t.Fatal(log)
			}
			if got := p.verify(false); strings.Contains(got, "passed alone") || !strings.Contains(got, "--rerun TestX") {
				t.Fatal(got)
			}
			if !inline {
				p.attemptRerun("unit", "e2e")
			} else {
				p.attemptRerun("e2e")
			}
			if len(p.records("unit")) != 2 || len(p.records("e2e")[0].RerunMissed) != 1 {
				t.Fatal("lost nested tests")
			}
		})
	}
}

func TestRerunUnknownDependencyDisablesPriority(t *testing.T) {
	guardMachine(t)
	p := newRecordProject(t, `verify: {full: [unit, e2e]}
tasks:
  unit:
    heavy: true
    remote: false
    cache: {skip: false}
    run: [[go, test, -json, -count=1, -run, Neighbor, ./...]]
  e2e:
    deps: [unit]
    heavy: true
    remote: false
    tests: go
    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}
    run: [[sh, .git/run, '{args}']]
`)
	p.write("go.mod", "module projectA\n\ngo 1.24\n")
	for i := range 5 {
		p.write(fmt.Sprintf("neighbor%d_test.go", i), "package projectA\nimport \"testing\"\nfunc TestNeighbor"+fmt.Sprint(i)+"(t *testing.T) {}\n")
	}
	p.write(".git/run", passX)
	p.record("e2e", time.Minute, stats.ResultFail, nil, failedX)
	if log := p.attemptRerun("unit", "e2e priority"); !strings.Contains(log, "dependency or nested tests") {
		t.Fatalf("unknown dependency did not disable priority: %s", log)
	}
	if got := p.verify(false); strings.Contains(got, "passed alone") {
		t.Fatalf("unknown dependency was reported as an alone pass: %s", got)
	}
	if log := p.attemptRerun("unit", "e2e"); strings.Contains(log, "passed CPU load limit by rerun priority") {
		t.Fatalf("second call retained rerun priority: %s", log)
	}
}

func TestRerunStepReports(t *testing.T) {
	replayGoTest(t)
	for _, tc := range []struct {
		name, unit, before string
		exact              bool
	}{
		{"depskipplain", "[go, test, -v, -count=1, -run, Neighbor], ", "", false},
		{"cutjson", "", "[sh, .git/cut], ", false},
		{"skiponly", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guardMachine(t)
			p := newRecordProject(t, fmt.Sprintf(`verify: {full: [unit, e2e]}
tasks:
  unit:
    heavy: true
    remote: false
    tests: go
    cache: {paths: ['**'], skip: false}
    run: [%s[go, test, -json, -count=1, -run, TestSkipped]]
  e2e:
    deps: [unit]
    heavy: true
    remote: false
    tests: go
    run: [%s[go, test, -json, -count=1, '{args}']]
`, tc.unit, tc.before))
			p.write("go.mod", "module projectA\n\ngo 1.24\n")
			p.write("x_test.go", `package projectA
import "testing"
func TestX(t *testing.T) {}
func TestNeighbor(t *testing.T) {}
func TestSkipped(t *testing.T) { t.Skip("control") }
`)
			// Keep only the package start, without a worker truncation marker.
			p.write(".git/cut", "go test -json -count=1 -run Neighbor > .git/events && sed -n '1p' .git/events\n")
			p.record("e2e", time.Minute, stats.ResultFail, nil, failedX)
			for i := range 2 {
				ticket := "e2e priority"
				if i == 1 && !tc.exact {
					ticket = "e2e"
				}
				p.attemptRerun("unit", ticket)
				if got := p.verify(false); strings.Contains(got, "TestX passed alone") != tc.exact {
					t.Errorf("attempt %d: %s", i+1, got)
				}
				if rec := p.records("e2e")[0]; (len(rec.RerunMissed) == 0) != tc.exact {
					t.Errorf("attempt %d: missed %v", i+1, rec.RerunMissed)
				}
			}
		})
	}
}

// go test runs a top-level test whole, so the subtests that passed next to
// the failed one belong to the selection, and so do more runs of the same
// test. Another top-level test does not. A test that passed has run, though
// all its subtests were skipped; one that was skipped itself has not.
func TestRerunOfATableTest(t *testing.T) {
	replayGoTest(t)
	const once, twice = "[go, test, -json, -count=1, '{args}'", "[go, test, -json, -count=2, '{args}'"
	for _, tc := range []struct {
		name, failed, step string
		exact, alone       bool
	}{
		{"siblings", "TestX/b", once + "]", true, true},
		{"beforesubtests", "TestX", once + "]", true, true},
		{"neighbour", "TestX/b", once + ", -run, 'TestX|TestNeighbor']", false, false},
		{"twice", "TestX/b", twice + "]", true, true},
		{"twicebeforesubtests", "TestX", twice + "]", true, true},
		{"twiceflat", "TestX", twice + ", -args, flat]", true, true},
		{"twiceneighbour", "TestX", twice + ", -run, 'TestX|TestNeighbor']", false, false},
		{"twicefailsecond", "TestX", twice + ", -args, failsecond]", true, false},
		{"twiceskipsecond", "TestX/b", twice + ", -args, skipsecond]", true, false},
		{"skippedsubtests", "TestX", once + ", -args, skipsubtests]", true, true},
		{"twiceskippedsubtests", "TestX", twice + ", -args, skipsubtests]", true, true},
		{"skippedfailed", "TestX/b", once + ", -args, skipsubtests]", false, false},
		{"skippeditself", "TestX", once + ", -args, 'skipsubtests skipitself']", false, false},
		{"notrun", "TestX", once + ", -run, TestNone]", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guardMachine(t)
			p := newRecordProject(t, "verify: {full: [e2e]}\ntasks:\n  e2e: {heavy: true, remote: false, tests: go, run: ["+tc.step+"]}\n")
			p.write("go.mod", "module projectA\n\ngo 1.24\n")
			p.write("x_test.go", `package projectA
import ("flag"; "strings"; "testing")
var runs int
func TestX(t *testing.T) {
	runs++
	mode := func(name string) bool { return strings.Contains(flag.Arg(0), name) }
	if mode("flat") { return }
	for _, name := range []string{"a", "b", "c"} {
		t.Run(name, func(t *testing.T) {
			if mode("skipsubtests") || mode("skipsecond") && runs == 2 { t.Skip() }
			if mode("failsecond") && runs == 2 { t.Fail() }
		})
	}
	if mode("skipitself") { t.Skip() }
}
func TestNeighbor(t *testing.T) {}
`)
			p.record("e2e", time.Minute, stats.ResultFail, nil, taskcache.Test{"go", "projectA", tc.failed})
			for i := range 2 {
				ticket := "e2e priority"
				if i == 1 && !tc.exact {
					ticket = "e2e"
				}
				log, err := p.tryRerun(ticket)
				if (err != nil) != (tc.name == "twicefailsecond") {
					t.Fatalf("attempt %d: %v\n%s", i+1, err, log)
				}
				if got := strings.Contains(log, "warning: rerun template"); got != (i == 0 && !tc.exact) {
					t.Errorf("attempt %d: warned %t\n%s", i+1, got, log)
				}
				if got := p.verify(false); strings.Contains(got, "TestX passed alone") != tc.alone {
					t.Errorf("attempt %d: %s", i+1, got)
				}
			}
		})
	}
}

// A test that failed though its subtests passed is repeated whole, keeps the
// priority when it fails again, and passed alone once it is repaired.
func TestRerunOfATestThatFailedItself(t *testing.T) {
	guardMachine(t)
	repair := filepath.Join(t.TempDir(), "repaired")
	p := newRecordProject(t, "verify: {full: [e2e]}\ntasks:\n  e2e: {heavy: true, remote: false, tests: go, run: [[go, test, -json, -count=1, '{args}']]}\n")
	p.write("go.mod", "module projectA\n\ngo 1.24\n")
	p.write("x_test.go", `package projectA
import ("os"; "testing")
const repaired = "`+repair+`"
func TestX(t *testing.T) {
	t.Run("a", func(t *testing.T) {})
	t.Run("b", func(t *testing.T) { t.Skip() })
	if _, err := os.Stat(repaired); err != nil { t.Error(err) }
}
func TestNeighbor(t *testing.T) {}
`)
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	if err := errors.Join(r.Run(t.Context(), "e2e", nil), r.Close()); err == nil {
		t.Fatal("the broken test passed")
	}
	if runs := p.records("e2e"); len(runs) != 1 || !slices.Equal(runs[0].Failed, []taskcache.Test{failedX}) {
		t.Fatalf("records = %+v", runs)
	}
	for _, repaired := range []bool{false, false, true} {
		if repaired {
			writeTestFile(t, repair, "")
		}
		log, err := p.tryRerun("e2e priority")
		if (err == nil) != repaired || strings.Contains(log, "warning: rerun") {
			t.Fatalf("repaired %t: %v\n%s", repaired, err, log)
		}
	}
	if got := p.verify(false); !strings.Contains(got, "TestX passed alone") {
		t.Error(got)
	}
}

// An inner --rerun has its own watch. Its skips may clear its own marker
// but must leave an unreported dependency visible to the calling shell.
func TestRerunNestedWatch(t *testing.T) {
	guardMachine(t)
	parent := t.TempDir()
	t.Setenv(rerunWatchEnv, parent)
	p := newRecordProject(t, `verify: {full: [e2e]}
tasks:
  unit:
    remote: false
    run: [[sh, .git/plain]]
  e2e:
    deps: [unit]
    heavy: true
    remote: false
    tests: go
    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}
    run: [[sh, .git/run, '{args}']]
`)
	p.write(".git/plain", "echo TestNeighbor\n")
	p.write(".git/run", strings.Replace(passX, "pass", "skip", 1))
	p.record("e2e", time.Minute, stats.ResultFail, nil, failedX)
	p.attemptRerun("e2e priority")
	if entries, err := os.ReadDir(parent); err != nil || len(entries) == 0 {
		t.Fatalf("lost dependency marker: %v, %v", entries, err)
	}
}

func TestRerunIncompleteReportFile(t *testing.T) {
	for _, tc := range []struct{ runner, flag, first, pass string }{
		{"jest", "-t", `echo '{"testResults":' > "$GRAFT_TEST_REPORT"`,
			`printf '{"testResults":[{"name":"%s/a.js","assertionResults":[{"fullName":"TestX","status":"passed"}]}]}' "$PWD"`},
		{"playwright", "--grep", "echo missing",
			`echo '{"suites":[{"file":"a.js","specs":[{"title":"TestX","tests":[{"status":"expected"}]}]}]}'`},
	} {
		t.Run(tc.runner, func(t *testing.T) {
			guardMachine(t)
			p := newRecordProject(t, fmt.Sprintf(`verify: {full: [e2e]}
tasks:
  e2e:
    heavy: true
    remote: false
    tests: %s
    rerun: {task: e2e, args: [%s, '{test_re}', '{package}']}
    run: [[sh, .git/first], [sh, .git/run, '{args}']]
`, tc.runner, tc.flag))
			p.write(".git/first", tc.first)
			p.write(".git/run", tc.pass+` > "$GRAFT_TEST_REPORT"`)
			x := taskcache.Test{tc.runner, "a.js", "TestX"}
			p.record("e2e", time.Minute, stats.ResultFail, nil, x)
			for _, ticket := range []string{"e2e priority", "e2e"} {
				p.attemptRerun(ticket)
				if rec := p.records("e2e")[0]; !slices.Equal(rec.Passed, []taskcache.Test{x}) || !slices.Equal(rec.RerunMissed, rec.Passed) {
					t.Fatalf("passed %v, missed %v", rec.Passed, rec.RerunMissed)
				}
				if got := p.verify(false); strings.Contains(got, "passed alone") {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestRerunDuplicateResults(t *testing.T) {
	const pass = `{"fullName":"TestX","status":"passed"}`
	const skip = `{"fullName":"TestX","status":"skipped"}`
	const flaky = `{"fullName":"TestX","status":"passed","invocations":2}`
	for _, tc := range []struct {
		name            string
		results         []string
		single, skipped int
	}{
		{"match", []string{pass, pass}, 1, 0},
		{"single", []string{pass}, 0, 0},
		{"extra", []string{pass, pass, pass}, 0, 0},
		{"flaky", []string{pass, pass, strings.Replace(flaky, "TestX", "Y", 1)}, 0, 0},
		{"sameflaky", []string{pass, flaky}, 0, 0},
		{"skip", []string{pass, skip}, 0, 1},
		{"onlyskip", []string{skip}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guardMachine(t)
			p := newRecordProject(t, `verify: {full: [e2e]}
tasks:
  e2e:
    heavy: true
    remote: false
    tests: jest
    rerun: {task: e2e, args: [-t, '{test_re}', '{package}']}
    run: [[sh, .git/run, '{args}']]
`)
			x := taskcache.Test{"jest", "a.test.js", "TestX"}
			p.record("e2e", time.Minute, stats.ResultFail, nil, x, x)
			p.write(".git/run", `printf '{"testResults":[{"name":"%s/a.test.js","status":"passed","assertionResults":[`+strings.Join(tc.results, ",")+`]}]}' "$PWD" > "$GRAFT_TEST_REPORT"`)
			p.attemptRerun("e2e priority")
			if got := p.verify(false); strings.Count(got, "passed alone") != tc.single || strings.Count(got, "was failing, now skipped") != tc.skipped {
				t.Fatal(got)
			}
		})
	}
}
