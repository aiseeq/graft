//go:build linux

package proc

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

// stoppable is a command with $1 the directory dir that StopOnCancel ends
// with grace, under a reaper for a local step and alone for a remote client.
func stoppable(t *testing.T, reaped bool, grace time.Duration, argv ...string) (*exec.Cmd, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if reaped {
		Reap(cmd)
	}
	StopOnCancel(cmd, grace, func(err error) { t.Error(err) })
	return cmd, cancel
}

func start(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
}

// stubbornEnv names the file where TestStubbornCommand writes its signals.
const stubbornEnv = "GRAFT_TEST_STUBBORN"

// TestStubbornCommand is a command for the tests below: it appends every
// SIGINT and SIGTERM to a file and runs on.
func TestStubbornCommand(t *testing.T) {
	path := os.Getenv(stubbornEnv)
	if path == "" {
		t.Skip("a command of the stop tests")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	if _, err := f.WriteString("ready\n"); err != nil {
		t.Fatal(err)
	}
	end := time.After(30 * time.Second)
	for {
		select {
		case s := <-sigs:
			if _, err := f.WriteString(s.String() + "\n"); err != nil {
				t.Fatal(err)
			}
		case <-end:
			return
		}
	}
}

func stubborn(t *testing.T, reaped bool, grace time.Duration) (*exec.Cmd, func(), string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signals")
	t.Setenv(stubbornEnv, path)
	cmd, cancel := stoppable(t, reaped, grace, os.Args[0], "-test.run=^TestStubbornCommand$")
	return cmd, cancel, path
}

// A stopped step gets SIGINT, the grace, SIGTERM, a grace and SIGKILL,
// whether it runs here or is the client of a remote host.
func TestStopOrder(t *testing.T) {
	const grace = time.Second // a loaded machine still delivers a signal within it
	for name, reaped := range map[string]bool{"local": true, "remote client": false} {
		t.Run(name, func(t *testing.T) {
			cmd, cancel, path := stubborn(t, reaped, grace)
			start(t, cmd)
			waitFile(t, path)
			cancel()
			began := time.Now()
			if sig := signalOf(t, cmd.Wait()); sig != syscall.SIGKILL {
				t.Errorf("the command ended by %v, want SIGKILL", sig)
			}
			if took := time.Since(began); took < 2*grace {
				t.Errorf("the command had %v, want both graces of %v", took, grace)
			}
			if got := waitFile(t, path); got != "ready\ninterrupt\nterminated" {
				t.Errorf("signals %q, want SIGINT, then SIGTERM", got)
			}
		})
	}
}

// Ctrl-C reaches the step's group from the terminal, and graft's own stop
// adds no second SIGINT; another Ctrl-C ends the grace.
func TestStopAfterTerminalInterrupt(t *testing.T) {
	cmd, cancel, path := stubborn(t, true, 20*time.Second)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	start(t, cmd)
	ctrlC := func() {
		if err := unix.Kill(-cmd.Process.Pid, unix.SIGINT); err != nil {
			t.Fatal(err)
		}
	}
	signals := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); waitFile(t, path) != want; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("signals %q, want %q", waitFile(t, path), want)
			}
		}
	}
	signals("ready")
	ctrlC()
	signals("ready\ninterrupt")
	cancel()
	time.Sleep(300 * time.Millisecond) //nolint:test-fixed-sleep-before-assert // a second SIGINT would come now
	signals("ready\ninterrupt")
	ctrlC()
	signals("ready\ninterrupt\ninterrupt\nterminated")
	ctrlC()
	if sig := signalOf(t, cmd.Wait()); sig != syscall.SIGKILL {
		t.Errorf("the command ended by %v, want SIGKILL", sig)
	}
}

// A process the command left has the step's grace for its cleanup, though
// the command itself ends at once.
func TestStopLetsDescendantCleanUp(t *testing.T) {
	dir := t.TempDir()
	cmd, cancel := stoppable(t, true, 20*time.Second, "sh", "-c", `sh -c 'trap "sleep 3; echo done > \"$1/cleaned\"; exit" TERM
echo $$ > "$1/pid"
while :; do sleep 0.05; done' sh "$1" &
while :; do sleep 0.05; done`, "sh", dir)
	start(t, cmd)
	pid := pidIn(t, filepath.Join(dir, "pid"))
	cancel()
	if err := cmd.Wait(); err == nil {
		t.Error("the stopped step succeeded")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "cleaned")); err != nil || string(data) != "done\n" {
		t.Errorf("the cleanup was cut short: %q, %v", data, err)
	}
	if running(pid) {
		t.Errorf("%d outlived the step", pid)
	}
}

