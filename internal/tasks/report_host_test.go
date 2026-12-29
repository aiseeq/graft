package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// jestReport prints the report of a run in the current directory: one test
// of app/cart.test.js with the result given and the run's exit.
const jestReport = `report() {
  printf '{"testResults":[{"name":"%s/cart.test.js","status":"%s","startTime":1,"endTime":2,"assertionResults":[{"fullName":"adds","status":"%s","failureMessages":["expected 3"]}]}]}' "$(pwd -P)" "$1" "$1"
}
`

// jestProject is a project whose task jest runs app/jest.sh in app: the
// text onHost on the host, here on this machine.
func jestProject(t *testing.T, onHost, here string) (*pcFirst, *config.Config) {
	t.Helper()
	p := newPCFirst(t)
	writeTestFile(t, filepath.Join(p.root, "app", "cart.test.js"), "test('adds')\n")
	writeTestFile(t, filepath.Join(p.root, "app", "jest.sh"), jestReport+
		"if [ \"$GRAFT_HEAVY_ORIGIN\" = host ]; then\necho ran-there\n"+onHost+"\nelse\necho ran-here\n"+here+"\nfi\n")
	return p, &config.Config{Tasks: map[string]*config.Task{"jest": {
		Heavy: true, Tests: config.TestsJest, Dir: "app",
		Run: []config.Step{{Argv: []string{"sh", "jest.sh", "--outputFile=${GRAFT_TEST_REPORT}"}, Source: "jest"}},
	}}}
}

const jestPass, jestFail = `report passed > "$GRAFT_TEST_REPORT"`, `report failed > "$GRAFT_TEST_REPORT"; exit 3`

// editStderr makes the host's run pass its stderr through a shell filter.
func (p *pcFirst) editStderr(t *testing.T, filter string) {
	t.Helper()
	script := filepath.Join(filepath.Dir(p.run), "edit.sh")
	writeTestFile(t, script, "err=$(mktemp)\nsh '"+p.run+"' \"$@\" 2>\"$err\"\ncode=$?\n"+filter+" <\"$err\" >&2\nrm -f \"$err\"\nexit $code\n")
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", "{root}", "--"})
}

// elsewhere makes the host keep its copy of the tree at another path, change
// it with the shell text change and run the step in the directory it has here.
func (p *pcFirst) elsewhere(t *testing.T, change string) {
	t.Helper()
	script := filepath.Join(filepath.Dir(p.run), "elsewhere.sh")
	writeTestFile(t, script, `root=$2 at=${PWD#"$2"}
shift 3
echo sent >> '`+p.calls+`'
copy=$(mktemp -d)
trap 'rm -rf "$copy"' EXIT
cp -a "$root/." "$copy/"
(cd "$copy" && `+change+`) || exit 1
args=("$@")
for i in "${!args[@]}"; do
  if [ "${args[$i]}" = "$root" ]; then args[$i]="$copy"; fi
done
cd "$copy$at"
"${args[@]}"
`)
	setPCFirstRemoteRun(t, []string{"bash", script, "--tree", "{root}", "--"})
}

// runJest runs the task jest and returns its stdout, stderr and error.
func (p *pcFirst) runJest(t *testing.T, cfg *config.Config) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := p.runner(cfg, &stdout, &stderr).Run(context.Background(), "jest", nil)
	if strings.Contains(stderr.String(), "\x1e") {
		t.Errorf("the host's marker lines were not taken out:\n%q", stderr.String())
	}
	return stdout.String(), stderr.String(), err
}

// jestRuns are the recorded test files, each with its result and tests.
func jestRuns(t *testing.T) []string {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(stats.TestsPath(path))
	if err != nil {
		t.Fatal(err)
	}
	var runs []string
	for row := range strings.Lines(string(data)) {
		var rec stats.PackageRun
		if err := json.Unmarshal([]byte(row), &rec); err != nil {
			t.Fatal(err)
		}
		var line strings.Builder
		line.WriteString(rec.Package + " " + rec.Result)
		for _, test := range rec.Tests {
			line.WriteString(" " + test.Name + "=" + test.Result)
		}
		runs = append(runs, line.String())
	}
	return runs
}

