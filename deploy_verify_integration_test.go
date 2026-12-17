package main

import (
	"os"
	"strings"
	"testing"
)

func fullDeployRepo(t *testing.T, checks, options string) *fixture {
	t.Helper()
	f := newRepo(t, map[string]string{
		"projectA": t.Name(), // distinguish the trees in the suite's shared cache
		"VERSION":  "1.0.0\n",
		".graft.yaml": `schema: 1
version: {mode: file}
envs: {local: {}}
deploy:
  remote: origin
  targets:
    prod:
      env: local
      verify: full
      run: [sh, -c, 'echo "$GRAFT_DEPLOY_STACK" > .git/shipped']
` + options + checks,
	}, "origin")
	f.mustPlainCommit("PROJ-123")
	f.git("push", "-q", "origin", "HEAD")
	return f
}

func refusedFullDeploy(t *testing.T, f *fixture, check bool, missing ...string) string {
	t.Helper()
	args := []string{"deploy", "prod"}
	if check {
		args = []string{"deploy", "check", "prod"}
	}
	out, code := f.graft("", args...)
	if code != 1 {
		t.Fatalf("%v: want exit 1, got %d\n%s", args, code, out)
	}
	for _, name := range missing {
		if !strings.Contains(out, "graft "+name+" --no-cache") {
			t.Errorf("%v: no command for %s\n%s", args, name, out)
		}
	}
	if _, err := os.Stat(f.path(".git/shipped")); !os.IsNotExist(err) {
		t.Fatalf("deploy script ran or marker unreadable: %v", err)
	}
	return out
}

const fullChecks = `verify:
  full: [unit, web]
  subsets: [smoke]
  none: ['docs/**']
tasks:
  unit:
    cache: {paths: [projectA]}
    run: [[sh, -c, 'echo unit >> .git/runs', '{args}']]
  web:
    cache: {paths: [projectA]}
    run: [[sh, -c, 'echo web >> .git/runs']]
  smoke: {run: [[false]]}
`

func TestDeployVerifyMissing(t *testing.T) {
	f := fullDeployRepo(t, fullChecks, "")
	refusedFullDeploy(t, f, true, "unit", "web")
	if fileExists(f.path(".git/runs")) {
		t.Fatal("deploy check ran a task")
	}
}

func TestDeployVerifyArguments(t *testing.T) {
	f := fullDeployRepo(t, fullChecks, "")
	f.mustGraft("web")
	f.mustGraft("unit", "--", "one")
	if out := refusedFullDeploy(t, f, true, "unit"); strings.Contains(out, "graft web --no-cache") {
		t.Fatalf("asked for a proven task:\n%s", out)
	}
}

func TestDeployVerifyDocsAndCacheHit(t *testing.T) {
	f := fullDeployRepo(t, fullChecks, "")
	for _, name := range []string{"unit", "web"} {
		f.mustGraft(name)
	}
	f.mustGraft("deploy", "check", "prod")
	f.write("docs/guide.md", "projectA")
	f.mustPlainCommit("docs: PROJ-123")
	f.git("push", "-q", "origin", "HEAD")
	refusedFullDeploy(t, f, true, "unit", "web")
	for _, name := range []string{"unit", "web"} {
		if out := f.mustGraft(name); !strings.Contains(out, "passed on this tree") {
			t.Fatalf("%s: expected a cache hit\n%s", name, out)
		}
	}
	refusedFullDeploy(t, f, true, "unit", "web")
	f.mustGraft("unit", "--no-cache")
	f.mustGraft("web", "--no-cache")
	f.mustGraft("deploy", "check", "prod")
	if got := f.read(".git/runs"); got != "unit\nweb\nunit\nweb\n" {
		t.Fatalf("real runs: %q", got)
	}
}

func TestDeployVerifyBeforeDepsAndScript(t *testing.T) {
	f := fullDeployRepo(t, fullChecks+`  prepare: {run: [[touch, .git/prepared]]}
`, "      deps: [prepare]\n")
	refusedFullDeploy(t, f, false, "unit", "web")
	if fileExists(f.path(".git/prepared")) {
		t.Fatal("deploy ran a dependency before verification")
	}
}

