// Command service-tests reruns the tests and subtests skipped by the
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
)

// These tests also skipped in the original, unsplit suite. Still run them
// locally and require the specific reason, since the environment can change.
var allowedSkips = map[string]string{
	"github.com/aiseeq/graft/v2/internal/iosched.TestEnterSystemd":      "test process is not in a scope under a user manager",
	"github.com/aiseeq/graft/v2.TestExecHeavyRecordsCgroupPeak":         "GRAFT_PROC test fixture has no self/cgroup; test-gate runs inside heavy and cannot create a real heavy scope",
	"github.com/aiseeq/graft/v2/internal/loadgate.TestYieldCrashHelper": "the helper process of TestOrdinaryCrashDuringYieldFreesTheQueue",
	"github.com/aiseeq/graft/v2/internal/proc.TestReapAbortCommand":     "a command of TestReapExitStatus",
	"github.com/aiseeq/graft/v2/internal/proc.TestReapSignalRecorder":   "a command of TestReapPassesSIGTERMNotSIGINT",
	"github.com/aiseeq/graft/v2/internal/testinputs.TestInputsChild":    "run by TestCacheMissesOnChildInputs",
}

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
		return err
	}
	var skipped map[string][]string
	if err := json.Unmarshal(data, &skipped); err != nil {
		return err
	}
	if skipped == nil {
		return errors.New("missing skip report")
	}
	var errs []error
	for _, pkg := range slices.Sorted(maps.Keys(skipped)) {
		if err := rerun(os.Stdout, pkg, skipped[pkg], args[1:]); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", pkg, err))
		}
	}
	return errors.Join(errs...)
}

// Go splits -run at unescaped slashes and top-level pipes. Anchor every
// component separately so a skipped branch cannot select a sibling.
func pattern(names []string) string {
	var paths []string
	for _, name := range names {
		parts := strings.Split(name, "/")
		for i, part := range parts {
			parts[i] = "^" + regexp.QuoteMeta(part) + "$"
		}
		paths = append(paths, strings.Join(parts, "/"))
	}
	return strings.Join(paths, "|")
}

func rerun(out io.Writer, pkg string, names, flags []string) error {
	if pkg == "" || strings.HasPrefix(pkg, "-") || strings.Contains(pkg, "...") || len(names) == 0 {
		return fmt.Errorf("invalid package or empty test selection")
	}
	args := append([]string{"test", "-json", "-count=1", "-timeout=0"}, flags...)
	cmd := exec.Command("go", append(args, "-run", pattern(names), pkg)...)
	var report bytes.Buffer
	cmd.Stdout = io.MultiWriter(out, &report)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	return verify(&report, pkg, names)
}

func verify(report io.Reader, pkg string, names []string) error {
	pending := make(map[string]bool)
	for _, name := range names {
		pending[name] = true
	}
	last := make(map[string]string)
	dec := json.NewDecoder(report)
	for {
		var e struct{ Action, Package, Test, Output string }
		if err := dec.Decode(&e); err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		if e.Package != pkg || e.Test == "" {
			continue
		}
		switch e.Action {
		case "output":
			if line := strings.TrimSpace(e.Output); !strings.HasPrefix(line, "--- SKIP:") {
				last[e.Test] = line
			}
		case "skip":
			reason := allowedSkips[pkg+"."+e.Test]
			if reason == "" || !strings.HasSuffix(last[e.Test], ": "+reason) {
				return fmt.Errorf("%s still skipped locally: %s", e.Test, last[e.Test])
			}
			delete(pending, e.Test)
		case "pass":
			delete(pending, e.Test)
		}
	}
	if len(pending) != 0 {
		return fmt.Errorf("missing local results for %v", slices.Sorted(maps.Keys(pending)))
	}
	return nil
}
