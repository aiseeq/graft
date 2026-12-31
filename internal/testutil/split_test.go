package testutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testEvent struct {
	Action  string
	Test    string
	Output  string
	Elapsed float64
}

func TestSplitTestsProbe(t *testing.T) {
	root := repositoryRoot(t)
	dir := t.TempDir()
	writeProbe(t, dir, root, `package probe
import ("os"; "testing")
func TestRouting(t *testing.T) { if os.Getenv("GRAFT_TEST_SPLIT_EXPECT_SPLIT") != "" && os.Getenv("GRAFT_TEST_SPLIT_PART") == "" { t.Fatal("package was not split") } }
func TestAlpha(t *testing.T) { t.Log("alpha ran") }
func TestGamma(t *testing.T) { t.Skip("skip marker") }
func TestDelta(t *testing.T) { t.Run("child", func(t *testing.T) { t.Log("child ran") }) }
func TestSolo(t *testing.T) { if os.Getenv("GRAFT_TEST_SPLIT_EXPECT_SINGLE") != "" && os.Getenv("GRAFT_TEST_SPLIT_PART") != "" { t.Fatal("single run was split") } }
func TestZuluFailure(t *testing.T) { t.Error("beta failed") }
`)
	output, code := probeGoTest(t, dir, []string{"GRAFT_TEST_SPLIT_EXPECT_SPLIT=1"}, "-json", "-count=1")
	if code == 0 {
		t.Fatal("expected the probe package to fail")
	}
	events := parseEvents(t, output)
	want := map[string]string{"TestAlpha": "pass", "TestZuluFailure": "fail", "TestGamma": "skip", "TestDelta": "pass", "TestDelta/child": "pass"}
	got := map[string]string{}
	for _, event := range events {
		if event.Test != "" && (event.Action == "pass" || event.Action == "fail" || event.Action == "skip") {
			got[event.Test] = event.Action
		}
	}
	for name, action := range want {
		if got[name] != action {
			t.Errorf("event %s = %q, want %q; output:\n%s", name, got[name], action, output)
		}
	}
	packageFailures := 0
	statusLines := 0
	for _, event := range events {
		if event.Action == "fail" && event.Test == "" {
			packageFailures++
		}
		if event.Action == "output" && event.Test == "" && (event.Output == "PASS\n" || event.Output == "FAIL\n") {
			statusLines++
		}
	}
	if packageFailures != 1 {
		t.Errorf("package should have one failure event, got %d:\n%s", packageFailures, output)
	}
	if statusLines != 1 {
		t.Errorf("package should have one final status line, got %d:\n%s", statusLines, output)
	}
	raw := runProbeBinary(t, dir)
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	markers := 0
	for _, line := range lines {
		if isStatusLine([]byte(line + "\n")) {
			markers++
		}
	}
	if markers != 1 || len(lines) == 0 || lines[len(lines)-1] != "\x16FAIL" {
		t.Errorf("raw test2json output should end with one prefixed FAIL marker, got %d markers:\n%q", markers, raw)
	}
	if out, code := probeGoTest(t, dir, []string{"GRAFT_TEST_SPLIT_EXPECT_SINGLE=1"}, "-json", "-count=1", "-run", "^TestSolo$"); code != 0 {
		t.Fatalf("a selected test was split or failed (exit %d):\n%s", code, out)
	}
}

