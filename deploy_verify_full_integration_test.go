package main

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestDeployVerifyFullRequiresRunOnTree(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		cfg = strings.Replace(cfg, "deploy:\n", "verify:\n  full: [unit]\ntasks:\n  unit:\n    run: [true]\n  release-dep:\n    run: ["+helperStep("append", ".git/dep-ran", "ran")+"]\ndeploy:\n", 1)
		cfg = strings.Replace(cfg, "    prod:\n      env: local\n      run: [sh, deploy.sh]\n      requires: test\n      confirm: sudo", "    prod:\n      env: local\n      run: [sh, deploy.sh]\n      deps: [release-dep]\n      verify: full", 1)
		return cfg
	})
	d.write(".git/dep-ran", "")

	check, code := d.graft("", "deploy", "check", "prod")
	if code == 0 || !strings.Contains(check, "unit") || !strings.Contains(check, "graft unit --no-cache") {
		t.Fatalf("deploy check should refuse for missing full run, code %d:\n%s", code, check)
	}
	out, code := d.graft("", "deploy", "prod")
	if code == 0 || !strings.Contains(out, "graft unit --no-cache") {
		t.Errorf("deploy should refuse for missing full run, code %d:\n%s", code, out)
	}
	if d.read(".git/dep-ran") != "" || d.stateExists("prod-run") {
		t.Fatal("deploy ran deps or its script without a full run")
	}

	command := ""
	for line := range strings.SplitSeq(check, "\n") {
		if strings.Contains(line, "graft unit --no-cache") {
			command = strings.TrimPrefix(strings.TrimSpace(line), "unit: run ")
		}
	}
	if command == "" {
		t.Fatalf("could not extract suggested command from refusal:\n%s", check)
	}
	if _, code := d.graft("", strings.Fields(command)[1:]...); code != 0 {
		t.Fatalf("suggested command %q did not pass", command)
	}
	if out := d.mustGraft("deploy", "check", "prod"); !strings.Contains(out, "passes its checks now") {
		t.Fatalf("deploy check after ordinary task run:\n%s", out)
	}
	d.mustGraft("deploy", "prod")
	if d.read(".git/dep-ran") != "ran\n" || !d.stateExists("prod-run") {
		t.Fatal("a verified deploy did not run its deps and script")
	}
}

func TestDeployVerifyFullSuggestsFailedTestBeforeWholeTask(t *testing.T) {
	t.Parallel()
	d := newVerifyDeployFixture(t, "unit", fullFailReport, false, true)
	config := strings.Replace(d.read(".graft.yaml"), "    tests: jest\n", "    tests: jest\n    rerun: {task: unit, args: ['{package}', -t, '{test_re}']}\n", 1)
	d.write(".graft.yaml", config)
	setVerifyDeployReport(d, fullFailReport)
	if _, code := d.graft("", "unit"); code == 0 {
		t.Fatal("red test run passed")
	}

	out, code := deployCheckOutput(d)
	if code == 0 {
		t.Fatalf("deploy check accepted a failed full run:\n%s", out)
	}
	single := "unit: run graft unit --no-cache --rerun works"
	whole := "unit: run graft unit --no-cache\n"
	if singleAt, wholeAt := strings.Index(out, single), strings.Index(out, whole); singleAt < 0 || wholeAt < 0 || singleAt >= wholeAt {
		t.Fatalf("deploy check should suggest the failed test before the whole task, single at %d whole at %d:\n%s", singleAt, wholeAt, out)
	}
}

