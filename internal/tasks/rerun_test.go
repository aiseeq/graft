package tasks

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

func (p *recordProject) record(name string, ago time.Duration, result string, args []string, tests ...taskcache.Test) {
	p.t.Helper()
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	defer r.Close()
	check, err := r.checkInputs(p.t.Context(), name, args, "")
	if err != nil {
		p.t.Fatal(err)
	}
	check.Result = result
	if len(args) > 0 {
		check.RerunOf = name
	}
	switch result {
	case stats.ResultFail:
		check.Failed = tests
	case stats.ResultSkip:
		check.Result, check.Skipped = stats.ResultPass, tests
	case stats.ResultPass:
		check.Passed = tests
	}
	check.Full = len(args) == 0 && result != stats.ResultSkip
	dir, err := taskcache.Dir()
	if err != nil {
		p.t.Fatal(err)
	}
	entry := taskcache.Entry{Task: name, Project: p.root, Time: time.Now().Add(-ago), Record: &check.Record}
	if err := taskcache.Store(dir, check.Key, entry); err != nil {
		p.t.Fatal(err)
	}
}

const webRerun = `verify: {full: [web-unit, e2e]}
tasks:
  web-unit: {run: [[true]]}
  e2e:
    tests: playwright
    rerun: {task: e2e, args: ['{package}', --grep, '{test_re}']}
    run: [[sh, run.sh, '{args}']]
`

func TestRerunPlaywrightDescribe(t *testing.T) {
	for _, tc := range []struct{ flag, field, want string }{
		{"--grep", "{test_re}", `(?:^| )e2e/login\.spec\.ts Login Recovery v2\.0 accepts a code(?: @\S+)*$`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			p := newRecordProject(t, webRerun)
			p.write("run.sh", "cp report \"$GRAFT_TEST_REPORT\"\nexit 1\n")
			p.write("report", `{"suites":[{"file":"e2e/login.spec.ts","suites":[
				{"title":"Login","suites":[{"title":"Recovery v2.0","specs":[
					{"title":"accepts a code","tests":[{"projectName":"browser","status":"unexpected"}]}
				]}]}
			]}]}`)
			r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
			defer r.Close()
			if err := r.Run(t.Context(), "e2e", nil); err == nil {
				t.Fatal("expected e2e failure")
			}
			got := p.verify(false)
			if !strings.Contains(got, "1. graft e2e --rerun 'Login Recovery v2.0 accepts a code'") {
				t.Fatal(got)
			}
			plan, err := r.rerunPlan(t.Context(), "e2e", "Login Recovery v2.0 accepts a code")
			if err != nil || len(plan) != 1 {
				t.Fatalf("plan: %v %v", plan, err)
			}
			args := plan[0].args
			if !slices.Equal(args, []string{`e2e/login\.spec\.ts`, tc.flag, tc.want}) {
				t.Fatalf("wrong Playwright selector: %v", args)
			}
		})
	}
}

