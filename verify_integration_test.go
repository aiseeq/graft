package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/taskcache"
)

func TestVerifyStackDependencyAndStep(t *testing.T) {
	t.Parallel()
	f := tasksRepo(t, `verify:
  full: [e2e, nested]
  subsets: [smoke]
  stack:
    check: [grep, -qx, Y, .git/label]
    id: [cat, .git/label]
    build: [stack-up]
    tasks: [e2e, nested]
tasks:
  stack-up:
    run: [{sh: 'echo Y > .git/label && echo build >> .git/order'}]
  e2e:
    deps: [stack-up]
    run: [{sh: 'grep -qx Y .git/label && echo test >> .git/order'}]
  nested:
    run: [[graft, stack-up]]
  smoke: {tests: go, run: [[true]]}
  missing: {tests: jest, run: [[true]]}
`, nil)
	f.mustGraft("e2e")
	if got := f.read(".git/order"); got != "build\ntest\n" {
		t.Fatalf("stack order: %q", got)
	}
	if got := f.mustGraft("verify"); !strings.Contains(got, "e2e: pass") || !strings.Contains(got, "stack Y") || !strings.Contains(got, "graft nested") {
		t.Fatalf("verify:\n%s", got)
	}
	if got, code := f.graft("", "nested"); code == 0 || !strings.Contains(got, "refused: graft stack-up") || !strings.Contains(got, "dependency") {
		t.Fatalf("nested build: %d\n%s", code, got)
	}
	if got := f.read(".git/order"); got != "build\ntest\n" {
		t.Fatalf("nested build ran: %q", got)
	}
	got := f.mustGraft("check")
	if !strings.Contains(got, "nested runs graft stack-up") || !strings.Contains(got, "missing has tests: jest but is not in verify.full or verify.subsets") || strings.Contains(got, "smoke has tests") {
		t.Fatalf("check:\n%s", got)
	}
}

func TestVerifyRunHistory(t *testing.T) {
	t.Parallel()
	f, journal := statsRepo(t, `verify:
  full: [unit]
  none: ['docs/**']
tasks:
  unit:
    cache: {paths: ['api/**']}
    tests: go
    run: [[sh, run.sh, '{args}']]
`)
	f.write("run.sh", `cat .git/events
test ! -f .git/fail
`)
	f.git("add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-qm", "PROJ-123")
	events := func(result string) {
		f.write(".git/events", `{"Action":"run","Package":"projectA","Test":"TestOne"}
{"Action":"`+result+`","Package":"projectA","Test":"TestOne"}
{"Action":"skip","Package":"projectA","Test":"TestSkipped"}
{"Action":"`+result+`","Package":"projectA"}
`)
	}
	rows := func(n int) []taskcache.Entry {
		t.Helper()
		runs, err := taskcache.Runs(filepath.Join(filepath.Dir(journal), "passed"), "unit", "", 0)
		if err != nil || len(runs) != n {
			t.Fatalf("want %d runs, got %+v, %v", n, runs, err)
		}
		return runs
	}
	events("pass")
	f.mustGraft("unit", "--", "-run", "TestOne")
	if e := rows(1)[0]; e.Full || !slices.Equal(e.Args, []string{"-run", "TestOne"}) || len(e.Passed) != 1 {
		t.Fatalf("partial: %+v", e.Record)
	}
	if out := f.mustGraft("verify"); !strings.Contains(out, "graft unit") {
		t.Fatalf("partial qualified: %s", out)
	}
	f.mustGraft("unit", "--no-cache")
	if out := f.mustGraft("unit"); !strings.Contains(out, "passed on this tree") {
		t.Fatalf("missing hit: %s", out)
	}
	pass := rows(2)[0]
	if pass.Run == "" || pass.Host == "" || pass.Head != f.git("rev-parse", "HEAD") || pass.Dirty || !pass.Full || pass.Tests != 1 || pass.SkipCount != 1 || pass.Packages != 1 {
		t.Fatalf("pass: %+v", pass.Record)
	}
	events("fail")
	f.write(".git/fail", "")
	if got, code := f.graft("", "unit", "--no-cache"); code == 0 {
		t.Fatalf("expected failure: %s", got)
	}
	if out := f.mustGraft("verify"); !strings.Contains(out, "failed: go projectA TestOne") || !strings.Contains(out, "graft unit") {
		t.Fatalf("no failure: %s", out)
	}
	if e := rows(3)[0]; e.Key != pass.Key || e.Result != "fail" || len(e.Failed) != 1 {
		t.Fatalf("failure: %+v", e.Record)
	}
	if err := os.Remove(f.path(".git/fail")); err != nil {
		t.Fatal(err)
	}
	events("pass")
	f.mustGraft("unit")
	rows(4)
	if out := f.mustGraft("verify", "--full"); !strings.Contains(out, "unit failed on this tree before it passed (1 of 3 full runs)") || strings.Contains(out, "graft unit --no-cache") {
		t.Fatalf("retry: %s", out)
	}
	f.write("docs/notes.md", "notes")
	if out := f.mustGraft("verify"); !strings.Contains(out, "unit: pass") {
		t.Fatalf("unaffected: %s", out)
	}
	if out := f.mustGraft("verify", "--full"); !strings.Contains(out, "graft unit --no-cache") {
		t.Fatalf("exact tree: %s", out)
	}
	rows(4)
	f.mustGraft("unit", "--no-cache")
	if e := rows(5)[0]; !e.Dirty || e.Content == pass.Content || e.Key != pass.Key {
		t.Fatalf("whole-tree and area: %+v", e.Record)
	}
}

func TestVerifyFlakyReport(t *testing.T) {
	t.Parallel()
	f := tasksRepo(t, `verify: {full: [web]}
tasks:
  web:
    tests: jest
    run: [{sh: 'cp report "$GRAFT_TEST_REPORT"'}]
`, map[string]string{"report": `{"testResults":[{"name":"projectA.test.js","status":"passed","assertionResults":[{"fullName":"retry","status":"passed","invocations":2}]}]}`})
	f.write("report", strings.Replace(f.read("report"), "projectA.test.js", f.path("projectA.test.js"), 1))
	f.mustGraft("web")
	if out := f.mustGraft("verify", "--full"); !strings.Contains(out, "flaky: jest projectA.test.js retry") || !strings.Contains(out, "graft web --no-cache") {
		t.Fatalf("flaky on exact tree: %s", out)
	}
}
