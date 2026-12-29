package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

// An alias records its failures under its own name and reruns them by the
// template of the task it stands for.
func TestRerunCLI(t *testing.T) {
	t.Parallel()
	for name, tasks := range map[string]string{
		"task": `
  e2e:
    tests: jest
    rerun: {task: e2e, args: [-t, '{test_re}', '{package}']}
    run: [[sh, run.sh, '{args}']]
`,
		"alias": `
  e2e:
    run: [['{task}', full, selected, '{args}']]
  full:
    tests: jest
    rerun: {task: selected, args: [-t, '{test_re}', '{package}']}
    run: [[sh, run.sh]]
  selected:
    tests: jest
    cache: {paths: ['**'], skip: false}
    run: [[sh, run.sh, '{args}']]
`,
	} {
		t.Run(name, func(t *testing.T) { rerunCLI(t, tasks) })
	}
}

func rerunCLI(t *testing.T, tasks string) {
	t.Helper()
	f := tasksRepo(t, "verify: {full: [e2e]}\ntasks:"+tasks, map[string]string{"run.sh": `
if [ "$#" = 0 ]; then
    printf '{"testResults":[{"name":"%s/a.test.js","status":"failed","assertionResults":[{"fullName":"X","status":"failed"},{"fullName":"Y","status":"failed"}]}]}' "$PWD" > "$GRAFT_TEST_REPORT"
    exit 1
fi
echo "selected $2 in ${3##*/}"
case "$2" in '^X$') name=X;; '^Y$') name=Y;; *) exit 2;; esac
printf '{"testResults":[{"name":"%s/a.test.js","status":"passed","assertionResults":[{"fullName":"%s","status":"passed"}]}]}' "$PWD" "$name" > "$GRAFT_TEST_REPORT"
`})
	if out, code := f.graft("", "e2e"); code != 1 {
		t.Fatalf("failure: %d %s", code, out)
	}
	if out, code := f.graft("", "verify"); code != 0 || !strings.Contains(out, "graft e2e --rerun X") || !strings.Contains(out, "graft e2e --rerun Y") {
		t.Errorf("advice: %d %s", code, out)
	}
	for _, args := range [][]string{{"e2e", "--rerun", "Z"}, {"e2e", "--rerun", "X", "--", "-t", "."}, {"e2e", "--rerun", "X", "Y"}} {
		if out, code := f.graft("", args...); code == 0 || strings.Contains(out, "selected ") {
			t.Errorf("%v: %d %s", args, code, out)
		}
	}
	if out, code := f.graft("", "e2e", "--", "-t", "^X$", "a.test.js"); code != 0 {
		t.Fatalf("raw: %d %s", code, out)
	}
	if out, code := f.graft("", "verify"); code != 0 || strings.Contains(out, "passed alone") {
		t.Errorf("raw args counted: %d %s", code, out)
	}
	if out, code := f.graft("", "run", "e2e", "--rerun", "X"); code != 0 || !strings.Contains(out, "selected ^X$ in .*(?:a.test.js|") || strings.Contains(out, "selected ^Y$") {
		t.Errorf("one: %d %s", code, out)
	}
	if out, code := f.graft("", "verify"); code != 0 || !strings.Contains(out, "X passed alone") || !strings.Contains(out, "graft e2e --rerun Y") {
		t.Errorf("one passed: %d %s", code, out)
	}
	if out, code := f.graft("", "e2e", "--rerun"); code != 0 || !strings.Contains(out, "selected ^X$ in .*(?:a.test.js|") || !strings.Contains(out, "selected ^Y$ in .*(?:a.test.js|") {
		t.Errorf("all: %d %s", code, out)
	}
	if out, code := f.graft("", "verify"); code != 0 || !strings.Contains(out, "X passed alone") || !strings.Contains(out, "Y passed alone") {
		t.Errorf("both passed: %d %s", code, out)
	}
}

// The steps of a rerun that takes no admission here have no mark of one.
func TestRerunMarkNeedsAdmission(t *testing.T) {
	t.Parallel()
	f, _ := statsRepo(t, `tasks:
  light:
    tests: go
    cache: {paths: ['**'], skip: false}
    rerun: {task: light, args: [-run, '{test_re}', '{package}']}
    run: [[sh, select.sh, '{args}']]
`)
	f.env = append(f.env, fakeMachine(t, t.TempDir(), 0))
	f.write("select.sh", `echo "${GRAFT_RERUN_ADMITTED:-none}" >> .git/marks
if [ "$#" = 0 ]; then
 echo '{"Action":"fail","Package":"projectA","Test":"TestX"}'
 echo '{"Action":"fail","Package":"projectA"}'
 exit 1
fi
echo '{"Action":"pass","Package":"projectA","Test":"TestX"}'
echo '{"Action":"pass","Package":"projectA"}'
`)
	f.env = append(f.env, "GRAFT_RERUN_ADMITTED=1") // as a graft in a step of a priority rerun has it
	if out, code := f.graft("", "light"); code != 1 {
		t.Fatalf("seed: %d %s", code, out)
	}
	if out, code := f.graft("", "light", "--rerun", "TestX"); code != 0 {
		t.Fatalf("rerun: %d %s", code, out)
	}
	if got := f.read(".git/marks"); got != "none\nnone\n" {
		t.Errorf("marks of light steps: %q", got)
	}
}

