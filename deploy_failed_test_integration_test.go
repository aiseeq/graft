package main

import (
	"strings"
	"testing"
)

// newFailedTestFixture has a target test without verify: full that runs unit in
// its deps. unit fails while the file broken is there.
func newFailedTestFixture(t *testing.T, rerun string) *deployFixture {
	t.Helper()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "deploy:\n", `verify: {full: [unit], none: ['docs/**']}
tasks:
  unit:
    tests: jest
`+rerun+`    run:
      - `+helperStep("append", ".git/unit-ran", "ran")+`
      - {sh: 'cp report "$GRAFT_TEST_REPORT"; test ! -e broken'}
      - [true, '{args}']
deploy:
`, 1)
		return strings.Replace(cfg, "    test:\n      env: local\n", "    test:\n      env: local\n      deps: [unit]\n", 1)
	})
	d.write(".git/unit-ran", "")
	d.write("broken", "")
	setVerifyDeployReport(d, fullFailReport)
	return d
}

const jestRerun = "    rerun: {task: unit, args: ['{package}', -t, '{test_re}']}\n"

func fixFailedTest(d *deployFixture, report string) {
	d.git("rm", "-q", "broken")
	setVerifyDeployReport(d, report)
}

func TestDeployRefusesUntilFailedTestPasses(t *testing.T) {
	t.Parallel()
	d := newFailedTestFixture(t, jestRerun)
	if out, code := d.graft("", "deploy", "test"); code == 0 || !strings.Contains(out, "unit") {
		t.Fatalf("the deploy passed a red dep, code %d:\n%s", code, out)
	}
	if ran := strings.Count(d.read(".git/unit-ran"), "ran"); ran != 1 {
		t.Fatalf("unit ran %d times in the first deploy, want 1", ran)
	}

	fixFailedTest(d, fullPassReport)
	single, whole := ": run graft unit --rerun works\n", "unit: run graft unit --no-cache\n"
	for _, args := range [][]string{{"deploy", "check", "test"}, {"deploy", "test"}} {
		out, code := d.graft("", args...)
		singleAt, wholeAt := strings.Index(out, single), strings.Index(out, whole)
		if code == 0 || singleAt < 0 || wholeAt < singleAt {
			t.Fatalf("%v should refuse and name the failed test before its task, code %d:\n%s", args, code, out)
		}
	}
	if ran := strings.Count(d.read(".git/unit-ran"), "ran"); ran != 1 || d.stateExists("test-run") {
		t.Fatalf("a refused deploy ran its deps (%d runs) or its script", ran)
	}

	d.mustGraft("unit", "--rerun", "works")
	if out := d.mustGraft("deploy", "check", "test"); !strings.Contains(out, "passes its checks now") {
		t.Fatalf("deploy check after the failed test passed:\n%s", out)
	}
	d.mustGraft("deploy", "test")
	if !d.stateExists("test-run") {
		t.Fatal("the deploy did not run its script after the failed test passed")
	}
}

// Without a rerun template the whole task is the shortest way to the answer.
func TestDeployNamesTheTaskOfAFailedTestWithoutRerun(t *testing.T) {
	t.Parallel()
	d := newFailedTestFixture(t, "")
	if _, code := d.graft("", "unit"); code == 0 {
		t.Fatal("red test run passed")
	}
	fixFailedTest(d, fullPassReport)
	out, code := d.graft("", "deploy", "check", "test")
	if code == 0 || !strings.Contains(out, "works, not passed since: run graft unit --no-cache\n") || strings.Contains(out, "--rerun") {
		t.Fatalf("deploy check should name the task, code %d:\n%s", code, out)
	}
	d.mustGraft("unit")
	d.mustGraft("deploy", "check", "test")
}

