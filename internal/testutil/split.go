package testutil

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

const (
	testLogHeader = "# test log\n"
	// splitByEnv names to a part the process that started it.
	splitByEnv = "GRAFT_TEST_SPLIT_BY"
)

// SplitTests runs the tests of a package in as many processes at once, all
// under one go test, and ends this process with their result. It is the first
// call of TestMain: tests that set the environment take turns in one process,
// and only processes of their own let them run side by side. It returns, and
// the tests run here as ever, in a run of chosen tests, as each part is, and
// with a flag that means one process, such as a profile or a random order. The
// number of parts is one a measurement chose.
func SplitTests(parts int) {
	flag.Parse()
	isPart := os.Getenv(splitByEnv) == strconv.Itoa(os.Getppid())
	// What the tests of the part start is no part.
	if err := os.Unsetenv(splitByEnv); err != nil {
		fmt.Fprintln(os.Stderr, "split tests:", err)
		os.Exit(1)
	}
	if parts < 2 || splitDisabled() {
		return
	}
	if isPart {
		// Its parts would split in their turn, until the machine has no process
		// left for anyone.
		fmt.Fprintln(os.Stderr, "split tests: a part was about to split again")
		os.Exit(1)
	}
	passed, err := splitTests(parts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "split tests:", err)
	}
	result, code := "PASS", 0
	if err != nil || !passed {
		result, code = "FAIL", 1
	}
	fmt.Fprintln(os.Stdout, statusMarker()+result)
	os.Exit(code)
}

// testPart is one process of the split tests.
type testPart struct {
	names  []string
	log    string // what its tests read, as testing tells go test; "" when it did not ask
	output bytes.Buffer
	err    error
}

func splitTests(parts int) (passed bool, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return false, fmt.Errorf("the package's directory: %w", err)
	}
	var listed bytes.Buffer
	if err := runSelf(&listed, os.Stderr, "-test.list", "^(Test|Example|Fuzz)"); err != nil {
		return false, fmt.Errorf("list the tests: %w", err)
	}
	names := strings.Fields(listed.String())
	if len(names) == 0 {
		return false, errors.New("the list of tests is empty")
	}
	split := make([]testPart, min(parts, len(names)))
	for i, name := range names {
		part := &split[i%len(split)]
		part.names = append(part.names, name)
	}
	logPath, marker := flagString("test.testlogfile"), statusMarker()
	live := &statusFilter{dst: os.Stdout, marker: marker}
	var running sync.WaitGroup
	for i := range split {
		part := &split[i]
		args := []string{"-test.run", "^(" + strings.Join(part.names, "|") + ")$"}
		if logPath != "" {
			// go test removes the directory of its log itself.
			part.log = fmt.Sprintf("%s.part-%d", logPath, i+1)
			args = append(args, "-test.testlogfile", part.log)
		}
		// The first part is seen as it goes, the others after it, each whole.
		var stdout, stderr io.Writer = &part.output, &part.output
		if i == 0 {
			stdout, stderr = live, os.Stderr
		}
		running.Go(func() {
			part.err = runSelf(stdout, stderr, args...)
		})
	}
	running.Wait()
	passed = true
	err = live.close()
	for i := range split {
		part := &split[i]
		whole := &statusFilter{dst: os.Stdout, marker: marker}
		_, writeErr := whole.Write(part.output.Bytes())
		err = errors.Join(err, writeErr, whole.close())
		if part.err != nil {
			passed = false
			fmt.Fprintf(os.Stderr, "split tests: part %d of %d failed: %v\n", i+1, len(split), part.err)
		}
	}
	return passed, errors.Join(err, joinTestLogs(logPath, cwd, split))
}