func TestStatusOfAPartIsDroppedBeforeTrailingOutput(t *testing.T) {
	const output = "before\n\x16PASS\nafter\nPASS: not a result\nend"
	const want = "before\nafter\nPASS: not a result\nend"
	if got := string(withoutStatus([]byte(output))); got != want {
		t.Errorf("withoutStatus = %q, want %q", got, want)
	}
	var live bytes.Buffer
	w := &statusFilter{dst: &live}
	for _, b := range []byte(output) { // however the writes cut the lines
		if _, err := w.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.close(); err != nil || live.String() != want {
		t.Errorf("statusFilter = %q, %v; want %q", live.String(), err, want)
	}
}

func TestSplitTestsPanicIsReported(t *testing.T) {
	root := repositoryRoot(t)
	dir := t.TempDir()
	writeProbe(t, dir, root, `package probe
import "testing"
func TestAlpha(t *testing.T) { t.Log("alpha ran") }
func TestCrash(t *testing.T) { panic("probe panic") }
`)
	output, code := probeGoTest(t, dir, []string{"GRAFT_TEST_SPLIT_EXPECT_SPLIT=1"}, "-json", "-count=1")
	if code == 0 || !strings.Contains(output, "probe panic") || !strings.Contains(output, "split tests: part 2 of 2 failed: exit status 2") {
		t.Fatalf("panic was not reported as a part failure (exit %d):\n%s", code, output)
	}
}

func TestSplitTestsSignalIsReported(t *testing.T) {
	root := repositoryRoot(t)
	dir := t.TempDir()
	writeProbe(t, dir, root, `package probe
import ("os"; "syscall"; "testing")
func TestAlpha(t *testing.T) { t.Log("alpha ran") }
func TestKilled(t *testing.T) { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL) }
`)
	output, code := probeGoTest(t, dir, []string{"GRAFT_TEST_SPLIT_EXPECT_SPLIT=1"}, "-json", "-count=1")
	if code != 1 || !strings.Contains(output, "split tests: part 2 of 2 failed: signal: killed") {
		t.Fatalf("signal termination was not identified (exit %d):\n%s", code, output)
	}
}

func TestSplitTestsCacheTracksLaterPartInput(t *testing.T) {
	root := repositoryRoot(t)
	dir := t.TempDir()
	input := filepath.Join(dir, "input.txt")
	if err := os.WriteFile(input, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The first part ends in another directory: the paths of the next one
	// still stand from the package's.
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(input, old, old); err != nil {
		t.Fatal(err)
	}
	writeProbe(t, dir, root, `package probe
import ("os"; "testing")
func TestAlpha(t *testing.T) { if err := os.Chdir("sub"); err != nil { t.Fatal(err) } }
func TestBeta(t *testing.T) { b, err := os.ReadFile("input.txt"); if err != nil { t.Fatal(err) }; if string(b) != "before" { t.Fatal("changed input") } }
`)
	for i := range 2 {
		out, code := probeGoTest(t, dir, nil, ".")
		if code != 0 {
			t.Fatalf("run %d failed:\n%s", i, out)
		}
		if i == 1 && !strings.Contains(out, "(cached)") {
			t.Fatalf("second run was not cached:\n%s", out)
		}
	}
	if err := os.WriteFile(input, []byte("after"), 0o600); err != nil {
		t.Fatal(err)
	}
	newTime := time.Now().Add(-time.Second)
	if err := os.Chtimes(input, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	out, code := probeGoTest(t, dir, nil, ".")
	if code == 0 || strings.Contains(out, "(cached)") || !strings.Contains(out, "changed input") {
		t.Fatalf("later-part input change did not invalidate cache (exit %d):\n%s", code, out)
	}
}

func writeProbe(t *testing.T, dir, root, tests string) {
	t.Helper()
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	modText := strings.Replace(string(mod), "module github.com/aiseeq/graft/v2", "module github.com/aiseeq/graft/v2/internal/probe", 1)
	modText += "\nrequire github.com/aiseeq/graft/v2 v2.0.0\nreplace github.com/aiseeq/graft/v2 => " + root + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(modText), 0o600); err != nil {
		t.Fatal(err)
	}
	main := `package probe
import ("os"; "testing"; "github.com/aiseeq/graft/v2/internal/testutil")
func TestMain(m *testing.M) { testutil.SplitTests(2); os.Exit(m.Run()) }
`
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main_test.go"), []byte(main), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probe_test.go"), []byte(tests), 0o600); err != nil {
		t.Fatal(err)
	}
}

// probeGoTest runs go test in dir with env added and returns what it printed
// and its exit code.
func probeGoTest(t *testing.T, dir string, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("go", append([]string{"test"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GOWORK=off"), env...)
	data, err := cmd.CombinedOutput()
	if err == nil {
		return string(data), 0
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return string(data), exit.ExitCode()
	}
	t.Fatalf("go test: %v\n%s", err, data)
	return "", 1
}

func runProbeBinary(t *testing.T, dir string) string {
	t.Helper()
	binary := filepath.Join(dir, "probe.test")
	build := exec.Command("go", "test", "-c", "-o", binary)
	build.Dir = dir
	build.Env = append(os.Environ(), "GOWORK=off")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build probe binary: %v\n%s", err, output)
	}
	cmd := exec.Command(binary, "-test.v=test2json")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GRAFT_TEST_SPLIT_EXPECT_SPLIT=1")
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("probe binary unexpectedly passed")
	}
	return string(output)
}

func parseEvents(t *testing.T, output string) []testEvent {
	t.Helper()
	var events []testEvent
	for line := range strings.SplitSeq(output, "\n") {
		if line == "" {
			continue
		}
		var event testEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("invalid go test JSON %q: %v", line, err)
		}
		events = append(events, event)
	}
	return events
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(filepath.Join(cwd, "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(root)
}