// Each process gets first the signal it cleans up on.
func TestFirstSignal(t *testing.T) {
	path, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		t.Fatal(err)
	}
	shell := filepath.Base(path)
	for _, c := range []struct {
		name string
		argv []string
		want unix.Signal
		// after is the program the command starts as and leaves by exec.
		after string
	}{
		{"plain", []string{"sleep", "30"}, unix.SIGINT, ""},
		{"ignores SIGINT", []string{"sh", "-c", "trap '' INT; exec sleep 30"}, unix.SIGTERM, shell},
		{"shell", []string{"sh", "-c", "sleep 30; :"}, unix.SIGTERM, ""},
		{"handles SIGTERM only", []string{"python3", "-Ic", `import signal, time
signal.signal(signal.SIGINT, signal.SIG_DFL)
signal.signal(signal.SIGTERM, lambda *a: None)
print("ready", flush=True)
time.sleep(30)`}, unix.SIGTERM, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := exec.LookPath(c.argv[0]); err != nil {
				t.Skip(err)
			}
			cmd := exec.Command(c.argv[0], c.argv[1:]...)
			start(t, cmd)
			t.Cleanup(func() {
				_ = akitproc.SignalCmd(cmd, syscall.SIGKILL)
				_ = cmd.Wait()
			})
			program := func() string {
				exe, _ := os.Readlink("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/exe")
				return filepath.Base(exe)
			}
			for deadline := time.Now().Add(5 * time.Second); c.after == program() || firstSignal(cmd.Process.Pid) != c.want; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("first signal %v, want %v", firstSignal(cmd.Process.Pid), c.want)
				}
			}
		})
	}
}