func TestDeployVerifyLightDepsOnly(t *testing.T) {
	f := fullDeployRepo(t, `verify: {full: [unit]}
tasks:
  unit: {heavy: true, run: [[sh, -c, 'echo unit >> .git/runs']]}
  slow: {heavy: true, dotenv: [PROJECTA_MISSING], run: [[false]]}
  prepare: {deps: [slow], run: [[sh, -c, 'echo prepare >> .git/runs']]}
`, "      deps: [unit, prepare]\n")
	f.mustGraft("unit", "--no-cache")
	if out := f.mustGraft("deploy", "check", "prod"); !strings.Contains(out, "deps before the script: prepare") {
		t.Fatalf("wrong deploy summary:\n%s", out)
	}
	f.mustGraft("deploy", "prod")
	if got := f.read(".git/runs"); got != "unit\nprepare\n" || !fileExists(f.path(".git/shipped")) {
		t.Fatalf("expected only the light dependency and the script after unit, got %q", got)
	}
}

const fullStackChecks = `verify:
  full: [e2e]
  stack:
    tasks: [e2e]
    id: [cat, .git/local]
    check: [test, -f, .git/current]
tasks:
  e2e: {run: [[true]]}
`

func TestDeployVerifyShippedStack(t *testing.T) {
	f := fullDeployRepo(t, fullStackChecks, "      stack: [cat, .git/image]\n")
	f.write(".git/current", "")
	f.write(".git/local", "Y\n")
	f.mustGraft("e2e")
	f.write(".git/image", "Z\n")
	refusedFullDeploy(t, f, true, "e2e")
	refusedFullDeploy(t, f, false, "e2e")
	f.write(".git/image", "\n")
	refusedFullDeploy(t, f, true, "e2e")
	f.write(".git/local", "Z\n")
	if err := os.Remove(f.path(".git/current")); err != nil {
		t.Fatal(err)
	}
	f.write(".git/image", "Y\n")
	f.mustGraft("deploy", "check", "prod")
	f.mustGraft("deploy", "prod")
	if got := f.read(".git/shipped"); got != "Y\n" {
		t.Fatalf("shipped label: %q", got)
	}
}

func TestDeployVerifyLocalStack(t *testing.T) {
	f := fullDeployRepo(t, fullStackChecks, "")
	f.write(".git/current", "")
	f.write(".git/local", "Y\n")
	f.mustGraft("e2e")
	f.mustGraft("deploy", "check", "prod")
	f.write(".git/local", "Z\n")
	refusedFullDeploy(t, f, true, "e2e")
	f.write(".git/local", "Y\n")
	if err := os.Remove(f.path(".git/current")); err != nil {
		t.Fatal(err)
	}
	refusedFullDeploy(t, f, true, "e2e")
}

func TestDeployVerifyFlaky(t *testing.T) {
	f := fullDeployRepo(t, `verify: {full: [web]}
tasks:
  web:
    tests: jest
    run: [{sh: 'cp .git/report "$GRAFT_TEST_REPORT"'}]
`, "")
	const report = `{"testResults":[{"name":"projectA.test.js","status":"passed","assertionResults":[{"fullName":"retry","status":"passed","invocations":2}]}]}`
	reportPath := strings.Replace(report, "projectA.test.js", f.path("projectA.test.js"), 1)
	f.write(".git/report", reportPath)
	f.mustGraft("web")
	if out := refusedFullDeploy(t, f, true, "web"); !strings.Contains(out, "flaky") {
		t.Fatalf("flaky test not reported:\n%s", out)
	}
	f.write(".git/report", strings.Replace(reportPath, "invocations\":2", "invocations\":1", 1))
	f.mustGraft("web", "--no-cache")
	if out := f.mustGraft("deploy", "check", "prod"); !strings.Contains(out, "web failed on this tree before it passed (1 of 2 full runs)") {
		t.Fatalf("no retry history:\n%s", out)
	}
}

