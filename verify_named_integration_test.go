package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const namedVerifyConfig = `verify:
  full: [e2e]
  subsets: [unit]
  none: ['docs/**', 'api/**']
  stack:
    check: [grep, -qx, Y, .git/label]
    id: [cat, .git/label]
    build: [stack-up]
    tasks: [e2e]
tasks:
  stack-up:
    run: [{sh: 'echo Y > .git/label'}]
  unit:
    cache: {paths: ['api/**']}
    run: [{sh: 'echo unit >> .git/order; test ! -e .git/fail'}]
  smoke:
    cache: {}
    run: [{task: unit}]
  e2e:
    cache: {paths: ['web/**'], skip: false}
    run: [{sh: 'echo e2e >> .git/order'}]
  plain: {run: [['true']]}
  over: {cache: tree, run: [{task: e2e}]}
  outside:
    cache: {files: [.git/ext]}
    run: [{sh: 'test ! -e .git/ext'}]
  comp: {cache: tree, run: [{task: outside}]}
  lib:
    cache: {paths: ['lib/**'], skip: false}
    tests: go
    run: [{sh: 'cat .git/events; test ! -e .git/fail-lib'}]
  app:
    deps: [lib]
    cache: {paths: ['lib/**'], skip: false}
    run: [['true']]
`

// The caller chooses the tasks by what it is about to do; graft only tells
// whether they passed on the inputs they have now.
func TestVerifyNamedTasks(t *testing.T) {
	t.Parallel()
	f := tasksRepo(t, namedVerifyConfig, map[string]string{"api/a": "1", "web/a": "1", "docs/a": "1"})
	verify := func(ok bool, tasks string, want ...string) {
		t.Helper()
		before := f.read(".git/order")
		out, code := f.graft("", append([]string{"verify"}, strings.Fields(tasks)...)...)
		if (code == 0) != ok {
			t.Fatalf("verify %s: exit %d\n%s", tasks, code, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("verify %s: no %q in\n%s", tasks, w, out)
			}
		}
		if got := f.read(".git/order"); got != before {
			t.Errorf("verify %s ran something: %q, then %q", tasks, before, got)
		}
	}
	f.write(".git/order", "")
	f.mustGraft("stack-up")
	verify(false, "unit smoke e2e", "unit: run graft unit", "smoke: run graft smoke", "e2e: run graft e2e")

	f.mustGraft("smoke")
	f.mustGraft("e2e")
	verify(true, "unit smoke e2e", "unit: passed", "smoke: passed", "e2e: passed")

	f.write("docs/a", "2") // no path of unit and e2e; smoke has the whole tree
	verify(true, "unit e2e")
	verify(false, "unit smoke e2e", "unit: passed", "smoke: run graft smoke")

	f.write("api/a", "2")
	verify(false, "unit e2e", "unit: run graft unit", "e2e: passed")
	f.write(".git/fail", "")
	if out, code := f.graft("", "unit"); code == 0 {
		t.Fatalf("unit passed:\n%s", out)
	}
	verify(false, "unit", "unit: run graft unit")

	verify(false, "over", "over starts e2e", "name e2e")
	verify(false, "stack-up", "stack-up keeps no passes")

	// What an inner task reads from outside the tree counts for the outer one.
	f.mustGraft("comp")
	verify(true, "comp")
	f.write(".git/ext", "")
	verify(false, "comp", "comp: run graft comp")

	// The failure of a dep leaves the pass of the task: it did not start.
	events := func(result string) {
		f.write(".git/events", `{"Action":"run","Package":"projectA","Test":"TestOne"}
{"Action":"`+result+`","Package":"projectA","Test":"TestOne"}
{"Action":"`+result+`","Package":"projectA"}
`)
	}
	events("pass")
	f.mustGraft("app")
	verify(true, "app", "app: passed")
	events("fail")
	f.write(".git/fail-lib", "")
	if out, code := f.graft("", "app"); code == 0 {
		t.Fatalf("app passed:\n%s", out)
	}
	verify(false, "app", "TestOne", "graft lib")

	// A failure without a test name, as of a build.
	f.write("lib/a", "2")
	f.write(".git/events", `{"Action":"pass","Package":"projectA"}
`)
	if err := os.Remove(filepath.Join(f.work, ".git/fail-lib")); err != nil {
		t.Fatal(err)
	}
	f.mustGraft("app")
	verify(true, "app")
	f.write(".git/events", `{"Action":"fail","Package":"projectA"}
`)
	f.write(".git/fail-lib", "")
	if out, code := f.graft("", "app"); code == 0 {
		t.Fatalf("app passed:\n%s", out)
	}
	verify(false, "app", "lib: the last run failed; run graft lib")

	f.write(".git/label", "N")
	verify(false, "e2e", "e2e: ", "verify.stack.check", "rebuild with graft stack-up")

	verify(false, "plain", "plain keeps no passes", "cache")
	verify(false, "absent", "absent")
	verify(false, "--full e2e", "graft verify <task>")
}
