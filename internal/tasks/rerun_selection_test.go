package tasks

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

func TestRerunRejectsOtherSelectors(t *testing.T) {
	for _, tc := range []struct{ runner, args string }{
		{"go", "-run, '{test_re}', '{package}', '--skip=^TestX$'"},
		{"go", "-run, '{test_re}', '--run=.'"},
		{"go", "-skip, '{test_re}', '{package}'"},
		{"go", "--grep, '{test_re}'"},
		{"playwright", "--grep-invert, '{test_re}'"},
		{"jest", "'--other={test_re}'"},
		{"jest", "'{test_re}'"},
	} {
		body := fmt.Sprintf(`schema: 1
version: {mode: file, file: VERSION}
tasks:
  e2e:
    tests: %s
    run: [[sh, run.sh, '{args}']]
    rerun: {task: e2e, args: [%s]}
`, tc.runner, tc.args)
		if _, err := config.Parse([]byte(body)); err == nil || !strings.Contains(err.Error(), "rerun.args") {
			t.Errorf("accepted wrong selector %s for %s: %v", tc.args, tc.runner, err)
		}
	}
}

func TestRerunAllowsFixedPackage(t *testing.T) {
	for _, step := range []string{
		"{sh: 'go test -json -v -count=1 {args} ./...'}",
		"[go, test, -json, '{args}', ./...]",
		"[go, test, projectA, '{args}']",
	} {
		body := fmt.Sprintf(`schema: 1
version: {mode: file, file: VERSION}
verify: {full: [e2e]}
tasks:
  e2e:
    tests: go
    run: [%s]
`, step)
		for _, extra := range []string{"", "    rerun: {task: e2e, args: [-run, '{test_re}', '{package}']}\n"} {
			if _, err := config.Parse([]byte(body + extra)); err != nil {
				t.Errorf("fixed package in %s, rerun %q: %v", step, extra, err)
			}
		}
	}
}

func TestRerunPlaywrightFullTitle(t *testing.T) {
	p := newRecordProject(t, webRerun)
	x := taskcache.Test{"playwright", "login.spec.js", "[browser] Login › Recovery v2.0 › accepts a code"}
	runs, _ := singleRuns(p.cfg.Tasks["e2e"].Rerun, []taskcache.Test{x})
	pattern := runs[0].args[2]
	t.Logf("Playwright --grep %q", pattern)
	if pattern != `(?:^| )login\.spec\.js Login Recovery v2\.0 accepts a code(?: @\S+)*$` {
		t.Fatalf("unexpected Playwright expression %q", pattern)
	}
	re := regexp.MustCompile(pattern)
	const title = "browser login.spec.js Login Recovery v2.0 accepts a code"
	if !re.MatchString(title) || re.MatchString(title+" twice") || re.MatchString(strings.Replace(title, "2.0", "2x0", 1)) ||
		re.MatchString("browser doc/login.spec.js Login Recovery v2.0 accepts a code") {
		t.Fatalf("wrong full title match for %q", pattern)
	}
}

func TestRerunDuplicateSkip(t *testing.T) {
	p := newRecordProject(t, webRerun)
	x := taskcache.Test{"playwright", "login.spec.js", "X"}
	p.record("e2e", time.Minute, stats.ResultFail, nil, x, x)
	p.write("run.sh", `echo '{"suites":[{"file":"login.spec.js","specs":[{"title":"X","tests":[{"status":"expected"},{"status":"skipped"}]}]}]}' > "$GRAFT_TEST_REPORT"`)
	p.run("e2e", false, nil)
	if got := p.verify(false); strings.Count(got, "X was failing, now skipped") != 1 || strings.Contains(got, "passed alone") {
		t.Fatal(got)
	}
}

func TestRerunWebStep(t *testing.T) {
	for _, tc := range []struct{ runner, step, flag string }{
		{"playwright", "env, 'PLAYWRIGHT_JSON_OUTPUT_FILE=${GRAFT_TEST_REPORT}', npx, playwright, test, '--reporter=dot,json'", "--grep"},
		{"jest", "npx, jest, --config, jest.config.js", "-t"},
	} {
		for _, extra := range []string{"", ", login.spec.js", ", tests", ", '{args}'"} {
			body := fmt.Sprintf(`schema: 1
version: {mode: file, file: VERSION}
verify: {full: [e2e]}
tasks:
  e2e:
    tests: %s
    rerun: {task: e2e, args: ['{package}', %s, '{test_re}']}
    run: [[%s, '{args}'%s]]
`, tc.runner, tc.flag, tc.step, extra)
			if _, err := config.Parse([]byte(body)); err != nil {
				t.Errorf("%s with extra %q: %v", tc.runner, extra, err)
			}
		}
	}
}

