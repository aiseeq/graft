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
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const (
	splitPartEnv  = "GRAFT_TEST_SPLIT_PART"
	testLogHeader = "# test log\n"
)

// SplitTests runs the tests of a package in as many processes at once, all
// under one go test, and ends this process with their result. It is the first
// call of TestMain: tests that set the environment take turns in one process,
// and only processes of their own let them run side by side. It returns, and
// the tests run here as ever, in a part and in a run of chosen tests, of a
// benchmark, with a profile or with coverage. The number of parts is one a
// measurement chose.
func SplitTests(parts int) {
	flag.Parse()
	if os.Getenv(splitPartEnv) != "" || parts < 2 || splitDisabled() {
		return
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
	log    string // what its tests read, as testing tells go test
	output bytes.Buffer
	err    error
}

func splitTests(parts int) (passed bool, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return false, fmt.Errorf("the package's directory: %w", err)
	}
	dir, err := os.MkdirTemp("", "graft-test-split-")
	if err != nil {
		return false, fmt.Errorf("temporary directory: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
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
	live := &statusFilter{dst: os.Stdout}
	var running sync.WaitGroup
	for i := range split {
		part := &split[i]
		part.log = filepath.Join(dir, fmt.Sprintf("part-%d.log", i+1))
		// The first part is seen as it goes, the others after it, each whole.
		var stdout, stderr io.Writer = &part.output, &part.output
		if i == 0 {
			stdout, stderr = live, os.Stderr
		}
		running.Go(func() {
			part.err = runSelf(stdout, stderr, "-test.run", "^("+strings.Join(part.names, "|")+")$", "-test.testlogfile", part.log)
		})
	}
	running.Wait()
	passed = true
	err = live.close()
	for i := range split {
		part := &split[i]
		_, writeErr := os.Stdout.Write(withoutStatus(part.output.Bytes()))
		err = errors.Join(err, writeErr)
		if part.err != nil {
			passed = false
			fmt.Fprintf(os.Stderr, "split tests: part %d of %d failed: %v\n", i+1, len(split), part.err)
		}
	}
	return passed, errors.Join(err, joinTestLogs(cwd, split))
}

// runSelf runs this test binary as a part, with the flags of this run and args.
func runSelf(stdout, stderr io.Writer, args ...string) error {
	cmd := exec.Command(os.Args[0], append(callerArgs(), args...)...) //nolint:self-exec-in-test // SplitTests returns at once in a process with splitPartEnv, so a part starts none.
	cmd.Env = append(os.Environ(), splitPartEnv+"=1")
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
			"test.mutexprofile", "test.trace", "test.coverprofile", "test.gocoverdir":
			disabled = true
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
		switch arg := os.Args[i]; {
		case arg == "-test.testlogfile":
			i++
		case !strings.HasPrefix(arg, "-test.testlogfile="):
			kept = append(kept, arg)
		}
	}
	return kept
}

// joinTestLogs writes the log go test asked for: it keeps the result of the
// package by the files and variables named there. The paths of a part stand
// from the package's directory until the part changes it, so each begins with
// that directory. When a part left no log, go test gets none and does not
// keep the result.
func joinTestLogs(cwd string, split []testPart) error {
	path := flagString("test.testlogfile")
	if path == "" {
		return nil
	}
	all := bytes.NewBufferString(testLogHeader)
	for i := range split {
		data, err := os.ReadFile(split[i].log)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("the test log of a part: %w", err)
		}
		lines, ok := bytes.CutPrefix(data, []byte(testLogHeader))
		if !ok {
			return nil
		}
		fmt.Fprintf(all, "chdir %s\n", cwd)
		all.Write(lines)
	}
	if err := os.WriteFile(path, all.Bytes(), 0o666); err != nil {
		// A cut log would name less than the tests read: the run fails, and go
		// test keeps no failed result.
		return fmt.Errorf("the test log: %w", err)
	}
	return nil
}

// statusFilter passes on all but the PASS or FAIL a part ends with.
type statusFilter struct {
	dst     io.Writer
	pending []byte
}

func (w *statusFilter) Write(p []byte) (int, error) {
	w.pending = append(w.pending, p...)
	end := bytes.LastIndexByte(w.pending, '\n') + 1
	if _, err := w.dst.Write(withoutStatus(w.pending[:end])); err != nil {
		return 0, err
	}
	w.pending = append(w.pending[:0], w.pending[end:]...)
	return len(p), nil
}

func (w *statusFilter) close() error {
	_, err := w.dst.Write(w.pending)
	return err
}

// withoutStatus is output without its lines of the result of a whole binary.
func withoutStatus(output []byte) []byte {
	var kept []byte
	for line := range bytes.Lines(output) {
		if !isStatusLine(line) {
			kept = append(kept, line...)
		}
	}
	return kept
}

// isStatusLine reports whether line is the result of a whole test binary, with
// the mark testing puts before it for go test -json or without.
func isStatusLine(line []byte) bool {
	text := strings.TrimPrefix(string(line), "\x16")
	return text == "PASS\n" || text == "FAIL\n"
}

func statusMarker() string {
	if flagString("test.v") == "test2json" {
		return "\x16"
	}
	return ""
}