// A step stopped once its command ended by itself gives what the command left
// the time a stopped step has, not what an orphan has.
func TestStopOfEndedStepLetsOrphanCleanUp(t *testing.T) {
	dir := t.TempDir()
	cmd, _ := stoppable(t, true, 20*time.Second, "sh", "-c", `sh -c 'trap "sleep 3; echo done > \"$1/cleaned\"; exit" TERM
while [ "$(ps -o ppid= -p $$ | tr -d " ")" != "$2" ]; do sleep 0.01; done
kill -TERM "$2"
while :; do sleep 0.05; done' sh "$1" "$PPID" &
exit 0`, "sh", dir)
	start(t, cmd)
	if err := cmd.Wait(); err != nil {
		t.Errorf("the command's exit 0 became %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "cleaned")); err != nil || string(data) != "done\n" {
		t.Errorf("the cleanup was cut short: %q, %v", data, err)
	}
}

// The steps of a graft below are left to it; a reaper whose graft is gone
// is not.
func TestNestedStepsAreLeftToTheirGraft(t *testing.T) {
	dir := t.TempDir()
	cmd := reaped(t, dir, `echo $$ > "$1/command"; exec sleep 30`)
	command := pidIn(t, filepath.Join(dir, "command"))
	reaper := cmd.Process.Pid
	t.Cleanup(func() {
		_ = akitproc.SignalCmd(cmd, syscall.SIGTERM)
		_ = cmd.Wait()
	})
	if got, _ := splitNestedSteps([]int{reaper, command}); !slices.Equal(got, []int{reaper}) {
		t.Errorf("a reaper that is this process's child: %v, want only itself %d", got, reaper)
	}
	// Seen from another process the reaper has a parent of its own.
	outer, _ := stoppable(t, true, time.Second, "sh", "-c", `GRAFT_TEST_NESTED="$1" "$2" -test.run='^TestNestedStop$'; :`, "sh", dir, os.Args[0])
	start(t, outer)
	waitFile(t, filepath.Join(dir, "inner"))
	if err := akitproc.SignalCmd(outer, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = outer.Wait()
	if got := waitFile(t, filepath.Join(dir, "inner")); got != "ready" {
		t.Errorf("the nested step got %q from the outer stop", got)
	}
}

// TestNestedStop is a graft of the test above, one that takes SIGINT and
// does not pass it on to its step before the outer stop goes on to SIGTERM.
func TestNestedStop(t *testing.T) {
	dir := os.Getenv("GRAFT_TEST_NESTED")
	if dir == "" {
		t.Skip("a command of TestNestedStepsAreLeftToTheirGraft")
	}
	signal.Notify(make(chan os.Signal, 8), syscall.SIGINT, syscall.SIGTERM)
	t.Setenv(stubbornEnv, filepath.Join(dir, "inner"))
	cmd := exec.Command(os.Args[0], "-test.run=^TestStubbornCommand$")
	Reap(cmd)
	_ = cmd.Run()
}

// A stop removes the build directories the step's test binary lies in and
// its compiler works in, and none that another process names or that was there
// before the step: they may be of somebody else's build.
func TestStopRemovesGoBuildDir(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work := func(name string) string {
		b001 := filepath.Join(dir, name, "b001")
		if err := os.MkdirAll(b001, 0o755); err != nil {
			t.Fatal(err)
		}
		return b001
	}
	program := func(path string) string {
		data, err := os.ReadFile("/proc/self/exe")
		if err == nil {
			err = os.MkdirAll(filepath.Dir(path), 0o755)
		}
		if err == nil {
			err = os.WriteFile(path, data, 0o755)
		}
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	compiler := program(filepath.Join(dir, "goroot/pkg/tool/linux_amd64/compile"))
	program(filepath.Join(work("go-build1"), "older.test"))
	if err := os.Symlink(dir, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // the directory's clock ticks more coarsely than time.Now
	t.Setenv(stubbornEnv, filepath.Join(dir, "signals"))
	cmd, cancel := stoppable(t, true, 500*time.Millisecond, "bash", "-c", `cd "$1" || exit
while [ ! -e go ]; do sleep 0.01; done
run() { "$@" & }
run go-build1/b001/older.test -test.run='^TestStubbornCommand$'
run go-build2/b001/own.test -test.run='^TestStubbornCommand$' "$1/go-build3/b001/x"
run "$2" -test.run='^TestStubbornCommand$' -- -o "$1/go-build4/b001/_pkg_.a" -X="$1/go-build5/b001/x" "$1/link/go-build6/b001/x"
run sh -c 'while :; do sleep 0.05; done' "$1/go-build7/b001/x"
run cat "$1/go-build8/b001/fifo"
(exec -a "$1/go-build9/b001/x" sleep 30) &
wait`, "bash", dir, compiler)
	start(t, cmd)
	// Made after the step's start, as by a build beside it.
	time.Sleep(20 * time.Millisecond)
	program(filepath.Join(work("go-build2"), "own.test"))
	for _, n := range []string{"3", "4", "5", "6", "7", "8", "9"} {
		work("go-build" + n)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "go-build8/b001/fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	named := func(pid int) string {
		argv, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
		if err != nil {
			return ""
		}
		return string(argv)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		pids, err := descendants(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		var argv strings.Builder
		for _, pid := range pids {
			argv.WriteString(named(pid))
		}
		signals, _ := os.ReadFile(filepath.Join(dir, "signals"))
		if strings.Contains(argv.String(), "/go-build7/") && strings.Contains(argv.String(), "/go-build8/") &&
			strings.Contains(argv.String(), "/go-build9/b001/x\x0030") && strings.Count(string(signals), "ready") == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the step's processes did not start: %q, %q", argv.String(), signals)
		}
	}
	cancel()
	_ = cmd.Wait()
	left, err := filepath.Glob(filepath.Join(dir, "go-build*"))
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, n := range []string{"1", "3", "5", "6", "7", "8", "9"} {
		want = append(want, filepath.Join(dir, "go-build"+n))
	}
	if !slices.Equal(left, want) {
		t.Errorf("left %v, want all but the test binary's and the compiler's own: %v", left, want)
	}
}

// The same with go itself, which leaves its directory on SIGINT and SIGTERM.
// The compiler is held where the stop finds it: between two compilers no
// process tells the directory.
func TestStopRemovesDirOfInterruptedGo(t *testing.T) {
	if testing.Short() {
		t.Skip("builds part of the standard library")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOTMPDIR", dir)
	t.Setenv("GOCACHE", t.TempDir())
	cmd, cancel := stoppable(t, true, 500*time.Millisecond, "go", "build", "-p", "1", "-o", os.DevNull, "net/http")
	start(t, cmd)
	compiles := func(pid int) bool {
		argv, _ := Cmdline(pid)
		return len(argv) > 0 && filepath.Base(argv[0]) == "compile" && strings.Contains(strings.Join(argv, " "), dir+"/go-build")
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		pids, err := descendants(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(pids, func(pid int) bool {
			if !compiles(pid) || akitproc.SignalDescendant(pid, syscall.SIGSTOP) != nil {
				return false
			}
			for {
				stat, err := ReadProcessStat(pid)
				if err != nil || stat.State == "Z" || stat.State == "X" {
					return false // it ended before the signal
				}
				if stat.State == "T" {
					return compiles(pid)
				}
				time.Sleep(time.Millisecond)
			}
		}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("go started no compiler")
		}
	}
	cancel()
	_ = cmd.Wait()
	if left, err := filepath.Glob(filepath.Join(dir, "go-build*")); err != nil || len(left) > 0 {
		t.Errorf("left in GOTMPDIR: %v, %v", left, err)
	}
}

// A nested step whose graft the stop ended first is stopped as soon as the
// reaper adopts it, not a grace later.
func TestStopReachesNestedStepOfDeadGraft(t *testing.T) {
	dir := t.TempDir()
	cmd, cancel := stoppable(t, true, 20*time.Second, os.Args[0], "-test.run=^TestAbandonedStep$")
	cmd.Env = append(cmd.Env, abandonedEnv+"="+dir)
	start(t, cmd)
	pid := pidIn(t, filepath.Join(dir, "pid"))
	stopAfter(t, pid)
	began := time.Now()
	cancel()
	_ = cmd.Wait()
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("the stop took %v: the nested step got its signal with SIGTERM's round", took)
	}
	if running(pid) {
		t.Errorf("the nested step %d outlived the stop", pid)
	}
}

const abandonedEnv = "GRAFT_TEST_ABANDONED"

// TestAbandonedStep is a graft of the test above: SIGINT ends it at once and
// leaves its step.
func TestAbandonedStep(t *testing.T) {
	dir := os.Getenv(abandonedEnv)
	if dir == "" {
		t.Skip("a command of TestStopReachesNestedStepOfDeadGraft")
	}
	_ = reaped(t, dir, `echo $$ > "$1/pid"; exec sleep 30`).Wait()
}
