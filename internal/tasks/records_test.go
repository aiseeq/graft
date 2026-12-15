package tasks

import (
	"bytes"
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

type checkProject struct {
	t    *testing.T
	root string
	cfg  *config.Config
}

func newCheckProject(t *testing.T, body string) *checkProject {
	t.Helper()
	root := filepath.Join(t.TempDir(), "projectA")
	gittest.Run(t, filepath.Dir(root), "init", "-q", root)
	cfg, err := config.Parse([]byte("schema: 1\nversion: {mode: file, file: VERSION}\n" + body))
	if err != nil {
		t.Fatal(err)
	}
	p := &checkProject{t, root, cfg}
	p.write("VERSION", "1.0.0\n")
	p.write("common/id", root)
	return p
}

func (p *checkProject) write(name, data string) {
	p.t.Helper()
	path := filepath.Join(p.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func (p *checkProject) run(name string, hit bool, configure func(*Runner)) string {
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

func (p *checkProject) records(name string) []taskcache.Entry {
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
	p := newCheckProject(t, unitConfig)
	p.run("unit", false, nil)
	newer := func(r *Runner) { r.GraftVersion = "2.0.0" }
	p.run("unit", true, newer)
	p.run("plain", false, nil)
	p.run("plain", false, newer)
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
	p := newCheckProject(t, unitConfig)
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
		if rows[i].Key == rows[i-1].Key {
			t.Errorf("whole tree task reused key at %d", i)
		}
	}
}

func TestRecordSkipFalse(t *testing.T) {
	p := newCheckProject(t, strings.Replace(unitConfig, "paths: ['api/**']", "paths: ['api/**'], skip: false", 1))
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
			p := newCheckProject(t, fmt.Sprintf(`verify:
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

func TestRecordFullCoverage(t *testing.T) {
	p := newCheckProject(t, `verify: {full: [unit]}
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
	p := newCheckProject(t, `tasks:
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
	p.run("unit", false, func(r *Runner) { r.GraftVersion = "2.0.0" })
	if rows := p.records("unit"); len(rows) != 2 || rows[0].Key == rows[1].Key || rows[0].Tests != 1 {
		t.Fatalf("versioned reports: %+v", rows)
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
	p := newCheckProject(t, `verify:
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
	p := newCheckProject(t, `verify: {full: [unit, suite]}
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
