package testutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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
import ("fmt"; "os"; "testing")
func TestAlpha(t *testing.T) { fmt.Printf("pid %d;\n", os.Getpid()); fmt.Println("PASS"); fmt.Print("no end") }
func TestGamma(t *testing.T) { t.Skip("skip marker") }
func TestDelta(t *testing.T) { t.Run("child", func(t *testing.T) { t.Log("child ran") }) }
func TestSolo(t *testing.T) { fmt.Printf("pid %d;\n", os.Getpid()); fmt.Println("FAIL"); fmt.Print("no end") }
func TestZuluFailure(t *testing.T) { t.Error("beta failed") }
func TestMark(t *testing.T) { for _, v := range os.Environ() { t.Log(v) } }
`)
	output, code := probeGoTest(t, dir, nil, "-json", "-count=1")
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
	markers := strings.Count(raw, "\x16PASS") + strings.Count(raw, "\x16FAIL")
	if markers != 1 || len(lines) == 0 || lines[len(lines)-1] != "\x16FAIL" {
		t.Errorf("raw test2json output should end with one prefixed FAIL marker, got %d markers:\n%q", markers, raw)
	}
	for name, line := range map[string]string{"TestAlpha": "PASS\n", "TestSolo": "FAIL\n"} {
		if !slices.ContainsFunc(events, func(e testEvent) bool { return e.Test == name && e.Output == line }) {
			t.Errorf("%s printed %q, which is lost:\n%s", name, line, output)
		}
	}
	if n := processes(output); n != 2 {
		t.Errorf("the tests ran in %d processes, want 2:\n%s", n, output)
	}
	if strings.Contains(output, splitByEnv) {
		t.Errorf("a test sees the mark of a part:\n%s", output)
	}
	// Runs of one process: of chosen tests and those whose flag asks for one.
	for _, flag := range []string{"-run=.", "-failfast", "-shuffle=on", "-count=2", "-cover"} {
		if out, _ := probeGoTest(t, dir, nil, "-json", flag); processes(out) != 1 {
			t.Errorf("with %s the tests ran in %d processes, want 1:\n%s", flag, processes(out), out)
		}
	}
}

// A part that gets as far as splitting stops: otherwise each would start the
// next until no process is left on the machine. The tests are not split here by
// a part's flags, so only the mark of the parent stands in the way.
func TestSplitTestsPartDoesNotSplit(t *testing.T) {
	root := repositoryRoot(t)
	dir := t.TempDir()
	writeProbe(t, dir, root, `package probe
import "testing"
func TestAlpha(t *testing.T) { t.Log("ran") }
func TestBeta(t *testing.T) { t.Log("ran") }
`)
	binary := buildProbe(t, dir)
	cmd := exec.Command(binary, "-test.v")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), splitByEnv+"="+strconv.Itoa(os.Getpid()))
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "a part was about to split again") || strings.Contains(string(output), "ran") {
		t.Fatalf("a part split again: %v\n%s", err, output)
	}
}

// The flags of a part take effect whatever ends the flags of the run, and the
// tests still see what stands after them.
func TestSplitTestsWithArguments(t *testing.T) {
	root := repositoryRoot(t)
	dir := t.TempDir()
	writeProbe(t, dir, root, `package probe
import ("flag"; "fmt"; "os"; "testing")
func TestAlpha(t *testing.T) { fmt.Printf("pid %d; %q\n", os.Getpid(), flag.Args()) }
func TestBeta(t *testing.T) { fmt.Printf("pid %d; %q\n", os.Getpid(), flag.Args()) }
`)
	binary := buildProbe(t, dir)
	for _, c := range []struct {
		args []string
		seen string
	}{
		{[]string{"--", "-run", "Trim"}, `["-run" "Trim"]`},
		{[]string{"word", "-run", "Trim"}, `["word" "-run" "Trim"]`},
	} {
		log := filepath.Join(t.TempDir(), "log")
		for _, logFlag := range [][]string{{"-test.testlogfile=" + log}, {"--test.testlogfile", log}} {
			cmd := exec.Command(binary, slices.Concat(logFlag, c.args)...)
			cmd.Dir = dir
			output, err := cmd.CombinedOutput()
			if err != nil || processes(string(output)) != 2 || strings.Count(string(output), c.seen) != 2 {
				t.Errorf("with %s and %q: %v, want 2 processes that see %s:\n%s", logFlag, c.args, err, c.seen, output)
			}
			// The joined log has such a line for each part.
			if data, err := os.ReadFile(log); err != nil || strings.Count(string(data), "chdir ") != 2 {
				t.Errorf("with %s and %q the test log is not of 2 parts: %v\n%s", logFlag, c.args, err, data)
			}
			if err := os.RemoveAll(log); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// processes counts the processes that say "pid N;" in output.
func processes(output string) int {
	pids := map[string]bool{}
	for _, pid := range regexp.MustCompile(`pid \d+;`).FindAllString(output, -1) {
		pids[pid] = true
	}
	return len(pids)
}

func TestStatusFilter(t *testing.T) {
	for _, c := range []struct{ marker, output, want string }{
		{"", "PASS\nof a test\nno endPASS\nFAIL\n", "PASS\nof a test\nno endPASS\nFAIL\n"},
		{"\x16", "PASS\nof a test\nno end\x16FAIL\nafter\n", "PASS\nof a test\nno endafter\n"},
		{"\x16", "one\n\x16PASS\ntwo", "one\ntwo"},
	} {
		for _, size := range []int{1, len(c.output)} { // however the writes cut the lines
			var got bytes.Buffer
			w := &statusFilter{dst: &got, marker: c.marker}
			for part := range slices.Chunk([]byte(c.output), size) {
				if _, err := w.Write(part); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.close(); err != nil || got.String() != c.want {
				t.Errorf("statusFilter(%q) of %q by %d = %q, %v; want %q", c.marker, c.output, size, got.String(), err, c.want)
			}
		}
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
	output, code := probeGoTest(t, dir, nil, "-json", "-count=1")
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
	output, code := probeGoTest(t, dir, nil, "-json", "-count=1")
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
	cmd.Env = append(append(os.Environ(), "GOWORK=off", "GOFLAGS="), env...)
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

func buildProbe(t *testing.T, dir string) string {
	t.Helper()
	binary := filepath.Join(dir, "probe.test")
	build := exec.Command("go", "test", "-c", "-o", binary)
	build.Dir = dir
	build.Env = append(os.Environ(), "GOWORK=off")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build probe binary: %v\n%s", err, output)
	}
	return binary
}

func runProbeBinary(t *testing.T, dir string) string {
	t.Helper()
	binary := buildProbe(t, dir)
	logs := t.TempDir()
	cmd := exec.Command(binary, "-test.v=test2json", "-test.testlogfile="+filepath.Join(logs, "log"))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("probe binary unexpectedly passed")
	}
	if left, err := filepath.Glob(filepath.Join(logs, "*")); err != nil || len(left) != 1 {
		t.Errorf("beside the test log there is %q, %v", left, err)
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