func TestDeployVerifyFailedRun(t *testing.T) {
	f := fullDeployRepo(t, `verify: {full: [unit, web]}
tasks:
  unit: {run: [[true]]}
  web:
    tests: go
    rerun: {task: web, args: [-run, '{test_re}', '{package}']}
    run: [[sh, .git/test.sh, '{args}']]
`, "")
	f.write(".git/test.sh", `result=pass
if test -f .git/fail; then result=fail; fi
echo '{"Action":"run","Package":"projectA","Test":"TestOne"}'
echo '{"Action":"'"$result"'","Package":"projectA","Test":"TestOne"}'
echo '{"Action":"'"$result"'","Package":"projectA"}'
test "$result" = pass
`)
	f.write(".git/fail", "")
	if out, code := f.graft("", "web"); code == 0 {
		t.Fatalf("expected failure:\n%s", out)
	}
	out := refusedFullDeploy(t, f, true, "web", "unit")
	retry := strings.Index(out, "graft web --no-cache --rerun")
	task := strings.LastIndex(out, "graft web --no-cache")
	if retry < 0 || retry >= task || task >= strings.Index(out, "graft unit --no-cache") {
		t.Fatalf("want failed test, its task, then unit:\n%s", out)
	}
	if err := os.Remove(f.path(".git/fail")); err != nil {
		t.Fatal(err)
	}
	f.mustGraft("web", "--no-cache", "--rerun", "TestOne")
	refusedFullDeploy(t, f, true, "web", "unit")
	f.mustGraft("unit")
	f.mustGraft("web", "--no-cache")
	if out := f.mustGraft("deploy", "prod"); !strings.Contains(out, "web failed on this tree before it passed (1 of 2 full runs)") {
		t.Fatalf("no retry history:\n%s", out)
	}
}

func TestDeployVerifyMaskedVersionAndInputs(t *testing.T) {
	f := fullDeployRepo(t, `verify: {full: [unit]}
tasks:
  unit: {cache: {files: [.git/input]}, run: [[true]]}
`, "")
	f.write(".git/input", "Y")
	f.write("projectA", "change before the version bump")
	f.mustGraft("unit")
	f.mustVersionedCommit(f.work, "PROJ-123", false)
	f.mustGraft("deploy", "check", "prod")
	f.write(".git/input", "Z")
	refusedFullDeploy(t, f, true, "unit")
}

func TestDeployVerifyStackChange(t *testing.T) {
	f := fullDeployRepo(t, fullStackChecks+`  replace: {run: [[sh, -c, 'echo Z > .git/image']]}
`, "      stack: [cat, .git/image]\n      deps: [replace]\n")
	f.write(".git/current", "")
	f.write(".git/local", "Y")
	f.write(".git/image", "Y")
	f.mustGraft("e2e")
	if out := refusedFullDeploy(t, f, false); !strings.Contains(out, "stack changed") {
		t.Fatalf("expected stack change before the script:\n%s", out)
	}
	f.env = append(f.env, "GRAFT_DEPLOY_TARGET=prod", "GRAFT_DEPLOY_STACK=Y", "GRAFT_DEPLOY_SHA="+f.git("rev-parse", "HEAD"))
	if out, code := f.graft("", "deploy", "check-head"); code != 1 || !strings.Contains(out, "stack changed") {
		t.Fatalf("check-head missed the stack change: %d\n%s", code, out)
	}
	f.write(".git/image", "Y")
	f.mustGraft("deploy", "check-head")
}

func TestDeployFullSkippedStepRecord(t *testing.T) {
	f := fullDeployRepo(t, `verify:
  full: [suite]
  stack:
    tasks: [suite]
    id: [cat, .git/local]
    check: [test, -s, .git/local]
tasks:
  suite: {run: [{task: engine}]}
  engine: {heavy: true, run: [[sh, -c, 'cat .git/local >> .git/tested']]}
`, "      stack: [cat, .git/image]\n      deps: [suite]\n")
	f.write(".git/local", "Y\n")
	f.write(".git/image", "Y\n")
	f.mustGraft("suite", "--heavy")
	f.write(".git/local", "Z\n")
	f.mustGraft("deploy", "prod")
	if got := f.read(".git/tested"); got != "Y\n" {
		t.Fatalf("engine ran during deploy: %q", got)
	}
	f.write(".git/image", "Z\n")
	if out, code := f.graft("", "deploy", "check", "prod"); code != 1 || !strings.Contains(out, "graft suite --heavy --no-cache") {
		t.Fatalf("skipped engine proved Z: exit %d\n%s", code, out)
	}
}

