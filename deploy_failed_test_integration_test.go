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
		cfg := strings.Replace(deployConfig(state, q), "deploy:\n", `verify: {full: [unit]}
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
	single, whole := ": run graft unit --rerun works\n", "unit: run graft unit\n"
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
	if code == 0 || !strings.Contains(out, "works, not passed since: run graft unit\n") || strings.Contains(out, "--rerun") {
		t.Fatalf("deploy check should name the task, code %d:\n%s", code, out)
	}
	d.mustGraft("unit")
	d.mustGraft("deploy", "check", "test")
}

// A test the fix removed or skips cannot pass: the whole task settles it.
func TestDeployGoesOnOnceTheTaskPassedWithoutTheFailedTest(t *testing.T) {
	t.Parallel()
	for name, report := range map[string]string{
		"removed": strings.ReplaceAll(fullPassReport, "works", "other"),
		"skipped": strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(fullSkipReport, "works", "third"), "other platform", "works"), "third", "other"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newFailedTestFixture(t, jestRerun)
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
			d.write("next.txt", "")
			setVerifyDeployReport(d, report)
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
