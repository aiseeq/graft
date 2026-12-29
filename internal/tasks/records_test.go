package tasks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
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

type recordProject struct {
	t    *testing.T
	root string
	cfg  *config.Config
}

func newRecordProject(t *testing.T, body string) *recordProject {
	t.Helper()
	root := filepath.Join(t.TempDir(), "projectA")
	gittest.Init(t, root)
	cfg, err := config.Parse([]byte("schema: 1\nversion: {mode: file, file: VERSION}\n" + body))
	if err != nil {
		t.Fatal(err)
	}
	p := &recordProject{t, root, cfg}
	p.write("VERSION", "1.0.0\n")
	p.write("common/id", root)
	return p
}

func (p *recordProject) write(name, data string) {
	p.t.Helper()
	path := filepath.Join(p.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func (p *recordProject) run(name string, hit bool, configure func(*Runner)) string {
	p.t.Helper()
	var out bytes.Buffer
	r := NewRunner(p.root, p.cfg, &out, &out)
	r.GraftVersion = "1.0.0"
	if configure != nil {
		configure(r)
	}
	if err := r.Run(p.t.Context(), name, nil); err != nil {
		p.t.Fatalf("%s: %v\n%s", name, err, out.String())
	}
	if err := r.Close(); err != nil {
		p.t.Fatal(err)
	}
	if strings.Contains(out.String(), "passed on this tree") != hit {
		p.t.Fatalf("%s: want hit=%t, got %s", name, hit, out.String())
	}
	return out.String()
}

func (p *recordProject) records(name string) []taskcache.Entry {
	p.t.Helper()
	dir, err := taskcache.Dir()
	if err != nil {
		p.t.Fatal(err)
	}
	runs, err := taskcache.Runs(dir, name, "", 0)
	if err != nil {
		p.t.Fatal(err)
	}
	return slices.DeleteFunc(runs, func(e taskcache.Entry) bool { return e.Project != p.root })
}

func (p *recordProject) verify(full bool) string {
	p.t.Helper()
	var out bytes.Buffer
	r := NewRunner(p.root, p.cfg, &out, &out)
	r.GraftVersion = "1.0.0"
	if err := errors.Join(r.Verify(p.t.Context(), full), r.Close()); err != nil {
		p.t.Fatal(err)
	}
	return out.String()
}

const unitConfig = `verify:
  full: [unit, web, system]
  all: ['common/**']
  none: ['docs/**', 'common/**']
tasks:
  unit:
    cache: {paths: ['api/**']}
    run: [[true]]
  web:
    cache: {paths: ['web/**']}
    run: [[true]]
  system:
    run: [[true]]
  plain:
    cache: tree
    run: [[true]]
`

func TestRecordVersionAndGate(t *testing.T) {
	// A run record is of the content alone, whatever of the gate the task names.
	p := newRecordProject(t, strings.Replace(unitConfig, "run: [[true]]", `run: [{sh: 'true "$GRAFT_GATE_BASE" "$GRAFT_COMMIT_MESSAGE_FILE"'}]`, 1))
	p.run("unit", false, nil)
	newer := func(r *Runner) { r.GraftVersion = "2.0.0" }
	p.run("unit", true, newer)
	p.run("plain", false, nil)
	p.run("plain", true, newer)
	p.run("unit", true, func(r *Runner) { r.GateBase = "PROJ-123"; r.Extra = map[string]string{MessageFileEnv: "message"} })
	p.write("VERSION", "2.0.0\n")
	p.run("unit", true, nil)
	if rows := p.records("unit"); len(rows) != 1 || !rows[0].Dirty || rows[0].Content == "" {
		t.Fatalf("cache hits added runs or missing content: %+v", rows)
	}
	p.cfg.Verify.Subsets = []string{"plain"}
	p.run("unit", false, nil)
}

func TestRecordPaths(t *testing.T) {
	p := newRecordProject(t, unitConfig)
	for _, change := range []struct {
		path      string
		unit, web bool
	}{
		{"", false, false}, {"api/file", false, true}, {"web/file", true, false},
		{"docs/file", true, true}, {"common/file", false, false}, {"unclaimed/new", false, false},
	} {
		if change.path != "" {
			p.write(change.path, "change")
		}
		p.run("unit", change.unit, nil)
		p.run("web", change.web, nil)
		p.run("system", false, nil)
	}
	rows := p.records("system")
	if len(rows) != 6 {
		t.Fatalf("uncached task runs: %d", len(rows))
	}
	for i := 1; i < len(rows); i++ {
		// Newest first: the third row is of docs/file, which verify.none names.
		if reused := rows[i].Key == rows[i-1].Key; reused != (i == 3) {
			t.Errorf("whole tree task: key reused at %d: %v", i, reused)
		}
	}
}

func TestRecordSkipFalse(t *testing.T) {
	p := newRecordProject(t, strings.Replace(unitConfig, "paths: ['api/**']", "paths: ['api/**'], skip: false", 1))
	p.run("unit", false, nil)
	p.run("unit", false, nil)
	rows := p.records("unit")
	if len(rows) != 2 || rows[0].Key != rows[1].Key || rows[0].Result != "pass" {
		t.Fatalf("expected two passes on the same key: %+v", rows)
	}
	r := NewRunner(p.root, p.cfg, &bytes.Buffer{}, &bytes.Buffer{})
	defer r.Close()
	if hit, err := r.cacheProbe(t.Context(), "unit", nil, p.cfg.Tasks["unit"]); err != nil || hit {
		t.Errorf("admission probe: %t, %v", hit, err)
	}
}

func TestRecordStackChecks(t *testing.T) {
	for _, tc := range []struct {
		what, label, step, want string
		fail                    bool
	}{
		{"wrong tree", "Z", "echo debug", "this run will not count", false},
		{"id changed", "Y", "echo Y2 > .git/stack", "stack changed during the run; not recorded", false},
		{"final check", "Y", "touch .git/invalid; exit 1", "stack changed during the run; not recorded", true},
		{"stable", "Y", "true", "", false},
	} {
		t.Run(tc.what, func(t *testing.T) {
			p := newRecordProject(t, fmt.Sprintf(`verify:
  full: [e2e]
  stack:
    tasks: [e2e]
    build: [stack-up]
    check: [sh, -c, 'test ! -f .git/invalid && grep -q ^Y .git/stack']
    id: [cat, .git/stack]
tasks:
  stack-up: {run: [[true]]}
  e2e:
    cache: {skip: false}
    run: [{sh: %q}]
`, tc.step))
			p.write(".git/stack", tc.label)
			var out bytes.Buffer
			r := NewRunner(p.root, p.cfg, &out, &out)
			defer r.Close()
			err := r.Run(t.Context(), "e2e", nil)
			if (err != nil) != tc.fail || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("error=%v, output=%s", err, out.String())
			}
			if tc.label == "Z" && (!strings.Contains(out.String(), "graft stack-up") || !strings.Contains(out.String(), "debug\n")) {
				t.Fatalf("missing debug run or rebuild hint: %s", out.String())
			}
			rows := p.records("e2e")
			if tc.want != "" {
				if len(rows) != 0 {
					t.Errorf("recorded invalid stack: %+v", rows)
				}
				return
			}
			if len(rows) != 1 || rows[0].Stack != "Y" || rows[0].Result != "pass" {
				t.Fatalf("stack pass: %+v", rows)
			}
			p.write(".git/stack", "Y2")
			p.run("e2e", false, nil)
			if p.records("e2e")[0].Key == rows[0].Key {
				t.Fatal("stack label did not enter key")
			}
		})
	}
}

func TestRecordReports(t *testing.T) {
	c := checkRun{packages: map[[2]string]bool{}}
	for _, runner := range []string{"go", "jest", "playwright"} {
		c.report(runner, []stats.PackageRun{{Package: "projectA", Tests: []stats.TestResult{
			{Name: "bad", Result: "fail"}, {Name: "retry", Result: "flaky"}, {Name: "ok", Result: "pass"}, {Name: "pending", Result: "skip"},
		}}})
	}
	if c.Tests != 9 || c.SkipCount != 3 || c.Packages != 3 || len(c.Failed) != 3 || len(c.Flaky) != 3 || c.Flaky[2] != (taskcache.Test{"playwright", "projectA", "retry"}) || c.Failed[0] != (taskcache.Test{"go", "projectA", "bad"}) {
		t.Fatalf("bad report: %+v", c.Record)
	}
}

// A test that passed with each of its subtests skipped counts for its own rerun
// alone: a whole run of nothing but such tests has no coverage.
func TestRecordOfATestWithSkippedSubtests(t *testing.T) {
	for _, rerun := range []bool{false, true} {
		c := checkRun{packages: map[[2]string]bool{}, rerun: rerun}
		c.report("go", []stats.PackageRun{{Package: "projectA", Tests: []stats.TestResult{
			{Name: "TestX/a", Result: stats.ResultSkip}, {Name: "TestX", Result: stats.ResultPass, SubtestsSkipped: true},
		}}})
		if passed := slices.Contains(c.Passed, taskcache.Test{"go", "projectA", "TestX"}); passed != rerun || (c.Tests == 1) != rerun || c.SkipCount != 1 {
			t.Errorf("rerun %t: %+v", rerun, c.Record)
		}
	}
}

func TestRecordFullCoverage(t *testing.T) {
	p := newRecordProject(t, `verify: {full: [unit]}
tasks:
  unit: {tests: go, run: [[true]]}
`)
	p.write("go.mod", "module projectA\n")
	p.write("api/api_test.go", "package api\nfunc TestA() {}\nfunc TestB() {}\nfunc TestC() {}\nfunc TestD() {}\nfunc TestE() {}\n")
	r := NewRunner(p.root, p.cfg, &bytes.Buffer{}, &bytes.Buffer{})
	defer r.Close()
	baseline := []taskcache.Entry{}
	check := func(tests int, want bool) taskcache.Entry {
		t.Helper()
		tree, err := r.content()
		if err != nil {
			t.Fatal(err)
		}
		c := checkRun{Record: taskcache.Record{Result: stats.ResultPass}, packages: map[[2]string]bool{}}
		pkg := stats.PackageRun{Package: "projectA/api"}
		for _, name := range []string{"TestA", "TestB", "TestC", "TestD", "TestE"}[:tests] {
			pkg.Tests = append(pkg.Tests, stats.TestResult{Name: name, Result: stats.ResultPass})
		}
		c.report("go", []stats.PackageRun{pkg})
		if got := r.fullRun("unit", &c, tree, baseline); got != want {
			t.Fatalf("%d tests: full=%t, want %t", tests, got, want)
		}
		return taskcache.Entry{Record: &c.Record}
	}
	baseline = append(baseline, check(5, true))
	check(4, true)
	check(3, false)
	p.write("api/api_test.go", "package api\nfunc TestA() {}\nfunc TestB() {}\nfunc TestC() {}\n")
	check(3, true)
	baseline[0].Packages = 2
	check(3, false)
}

func TestRecordCachedTestsWithoutVerify(t *testing.T) {
	p := newRecordProject(t, `tasks:
  unit:
    tests: go
    cache: tree
    run: [[cat, events]]
`)
	p.write("events", `{"Action":"pass","Package":"projectA","Test":"TestOne"}
{"Action":"pass","Package":"projectA"}
`)
	p.run("unit", false, nil)
	p.run("unit", true, nil)
	p.run("unit", true, func(r *Runner) { r.GraftVersion = "2.0.0" })
	if rows := p.records("unit"); len(rows) != 1 || rows[0].Tests != 1 {
		t.Fatalf("a pass on this tree ran again, reports: %+v", rows)
	}
}

type stackQueueLog struct {
	task   string
	events chan<- string
}

func (l stackQueueLog) Write(b []byte) (int, error) {
	if strings.HasPrefix(string(b), "graft: waiting") {
		l.events <- l.task + " waiting"
	}
	return len(b), nil
}

func TestRecordStackQueue(t *testing.T) {
	p := newRecordProject(t, `verify:
  full: [early, late]
  stack:
    check: [true]
    id: [cat, .git/label]
    tasks: [early, late]
    build: [stack-up]
tasks:
  early: {run: [[true]]}
  late: {cache: tree, run: [[true]]}
  stack-up:
    run: [{sh: 'echo Y2 > .git/label'}]
`)
	p.write(".git/label", "Y")
	p.run("late", false, nil)
	p.run("late", true, nil)
	events := make(chan string, 16)
	ctx := t.Context()
	release := make(chan struct{})
	start := func(task string) {
		r := NewRunner(p.root, p.cfg, &bytes.Buffer{}, stackQueueLog{task, events})
		r.stepStarted = func() {
			events <- task + " running"
			if task == "early" {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		}
		go func() {
			err := errors.Join(r.Run(ctx, task, nil), r.Close())
			if err != nil {
				events <- err.Error()
				return
			}
			events <- task + " done"
		}()
	}
	expect := func(want string) {
		t.Helper()
		if got := <-events; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	start("early")
	expect("early running")
	start("stack-up")
	expect("stack-up waiting")
	start("late")
	expect("late waiting")
	close(release)
	// Completion notices can race with the next command taking the lock.
	var order []string
	for done := 0; done < 3; {
		event := <-events
		switch {
		case strings.HasSuffix(event, " done"):
			done++
		case strings.HasSuffix(event, " running"):
			order = append(order, event)
		case !strings.HasSuffix(event, " waiting"):
			t.Fatal(event)
		}
	}
	if !slices.Equal(order, []string{"stack-up running", "late running"}) {
		t.Fatalf("order: %v", order)
	}
	rows := p.records("late")
	if len(rows) != 2 || rows[0].Stack != "Y2" || rows[1].Stack != "Y" {
		t.Fatalf("late task saw wrong stack: %+v", rows)
	}
}

func TestRecordVerifyCommandsRespectAdmission(t *testing.T) {
	p := newRecordProject(t, `verify: {full: [unit, suite]}
tasks:
  unit: {run: [[true]]}
  suite: {deps: [build], run: [[true]]}
  build: {heavy: true, cache: {skip: false}, run: [[true]]}
`)
	var out bytes.Buffer
	r := NewRunner(p.root, p.cfg, &out, &out)
	defer r.Close()
	r.HeavyHistoryPath = filepath.Join(t.TempDir(), "stats.jsonl")
	r.HeavyHistoryKeyPrefix = "projectA"
	r.LightLimit = 10 * time.Second
	for i := range 5 {
		sample := stats.HeavySample{Time: time.Now().Add(-time.Duration(i+1) * time.Minute), OwnS: 15}
		if err := stats.AppendHeavySample(r.HeavyHistoryPath, "task", "projectA\x00unit", sample); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Verify(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	for _, task := range []string{"unit", "suite"} {
		if !strings.Contains(out.String(), "graft "+task+" --heavy --no-cache") {
			t.Errorf("missing explicit command for %s: %s", task, out.String())
		}
	}
}

func goReportProject(t *testing.T) *recordProject {
	t.Helper()
	return newRecordProject(t, `verify: {full: [unit]}
tasks:
  unit:
    tests: go
    cache: tree
    run: [[cat, .git/events]]
`)
}

func TestReviewFirstRunNoTests(t *testing.T) {
	p := goReportProject(t)
	p.write(".git/events", `{"Action":"skip","Package":"projectA","Test":"TestNeedsDB"}
{"Action":"pass","Package":"projectA"}
`)
	p.run("unit", false, nil)
	e := p.records("unit")[0]
	if e.Packages != 1 || e.Tests != 0 || e.SkipCount != 1 || e.Full {
		t.Fatalf("packages=%d tests=%d skipped=%d full=%t", e.Packages, e.Tests, e.SkipCount, e.Full)
	}
}

func goTestProject(t *testing.T, flags string) *recordProject {
	t.Helper()
	p := newRecordProject(t, fmt.Sprintf(`verify: {full: [unit]}
tasks:
  unit:
    tests: go
    cache: tree
    run: ['go test -json %s .']
`, flags))
	p.write("go.mod", "module projectA\n\ngo 1.23\n")
	// Give each fixture its own test binary, even across repeated test runs.
	p.write("unit_test.go", fmt.Sprintf(`package projectA

import "testing"

func TestOne(t *testing.T) { t.Log(%q) }
func TestTwo(t *testing.T) { t.Skip("offline") }
`, p.root))
	return p
}

func TestFirstRunGoSelection(t *testing.T) {
	for _, tc := range []struct {
		env, flags string
		tests      int
	}{
		{"-run=TestMissing", "", 0},
		{"-run=TestOne", "", 1},
		{"-skip=TestTwo", "", 1},
		{"-short", "", 1},
		{"", "-run TestOne", 1},
		{"", "-test.skip=TestTwo", 1},
	} {
		t.Run(tc.env+tc.flags, func(t *testing.T) {
			t.Setenv("GOFLAGS", "-mod=readonly "+tc.env)
			p := goTestProject(t, tc.flags)
			p.run("unit", false, nil)
			e := p.records("unit")[0]
			if e.Tests != tc.tests || e.Full {
				t.Fatalf("tests=%d full=%t", e.Tests, e.Full)
			}
		})
	}
}

func TestFilteredAfterBaseline(t *testing.T) {
	t.Setenv("GOFLAGS", "-mod=readonly")
	p := goTestProject(t, "")
	noCache := func(r *Runner) { r.NoCache = true }
	p.run("unit", false, noCache)
	base := p.records("unit")[0]
	if !base.Full || base.Tests != 1 {
		t.Fatalf("baseline: %+v", base.Record)
	}
	for _, flag := range []string{"-run=TestOne", "-skip=TestTwo"} {
		t.Setenv("GOFLAGS", "-mod=readonly "+flag)
		p.run("unit", false, noCache)
		row := p.records("unit")[0]
		if row.Full || row.Tests != base.Tests || row.Packages != base.Packages {
			t.Fatalf("%s: full=%t tests=%d packages=%d", flag, row.Full, row.Tests, row.Packages)
		}
		if got := p.verify(true); !strings.Contains(got, "unit: pass (partial)") {
			t.Fatalf("%s: %s", flag, got)
		}
	}
}

func TestVerifyNamesTheInputOfAnUnmatchedPass(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	t.Setenv("GOFLAGS", "")
	oldInput, hadInput := os.LookupEnv("GRAFT_TEST_INPUT")
	t.Cleanup(func() {
		if hadInput {
			_ = os.Setenv("GRAFT_TEST_INPUT", oldInput)
		} else {
			_ = os.Unsetenv("GRAFT_TEST_INPUT")
		}
	})
	if err := os.Unsetenv("GRAFT_TEST_INPUT"); err != nil {
		t.Fatal(err)
	}
	p := newRecordProject(t, `verify: {full: [unit]}
tasks:
  unit:
    tests: go
    cache: {paths: [go.mod, unit_test.go], env: [GRAFT_TEST_INPUT]}
    run: [[go, test, -json, .]]
`)
	p.write("go.mod", "module projectA\n\ngo 1.23\n")
	p.write("unit_test.go", `package projectA
import "testing"
func TestOne(t *testing.T) {}
func TestTwo(t *testing.T) {}
`)
	if _, set := os.LookupEnv("GRAFT_TEST_INPUT"); set {
		t.Fatal("test input unexpectedly set")
	}
	p.run("unit", false, nil)
	entry := p.records("unit")[0]
	if !entry.Full {
		t.Fatal("the run was not full")
	}
	if len(entry.Inputs["$GRAFT_TEST_INPUT"]) != 12 {
		t.Fatalf("input fingerprint = %v", entry.Inputs)
	}
	files, err := os.ReadDir(mustTaskCacheDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if !strings.HasPrefix(file.Name(), "run-") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(mustTaskCacheDir(t), file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "secret-value") {
			t.Fatalf("cache entry exposes input value: %s", data)
		}
	}
	t.Setenv("GRAFT_TEST_INPUT", "secret-value")
	got := p.verify(true)
	if !strings.Contains(got, "$GRAFT_TEST_INPUT") || strings.Contains(got, "secret-value") {
		t.Fatalf("verify output = %q", got)
	}
	r := NewRunner(p.root, p.cfg, &bytes.Buffer{}, &bytes.Buffer{})
	missing, err := r.FullMissing(t.Context())
	if closeErr := r.Close(); err != nil || closeErr != nil || !strings.Contains(strings.Join(missing, "\n"), "$GRAFT_TEST_INPUT") {
		t.Fatalf("full refusal = %v, err %v, close %v", missing, err, closeErr)
	}
	if err := os.Unsetenv("GRAFT_TEST_INPUT"); err != nil {
		t.Fatal(err)
	}
	if got := p.verify(true); !strings.Contains(got, "unit: pass") {
		t.Fatalf("original input did not pass: %s", got)
	}
}

func mustTaskCacheDir(t *testing.T) string {
	t.Helper()
	dir, err := taskcache.Dir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestVerifyNamesNoRunOfAnotherTree(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	p := newRecordProject(t, `verify: {full: [unit]}
tasks:
  unit: {cache: {env: [GRAFT_TEST_INPUT]}, run: [[true]]}
`)
	t.Setenv("GRAFT_TEST_INPUT", "current")
	r := NewRunner(p.root, p.cfg, &bytes.Buffer{}, &bytes.Buffer{})
	defer r.Close()
	tree, err := r.content()
	if err != nil {
		t.Fatal(err)
	}
	key, err := r.cacheKeyOn(t.Context(), "unit", nil, tree, "")
	if err != nil {
		t.Fatal(err)
	}
	whole, err := r.wholeTree(tree)
	if err != nil {
		t.Fatal(err)
	}
	dir := mustTaskCacheDir(t)
	for i, tc := range []struct {
		content string
		full    bool
		args    []string
		result  string
		flaky   []taskcache.Test
	}{
		{content: whole + "other", full: true, result: stats.ResultPass},
		{content: whole, result: stats.ResultPass},
		{content: whole, full: true, args: []string{"-run=TestOne"}, result: stats.ResultPass},
		{content: whole, full: true, result: stats.ResultFail},
		{content: whole, full: true, result: stats.ResultPass, flaky: []taskcache.Test{{"projectA", "TestOne"}}},
	} {
		parts := make(map[string]string, len(key.parts))
		for part, sum := range key.parts {
			parts[part] = sum
		}
		parts["definition"] = fmt.Sprintf("different-%d", i)
		e := taskcache.Entry{Project: r.project(), Task: "unit", Time: time.Now().Add(time.Duration(i) * time.Second), Parts: parts,
			Record: &taskcache.Record{Repo: r.recordRepo(), Key: fmt.Sprintf("foreign-%d", i), Content: tc.content, Full: tc.full, Args: tc.args, Result: tc.result, Flaky: tc.flaky}}
		if err := taskcache.Store(dir, e.Record.Key, e); err != nil {
			t.Fatal(err)
		}
	}
	if got := p.verify(true); !strings.Contains(got, "unit: no pass on this tree") || strings.Contains(got, "another task definition") {
		t.Fatalf("verify output = %q", got)
	}
}

// A task that failed on this tree says so, not that it has no pass.
func TestVerifyShowsAFailureWithoutTheUnmatchedPass(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	p := newRecordProject(t, `verify: {full: [unit]}
tasks:
  unit: {cache: {env: [GRAFT_TEST_INPUT]}, run: [[sh, -c, 'test -z "$GRAFT_TEST_INPUT"']]}
`)
	t.Setenv("GRAFT_TEST_INPUT", "")
	p.run("unit", false, nil)
	t.Setenv("GRAFT_TEST_INPUT", "x")
	if got := p.verify(true); !strings.Contains(got, "unit: no pass on this tree: the full run of ") || !strings.Contains(got, "another $GRAFT_TEST_INPUT") {
		t.Fatalf("before the failure: %s", got)
	}
	var out bytes.Buffer
	r := NewRunner(p.root, p.cfg, &out, &out)
	r.GraftVersion = "1.0.0"
	if err := r.Run(t.Context(), "unit", nil); err == nil {
		t.Fatal("the task passed")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if got := p.verify(true); !strings.Contains(got, "unit: fail at ") || strings.Contains(got, "no pass on this tree") {
		t.Fatalf("after the failure: %s", got)
	}
}

func TestVerifyReadsRecordsWithoutInputs(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	p := newRecordProject(t, `verify: {full: [unit]}
tasks:
  unit: {cache: {env: [GRAFT_TEST_INPUT]}, run: [[true]]}
`)
	t.Setenv("GRAFT_TEST_INPUT", "new")
	r := NewRunner(p.root, p.cfg, &bytes.Buffer{}, &bytes.Buffer{})
	defer r.Close()
	tree, err := r.content()
	if err != nil {
		t.Fatal(err)
	}
	key, err := r.cacheKeyOn(t.Context(), "unit", nil, tree, "")
	if err != nil {
		t.Fatal(err)
	}
	whole, err := r.wholeTree(tree)
	if err != nil {
		t.Fatal(err)
	}
	e := taskcache.Entry{Project: r.project(), Task: "unit", Time: time.Now(), Parts: key.parts,
		Record: &taskcache.Record{Repo: r.recordRepo(), Key: key.id, Content: whole, Full: true, Result: stats.ResultPass}}
	if err := taskcache.Store(mustTaskCacheDir(t), key.id, e); err != nil {
		t.Fatal(err)
	}
	if got := p.verify(true); !strings.Contains(got, "unit: pass") {
		t.Fatalf("old record did not count: %s", got)
	}
	key, err = r.cacheKeyOn(t.Context(), "unit", nil, tree, "")
	if err != nil {
		t.Fatal(err)
	}
	key.id = "different-key"
	key.parts["inputs"] = "different"
	why, err := r.otherInputsPass(mustTaskCacheDir(t), "unit", key, whole)
	if err != nil || !strings.Contains(why, "another set of inputs") {
		t.Fatalf("old record explanation = %q, err %v", why, err)
	}
}

func TestReviewSkippedGoSubtests(t *testing.T) {
	p := goReportProject(t)
	run := func(n int) *taskcache.Record {
		t.Helper()
		var events strings.Builder
		for i := range 10 {
			action := "pass"
			if i >= n {
				action = "skip"
			}
			fmt.Fprintf(&events, "{\"Action\":%q,\"Package\":\"projectA\",\"Test\":\"TestTable/%d\"}\n", action, i)
		}
		events.WriteString(`{"Action":"pass","Package":"projectA","Test":"TestTable"}
{"Action":"pass","Package":"projectA"}
`)
		p.write(".git/events", events.String())
		p.run("unit", false, func(r *Runner) { r.NoCache = true })
		return p.records("unit")[0].Record
	}
	base := run(10)
	current := run(1)
	if !base.Full || base.Tests != 10 || current.Full || current.Tests != 1 || current.SkipCount != 9 {
		t.Fatalf("baseline tests=%d full=%t, current tests=%d skipped=%d full=%t", base.Tests, base.Full, current.Tests, current.SkipCount, current.Full)
	}
	if !slices.Equal(current.Passed, []taskcache.Test{{"go", "projectA", "TestTable/0"}}) {
		t.Fatalf("partial pass: %v", current.Passed)
	}
}

func TestReviewGoCacheNoCache(t *testing.T) {
	t.Setenv("GOFLAGS", "-mod=readonly")
	p := goTestProject(t, "")
	noCache := func(r *Runner) { r.NoCache = true }
	if out := p.run("unit", false, noCache); strings.Contains(out, "(cached)") {
		t.Fatalf("first go test reused a package: %s", out)
	}
	out := p.run("unit", false, noCache)
	if !strings.Contains(out, "(cached)") {
		t.Fatalf("go test did not reuse the package: %s", out)
	}
	rows := p.records("unit")
	if len(rows) != 2 {
		t.Fatalf("got %d records", len(rows))
	}
	for i, e := range rows {
		if !e.Full || e.Packages != 1 || e.Tests != 1 || e.SkipCount != 1 {
			t.Fatalf("run %d: full=%t packages=%d tests=%d skipped=%d", 2-i, e.Full, e.Packages, e.Tests, e.SkipCount)
		}
		if e.CachedPackages != 1-i {
			t.Fatalf("run %d: cached packages=%d", 2-i, e.CachedPackages)
		}
	}
	if got := p.verify(false); !strings.Contains(got, "1 from go test cache") {
		t.Fatalf("cached package missing: %s", got)
	}
	p.run("unit", true, nil)
	t.Setenv("GOFLAGS", "-mod=readonly -count=1")
	p.run("unit", false, noCache)
	if e := p.records("unit")[0]; !e.Full || e.Tests != 1 || e.CachedPackages != 0 {
		t.Fatalf("-count=1: %+v", e.Record)
	}
	if got := p.verify(true); !strings.Contains(got, "0 from go test cache") {
		t.Fatalf("fresh run: %s", got)
	}
}

func TestNoCacheFailureReplacesPassForTaskWithoutTests(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "fail")
	p := newRecordProject(t, fmt.Sprintf(`tasks: {ordinary: {cache: tree, run: [[sh, -c, %q]]}}`, "test ! -e "+marker))
	p.run("ordinary", false, nil)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	r := NewRunner(p.root, p.cfg, &output, &output)
	r.GraftVersion = "1.0.0"
	r.NoCache = true
	if err := r.Run(p.t.Context(), "ordinary", nil); err == nil {
		t.Fatal("--no-cache task unexpectedly passed")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	var next bytes.Buffer
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	r = NewRunner(p.root, p.cfg, &next, &next)
	r.GraftVersion = "1.0.0"
	err := r.Run(p.t.Context(), "ordinary", nil)
	_ = r.Close()
	if err != nil || strings.Contains(next.String(), "passed on this tree") || !strings.Contains(next.String(), "sh -c") {
		t.Fatalf("ordinary run reused old pass: err=%v output=%s", err, next.String())
	}
}

func TestGoCachedPackageWithoutReplay(t *testing.T) {
	p := goReportProject(t)
	run := func(events string) *taskcache.Record {
		t.Helper()
		p.write(".git/events", events)
		p.run("unit", false, func(r *Runner) { r.NoCache = true })
		return p.records("unit")[0].Record
	}
	const cached = `{"Action":"output","Package":"projectA/a","Output":"ok  \tprojectA/a\t(cached)\n"}
{"Action":"pass","Package":"projectA/a"}
`
	const other = `{"Action":"pass","Package":"projectA/b","Test":"TestB"}
{"Action":"pass","Package":"projectA/b"}
`
	if e := run(cached); e.Full || e.Tests != 0 {
		t.Fatalf("unknown package: %+v", e)
	}
	const tests = `{"Action":"pass","Package":"projectA/a","Test":"TestA/one"}
{"Action":"pass","Package":"projectA/a","Test":"TestA/two"}
{"Action":"skip","Package":"projectA/a","Test":"TestA/three"}
{"Action":"pass","Package":"projectA/a","Test":"TestA"}
`
	if e := run(tests + cached + other); !e.Full || e.Packages != 2 || e.Tests != 3 || e.SkipCount != 1 {
		t.Fatalf("replayed tests: %+v", e)
	}
	if e := run(cached + other); !e.Full || e.Packages != 2 || e.CachedPackages != 1 || e.Tests != 3 || !slices.Equal(e.Skipped, []taskcache.Test{{"go", "projectA/a", "TestA/three"}}) {
		t.Fatalf("missing replay: %+v", e)
	}
	if e := run(`{"Action":"skip","Package":"projectA/a","Test":"TestA"}
` + cached + other); e.Full || e.Tests != 1 {
		t.Fatalf("actual skips must supersede past passes: %+v", e)
	}
	if e := run(strings.Replace(cached, "(cached)", "(cached) [no tests to run]", 1)); e.Full || e.Tests != 0 {
		t.Fatalf("explicitly empty selection: %+v", e)
	}
}

// The host takes the go test step and refuses the inline task after it: that
// task runs again here, and still reads the skips of the step before.
func TestInlineTaskRerunHereReadsTheReportAgain(t *testing.T) {
	p := newPCFirst(t)
	writeTestFile(t, p.refuseAt, "2")
	writeTestFile(t, filepath.Join(p.root, "report"), `{"Action":"start","Package":"projectA"}
{"Action":"run","Package":"projectA","Test":"TestDB"}
{"Action":"skip","Package":"projectA","Test":"TestDB"}
{"Action":"pass","Package":"projectA"}
`)
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"suite": {Heavy: true, Tests: "go", Run: []config.Step{{Argv: []string{"cat", "report"}, Source: "cat report"}, {Task: "retry", Source: "task retry"}}},
		"retry": {Run: []config.Step{{Argv: []string{"true"}, Source: "true"}, {Argv: []string{"cat", goSkipsPlaceholder}, Source: "skips"}}},
	}}
	var stdout, stderr bytes.Buffer
	if err := p.runner(cfg, &stdout, &stderr).Run(context.Background(), "suite", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if p.admitted != 1 || !strings.Contains(stdout.String(), `{"projectA":["TestDB"]}`) {
		t.Fatalf("admissions=%d, want the skips from a rerun here:\n%s\n%s", p.admitted, stdout.String(), stderr.String())
	}
}

func TestFirstRunWebSelection(t *testing.T) {
	for _, tc := range []struct {
		runner, flag, env, report string
	}{
		{"jest", "--testNamePattern=one", "JEST_ARGS", `{"testResults":[{"name":%q,"status":"passed","assertionResults":[{"fullName":"one","status":"passed"}]}]}`},
		{"playwright", "--grep=one", "PLAYWRIGHT_ARGS", `{"suites":[{"file":"a.test.js","specs":[{"title":"one","tests":[{"status":"expected"}]}]}]}`},
	} {
		for _, viaEnv := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/env=%t", tc.runner, viaEnv), func(t *testing.T) {
				flag := tc.flag
				if viaEnv {
					t.Setenv(tc.env, flag)
					flag = "--json"
				}
				p := newRecordProject(t, fmt.Sprintf(`verify: {full: [web]}
tasks:
  web:
    tests: %s
    run: [[sh, run.sh, %q]]
`, tc.runner, flag))
				p.write("run.sh", "cp report \"$GRAFT_TEST_REPORT\"\n")
				report := tc.report
				if tc.runner == "jest" {
					report = fmt.Sprintf(report, filepath.Join(p.root, "a.test.js"))
				}
				p.write("report", report)
				p.run("web", false, nil)
				if e := p.records("web")[0]; e.Full || e.Tests != 1 {
					t.Fatalf("filtered first run: %+v", e.Record)
				}
			})
		}
	}
}

func TestVerifyFailedCheckDependency(t *testing.T) {
	for _, tc := range []struct{ name, full, cache string }{
		{"required", "unit, dep", ""},
		{"cached tests", "unit", "cache: tree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRecordProject(t, fmt.Sprintf(`verify: {full: [%s]}
tasks:
  dep:
    %s
    tests: go
    run: [[sh, -c, 'cat .git/events && test ! -f .git/broken']]
  unit: {cache: tree, deps: [dep], run: [[true]]}
`, tc.full, tc.cache))
			events := func(result string) {
				p.write(".git/events", fmt.Sprintf(`{"Action":%q,"Package":"projectA","Test":"TestDependency"}
{"Action":%q,"Package":"projectA"}
`, result, result))
			}
			events("pass")
			p.run("unit", false, nil)
			if tc.cache != "" {
				if got := p.verify(false); strings.Contains(got, "dep:") || strings.Contains(got, "graft dep") {
					t.Fatalf("optional dependency became a required check: %s", got)
				}
			}
			events("fail")
			p.write(".git/broken", "x")
			var out bytes.Buffer
			r := NewRunner(p.root, p.cfg, &out, &out)
			r.NoCache = true
			r.GraftVersion = "1.0.0"
			err := r.Run(t.Context(), "unit", nil)
			if closeErr := r.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if err == nil {
				t.Fatalf("expected dependency failure: %s", out.String())
			}
			if rows := p.records("unit"); len(rows) != 1 || rows[0].Result != stats.ResultPass {
				t.Fatalf("parent did not run again: %+v", rows)
			}
			rows := p.records("dep")
			if len(rows) != 2 || rows[0].Key != rows[1].Key || rows[0].Result != stats.ResultFail || rows[1].Result != stats.ResultPass {
				t.Fatalf("dependency history: %+v", rows)
			}
			for _, full := range []bool{false, true} {
				got := p.verify(full)
				if !strings.Contains(got, "unit: pass") || strings.Count(got, "dep: fail") != 1 || !strings.Contains(got, "failed: go projectA TestDependency") {
					t.Fatalf("verify full=%t: %s", full, got)
				}
			}
		})
	}
}

func TestCountDistinctGoCacheHits(t *testing.T) {
	c := checkRun{packages: map[[2]string]bool{}}
	for _, cached := range []bool{false, true, true} {
		c.report(config.TestsGo, []stats.PackageRun{
			{Package: "projectA/a", Result: stats.ResultPass, Cached: cached, Tests: []stats.TestResult{{Name: "TestOne", Result: stats.ResultPass}}},
			{Package: "projectA/b", Result: stats.ResultPass, Tests: []stats.TestResult{{Name: "TestTwo", Result: stats.ResultPass}}},
		})
	}
	if c.CachedPackages != 1 || c.Packages != 2 {
		t.Fatalf("packages=%d cached=%d", c.Packages, c.CachedPackages)
	}
}