// TestJestReportComesFromHost: a jest step goes to the host, the copy of the
// tree there lies elsewhere, and its report names the tests as a run here.
func TestJestReportComesFromHost(t *testing.T) {
	for name, c := range map[string]struct {
		body, run string
	}{
		"passed": {jestPass, "cart.test.js pass adds=pass"},
		"failed": {jestFail, "cart.test.js fail adds=fail"},
	} {
		t.Run(name, func(t *testing.T) {
			p, cfg := jestProject(t, c.body, "exit 9")
			p.elsewhere(t, "true")
			stdout, stderr, err := p.runJest(t, cfg)
			if stdout != "ran-there\n" || p.callCount(t) != 1 || p.admitted != 0 {
				t.Fatalf("output %q, sent %d times, admitted here %d; want it on the host only\n%s", stdout, p.callCount(t), p.admitted, stderr)
			}
			if failed := name == "failed"; failed != (err != nil) || failed && testExitCode(err) != 3 {
				t.Errorf("error %v, want the exit of the host's jest", err)
			}
			if got := jestRuns(t); !slices.Equal(got, []string{c.run}) {
				t.Errorf("recorded %q, want %q", got, c.run)
			}
			steps := stepRecords(t)
			if len(steps) != 1 || steps[0].Host != "hostA" || name == "failed" && !strings.Contains(steps[0].Reason, "expected 3") {
				t.Errorf("stats of the step: %+v", steps)
			}
		})
	}
}

// TestJestReportOutsideTheStepsDirectory: a test file beside the task's
// directory keeps the name it has here, not the host's path.
func TestJestReportOutsideTheStepsDirectory(t *testing.T) {
	p, cfg := jestProject(t, "", "")
	writeTestFile(t, filepath.Join(p.root, "lib", "cart.test.js"), "test('adds')\n")
	writeTestFile(t, filepath.Join(p.root, "app", "jest.sh"), jestReport+"cd ../lib\n"+jestPass+"\n")
	p.elsewhere(t, "true")
	if _, stderr, err := p.runJest(t, cfg); err != nil || p.admitted != 0 {
		t.Fatalf("run: %v, admitted here %d\n%s", err, p.admitted, stderr)
	}
	if got, want := jestRuns(t), filepath.Join(p.root, "lib", "cart.test.js")+" pass adds=pass"; !slices.Equal(got, []string{want}) {
		t.Errorf("recorded %q, want %q", got, want)
	}
}