func TestDeployFullSkippedStepCache(t *testing.T) {
	f := fullDeployRepo(t, `verify: {full: [unit]}
tasks:
  unit: {run: [[true]]}
  prepare: {cache: tree, deps: [shared], run: [[touch, .git/prepared]]}
  shared: {cache: tree, run: [{task: engine}]}
  engine: {heavy: true, run: [[touch, .git/tested]]}
`, "      deps: [shared, prepare]\n")
	f.mustGraft("unit")
	f.mustGraft("deploy", "prod")
	if !fileExists(f.path(".git/prepared")) || fileExists(f.path(".git/tested")) {
		t.Fatal("expected only the light steps during deploy")
	}
	out := f.mustGraft("prepare", "--heavy")
	if !fileExists(f.path(".git/tested")) {
		t.Fatalf("a shortened dependency graph populated the cache:\n%s", out)
	}
}

func TestDeployFullInputAfterDeps(t *testing.T) {
	f := fullDeployRepo(t, `verify: {full: [unit]}
tasks:
  unit: {cache: {files: [.git/input]}, run: [[true]]}
  prepare: {run: [[sh, -c, 'echo Z > .git/input']]}
`, "      deps: [prepare]\n")
	f.write(".git/input", "Y\n")
	f.mustGraft("unit")
	f.mustGraft("deploy", "check", "prod")
	refusedFullDeploy(t, f, false, "unit")
	if got := f.read(".git/input"); got != "Z\n" {
		t.Fatalf("input after prepare: %q", got)
	}
	f.mustGraft("unit", "--no-cache")
	f.mustGraft("deploy", "prod")
}

func TestDeployFullFlakyAfterDeps(t *testing.T) {
	f := fullDeployRepo(t, `verify: {full: [web]}
tasks:
  web:
    tests: jest
    run: [{sh: 'cp .git/report "$GRAFT_TEST_REPORT"'}]
`, "      deps: [web]\n")
	report := `{"testResults":[{"name":"` + f.path("projectA.test.js") + `","status":"passed","assertionResults":[{"fullName":"retry","status":"passed","invocations":1}]}]}`
	f.write(".git/report", report)
	f.mustGraft("web")
	f.write(".git/report", strings.Replace(report, `"invocations":1`, `"invocations":2`, 1))
	f.mustGraft("deploy", "check", "prod")
	if out := refusedFullDeploy(t, f, false, "web"); !strings.Contains(out, "flaky") {
		t.Fatalf("missing flaky dependency report:\n%s", out)
	}
}

func TestDeployFullStackEnvironment(t *testing.T) {
	f := fullDeployRepo(t, fullStackChecks, `      dotenv: [PROJECTA_IMAGE]
      stack: [sh, .git/label]
`)
	f.write(".git/info/exclude", ".env\n")
	f.write(".env", "PROJECTA_IMAGE=prod\n")
	f.write(".git/label", `cat ".git/${PROJECTA_IMAGE:-local}"`)
	f.write(".git/current", "")
	f.write(".git/local", "Y")
	f.write(".git/prod", "Z")
	f.mustGraft("e2e")
	refusedFullDeploy(t, f, true, "e2e")
	refusedFullDeploy(t, f, false, "e2e")
	f.write(".git/local", "Z")
	f.mustGraft("e2e")
	f.write(".git/local", "Y")
	f.mustGraft("deploy", "prod")
	if got := f.read(".git/shipped"); got != "Z\n" {
		t.Fatalf("script received %q", got)
	}
	f.env = append(f.env, "GRAFT_DEPLOY_TARGET=prod", "GRAFT_DEPLOY_STACK=Z", "GRAFT_DEPLOY_SHA="+f.git("rev-parse", "HEAD"))
	f.mustGraft("deploy", "check-head")
}

func TestDeployFullCheckHeadMissingTarget(t *testing.T) {
	f := fullDeployRepo(t, fullStackChecks, "      stack: [cat, .git/image]\n")
	f.write(".git/image", "Z")
	f.env = append(f.env, "GRAFT_DEPLOY_STACK=Y", "GRAFT_DEPLOY_SHA="+f.git("rev-parse", "HEAD"))
	if out, code := f.graft("", "deploy", "check-head"); code != 1 || !strings.Contains(out, "GRAFT_DEPLOY_TARGET") {
		t.Fatalf("lost target: exit %d\n%s", code, out)
	}
}
