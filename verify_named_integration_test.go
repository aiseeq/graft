package main

import (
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

	f.write(".git/label", "N")
	verify(false, "e2e", "e2e: ", "verify.stack.check", "rebuild with graft stack-up")

	verify(false, "plain", "plain keeps no passes", "cache")
	verify(false, "absent", "absent")
	verify(false, "--full e2e", "graft verify <task>")
}
