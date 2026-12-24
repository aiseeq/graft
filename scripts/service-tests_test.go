package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/testreport"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

const examplePkg = "example.org/project"

func TestMain(m *testing.M) {
	if err := testutil.SpareGC(); err != nil {
		fmt.Fprintln(os.Stderr, "service tests setup:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func serviceModule(t *testing.T, source string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "testutil"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod": "module " + examplePkg + "\n\ngo 1.26\n",
		"testutil/helper.go": `package testutil
import "os"
const DSN = "GRAFT_TEST_PG_DSN"
func Ready() bool { return os.Getenv(DSN) != "" }
`,
		"service_test.go": `package example
import (
	"testing"
	"example.org/project/testutil"
)
` + source,
	}
	for name, source := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	t.Setenv("GRAFT_TEST_PG_DSN", "")
}

func portableReport(t *testing.T, data []byte) map[string][]string {
	t.Helper()
	report := testreport.NewRemoteGoTest(io.Discard, false)
	if _, err := report.Write(data); err != nil {
		t.Fatal(err)
	}
	if _, err := report.Close(); err != nil || report.SkippedTests() == nil {
		t.Fatalf("incomplete report: %v\n%s", err, data)
	}
	return report.SkippedTests()
}

func TestServiceTests(t *testing.T) {
	serviceModule(t, `
func TestA(t *testing.T) {
	if !testutil.Ready() { t.Skip("changed: needs service") }
	t.Run("other", func(t *testing.T) {})
}
func TestB(t *testing.T) {
	t.Run("db", func(t *testing.T) {
		if !testutil.Ready() { t.Skip("needs service") }
	})
	t.Run("sibling", func(t *testing.T) {})
}
func TestAnother(t *testing.T) {
	if testutil.Ready() { t.Fatal("unrelated test ran twice") }
}
`)
	// A matching suffix must not allow a changed skip reason.
	allowedSkips[examplePkg+".TestA"] = "needs service"
	defer delete(allowedSkips, examplePkg+".TestA")
	var out bytes.Buffer
	if err := rerun(&out, examplePkg, nil, nil); err == nil || !strings.Contains(err.Error(), "TestA still skipped") {
		t.Fatalf("expected an unexpected skip, got %v\n%s", err, &out)
	}
	report := portableReport(t, out.Bytes())
	if got := strings.Join(report[examplePkg], ","); got != "TestA,TestB/db" {
		t.Fatalf("skips: %s", got)
	}
	t.Setenv("GRAFT_TEST_PG_DSN", "synthetic")
	out.Reset()
	if err := retryPackages(&out, report, nil); err != nil {
		t.Fatalf("rerun: %v\n%s", err, &out)
	}
	for _, name := range []string{"TestA/other", "TestB/db", "TestB/sibling"} {
		if !strings.Contains(out.String(), `"Test":"`+name+`"`) {
			t.Errorf("missing %s\n%s", name, &out)
		}
	}
}

func TestHelperMaySkip(t *testing.T) {
	serviceModule(t, `
func TestHelper(t *testing.T) {
	if !testutil.Ready() { t.Skip("a command of TestA") }
}
`)
	var out bytes.Buffer
	if err := rerun(&out, examplePkg, []string{"TestHelper"}, nil); err != nil {
		t.Fatalf("a helper's skip refused: %v\n%s", err, &out)
	}
}

func TestMissingSkipResult(t *testing.T) {
	serviceModule(t, `func TestPresent(t *testing.T) { _ = testutil.Ready() }`)
	err := rerun(io.Discard, examplePkg, []string{"TestPresent", "TestMissing/db"}, nil)
	if err == nil || !strings.Contains(err.Error(), "missing local results for [TestMissing TestMissing/db]") {
		t.Fatalf("missing parent: %v", err)
	}
}

func TestWholePackageRetry(t *testing.T) {
	serviceModule(t, `
func TestMain(m *testing.M) { if testutil.Ready() { m.Run() } }
func TestDatabase(t *testing.T) {}
`)
	var out bytes.Buffer
	if err := rerun(&out, examplePkg, nil, nil); err == nil || !strings.Contains(err.Error(), "local package result") {
		t.Fatalf("empty local result: %v\n%s", err, &out)
	}
	empty := portableReport(t, out.Bytes())
	t.Setenv("GRAFT_TEST_PG_DSN", "synthetic")
	for _, report := range []map[string][]string{
		empty,
		portableReport(t, []byte(`{"Action":"skip","Package":"example.org/project"}`)),
	} {
		out.Reset()
		if err := retryPackages(&out, report, nil); err != nil || !strings.Contains(out.String(), `"Test":"TestDatabase"`) {
			t.Fatalf("whole package retry: %v\n%s", err, &out)
		}
	}
	if err := retryPackages(io.Discard, map[string][]string{"example.org/other": {}}, nil); err == nil || !strings.Contains(err.Error(), "missing package result") {
		t.Fatalf("absent package: %v", err)
	}
}

// A subtest skipped on the host must run here: its parent passing without
// creating it again is no result for it.
func TestMissingSkippedSubtest(t *testing.T) {
	serviceModule(t, `func TestA(t *testing.T) { _ = testutil.Ready() }`)
	err := rerun(io.Discard, examplePkg, []string{"TestA/db"}, nil)
	if err == nil || !strings.Contains(err.Error(), "missing local results for [TestA/db]") {
		t.Fatalf("missing subtest: %v", err)
	}
}

// The host reports a package without test files as null: no test results.
// It has no test files here either, so there is nothing to rerun.
func TestPackageWithoutTestsNeedsNoRerun(t *testing.T) {
	serviceModule(t, `func TestA(t *testing.T) {}`)
	if err := retryPackages(io.Discard, map[string][]string{examplePkg: {}, "example.org/notests": nil}, nil); err != nil {
		t.Fatalf("package without tests: %v", err)
	}
}