func TestRerunVerifyOrder(t *testing.T) {
	p := newRecordProject(t, webRerun)
	x := taskcache.Test{"playwright", "e2e/login.spec.ts", "[browser] wrong code keeps status"}
	args := []string{`e2e/login\.spec\.ts`, "--grep", `(?:^| )e2e/login\.spec\.ts wrong code keeps status(?: @\S+)*$`}
	p.record("e2e", 12*time.Minute, stats.ResultFail, nil, x)
	p.write("fix", "PROJ-123")
	const commands = "  1. graft e2e --rerun 'wrong code keeps status'\n  2. graft e2e\n  3. graft web-unit\n"
	if got := p.verify(false); !strings.HasSuffix(got, commands) || !strings.Contains(got, "and has not passed on this tree") {
		t.Fatalf("expected failure first:\n%s", got)
	}
	p.record("e2e", 5*time.Minute, stats.ResultPass, args, x)
	p.write("fix", "PROJ-123 revised")
	p.record("e2e", 4*time.Minute, stats.ResultPass, args)
	if got := p.verify(false); strings.Contains(got, "passed alone") || !strings.HasSuffix(got, commands) {
		t.Fatalf("other content or an empty report counted:\n%s", got)
	}
	p.record("e2e", 2*time.Minute, stats.ResultPass, args, x)
	if got := p.verify(false); !strings.Contains(got, "e2e: wrong code keeps status passed alone ") ||
		!strings.Contains(got, "ago; now the whole task: graft e2e") || strings.Contains(got, "--rerun") ||
		!strings.HasSuffix(got, "  1. graft e2e\n  2. graft web-unit\n") {
		t.Fatalf("expected full task after single pass:\n%s", got)
	}
	p.record("e2e", time.Minute, stats.ResultSkip, args, x)
	if got := p.verify(false); !strings.Contains(got, "wrong code keeps status was failing, now skipped") || strings.Contains(got, "passed alone") {
		t.Fatalf("expected skipped test:\n%s", got)
	}
	p.record("e2e", 0, stats.ResultPass, nil, x)
	if got := p.verify(false); strings.Contains(got, "graft e2e") || strings.Contains(got, "was failing") {
		t.Fatalf("old failure after whole pass:\n%s", got)
	}
	p.write("fix", "PROJ-123 changed again")
	if got := p.verify(false); strings.Contains(got, "--rerun") || strings.Contains(got, "has not passed") {
		t.Fatalf("the whole pass did not settle the older failure once the tree changed:\n%s", got)
	}
}