// The refusal lists what to run in the order graft verify --full does: the
// single tests of every task, then the whole tasks.
func TestDeployVerifyFullListsSingleTestsOfEveryTaskFirst(t *testing.T) {
	t.Parallel()
	d := newVerifyDeployFixture(t, "unit, web, lint", fullFailReport, false, true)
	config := d.read(".graft.yaml")
	for _, task := range []string{"unit", "web"} {
		config = strings.Replace(config, "  "+task+":\n    tests: jest\n", "  "+task+":\n    tests: jest\n    rerun: {task: "+task+", args: ['{package}', -t, '{test_re}']}\n", 1)
	}
	d.write(".graft.yaml", config)
	setVerifyDeployReport(d, fullFailReport)
	for _, task := range []string{"unit", "web"} {
		if _, code := d.graft("", task); code == 0 {
			t.Fatalf("red run of %s passed", task)
		}
	}

	refusal, code := deployCheckOutput(d)
	if code == 0 {
		t.Fatalf("deploy check accepted failed full runs:\n%s", refusal)
	}
	var names, commands []string
	for line := range strings.SplitSeq(refusal, "\n") {
		if name, command, ok := strings.Cut(strings.TrimSpace(line), ": run "); ok {
			names, commands = append(names, name), append(commands, command)
		}
	}
	if got := strings.Join(names, " "); got != "unit web unit web lint" {
		t.Errorf("the refusal names %q, want the single tests first:\n%s", got, refusal)
	}
	report, _ := d.graft("", "verify", "--full")
	var listed []string
	for line := range strings.SplitSeq(report, "\n") {
		if number, command, ok := strings.Cut(strings.TrimSpace(line), ". "); ok && number == strconv.Itoa(len(listed)+1) {
			listed = append(listed, command)
		}
	}
	if !slices.Equal(commands, listed) {
		t.Errorf("the refusal lists\n%q\ngraft verify --full\n%q", commands, listed)
	}
}

const fullPassReport = `{"testResults":[{"name":"projectA.test.js","status":"passed","assertionResults":[{"fullName":"works","status":"passed"}]}]}`
const fullFailReport = `{"testResults":[{"name":"projectA.test.js","status":"failed","assertionResults":[{"fullName":"works","status":"failed"}]}]}`
const fullSkipReport = `{"testResults":[{"name":"projectA.test.js","status":"passed","assertionResults":[{"fullName":"works","status":"passed"},{"fullName":"other platform","status":"skipped"}]}]}`
const fullFlakyReport = `{"testResults":[{"name":"projectA.test.js","status":"passed","assertionResults":[{"fullName":"works","status":"passed","invocations":2}]}]}`

func newVerifyDeployFixture(t *testing.T, full, report string, taskEnv bool, verifyTarget bool) *deployFixture {
	t.Helper()
	return newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		tasks := strings.Split(full, ",")
		var definitions strings.Builder
		for _, task := range tasks {
			task = strings.TrimSpace(task)
			definitions.WriteString("  " + task + ":\n    tests: jest\n")
			if taskEnv {
				definitions.WriteString("    env: {MODE: task-value}\n")
			}
			step := "    run: [{sh: 'cp report \"$GRAFT_TEST_REPORT\"'}, [true, '{args}']]\n"
			if report == fullFailReport {
				step = "    run: [{sh: 'cp report \"$GRAFT_TEST_REPORT\"; exit 1'}, [true, '{args}']]\n"
			}
			definitions.WriteString(step)
		}
		cfg = strings.Replace(cfg, "deploy:\n  remote:", "verify:\n  full: ["+full+"]\ntasks:\n"+definitions.String()+"deploy:\n  remote:", 1)
		cfg = strings.Replace(cfg, "      requires: test\n      confirm: sudo", "", 1)
		if verifyTarget {
			cfg = strings.Replace(cfg, "    prod:\n      env: local\n      run: [sh, deploy.sh]", "    prod:\n      env: local\n      run: [sh, deploy.sh]\n      verify: full", 1)
		} else {
			cfg = strings.Replace(cfg, "verify:\n  full: ["+full+"]\n", "", 1)
		}
		return cfg
	})
}

func setVerifyDeployReport(d *deployFixture, report string) {
	d.write("projectA.test.js", "")
	report = strings.ReplaceAll(report, "projectA.test.js", d.path("projectA.test.js"))
	d.write("report", report)
	d.git("add", "-A")
	d.git("-c", "core.hooksPath=/dev/null", "commit", "-qm", "test: set report")
	d.git("push", "-q")
}

func deployCheckOutput(d *deployFixture) (string, int) {
	return d.graft("", "deploy", "check", "prod")
}