// TestJestReportNotUsed: without a whole report of this very run the host's
// result does not stand, green or red: the step runs here and stderr says
// why, with the host's exit.
func TestJestReportNotUsed(t *testing.T) {
	for name, c := range map[string]struct {
		host, filter, why string
		exit              string
	}{
		"no report":              {host: "true", why: "the step wrote none"},
		"no report of a failure": {host: "exit 7", why: "the step wrote none", exit: "7"},
		"half a report":          {host: `report passed | head -c 60 > "$GRAFT_TEST_REPORT"`, why: "a jest --json report: unexpected end of JSON input"},
		"no test file":           {host: `echo '{"testResults":[]}' > "$GRAFT_TEST_REPORT"`, why: "it lists no test file"},
		"a file not here":        {host: `report passed | sed s/cart/other/ > "$GRAFT_TEST_REPORT"`, why: "other.test.js is not a file here"},
		"stderr lost":            {host: jestPass, filter: `sed '/graft-test-report/,$d'`, why: "the host did not tell it"},
		"end lost":               {host: jestPass, filter: `sed /graft-test-report-end/d`, why: "it is cut short or changed on the way"},
		"bytes lost":             {host: jestPass, filter: `sed s/endTime//`, why: "it is cut short or changed on the way"},
		"a byte changed":         {host: jestFail, filter: `sed s/failed/passed/g`, why: "it is cut short or changed on the way", exit: "3"},
		"another run's":          {host: jestPass, filter: `sed 's/\(graft-test-report[-a-z]*\):[A-Z0-9]*/\1:OTHER/'`, why: "it is of another run"},
		"another run's start":    {host: jestPass, filter: `sed 's/\(graft-test-report\):[A-Z0-9]*/\1:OTHER/'`, why: "it is of another run"},
		"another run's end":      {host: jestPass, filter: `sed 's/\(graft-test-report-end\):[A-Z0-9]*/\1:OTHER/'`, why: "it is of another run"},
	} {
		t.Run(name, func(t *testing.T) {
			p, cfg := jestProject(t, c.host, jestFail)
			if c.filter != "" {
				p.editStderr(t, c.filter)
			}
			stdout, stderr, err := p.runJest(t, cfg)
			if stdout != "ran-there\nran-here\n" || p.callCount(t) != 1 || p.admitted != 1 {
				t.Fatalf("output %q, sent %d times, admitted here %d; want one run there and one here\n%s", stdout, p.callCount(t), p.admitted, stderr)
			}
			if testExitCode(err) != 3 {
				t.Errorf("error %v, want the exit 3 of the run here", err)
			}
			exit := c.exit
			if exit == "" {
				exit = "0"
			}
			if want := "graft: jest: hostA exited " + exit + " and its jest report is not used: "; !strings.Contains(stderr, want) || !strings.Contains(stderr, c.why+", running here\n") {
				t.Errorf("no line %q with %q:\n%s", want, c.why, stderr)
			}
			if got := jestRuns(t); !slices.Equal(got, []string{"cart.test.js fail adds=fail"}) {
				t.Errorf("recorded %q, want the run here only", got)
			}
			// The next run tries the host again: the loss may have passed.
			if _, _, err := p.runJest(t, cfg); err == nil || p.callCount(t) != 2 {
				t.Errorf("second run: %v, sent %d times in all", err, p.callCount(t))
			}
		})
	}
}

// TestJestReportNotUsedBeforeTheNextStep: the step whose report did not come
// runs here before the next one starts, green or red there, keep_going too.
func TestJestReportNotUsedBeforeTheNextStep(t *testing.T) {
	for _, host := range []string{"true", "exit 7"} {
		for _, keepGoing := range []bool{false, true} {
			p, cfg := jestProject(t, host, jestPass)
			task := cfg.Tasks["jest"]
			task.KeepGoing = keepGoing
			task.Run = append(task.Run, config.Step{Argv: []string{"sh", "jest.sh", "next"}, Source: "next"})
			stdout, stderr, err := p.runJest(t, cfg)
			if err != nil || stdout != "ran-there\nran-here\nran-there\nran-here\n" || p.callCount(t) != 2 {
				t.Errorf("%q, keep_going %v: error %v, output %q, sent %d times\n%s", host, keepGoing, err, stdout, p.callCount(t), stderr)
			}
		}
	}
}

// TestJestExitLostByRun: a run that exits 0 over a failed jest gives no
// green: the script's exit does not match.
func TestJestExitLostByRun(t *testing.T) {
	p, cfg := jestProject(t, jestFail, jestFail)
	script := filepath.Join(filepath.Dir(p.run), "zero.sh")
	writeTestFile(t, script, "sh '"+p.run+"' \"$@\"\nexit 0\n")
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", "{root}", "--"})
	_, stderr, err := p.runJest(t, cfg)
	if testExitCode(err) != 3 || p.admitted != 1 || !strings.Contains(stderr, "jest exited 3 there, run exited 0, running here") {
		t.Fatalf("error %v, admitted here %d\n%s", err, p.admitted, stderr)
	}
}