func TestRerunSameName(t *testing.T) {
	p := newRecordProject(t, goRerun)
	p.record("e2e", time.Minute, stats.ResultFail, nil, taskcache.Test{"go", "projectA", "X"}, taskcache.Test{"go", "projectA/sub", "X"})
	failed := p.records("e2e")[0].Failed
	noPackage := &config.Rerun{Task: "e2e", Args: []string{"-run", "{test_re}"}}
	if runs, _ := singleRuns(noPackage, failed); len(runs) != 2 {
		t.Fatal("collapsed same-named failures from different packages")
	}
	got := p.verify(false)
	r := NewRunner(p.root, p.cfg, &strings.Builder{}, &strings.Builder{})
	defer r.Close()
	if _, err := r.rerunPlan(t.Context(), "e2e", "X"); err == nil {
		t.Fatal("accepted ambiguous selection")
	}
	for _, pkg := range []string{"projectA", "projectA/sub"} {
		selector := pkg + "::X"
		plan, err := r.rerunPlan(t.Context(), "e2e", selector)
		if !strings.Contains(got, "graft e2e --rerun "+selector) || err != nil || len(plan) != 1 || plan[0].args[2] != pkg {
			t.Errorf("%s: %v %v\n%s", selector, plan, err, got)
		}
	}
}

func TestRerunRefusal(t *testing.T) {
	outsideHeavyWork(t)
	p := newRecordProject(t, webRerun)
	p.record("e2e", time.Minute, stats.ResultFail, nil, taskcache.Test{"playwright", "login.spec.js", "Login › accepts a code"})
	r := NewRunner(p.root, p.cfg, &strings.Builder{}, &strings.Builder{})
	defer r.Close()
	const command = "graft e2e --heavy --rerun 'Login accepts a code'"
	check := func() {
		t.Helper()
		if err := r.Rerun(t.Context(), "e2e", "Login accepts a code"); err == nil || !strings.Contains(err.Error(), command) {
			t.Fatalf("expected rerun advice, got %v", err)
		}
	}
	p.cfg.Tasks["e2e"].Deps = []string{"web-unit"}
	p.cfg.Tasks["web-unit"].Heavy = true
	check()
	p.cfg.Tasks["e2e"].Deps = nil
	r.HeavyHistoryPath, r.HeavyHistoryKeyPrefix, r.LightLimit = t.TempDir()+"/stats.jsonl", "projectA", time.Second
	for i := range 5 {
		if err := stats.AppendHeavySample(r.HeavyHistoryPath, "task", "projectA\x00e2e", stats.HeavySample{Time: time.Now().Add(-time.Duration(i+1) * time.Minute), OwnS: 10}); err != nil {
			t.Fatal(err)
		}
	}
	check()
}

func TestRerunPlaywrightTagsAndPath(t *testing.T) {
	for _, tc := range []struct{ file, title, tags string }{
		{"login.spec.js", "accepts a code", " @fast"},
		{"login(1).spec.js", "accepts a code", ""},
		{"auth/[v2]+(1).spec.js", "accepts (a+b) [2] $5? @fast", " @fast @retry"},
	} {
		x := taskcache.Test{"playwright", tc.file, "[browser] Login › Recovery v2.0 › " + tc.title}
		spec := &config.Rerun{Args: []string{"{package}", "--grep", "{test_re}"}}
		runs, _ := singleRuns(spec, []taskcache.Test{x})
		args := runs[0].args
		t.Logf("Playwright %q --grep %q", args[0], args[2])
		if args[0] != regexp.QuoteMeta(tc.file) {
			t.Fatalf("unescaped file filter: %q", args[0])
		}
		re := regexp.MustCompile(args[2])
		title := "browser " + tc.file + " Login Recovery v2.0 " + tc.title
		if !re.MatchString(title+tc.tags) || re.MatchString(title+" twice"+tc.tags) || re.MatchString(strings.Replace(title, "v2.0", "v2X0", 1)+tc.tags) {
			t.Fatal(args)
		}
	}
}