func TestDeployVerifyFullRejectsRedPartialAndChangedTree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		report  string
		partial bool
		change  bool
	}{
		{name: "red", report: fullFailReport},
		{name: "partial", report: fullPassReport, partial: true},
		{name: "changed tree", report: fullPassReport, change: true},
		{name: "flaky", report: fullFlakyReport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newVerifyDeployFixture(t, "unit", tc.report, false, true)
			setVerifyDeployReport(d, tc.report)
			if tc.partial {
				d.mustGraft("unit", "--", "-run", "X")
			} else if tc.report == fullFailReport {
				if _, code := d.graft("", "unit"); code == 0 {
					t.Fatal("red test run passed")
				}
			} else {
				d.mustGraft("unit")
			}
			if tc.change {
				d.write("changed.txt", "new source\n")
				d.git("add", "changed.txt")
				d.git("-c", "core.hooksPath=/dev/null", "commit", "-qm", "fix: changed after tests")
				d.git("push", "-q")
			}
			for _, args := range [][]string{{"deploy", "check", "prod"}, {"deploy", "prod"}} {
				out, code := d.graft("", args...)
				if code == 0 || !strings.Contains(out, "unit") || !strings.Contains(out, "graft unit --no-cache") {
					t.Fatalf("%v should reject %s run, exit %d:\n%s", args, tc.name, code, out)
				}
				if d.stateExists("prod-run") {
					t.Fatalf("%v ran deploy script after rejecting %s run", args, tc.name)
				}
			}
		})
	}
}

func TestDeployVerifyFullOnlyNamesUnpassedTask(t *testing.T) {
	t.Parallel()
	d := newVerifyDeployFixture(t, "unit, lint", fullPassReport, false, true)
	setVerifyDeployReport(d, fullPassReport)
	d.mustGraft("unit")
	out, code := deployCheckOutput(d)
	if code == 0 || !strings.Contains(out, "lint") || !strings.Contains(out, "graft lint --no-cache") || strings.Contains(out, "unit: run") {
		t.Fatalf("only lint should be missing, exit %d:\n%s", code, out)
	}
}

func TestDeployVerifyFullAcceptsSkippedAndTaskEnvironment(t *testing.T) {
	t.Parallel()
	d := newVerifyDeployFixture(t, "unit", fullSkipReport, true, true)
	setVerifyDeployReport(d, fullSkipReport)
	d.mustGraft("unit")
	if out, code := deployCheckOutput(d); code != 0 || !strings.Contains(out, "passes its checks now") {
		t.Fatalf("skipped test or task environment blocked deploy check, exit %d:\n%s", code, out)
	}
	if _, code := d.graft("", "deploy", "prod"); code != 0 || !d.stateExists("prod-run") {
		t.Fatalf("verified deploy failed or did not run its script, exit %d", code)
	}
}

func TestDeployWithoutVerifyFullKeepsBehavior(t *testing.T) {
	t.Parallel()
	d := newVerifyDeployFixture(t, "unit", fullPassReport, false, false)
	setVerifyDeployReport(d, fullPassReport)
	if out, code := deployCheckOutput(d); code != 0 || !strings.Contains(out, "passes its checks now") {
		t.Fatalf("target without verify: exit %d:\n%s", code, out)
	}
}

// The version a commit raises is masked: the full run before the commit
// counts. A file of the task's cache.files outside git does not.
func TestDeployVerifyFullGoesByVersionlessTreeAndCacheFiles(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "deploy:\n", "verify: {full: [unit]}\ntasks:\n  unit: {cache: {files: [.git/input]}, run: [[true]]}\ndeploy:\n", 1)
		return strings.Replace(cfg, "      requires: test\n      confirm: sudo", "      verify: full", 1)
	})
	d.write(".git/input", "Y")
	d.write("projectA", "change before the version bump")
	d.mustGraft("unit")
	d.mustVersionedCommit(d.work, "PROJ-123", false)
	if out := d.mustGraft("deploy", "check", "prod"); !strings.Contains(out, "passes its checks now") {
		t.Fatalf("the full run before the commit is lost:\n%s", out)
	}
	d.write(".git/input", "Z")
	if out, code := d.graft("", "deploy", "check", "prod"); code == 0 || !strings.Contains(out, "graft unit --no-cache") {
		t.Fatalf("a changed input kept the full run, exit %d:\n%s", code, out)
	}
}

