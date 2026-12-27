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

	"github.com/aiseeq/graft/v2/internal/testutil"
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

// undumpableEnv makes it a process whose /proc/<pid>/exe nobody else reads.
const undumpableEnv = "GRAFT_TEST_UNDUMPABLE"

// TestStubbornCommand is a command for the tests below: it appends every
// SIGINT and SIGTERM to a file and runs on.
func TestStubbornCommand(t *testing.T) {
	path := os.Getenv(stubbornEnv)
	if path == "" {
		t.Skip("a command of the stop tests")
	}
	if os.Getenv(undumpableEnv) != "" {
		if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Readlink("/proc/self/exe"); err != nil {
			t.Fatal(err)
		}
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

// headlessEnv makes the test binary a process whose main thread has ended while
// its others run on, with a stubborn command below it.
const headlessEnv = "GRAFT_TEST_HEADLESS"

// Only init is sure to run on the main thread.
func init() {
	if os.Getenv(headlessEnv) == "" {
		return
	}
	if err := os.Unsetenv(headlessEnv); err != nil {
		panic(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestStubbornCommand$")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		panic(err)
	}
	go func() {
		time.Sleep(30 * time.Second)
		os.Exit(1)
	}()
	_, _, err := unix.Syscall(unix.SYS_EXIT, 0, 0, 0)
	panic(err)
}

// The kernel calls a process whose main thread has ended a zombie while its
// other threads run, as those of a killed go do for a while on a busy machine.
// It is alive, and so is what it started: a stop ends both.
func TestStopReachesProcessWithoutMainThread(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signals")
	t.Setenv(stubbornEnv, path)
	t.Setenv(headlessEnv, "1")
	cmd, cancel := stoppable(t, true, 200*time.Millisecond, os.Args[0], "-test.run=^$")
	start(t, cmd)
	testutil.WaitFile(t, path)
	pids, err := descendants(cmd.Process.Pid)
	if err != nil || len(pids) != 2 {
		t.Fatalf("the step runs as %v, %v, want two processes", pids, err)
	}
	cancel()
	_ = cmd.Wait()
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); err == nil {
			t.Errorf("process %d outlived the stop", pid)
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
			testutil.WaitFile(t, path)
			cancel()
			began := time.Now()
			if sig := signalOf(t, cmd.Wait()); sig != syscall.SIGKILL {
				t.Errorf("the command ended by %v, want SIGKILL", sig)
			}
			if took := time.Since(began); took < 2*grace {
				t.Errorf("the command had %v, want both graces of %v", took, grace)
			}
			if got := testutil.WaitFile(t, path); got != "ready\ninterrupt\nterminated" {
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
		if err := unix.Kill(-cmd.Process.Pid, unix.SIGINT); err != nil { //nolint:raw-process-kill // The test verifies terminal Ctrl-C delivery to the child's process group.
			t.Fatal(err)
		}
	}
	signals := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); testutil.WaitFile(t, path) != want; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("signals %q, want %q", testutil.WaitFile(t, path), want)
			}
		}
	}
	signals("ready")
	ctrlC()
	signals("ready\ninterrupt")
	cancel()
	time.Sleep(300 * time.Millisecond)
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
	testutil.WaitFile(t, filepath.Join(dir, "inner"))
	if err := akitproc.SignalCmd(outer, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = outer.Wait()
	if got := testutil.WaitFile(t, filepath.Join(dir, "inner")); got != "ready" {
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

// holdDescendant stops (SIGSTOP) the first descendant of cmd whose argv is
// wanted and returns once the stop holds it.
func holdDescendant(t *testing.T, cmd *exec.Cmd, wanted func(argv []string) bool) {
	t.Helper()
	is := func(pid int) bool {
		argv, err := Cmdline(pid)
		return err == nil && wanted(argv)
	}
	held := func(pid int) bool {
		if !is(pid) || akitproc.SignalDescendant(pid, syscall.SIGSTOP) != nil {
			return false
		}
		for {
			stat, err := ReadProcessStat(pid)
			if err != nil || stat.State == "Z" || stat.State == "X" {
				return false // it ended before the signal
			}
			if stat.State == "T" {
				return is(pid)
			}
			time.Sleep(time.Millisecond)
		}
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		pids, err := descendants(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(pids, held) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the step's process did not start")
		}
	}
}

// buildTmp is a GOTMPDIR for a step's go.
func buildTmp(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOTMPDIR", dir)
	t.Setenv("GOFLAGS", "")
	return dir
}

// A stop removes the build directory of the step's go, which leaves it on
// SIGINT and SIGTERM. The tool is held where the stop finds it: between two
// tools no process tells the directory.
func TestStopRemovesDirOfInterruptedGo(t *testing.T) {
	if testing.Short() {
		t.Skip("builds part of the standard library")
	}
	for tool, argv := range map[string][]string{
		"compile": {"go", "build", "-p", "1", "-o", os.DevNull, "net/http"},
		"vet":     {"go", "vet", "errors"},
	} {
		t.Run(tool, func(t *testing.T) {
			dir := buildTmp(t)
			t.Setenv("GOCACHE", t.TempDir()) // go runs the tool to be stopped
			cmd, cancel := stoppable(t, true, 500*time.Millisecond, argv...)
			start(t, cmd)
			holdDescendant(t, cmd, func(argv []string) bool {
				return filepath.Base(argv[0]) == tool && strings.Contains(strings.Join(argv, " "), dir+"/go-build")
			})
			cancel()
			_ = cmd.Wait()
			if left, err := filepath.Glob(filepath.Join(dir, "go-build*")); err != nil || len(left) > 0 {
				t.Errorf("left in GOTMPDIR: %v, %v", left, err)
			}
		})
	}
}

// The build directory of somebody else stays, whatever the step does with
// it: writes there with go's tools, runs its test binary, builds its source.
func TestStopLeavesForeignBuildDir(t *testing.T) {
	for name, c := range map[string]struct {
		script string // $1 is the foreign directory
		held   string // the program the stop finds running
	}{
		"go tool compile": {`go tool compile -o "$1/b001/x.o" "$1/b001/fifo.go"`, "compile"},
		"go tool cover":   {`go tool cover -mode=set -o "$1/b001/x.go" "$1/b001/fifo.go"`, "cover"},
		"its test binary": {`"$1/b001/a.test" -test.run='^TestStubbornCommand$'`, "a.test"},
		// The compiler of so small a file ends before a busy machine sees it:
		// this one waits for its profile on the FIFO, whose path is new every
		// time, so go runs the compiler with a warm cache too.
		"go build": {`go build -gcflags="-pgoprofile=$1/b001/fifo.go" -o /dev/null "$1/b001/main.go"`, "compile"},
	} {
		t.Run(name, func(t *testing.T) {
			foreign := filepath.Join(buildTmp(t), "go-build3344")
			t.Setenv(stubbornEnv, filepath.Join(t.TempDir(), "signals"))
			cmd, cancel := stoppable(t, true, 500*time.Millisecond, "sh", "-c", `while [ ! -e "$1/ready" ]; do sleep 0.01; done; `+c.script, "sh", foreign)
			start(t, cmd)
			// Made after the step's start, as by a build beside it.
			time.Sleep(20 * time.Millisecond)
			b001 := filepath.Join(foreign, "b001")
			if err := os.MkdirAll(b001, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(filepath.Join(b001, "fifo.go"), 0o644); err != nil {
				t.Fatal(err)
			}
			self, err := os.ReadFile("/proc/self/exe")
			if err != nil {
				t.Fatal(err)
			}
			for path, data := range map[string][]byte{
				filepath.Join(b001, "a.test"):   self,
				filepath.Join(b001, "main.go"):  []byte("package main\n\nfunc main() {}\n"),
				filepath.Join(foreign, "ready"): nil,
			} {
				if err := os.WriteFile(path+".new", data, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{filepath.Join(b001, "a.test"), filepath.Join(b001, "main.go"), filepath.Join(foreign, "ready")} {
				if err := os.Rename(path+".new", path); err != nil {
					t.Fatal(err)
				}
			}
			holdDescendant(t, cmd, func(argv []string) bool {
				return filepath.Base(argv[0]) == c.held && strings.Contains(strings.Join(argv, " "), foreign+"/")
			})
			cancel()
			_ = cmd.Wait()
			if _, err := os.Stat(b001); err != nil {
				t.Errorf("the foreign directory is gone: %v", err)
			}
		})
	}
}

// Only what go itself gives its tool to write to is its build directory.
func TestGoOutputDir(t *testing.T) {
	const own, foreign = "/tmp/go-build1", "/tmp/go-build2"
	compile := []string{"/go/pkg/tool/linux_amd64/compile", "-o", own + "/b001/_pkg_.a", "-trimpath", own + "/b001=>", "a.go"}
	for name, c := range map[string]struct {
		goArgv, argv []string
		want         string
	}{
		"compile":            {[]string{"go", "build"}, compile, own},
		"after -C":           {[]string{"go", "-C", "tool", "build"}, compile, own},
		"after -C=":          {[]string{"go", "-C=tool", "test", "./..."}, compile, own},
		"after --C":          {[]string{"go", "--C", "tool", "build"}, compile, own},
		"after --C=":         {[]string{"go", "--C=tool", "vet"}, compile, own},
		"cgo":                {[]string{"go", "run"}, []string{"cgo", "-objdir", own + "/b002/", "a.go"}, own},
		"vet":                {[]string{"go", "vet"}, []string{"vet", "-json", own + "/b002/vet.cfg"}, own},
		"go tool":            {[]string{"go", "tool", "compile"}, compile, ""},
		"go generate":        {[]string{"go", "generate"}, compile, ""},
		"go alone":           {[]string{"go"}, compile, ""},
		"a source":           {[]string{"go", "build"}, []string{"compile", "-o", "x.a", foreign + "/b001/a.go"}, ""},
		"a source beside it": {[]string{"go", "build"}, append(compile, foreign+"/b001/a.go"), ""},
		"a second output":    {[]string{"go", "build"}, append([]string{"compile", "-o", foreign + "/b001/x"}, compile[1:]...), ""},
		"-toolexec":          {[]string{"go", "build"}, []string{"link", "-o", foreign + "/b001/x", compile[0], "-V=full"}, ""},
		"another vet.cfg":    {[]string{"go", "vet"}, []string{"vet", foreign + "/b002/vet.cfg", "x"}, ""},
	} {
		if got := goOutputDir(c.goArgv, c.argv); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// A noted directory goes only when it was made after its go started and its
// path leads there without a symbolic link.
func TestRemoveBuildDirs(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mkdir := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	older := mkdir("go-build1")
	birth := func(path string) time.Time {
		t.Helper()
		var st unix.Statx_t
		if err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_BTIME, &st); err != nil || st.Mask&unix.STATX_BTIME == 0 {
			t.Fatalf("birth time of %s: %v (mask %#x)", path, err, st.Mask)
		}
		return time.Unix(st.Btime.Sec, int64(st.Btime.Nsec))
	}
	olderBirth := birth(older)
	var own string
	var since time.Time
	deadline := time.Now().Add(5 * time.Second)
	for {
		own = mkdir("go-build2")
		since = birth(own)
		if since.After(olderBirth) {
			break
		}
		if err := os.Remove(own); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("temporary directories did not get distinct birth times")
		}
		time.Sleep(20 * time.Millisecond)
	}
	linked := mkdir("go-build3")
	if err := os.Symlink(dir, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	r := &reaper{buildDirs: map[string]time.Time{older: since, own: since, filepath.Join(dir, "link", "go-build3"): since}}
	if err := r.removeBuildDirs(); err != nil {
		t.Fatal(err)
	}
	if left, err := filepath.Glob(filepath.Join(dir, "go-build*")); err != nil || !slices.Equal(left, []string{older, linked}) {
		t.Errorf("left %v, %v, want %v", left, err, []string{older, linked})
	}
}

// A process whose program this user may not read, a setuid one, is no go
// tool, and the stop, which looks every few milliseconds, says nothing of it.
func TestStopIsSilentAboutUnreadableProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signals")
	t.Setenv(stubbornEnv, path)
	t.Setenv(undumpableEnv, "1")
	cmd, cancel := stoppable(t, true, 500*time.Millisecond, os.Args[0], "-test.run=^TestStubbornCommand$")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	start(t, cmd)
	testutil.WaitFile(t, path)
	cancel()
	_ = cmd.Wait()
	if stderr.String() != "" {
		t.Errorf("the reaper wrote:\n%s", stderr.String())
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