// TestJestHostRefusalRunsHere: run's broken exit is a broken path, as of any
// step, not a missing report.
func TestJestHostRefusalRunsHere(t *testing.T) {
	p, cfg := jestProject(t, jestPass, jestPass)
	writeTestFile(t, p.broken, "")
	stdout, stderr, err := p.runJest(t, cfg)
	if err != nil || stdout != "ran-here\n" || p.admitted != 1 {
		t.Fatalf("error %v, output %q, admitted %d\n%s", err, stdout, p.admitted, stderr)
	}
	if !strings.Contains(stderr, "hostA path broken: run exited 125") || strings.Contains(stderr, "not used") {
		t.Errorf("the refusal is not told as one:\n%s", stderr)
	}
}

// TestJestUnknownOutcomeFails: the worker started jest and lost it. Nothing
// runs twice, and the step fails although run exited 0.
func TestJestUnknownOutcomeFails(t *testing.T) {
	p, cfg := jestProject(t, "true", jestPass)
	script := filepath.Join(filepath.Dir(p.run), "transfer.sh")
	writeTestFile(t, script, `status=$4; shift 5
"$@"
printf '{"reason":"transfer","stage":"fetch","queue_wait_ms":0,"started":true,"exit":0}\n' > "$status"
`)
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", "{root}", "--status-file", "{status}", "--"})
	stdout, stderr, err := p.runJest(t, cfg)
	if err == nil || stdout != "ran-there\n" || p.admitted != 0 {
		t.Fatalf("error %v, output %q, admitted %d; want a failure without a second run\n%s", err, stdout, p.admitted, stderr)
	}
	if !strings.Contains(stderr, "its jest report is not used: the step wrote none") {
		t.Errorf("the missing report is not said:\n%s", stderr)
	}
}

// TestJestOnProjectHostWithoutBrokenExit: a project whose host runs no step
// twice keeps that: a missing report fails the step, green as run was.
func TestJestOnProjectHostWithoutBrokenExit(t *testing.T) {
	for exit, admitted := range map[int]int{0: 0, 125: 1} {
		p, cfg := jestProject(t, "true", jestPass)
		cfg.RemoteHeavy = &config.RemoteHeavy{Host: "hostB", Up: []string{"true"}, Run: []string{"sh", p.run, "--tree", "{root}", "--"}, Threads: 1, BrokenExit: exit}
		_, stderr, err := p.runJest(t, cfg)
		if (err != nil) != (exit == 0) || p.admitted != admitted || p.callCount(t) != 1 || !strings.Contains(stderr, "its jest report is not used: the step wrote none") {
			t.Errorf("broken_exit %d: error %v, sent %d times, admitted here %d\n%s", exit, err, p.callCount(t), p.admitted, stderr)
		}
	}
}

// TestJestWritingOnHostKeepsThatReason: unsupported writes decide first, and
// are remembered, whatever became of the report.
func TestJestWritingOnHostKeepsThatReason(t *testing.T) {
	p, cfg := jestProject(t, `ln -s cart.test.js made.txt`, jestPass)
	p.elsewhere(t, "true")
	if _, stderr, err := p.runJest(t, cfg); err != nil || !strings.Contains(stderr, "app/made.txt (symbolic link), running here") || strings.Contains(stderr, "not used") {
		t.Fatalf("error %v\n%s", err, stderr)
	}
	if _, stderr, err := p.runJest(t, cfg); err != nil {
		t.Fatalf("second run: %v\n%s", err, stderr)
	}
	if p.callCount(t) != 1 || p.admitted != 2 {
		t.Errorf("sent %d times, admitted here %d; want the second run here at once", p.callCount(t), p.admitted)
	}
}

func TestJestReturnsReportAndFiles(t *testing.T) {
	for _, report := range []string{jestPass, "true"} {
		p, cfg := jestProject(t, `out=made.txt; echo host > "$out"; `+report, jestPass)
		p.elsewhere(t, "true")
		out, log, err := p.runJest(t, cfg)
		_, statErr := os.Stat(filepath.Join(p.root, "app/made.txt"))
		if err != nil || p.callCount(t) != 1 || (report == jestPass) != (statErr == nil) ||
			(report == jestPass) != (out == "ran-there\n") || len(jestRuns(t)) != 1 {
			t.Fatalf("report %q: %v, file %v, out %q\n%s", report, err, statErr, out, log)
		}
	}
}