// A pass graft could not look up is not a pass that is missing: running the
// task again may record nothing, so the refusal says what stopped the lookup.
func TestDeployVerifyFullNamesWhyAPassWasNotLookedUp(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "deploy:\n", `verify:
  full: [unit, e2e]
  stack:
    check: [grep, -qx, Y, .git/label]
    id: [cat, .git/label]
    build: [stack-up]
    tasks: [e2e]
tasks:
  stack-up: {run: [[true]]}
  unit: {cache: {files: [.git/input]}, run: [[true]]}
  e2e: {run: [[true]]}
deploy:
`, 1)
		return strings.Replace(cfg, "      requires: test\n      confirm: sudo", "      verify: full", 1)
	})
	d.write(".git/input", "Y")
	d.write(".git/label", "Y\n")
	if out, code := deployCheckOutput(d); code == 0 || !strings.Contains(out, "on this tree:\n    unit: run graft unit --no-cache\n    e2e: run graft e2e --no-cache\n") {
		t.Fatalf("passes that are only missing need no more than their commands, exit %d:\n%s", code, out)
	}
	d.mustGraft("unit")
	d.mustGraft("e2e")
	d.mustGraft("deploy", "check", "prod")
	d.write(".git/label", "N\n")
	if err := os.Chmod(d.path(".git/input"), 0); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"deploy", "check", "prod"}, {"deploy", "prod"}} {
		out, code := d.graft("", args...)
		if code == 0 || d.stateExists("prod-run") {
			t.Fatalf("%v passed: exit %d\n%s", args, code, out)
		}
		for _, want := range [][]string{
			{"unit: no pass (", "permission denied"},
			{"e2e: no pass (verify.stack.check ", "rebuild with graft stack-up"},
			{"unit: run graft unit --no-cache"},
			{"e2e: run graft e2e --no-cache"},
		} {
			if !lineWith(out, want...) {
				t.Errorf("%v: no line with %q:\n%s", args, want, out)
			}
		}
	}
}

// One cause of several tasks is told once, with the rest of its lines under it.
// A pass cannot be recorded either while the task's cache key does not come
// out, so the advice to run the task comes after that to fix the key.
func TestDeployVerifyFullTellsOneCauseOnce(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "deploy:\n", `verify:
  full: [unit, e2e, e2e-two]
  stack:
    check: [sh, -c, "echo stack is down >&2; echo start it >&2; exit 1"]
    id: [cat, .git/label]
    build: [stack-up]
    tasks: [e2e, e2e-two]
tasks:
  stack-up: {run: [[true]]}
  unit: {cache: {commands: [[sh, -c, "echo no tool >&2; exit 1"]]}, run: [[true]]}
  e2e: {run: [[true]]}
  e2e-two: {run: [[true]]}
deploy:
`, 1)
		return strings.Replace(cfg, "      requires: test\n      confirm: sudo", "      verify: full", 1)
	})
	out, code := deployCheckOutput(d)
	if want := "on this tree:\n" +
		"    unit: no pass (cache.commands sh -c echo no tool >&2; exit 1: exit status 1: no tool); fix that first, or a run is not recorded\n" +
		"    unit: run graft unit --no-cache\n" +
		"    e2e, e2e-two: no pass (verify.stack.check sh -c echo stack is down >&2; echo start it >&2; exit 1: exit status 1: stack is down\n" +
		"      start it). rebuild with graft stack-up\n" +
		"    e2e: run graft e2e --no-cache\n" +
		"    e2e-two: run graft e2e-two --no-cache\n"; code == 0 || !strings.Contains(out, want) {
		t.Fatalf("exit %d, want\n%s\ngot\n%s", code, want, out)
	}
}

// A deploy takes a run made with a source Git ignores, also in a project whose
// install does not.
func TestDeployVerifyFullTakesRunWithIgnoredSource(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "deploy:\n", "verify: {full: [unit]}\ntasks:\n  unit: {run: [[true]]}\n  install: {verify: full, run: [{install: deploy.sh}]}\ndeploy:\n", 1)
		return strings.Replace(cfg, "      requires: test\n      confirm: sudo", "      verify: full", 1)
	})
	d.write(".git/info/exclude", "ignored.go\n")
	d.write("ignored.go", "package projecta\n")
	d.mustGraft("unit")
	if out := d.mustGraft("deploy", "check", "prod"); !strings.Contains(out, "passes its checks now") {
		t.Fatalf("the deploy does not take the run:\n%s", out)
	}
}
