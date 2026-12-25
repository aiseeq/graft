// Command service-tests reruns the top-level tests with skips in the
// portable part of this invocation. Its stdout remains a go test JSON stream.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testreport"
)

// These tests also skipped in the original, unsplit suite. Still run them
// locally and require the specific reason, since the environment can change.
var allowedSkips = map[string]string{
	"github.com/aiseeq/graft/v2/internal/iosched.TestEnterSystemd": "test process is not in a scope under a user manager",
	"github.com/aiseeq/graft/v2.TestExecHeavyRecordsCgroupPeak":    "GRAFT_PROC test fixture has no self/cgroup; test-gate runs inside heavy and cannot create a real heavy scope",
}

// helperReason is the reason of a test that is only the command another test
// starts: skipped by itself on any machine.
const helperReason = "a command of "

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "service-tests:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 1 {
		return errors.New("missing skip report")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return fmt.Errorf("reading skip report: %w", err)
	}
	var skipped map[string][]string
	if err := json.Unmarshal(data, &skipped); err != nil {
		return fmt.Errorf("decoding skip report: %w", err)
	}
	if skipped == nil {
		return errors.New("missing skip report")
	}
	return retryPackages(os.Stdout, skipped, args[1:])
}

// A package with test files must have a result, even when TestMain
// returns before calling m.Run. Use the same build flags as the suite.
func retryPackages(out io.Writer, report map[string][]string, flags []string) error {
	args := append([]string{"list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}"}, flags...)
	cmd := exec.Command("go", append(args, "./...")...)
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("listing packages with tests: %w", err)
	}
	var errs []error
	for pkg := range strings.FieldsSeq(string(data)) {
		names, ok := report[pkg]
		if !ok {
			errs = append(errs, fmt.Errorf("%s: missing package result", pkg))
			continue
		}
		delete(report, pkg)
		if names != nil && len(names) == 0 {
			continue // tests ran and none skipped
		}
		if err := rerun(out, pkg, names, flags); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", pkg, err))
		}
	}
	for _, pkg := range slices.Sorted(maps.Keys(report)) {
		// null: the host's package had no test results, as it has no test
		// files here; skipped names with no local tests to run them fail.
		if len(report[pkg]) != 0 {
			errs = append(errs, fmt.Errorf("%s: no local test files for skipped tests", pkg))
		}
	}
	return errors.Join(errs...)
}

// A slash in -run filters subtests. Select only their parents so all
// branches of a selected test run, including ones unseen on the host;
// each name skipped there, a subtest too, must have a result here.
func rerun(out io.Writer, pkg string, names, flags []string) error {
	args := append([]string{"test", "-json", "-count=1", "-timeout=0"}, flags...)
	pending := make(map[string]bool)
	tops := make(map[string]bool)
	for _, name := range names {
		top, _, _ := strings.Cut(name, "/")
		pending[name], pending[top], tops[top] = true, true, true
	}
	if len(tops) != 0 {
		var patterns []string
		for _, name := range slices.Sorted(maps.Keys(tops)) {
			patterns = append(patterns, regexp.QuoteMeta(name))
		}
		args = append(args, "-run", "^("+strings.Join(patterns, "|")+")$")
	}
	cmd := exec.Command("go", append(args, pkg)...)
	report := testreport.NewGoTest(io.Discard, false)
	var stream bytes.Buffer
	cmd.Stdout = io.MultiWriter(out, report, &stream)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running local tests: %w", err)
	}
	runs, err := report.Close()
	if err != nil {
		return err
	}
	if !report.Complete() || len(runs) != 1 || runs[0].Package != pkg || runs[0].Result != stats.ResultPass {
		return errors.New("missing or incomplete local package result")
	}
	for _, test := range runs[0].Tests {
		if test.Result == stats.ResultSkip {
			reason, allowed := sourceLocation.ReplaceAllString(test.Reason, ""), allowedSkips[pkg+"."+test.Name]
			if !strings.HasPrefix(reason, helperReason) && (allowed == "" || reason != allowed) {
				return fmt.Errorf("%s still skipped locally: %s", test.Name, test.Reason)
			}
		}
		delete(pending, test.Name)
	}
	if err := settleSubtests(&stream, pending); err != nil {
		return err
	}
	if len(pending) != 0 {
		return fmt.Errorf("missing local results for %v", slices.Sorted(maps.Keys(pending)))
	}
	return nil
}

// settleSubtests takes the subtests with a result out of pending and refuses
// a skipped one: the report keeps top-level tests, a subtest's result is in
// the stream.
func settleSubtests(stream io.Reader, pending map[string]bool) error {
	dec := json.NewDecoder(stream)
	for {
		var ev struct{ Action, Test string }
		if err := dec.Decode(&ev); err != nil { //nolint:silent-error-handling // The stream also carries plain test output; pending results detect missing JSON events.
			return nil
		}
		if !strings.Contains(ev.Test, "/") || !pending[ev.Test] {
			continue
		}
		switch ev.Action {
		case "pass", "fail":
			delete(pending, ev.Test)
		case "skip":
			return fmt.Errorf("%s still skipped locally", ev.Test)
		}
	}
}

// Strip only the file and line added by testing, leaving the message intact.
var sourceLocation = regexp.MustCompile(`^[^:]+\.go:[0-9]+: `)