// TestRerunOlderFailureSkippedByThePass: a whole pass settles the failure it
// ran and not an older one of a test it skipped.
func TestRerunOlderFailureSkippedByThePass(t *testing.T) {
	p := newRecordProject(t, webRerun)
	older := taskcache.Test{"playwright", "e2e/login.spec.ts", "[browser] older failure"}
	newer := taskcache.Test{"playwright", "e2e/login.spec.ts", "[browser] newer failure"}
	p.record("e2e", 3*time.Minute, stats.ResultFail, nil, older)
	p.record("e2e", 2*time.Minute, stats.ResultFail, nil, newer)
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	defer r.Close()
	check, err := r.checkInputs(t.Context(), "e2e", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	check.Result, check.Full = stats.ResultPass, true
	check.Passed, check.Skipped = []taskcache.Test{newer}, []taskcache.Test{older}
	dir, err := taskcache.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := taskcache.Store(dir, check.Key, taskcache.Entry{Task: "e2e", Project: p.root, Time: time.Now().Add(-time.Minute), Record: &check.Record}); err != nil {
		t.Fatal(err)
	}
	p.write("fix", "PROJ-123")
	if got := p.verify(false); !strings.Contains(got, "--rerun 'older failure'") || strings.Contains(got, "newer failure") {
		t.Fatalf("want the failure the pass skipped alone:\n%s", got)
	}
}

const goRerun = `verify: {full: [e2e]}
tasks:
  e2e: {heavy: true, remote: false, tests: go, run: [[go, test, -json, '{args}']]}
`

func TestRerunDefaultAndLimit(t *testing.T) {
	p := newRecordProject(t, goRerun)
	var failed []taskcache.Test
	for _, name := range []string{"X/a", "X/b", "B", "C", "D", "E", "F", "G"} {
		failed = append(failed, taskcache.Test{"go", "projectA", name})
	}
	p.record("e2e", time.Minute, stats.ResultFail, nil, failed...)
	got := p.verify(false)
	if strings.Count(got, " --rerun ") != 5 || !strings.Contains(got, "2 more failed tests") ||
		!strings.Contains(got, "1. graft e2e --rerun X") || !strings.Contains(got, "5. graft e2e --rerun E") ||
		!strings.Contains(got, "6. graft e2e\n") {
		t.Fatalf("expected first five:\n%s", got)
	}
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	defer r.Close()
	for _, name := range []string{"X", "E", "F"} {
		args := []string{"-run", "^" + name + "$", "projectA"}
		plan, err := r.rerunPlan(t.Context(), "e2e", name)
		if (err == nil) != (name != "F") || err == nil && (len(plan) != 1 || !slices.Equal(plan[0].args, args)) {
			t.Errorf("wrong eligibility for %v", args)
		}
	}
	p.record("e2e", 0, stats.ResultFail, []string{"-run", "B"}, failed[2])
	_, old := r.rerunPlan(t.Context(), "e2e", "X")
	latest, err := r.rerunPlan(t.Context(), "e2e", "B")
	if old == nil || err != nil || len(latest) != 1 || !slices.Equal(latest[0].args, []string{"-run", "^B$", "projectA"}) {
		t.Error("only the latest failed record should count")
	}
}

func TestRerunRegexpSelectors(t *testing.T) {
	for _, tc := range []struct{ runner, step, args, flag string }{
		{"go", "[go, test, '{args}']", "'-test.run={test_re}|.*'", "-test.run"},
		{"playwright", "[sh, run.sh, '{args}']", "-g, '.*', '{test_re}'", "-g"},
	} {
		body := fmt.Sprintf(`schema: 1
version: {mode: file, file: VERSION}
tasks:
  e2e:
    tests: %s
    run: [%s]
    rerun: {task: e2e, args: [%s]}
`, tc.runner, tc.step, tc.args)
		_, err := config.Parse([]byte(body))
		if err == nil || !strings.Contains(err.Error(), "tasks.e2e.rerun.args") ||
			!strings.Contains(err.Error(), tc.flag) || !strings.Contains(err.Error(), "{test_re}") {
			t.Errorf("expected %s selector error for %s, got %v", tc.flag, tc.args, err)
		}
	}
}

func TestRerunPassedAloneExactTests(t *testing.T) {
	p := newRecordProject(t, goRerun)
	x := taskcache.Test{"go", "projectA", "TestX"}
	args := []string{"-run", "^TestX$", "projectA"}
	p.record("e2e", 3*time.Minute, stats.ResultFail, nil, x)
	p.record("e2e", 2*time.Minute, stats.ResultPass, args, x)
	if got := p.verify(false); !strings.Contains(got, "TestX passed alone") {
		t.Fatal(got)
	}
	p.record("e2e", time.Minute, stats.ResultPass, args, x, taskcache.Test{"go", "projectA", "TestXNeighbor"})
	if got := p.verify(false); strings.Contains(got, "passed alone") ||
		!strings.Contains(got, "1. graft e2e --rerun TestX") {
		t.Fatalf("a broader run counted as a single pass:\n%s", got)
	}
}

func TestRerunUnrecordedTarget(t *testing.T) {
	const body = `schema: 1
version: {mode: file, file: VERSION}
verify: {full: [e2e]}
tasks:
  e2e:
    tests: jest
    run: [[sh, run.sh]]
    rerun: {task: single, args: [-t,'{test_re}']}
  single: {tests: jest, run: [[sh, run.sh, '{args}']]}
`
	_, err := config.Parse([]byte(body))
	if err == nil || !strings.Contains(err.Error(), "tasks.e2e.rerun.task") || !strings.Contains(err.Error(), "single") ||
		!strings.Contains(err.Error(), "verify.full") || !strings.Contains(err.Error(), "cache") {
		t.Fatalf("expected instructions for recording single runs, got %v", err)
	}
	if _, err := config.Parse([]byte(strings.Replace(body, "[e2e]", "[e2e, single]", 1))); err != nil {
		t.Fatalf("verify.full already records single runs: %v", err)
	}
}

func TestRerunSeparateTask(t *testing.T) {
	p := newRecordProject(t, `verify: {full: [e2e]}
tasks:
  e2e:
    tests: jest
    run: [[sh, run.sh]]
    rerun: {task: single, args: ['{package}', '--testNamePattern={test_re}']}
  single: {cache: tree, tests: jest, run: [[sh, run.sh, '{args}']]}
`)
	p.write("run.sh", `printf '{"testResults":[{"name":"%s","status":"passed","assertionResults":[{"fullName":"%s","status":"passed"}]}]}\n' "$PWD/login.test.js" "user's [a.b] {package}" > "$GRAFT_TEST_REPORT"
`)
	x := taskcache.Test{"jest", "login.test.js", "user's [a.b] {package}"}
	p.record("e2e", time.Minute, stats.ResultFail, nil, x)
	got := p.verify(false)
	_, cmd, ok := strings.Cut(got, "1. graft e2e --rerun ")
	cmd, _, _ = strings.Cut(cmd, "\n")
	args, err := config.SplitCommand(cmd)
	want := []string{x[1], `--testNamePattern=^user's \[a\.b\] \{package\}$`}
	if !ok || err != nil || !slices.Equal(args, []string{x[2]}) {
		t.Fatalf("command did not round-trip: %v, %v\n%s", args, err, got)
	}
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	defer r.Close()
	plan, err := r.rerunPlan(t.Context(), "e2e", args[0])
	if err != nil || len(plan) != 1 || plan[0].target != "single" || !slices.Equal(plan[0].args, want) {
		t.Fatal("wrong target")
	}
	if err := r.Rerun(t.Context(), "e2e", args[0]); err != nil {
		t.Fatal(err)
	}
	if got := p.verify(false); !strings.Contains(got, x[2]+" passed alone ") || !strings.Contains(got, "now the whole task: graft e2e") || strings.Contains(got, "--rerun") {
		t.Fatalf("separate task pass: %s", got)
	}
	if runs := p.records("single"); len(runs) != 1 || !slices.Equal(runs[0].Args, want) || !slices.Equal(runs[0].Passed, []taskcache.Test{x}) {
		t.Fatalf("wrong single run: %+v", runs)
	}
}

func TestRerunUndeclared(t *testing.T) {
	p := newRecordProject(t, `verify: {full: [e2e]}
tasks:
  e2e: {tests: go, run: [[go, test, -json], [sh, run.sh, '{args}']]}
`)
	p.record("e2e", 0, stats.ResultFail, nil, taskcache.Test{"go", "projectA", "X"})
	if got := p.verify(false); !strings.Contains(got, "rerun is not declared") || strings.Contains(got, "-run") || !strings.HasSuffix(got, "1. graft e2e\n") {
		t.Fatal(got)
	}
}

func TestRerunValidation(t *testing.T) {
	for _, spec := range []string{"task: missing, args: ['{test}']", "task: fixed, args: ['{test}']", "task: e2e, args: [-run, .]", "task: e2e, args: ['{test}', '{typo}']"} {
		body := fmt.Sprintf("schema: 1\nversion: {mode: file, file: VERSION}\ntasks:\n  fixed: {run: [[true]]}\n  e2e: {tests: go, run: [[go, test, '{args}']], rerun: {%s}}\n", spec)
		if _, err := config.Parse([]byte(body)); err == nil || !strings.Contains(err.Error(), "rerun") {
			t.Errorf("rerun %s: %v", spec, err)
		}
	}
}

func TestRerunWorkLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{{"ancestor", true}, {"unrelated", false}, {"other dirty worktree", false}, {"same dirty worktree", true}, {"same content", true}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRecordProject(t, goRerun)
			commit := func(root string) {
				gittest.Run(t, root, "add", "-A")
				gittest.Run(t, root, "commit", "-qm", "PROJ-123")
			}
			commit(p.root)
			other := &recordProject{t, filepath.Join(t.TempDir(), "other"), p.cfg}
			gittest.Run(t, p.root, "worktree", "add", "-q", "--detach", other.root, "HEAD")
			if tc.name != "ancestor" {
				other.write("fix", "X")
			}
			if tc.name == "unrelated" || tc.name == "same content" {
				commit(other.root)
			}
			other.record("e2e", time.Minute, stats.ResultFail, nil, taskcache.Test{"go", "projectA", "X"})
			switch tc.name {
			case "same dirty worktree":
				p = other
				p.write("fix", "changed")
			case "same content", "other dirty worktree":
				p.write("fix", "X")
			default:
				p.write("fix", "changed")
				commit(p.root)
			}
			r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
			defer r.Close()
			if _, err := r.rerunPlan(t.Context(), "e2e", "X"); (err == nil) != tc.want {
				t.Errorf("want priority %v", tc.want)
			}
			if got := p.verify(false); strings.Contains(got, " --rerun ") != tc.want {
				t.Errorf("wrong rerun advice:\n%s", got)
			}
		})
	}
}
