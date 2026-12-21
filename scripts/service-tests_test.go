package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/testreport"
)

func TestServiceTests(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "testutil"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod": "module example.org/project\n\ngo 1.26\n",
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
func TestCases(t *testing.T) {
	t.Run("db.+|read", func(t *testing.T) {
		if !testutil.Ready() { t.Skip("needs service") }
	})
	t.Run("dbX", func(t *testing.T) {
		if testutil.Ready() { t.Fatal("ordinary sibling ran twice") }
	})
}
`,
	}
	for name, source := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	t.Setenv("GRAFT_TEST_PG_DSN", "")
	const pkg = "example.org/project"
	var out bytes.Buffer
	if err := rerun(&out, pkg, []string{"TestCases"}, nil); err == nil || !strings.Contains(err.Error(), "still skipped") {
		t.Fatalf("expected an unexpected skip, got %v\n%s", err, &out)
	}
	report := testreport.NewRemoteGoTest(&bytes.Buffer{}, false)
	if _, err := report.Write(out.Bytes()); err != nil {
		t.Fatal(err)
	}
	runs, err := report.Close()
	if err != nil || !report.Complete() || len(runs) != 1 {
		t.Fatalf("report: %v, %v\n%s", runs, err, &out)
	}
	names := report.SkippedTests()[pkg]
	if len(names) != 1 || names[0] != "TestCases/db.+|read" {
		t.Fatalf("skips: %v", names)
	}
	t.Setenv("GRAFT_TEST_PG_DSN", "synthetic")
	out.Reset()
	if err := rerun(&out, pkg, names, nil); err != nil {
		t.Fatalf("rerun: %v\n%s", err, &out)
	}
}

func TestMissingSkipResult(t *testing.T) {
	for _, test := range []string{"TestCases", "TestCases/other"} {
		data, err := json.Marshal(map[string]string{"Package": "example", "Test": test, "Action": "pass"})
		if err != nil {
			t.Fatal(err)
		}
		if err := verify(bytes.NewReader(data), "example", []string{"TestCases/db"}); err == nil {
			t.Fatalf("%s passing hid a missing subtest", test)
		}
	}
}