func TestRerunNestedGraft(t *testing.T) {
	t.Parallel()
	f, path := statsRepo(t, `verify: {full: [unit, e2e]}
tasks:
  unit:
    tests: go
    heavy: true
    remote: false
    cache: {paths: ['**'], skip: false}
    run: [[sh, unit.sh]]
  e2e:
    tests: go
    heavy: true
    remote: false
    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}
    run: [[sh, before.sh], [graft, unit], [sh, select.sh, '{args}']]
`)
	f.env = append(f.env, fakeMachine(t, t.TempDir(), 0))
	f.write("before.sh", `echo "${GRAFT_ADMITTED:-ordinary}${GRAFT_RERUN_ADMITTED:+ rerun}" >> .git/inherited`)
	f.write("unit.sh", `sh before.sh; echo '{"Action":"pass","Package":"projectA","Test":"TestXNeighbor"}'
echo '{"Action":"pass","Package":"projectA"}'
`)
	f.write("select.sh", `if [ "$#" = 0 ]; then
 echo '{"Action":"fail","Package":"projectA","Test":"TestX"}'
 echo '{"Action":"fail","Package":"projectA"}'
 exit 1
fi
echo '{"Action":"pass","Package":"projectA","Test":"TestX"}'
echo '{"Action":"pass","Package":"projectA"}'
`)
	if out, code := f.graft("", "e2e"); code != 1 {
		t.Fatalf("seed: %d %s", code, out)
	}
	for range 2 {
		if out, code := f.graft("", "e2e", "--rerun", "TestX"); code != 0 {
			t.Fatalf("rerun: %d %s", code, out)
		}
		if out, code := f.graft("", "verify"); code != 0 || strings.Contains(out, "passed alone") || !strings.Contains(out, "--rerun TestX") {
			t.Fatalf("verify: %d %s", code, out)
		}
	}
	if got := f.read(".git/inherited"); got != "1\n1\nordinary rerun\n1\n1\n1\n" {
		t.Fatalf("unexpected inherited admissions: %q", got)
	}
	recs, _, err := stats.Load(path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var priority []bool
	var units int
	for _, rec := range recs {
		if rec.Kind != stats.KindTask {
			continue
		}
		if rec.Task == "unit" {
			units++
		}
		if rec.Task == "e2e" && rec.Rerun {
			priority = append(priority, rec.RerunPriority)
		}
	}
	if units != 3 || !slices.Equal(priority, []bool{true, false}) {
		t.Fatalf("unit runs %d, priority %v", units, priority)
	}
}

// The shell hides the nested command's output. The parent sees a complete
// report for X, so only the nested task's marker can invalidate the pass.
func TestRerunShellStepReports(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, extra string
		exact       bool
	}{
		{"skip", "", true},
		{"unfinished", `echo '{"Action":"run","Package":"projectA","Test":"TestNeighbor"}'`, false},
		{"exec", `graft exec -- sh -c 'echo TestNeighbor' >/dev/null || exit 2`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := statsRepo(t, `verify: {full: [unit, inner, e2e]}
tasks:
  inner:
    remote: false
    tests: go
    cache: {skip: false}
    run: [[sh, inner.sh]]
  unit:
    remote: false
    tests: go
    cache: {skip: false}
    run: [{task: inner}, [sh, skip.sh]]
  e2e:
    tests: go
    heavy: true
    remote: false
    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}
    run: [[sh, select.sh, '{args}']]
`)
			f.env = append(f.env, fakeMachine(t, t.TempDir(), 0))
			f.write("skip.sh", `echo '{"Action":"skip","Package":"projectA","Test":"TestSkipped"}'
echo '{"Action":"pass","Package":"projectA"}'
`)
			f.write("inner.sh", tc.extra+"\nsh skip.sh\n")
			f.write("select.sh", `if [ "$#" = 0 ]; then
 echo '{"Action":"fail","Package":"projectA","Test":"TestX"}'
 echo '{"Action":"fail","Package":"projectA"}'
 exit 1
fi
graft unit >/dev/null || exit 2
echo '{"Action":"pass","Package":"projectA","Test":"TestX"}'
echo '{"Action":"pass","Package":"projectA"}'
`)
			if out, code := f.graft("", "e2e"); code != 1 {
				t.Fatalf("seed: %d %s", code, out)
			}
			for range 2 {
				f.mustGraft("e2e", "--rerun", "TestX")
				if got := f.mustGraft("verify"); strings.Contains(got, "TestX passed alone") != tc.exact {
					t.Fatal(got)
				}
			}
		})
	}
}