// runSelf runs this test binary with the flags of this run and args, one of
// which is of splitDisabled: SplitTests returns there at once. They stand
// first: after "--" or a word that is no flag, package flag reads none.
func runSelf(stdout, stderr io.Writer, args ...string) error {
	cmd := exec.Command(os.Args[0], append(args, callerArgs()...)...) //nolint:self-exec-in-test // args have -test.run or -test.list, with which SplitTests starts nothing.
	cmd.Env = append(os.Environ(), splitByEnv+"="+strconv.Itoa(os.Getpid()))
	cmd.Stdout, cmd.Stderr = stdout, stderr
	dieWithParent(cmd)
	// The death of the parent is that of the thread that started the child.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return cmd.Run()
}

func splitDisabled() bool {
	disabled := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "test.run", "test.list", "test.bench", "test.fuzz", "test.cpuprofile", "test.memprofile", "test.blockprofile",
			"test.mutexprofile", "test.trace", "test.coverprofile", "test.gocoverdir", "test.failfast", "test.shuffle":
			disabled = true
		case "test.count":
			// A part whose tests all skip does not run them again, unlike a
			// package where another test ran.
			disabled = disabled || f.Value.String() != "1"
		}
	})
	return disabled
}

func flagString(name string) string {
	if f := flag.Lookup(name); f != nil {
		return f.Value.String()
	}
	return ""
}

// callerArgs are the arguments of this process but the log of what the tests
// read: each part has a log of its own.
func callerArgs() []string {
	var kept []string
	for i := 1; i < len(os.Args); i++ {
		name, _, hasValue := strings.Cut(os.Args[i], "=")
		if name != "-test.testlogfile" && name != "--test.testlogfile" {
			kept = append(kept, os.Args[i])
		} else if !hasValue {
			i++
		}
	}
	return kept
}

// joinTestLogs writes the log go test asked for: it keeps the result of the
// package by the files and variables named there. The paths of a part stand
// from the package's directory until the part changes it, so each begins with
// that directory. When a part left no log, go test gets none and does not
// keep the result.
func joinTestLogs(path, cwd string, split []testPart) error {
	if path == "" {
		return nil
	}
	all, whole := bytes.NewBufferString(testLogHeader), true
	for i := range split {
		data, err := os.ReadFile(split[i].log)
		if errors.Is(err, fs.ErrNotExist) {
			whole = false
			continue
		}
		if err := errors.Join(err, os.Remove(split[i].log)); err != nil {
			return fmt.Errorf("the test log of a part: %w", err)
		}
		lines, ok := bytes.CutPrefix(data, []byte(testLogHeader))
		whole = whole && ok
		fmt.Fprintf(all, "chdir %s\n", cwd)
		all.Write(lines)
	}
	if !whole {
		return nil
	}
	if err := os.WriteFile(path, all.Bytes(), 0o666); err != nil {
		// A cut log would name less than the tests read: the run fails, and go
		// test keeps no failed result.
		return fmt.Errorf("the test log: %w", err)
	}
	return nil
}

// statusFilter passes on all but the PASS or FAIL a part ends with under
// go test -json, where testing marks it apart from what the tests print. Read
// as the result of the package, it would end it too early. With no mark it
// passes on everything: then these lines are only for the eye.
type statusFilter struct {
	dst    io.Writer
	marker string
	line   []byte // a line without its end yet
}

func (w *statusFilter) Write(p []byte) (int, error) {
	if w.marker == "" {
		return w.dst.Write(p)
	}
	w.line = append(w.line, p...)
	end := bytes.LastIndexByte(w.line, '\n') + 1
	out := bytes.ReplaceAll(w.line[:end], []byte(w.marker+"PASS\n"), nil)
	out = bytes.ReplaceAll(out, []byte(w.marker+"FAIL\n"), nil)
	w.line = append(w.line[:0], w.line[end:]...)
	if _, err := w.dst.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *statusFilter) close() error {
	_, err := w.dst.Write(w.line)
	return err
}

// statusMarker is what testing puts before the result for go test -json.
func statusMarker() string {
	if flagString("test.v") == "test2json" {
		return "\x16"
	}
	return ""
}