// A test the fix removed or skips cannot pass: the whole task settles it.
func TestDeployGoesOnOnceTheTaskPassedWithoutTheFailedTest(t *testing.T) {
	t.Parallel()
	removed := strings.ReplaceAll(fullPassReport, "works", "other")
	for name, tc := range map[string]struct{ report, task string }{
		"removed": {removed, jestRerun},
		"skipped": {strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(fullSkipReport, "works", "third"), "other platform", "works"), "third", "other"), jestRerun},
		// Every run of such a task is partial.
		"filter in the step": {removed, "    deps: [picked]\n  picked:\n    tests: jest\n    cache: {paths: [report, broken]}\n    run: [{sh: 'cp report \"$GRAFT_TEST_REPORT\"; test ! -e broken'}, [true, -t, o]]\n  other:\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			report := tc.report
			d := newFailedTestFixture(t, tc.task)
			if _, code := d.graft("", "unit"); code == 0 {
				t.Fatal("red test run passed")
			}
			fixFailedTest(d, report)
			if out, code := d.graft("", "deploy", "check", "test"); code == 0 {
				t.Fatalf("deploy check passed before any run:\n%s", out)
			}
			d.mustGraft("unit")
			if out, code := d.graft("", "deploy", "check", "test"); code != 0 {
				t.Fatalf("deploy check refuses after the whole task passed, code %d:\n%s", code, out)
			}
			setVerifyDeployReport(d, strings.ReplaceAll(report, "other", "another"))
			if out, code := d.graft("", "deploy", "check", "test"); code != 0 {
				t.Fatalf("the settled failure is back on the next commit, code %d:\n%s", code, out)
			}
		})
	}
}

// A pass on an older commit does not settle a failure: what broke the test may
// have come after it.
func TestDeployRefusesAfterAPassOnAnOlderCommit(t *testing.T) {
	t.Parallel()
	d := newFailedTestFixture(t, jestRerun)
	fixFailedTest(d, fullPassReport)
	older := strings.TrimSpace(d.git("rev-parse", "HEAD"))
	d.write("broken", "")
	setVerifyDeployReport(d, fullFailReport)
	branch := strings.TrimSpace(d.git("branch", "--show-current"))
	if _, code := d.graft("", "unit"); code == 0 {
		t.Fatal("red test run passed")
	}
	d.git("checkout", "-q", older)
	d.mustGraft("unit")
	d.git("checkout", "-q", branch)
	if out, code := d.graft("", "deploy", "check", "test"); code == 0 || !strings.Contains(out, "works, not passed since: run graft unit") {
		t.Fatalf("a pass on an older commit settled the failure, code %d:\n%s", code, out)
	}
}

// After a revert the tree is one the task has passed on: a cached task would not
// run, and there is nothing to run for the test.
func TestDeployGoesOnAfterARevertToAGreenTree(t *testing.T) {
	t.Parallel()
	d := newFailedTestFixture(t, "    cache: {paths: [broken, report]}\n")
	fixFailedTest(d, fullPassReport)
	d.mustGraft("unit")
	d.write("broken", "")
	setVerifyDeployReport(d, fullFailReport)
	if _, code := d.graft("", "deploy", "test"); code == 0 {
		t.Fatal("the deploy passed a red dep")
	}
	d.git("-c", "core.hooksPath=/dev/null", "revert", "--no-edit", "HEAD")
	d.write("docs/unrelated.md", "")
	d.git("add", "-A")
	d.git("-c", "core.hooksPath=/dev/null", "commit", "-qm", "docs: unrelated")
	d.git("push", "-q")
	if out, code := d.graft("", "deploy", "check", "test"); code != 0 {
		t.Fatalf("deploy check refuses on a tree the task passed on, code %d:\n%s", code, out)
	}
	// The same tree red again, as a flaky test is: its last run counts.
	d.write("broken", "")
	setVerifyDeployReport(d, fullFailReport)
	if out, code := d.graft("", "deploy", "check", "test"); code == 0 {
		t.Fatalf("deploy check passed the red tree:\n%s", out)
	}
}

// A key that cannot be made hides the passes: the refusal says why.
func TestDeployTellsWhyPassesWereNotLookedUp(t *testing.T) {
	t.Parallel()
	d := newFailedTestFixture(t, "    cache: {commands: [[sh, -c, 'test ! -e .git/no-key']]}\n")
	if _, code := d.graft("", "unit"); code == 0 {
		t.Fatal("red test run passed")
	}
	d.write(".git/no-key", "")
	out, code := d.graft("", "deploy", "check", "test")
	if code == 0 || !strings.Contains(out, "passes on this tree not looked up: ") || !strings.Contains(out, "run graft unit --no-cache\n") {
		t.Fatalf("the refusal hides why no pass was found, code %d:\n%s", code, out)
	}
}
