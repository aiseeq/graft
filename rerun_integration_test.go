package main

import (
	"strings"
	"testing"
)

func TestRerunCLI(t *testing.T) {
	f := tasksRepo(t, `verify: {full: [e2e]}
tasks:
  e2e:
    tests: jest
    rerun: {task: e2e, args: [-t, '{test_re}', '{package}']}
    run: [[sh, run.sh, '{args}']]
`, map[string]string{"run.sh": `
if [ "$#" = 0 ]; then
    printf '{"testResults":[{"name":"%s/a.test.js","status":"failed","assertionResults":[{"fullName":"X","status":"failed"},{"fullName":"Y","status":"failed"}]}]}' "$PWD" > "$GRAFT_TEST_REPORT"
    exit 1
fi
echo "selected $*"
case "$2" in '^X$') name=X;; '^Y$') name=Y;; *) exit 2;; esac
printf '{"testResults":[{"name":"%s/a.test.js","status":"passed","assertionResults":[{"fullName":"%s","status":"passed"}]}]}' "$PWD" "$name" > "$GRAFT_TEST_REPORT"
`})
	if out, code := f.graft("", "e2e"); code != 1 {
		t.Fatalf("failure: %d %s", code, out)
	}
	if out, code := f.graft("", "verify"); code != 0 || !strings.Contains(out, "graft e2e --rerun X") || !strings.Contains(out, "graft e2e --rerun Y") {
		t.Errorf("advice: %d %s", code, out)
	}
	for _, args := range [][]string{{"e2e", "--rerun", "Z"}, {"e2e", "--rerun", "X", "--", "-t", "."}, {"e2e", "--rerun", "X", "Y"}} {
		if out, code := f.graft("", args...); code == 0 || strings.Contains(out, "selected ") {
			t.Errorf("%v: %d %s", args, code, out)
		}
	}
	if out, code := f.graft("", "e2e", "--", "-t", "^X$", "a.test.js"); code != 0 {
		t.Fatalf("raw: %d %s", code, out)
	}
	if out, code := f.graft("", "verify"); code != 0 || strings.Contains(out, "passed alone") {
		t.Errorf("raw args counted: %d %s", code, out)
	}
	if out, code := f.graft("", "run", "e2e", "--rerun", "X"); code != 0 || !strings.Contains(out, "selected -t ^X$ a.test.js") || strings.Contains(out, "selected -t ^Y$") {
		t.Errorf("one: %d %s", code, out)
	}
	if out, code := f.graft("", "verify"); code != 0 || !strings.Contains(out, "X passed alone") || !strings.Contains(out, "graft e2e --rerun Y") {
		t.Errorf("one passed: %d %s", code, out)
	}
	if out, code := f.graft("", "e2e", "--rerun"); code != 0 || !strings.Contains(out, "selected -t ^X$ a.test.js") || !strings.Contains(out, "selected -t ^Y$ a.test.js") {
		t.Errorf("all: %d %s", code, out)
	}
	if out, code := f.graft("", "verify"); code != 0 || !strings.Contains(out, "X passed alone") || !strings.Contains(out, "Y passed alone") {
		t.Errorf("both passed: %d %s", code, out)
	}
}