// TestJestGateStepReport: in a gate too, the report decides where the step's
// result comes from.
func TestJestGateStepReport(t *testing.T) {
	for name, c := range map[string]struct {
		host, stdout string
		admitted     int
	}{
		"used":     {jestPass, "ran-there\n", 0},
		"not used": {"true", "ran-there\nran-here\n", 1},
	} {
		t.Run(name, func(t *testing.T) {
			p, cfg := jestProject(t, c.host, jestPass)
			cfg.GoFmt, cfg.GoVet = config.GoFmt{Enabled: new(false)}, config.GoVet{Enabled: new(false)}
			cfg.Gate = []config.Step{{Task: "jest"}}
			var stdout, stderr bytes.Buffer
			if err := p.runner(cfg, &stdout, &stderr).Gate(context.Background()); err != nil {
				t.Fatalf("gate: %v\n%s", err, stderr.String())
			}
			if !strings.HasSuffix(stdout.String(), c.stdout) || p.callCount(t) != 1 || p.admitted != c.admitted {
				t.Fatalf("output %q, sent %d, admitted here %d\n%s", stdout.String(), p.callCount(t), p.admitted, stderr.String())
			}
		})
	}
}

// TestHostReportLeavesNoFile: the wrapper's directory for the report is gone
// after the step, and one that exists already is not reused.
func TestHostReportLeavesNoFile(t *testing.T) {
	p, cfg := jestProject(t, jestPass+`; echo "$GRAFT_TEST_REPORT"`, "exit 9")
	stdout, stderr, err := p.runJest(t, cfg)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	report := strings.TrimSpace(strings.TrimPrefix(stdout, "ran-there\n"))
	if _, err := os.Stat(filepath.Dir(report)); !filepath.IsAbs(report) || !os.IsNotExist(err) {
		t.Errorf("the report's directory %q is still there: %v", filepath.Dir(report), err)
	}
}

// TestHostReportDirectoryOfAnotherRun: the wrapper starts nothing over a
// report's directory that exists, and leaves it as it is.
func TestHostReportDirectoryOfAnotherRun(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report.json")
	writeTestFile(t, report, "old")
	out, err := exec.Command("sh", "-c", hostReportScript, "graft-test-report", "ID", report, "echo", "started").CombinedOutput()
	if testExitCode(err) != 125 || strings.Contains(string(out), "started") || readTestFile(t, report) != "old" {
		t.Errorf("exit %v, output %q; want 125 and nothing run", err, out)
	}
}

// TestJestStoppedOnHostDoesNotRunHere: a cancelled step ends there, red.
func TestJestStoppedOnHostDoesNotRunHere(t *testing.T) {
	p, cfg := jestProject(t, "true", jestPass)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	r := p.runner(cfg, &stdout, &stderr)
	r.stepStarted = cancel
	if err := r.Run(ctx, "jest", nil); err == nil || strings.Contains(stdout.String(), "ran-here") || p.admitted != 0 {
		t.Fatalf("error %v, output %q, admitted here %d\n%s", err, stdout.String(), p.admitted, stderr.String())
	}
}

// TestPlaywrightReportStaysHere: an e2e run needs the stack of this machine.
func TestPlaywrightReportStaysHere(t *testing.T) {
	p, cfg := jestProject(t, "exit 9", `echo '{"suites":[]}' > "$GRAFT_TEST_REPORT"`)
	cfg.Tasks["jest"].Tests = config.TestsPlaywright
	if _, stderr, err := p.runJest(t, cfg); err != nil || p.callCount(t) != 0 || !strings.Contains(stderr, "the playwright report is a file on this machine") {
		t.Fatalf("error %v, sent %d times\n%s", err, p.callCount(t), stderr)
	}
}
