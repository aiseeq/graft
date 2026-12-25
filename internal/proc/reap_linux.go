//go:build linux

package proc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

// reapArg0 is the argv[0] that turns a binary importing this package into
// the reaper of the command after it (Reap). The binary runs again through
// /proc/self/exe, so a graft replaced on disk meanwhile reaps too, and so do
// the test binaries of the packages that run commands.
const reapArg0 = "graft-reap"

func init() {
	if len(os.Args) >= 3 && os.Args[0] == reapArg0 {
		os.Exit(RunReaper(os.Args[1], os.Args[2:]))
	}
}

// ReapStart carries the notification that a reaped command has exec'd.
type ReapStart struct {
	reader *os.File
	writer *os.File
}

// ReapStart.Wait waits until the reaper's command has exec'd and returns the
// local time when the notification was received and the elapsed time since
// ForkExec, measured with CLOCK_MONOTONIC in both processes. A command that
// failed to start closes the pipe without a timestamp. Wait can be canceled
// while the command is pending.
func (s *ReapStart) Wait(ctx context.Context) (time.Time, time.Duration, error) {
	if s == nil {
		return time.Now(), 0, nil
	}
	_ = s.writer.Close()
	type result struct {
		receivedAt time.Time
		elapsed    time.Duration
		err        error
	}
	read := make(chan result, 1)
	go func() {
		var data [16]byte
		_, err := io.ReadFull(s.reader, data[:])
		if err != nil {
			read <- result{err: fmt.Errorf("waiting for reaper command start: %w", err)}
			return
		}
		receivedAt := time.Now()
		var now unix.Timespec
		if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
			read <- result{err: fmt.Errorf("reading monotonic clock: %w", err)}
			return
		}
		startedSec := int64(binary.LittleEndian.Uint64(data[:8]))
		startedNsec := int64(binary.LittleEndian.Uint64(data[8:]))
		elapsed := time.Duration(now.Sec-startedSec)*time.Second + time.Duration(now.Nsec-startedNsec)
		read <- result{receivedAt: receivedAt, elapsed: elapsed}
	}()
	select {
	case r := <-read:
		_ = s.reader.Close()
		return r.receivedAt, r.elapsed, r.err
	case <-ctx.Done():
		_ = s.reader.Close()
		return time.Time{}, 0, ctx.Err()
	}
}

// Close releases the notification pipe when the command could not be
// started or the caller does not need its start time.
func (s *ReapStart) Close() {
	if s != nil {
		_ = s.reader.Close()
		_ = s.writer.Close()
	}
}

// Reap makes cmd run under a reaper, a process of the same binary between
// graft and the command: a process the command leaves behind becomes its
// child instead of the session manager's (systemd --user), so the kill
// "$PPID" of such an orphan ends this command, not the user's session, and
// the orphans still in the command's session end with it. Call it before
// Start. A cmd that failed to resolve, or a path that is no executable
// file, is left as it is: Start reports it as it would. A reapHoldEnv the
// caller's environment has is dropped: only HoldInReaper names a descriptor
// for the reaper.
func Reap(cmd *exec.Cmd) {
	_ = reap(cmd, false)
}

// ReapWithStart makes cmd run under a reaper and returns a notification for
// the instant its child command has exec'd. Call it before Start.
func ReapWithStart(cmd *exec.Cmd) *ReapStart {
	return reap(cmd, true)
}

func reap(cmd *exec.Cmd, notifyStart bool) *ReapStart {
	if cmd.Err != nil {
		return nil
	}
	if cmd.Process != nil {
		return nil
	}
	if err := startable(cmd); err != nil {
		// Start reports it, as the command would have failed to start.
		cmd.Err = &exec.Error{Name: cmd.Path, Err: err}
		return nil
	}
	var reader, writer *os.File
	if notifyStart {
		var err error
		reader, writer, err = os.Pipe()
		if err != nil {
			cmd.Err = &exec.Error{Name: cmd.Path, Err: err}
			return nil
		}
	}
	args := cmd.Args
	if len(args) == 0 {
		args = []string{cmd.Path}
	}
	dropReapEnv(cmd)
	cmd.Args = append([]string{reapArg0, cmd.Path}, args...)
	cmd.Path = "/proc/self/exe"
	if notifyStart {
		cmd.ExtraFiles = append(cmd.ExtraFiles, writer)
		cmd.Env = append(cmd.Env, reapStartFDEnv+"="+strconv.Itoa(2+len(cmd.ExtraFiles)))
		return &ReapStart{reader: reader, writer: writer}
	}
	return nil
}

const reapStartFDEnv = "GRAFT_REAP_START_FD"

// dropReapEnv removes reaper control variables from cmd's environment, its
// own or, when it has none, graft's.
func dropReapEnv(cmd *exec.Cmd) {
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, reapHoldEnv+"=") || strings.HasPrefix(kv, reapStartFDEnv+"=") || strings.HasPrefix(kv, stepGraceEnv+"=")
	})
}

// startable is why cmd's path, a relative one from cmd's directory, names
// no file this process may execute, nil when it names one: exec.Command
// looks up only a bare name.
func startable(cmd *exec.Cmd) error {
	path := cmd.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(cmd.Dir, path)
	}
	if err := unix.Faccessat(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS); err != nil {
		return fmt.Errorf("executing %s: %w", path, err)
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return fmt.Errorf("executing %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return fmt.Errorf("executing %s: %w", path, unix.EISDIR)
	}
	return nil
}

// The reaper's timing: how long a process left behind gets to leave the
// session (a daemon starting) before it is taken for an orphan, how long the
// orphans get after SIGTERM, how long SIGKILL takes, and the poll between.
var (
	orphanSettle = 500 * time.Millisecond
	orphanGrace  = 2 * time.Second
	orphanKill   = time.Second
	orphanPoll   = 50 * time.Millisecond
)

// dyingWait is how long the reaper waits for a child on its way out: the kernel
// has yet to free its memory and the files of its mounts, a tenth of a second
// for hundreds of megabytes. Under a stop, whose caller counts the reaper's
// time (reaperSettle), it is dyingStopWait.
var (
	dyingWait     = 2 * time.Second
	dyingStopWait = 500 * time.Millisecond
)

var isDying = dying

// ExitReaper is the reaper's own failure: it could not become a subreaper.
const ExitReaper = 125

var signalReaperCmd = akitproc.SignalCmd

func signalReaperCommand(pid int, cmd *exec.Cmd, sig unix.Signal) {
	// The command is not reaped yet: its pid is still its own.
	if err := signalReaperCmd(cmd, syscall.Signal(sig)); err != nil && !errors.Is(err, os.ErrProcessDone) {
		if errors.Is(err, akitproc.ErrPidfdUnavailable) {
			fmt.Fprintf(os.Stderr, "graft: reaper: command %d was not signaled because pidfd_open is unavailable\n", pid)
		} else {
			fmt.Fprintf(os.Stderr, "graft: reaper: passing %v to %d: %v\n", sig, pid, err)
		}
	}
}

// RunReaper runs path with argv as a subreaper (graft reap, Reap) and
// returns the command's exit status; a command a signal ended ends the
// reaper with the same signal, so the caller sees what it would have seen
// of the command. SIGTERM stops the command: a step's reaper
// (StopOnCancel) ends its whole session in order (stop_linux.go), graft
// reap passes the signal on to the command. SIGINT, SIGQUIT and SIGHUP are
// not passed on, the terminal sends them to the command's process group
// itself; a SIGHUP or SIGINT the reaper was started ignoring stays ignored
// for the command (Go keeps no other signal ignored). Once the command
// ended, the processes left in its session get SIGTERM, then SIGKILL: at
// once when graft reap was told to stop, with a stopped step's graces under
// StopOnCancel; those that
// left the session (daemons) stay and are not waited for. A command that
// could not start exits 127 when it is missing, 126 otherwise.
func RunReaper(path string, argv []string) int {
	// The command's Pdeathsig follows the thread that started it.
	runtime.LockOSThread()
	startFile, err := takeReapStartFile()
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		return ExitReaper
	}
	if startFile != nil {
		defer startFile.Close()
	}
	grace, err := takeStepGrace()
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		return ExitReaper
	}
	if err := akitproc.BecomeChildSubreaper(); err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: becoming a subreaper: %v\n", err)
		return ExitReaper
	}
	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, unix.SIGCHLD)
	// A SIGHUP or SIGINT the reaper was started ignoring (nohup, a background
	// job) stays ignored for the command: a handler would reset it on exec.
	// Go's runtime keeps only these two ignored, SIGTERM and SIGQUIT it
	// handles whatever it inherited.
	for _, sig := range []os.Signal{unix.SIGTERM, unix.SIGINT, unix.SIGQUIT, unix.SIGHUP} {
		if !signal.Ignored(sig) {
			signal.Notify(sigs, sig)
		}
	}
	// The descriptor graft gave the reaper alone (HoldInReaper) stays its:
	// the command and its daemons, which may outlive the reaper, do not get
	// it. Every other inherited descriptor reaches the command.
	if err := keepHeld(); err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		return ExitReaper
	}
	gate, err := takeReapTestGate(reapTestGateEnv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		return ExitReaper
	}
	deliveryGate, err := takeReapTestGate(reapTestDeliveryGateEnv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		return ExitReaper
	}
	r := &reaper{stepGrace: grace}
	pid, pending, err := startReaperCommand(path, argv, startFile, reaperTestGates{gate, deliveryGate}, sigs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		var startErr *reaperCommandStartError
		if errors.As(err, &startErr) {
			return startErr.status
		}
		return ExitReaper
	}
	r.child = pid
	cmd := &exec.Cmd{Process: &os.Process{Pid: pid}}
	if err := waitReaperCommand(r, cmd, sigs, pending); err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		return ExitReaper
	}
	// A signal sent to the group with the command (Ctrl-C) may still wait
	// behind the SIGCHLD of the command it ended; read after the command, it
	// stops the orphans as one in the settle would.
	for drained := false; !drained; {
		select {
		case sig := <-sigs:
			r.note(sig)
		default:
			drained = true
		}
	}
	// The new name tells graft the command ended alone: a SIGTERM from now
	// on stops the orphans and does not end the command (reaperEnded). A
	// command a signal reached may have ended by it, even with status 0: the
	// reaper keeps its name, and graft's stop counts as the command's end.
	if !r.signalled {
		if err := nameReaped(); err != nil {
			// graft then takes a signal it sends for the end of the command.
			fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		}
	}
	// The signals stay caught to the end: one that ended the reaper now
	// would lose the command's status and leave its orphans behind.
	err = r.endOrphans(sigs)
	if err == nil {
		err = r.reapDying(sigs)
	}
	if err := errors.Join(err, r.removeBuildDirs()); err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
	}
	if r.status.Signaled() {
		// The parent sees the command's own signal; a core-dumping one leaves
		// no second crash record, akit turns the reaper non-dumpable first.
		akitproc.ExitWithSignal(r.status.Signal())
	}
	return r.status.ExitStatus()
}

type reaperCommandStartError struct {
	status int
	err    error
}

func (e *reaperCommandStartError) Error() string { return e.err.Error() }

func (e *reaperCommandStartError) Unwrap() error { return e.err }

// reaperTestGates are the FIFOs of the test gates (takeReapTestGate): before
// ForkExec and before the start notification.
type reaperTestGates struct{ start, delivery string }

// startReaperCommand starts the command and reports its start through
// startFile. It returns the signals the reaper took at a test gate, for
// waitReaperCommand to handle once the command runs.
func startReaperCommand(path string, argv []string, startFile *os.File, gates reaperTestGates, sigs <-chan os.Signal) (int, []os.Signal, error) {
	pending, err := waitReapTestGate(gates.start, sigs)
	if err != nil {
		return 0, nil, &reaperCommandStartError{status: ExitReaper, err: fmt.Errorf("test gate: %w", err)}
	}
	var started unix.Timespec
	if startFile != nil {
		if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &started); err != nil {
			return 0, nil, &reaperCommandStartError{status: ExitReaper, err: fmt.Errorf("reading command start time: %w", err)}
		}
	}
	pid, err := syscall.ForkExec(path, argv, &syscall.ProcAttr{
		Env:   os.Environ(),
		Files: []uintptr{0, 1, 2},
		// The reaper killed outright takes the command along.
		Sys: &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL},
	})
	if err != nil {
		startErr := &reaperCommandStartError{status: ExitCannotRun, err: fmt.Errorf("starting %s: %w", path, err)}
		if errors.Is(err, syscall.ENOENT) {
			startErr.status = ExitNotFound
		}
		return 0, nil, startErr
	}
	if startFile != nil {
		// A gate a signal already ended is not waited at again: the reaper
		// gets on as a slow one would (waitReapTestGate).
		if len(pending) == 0 || pending[len(pending)-1] == unix.SIGCHLD {
			taken, err := waitReapTestGate(gates.delivery, sigs)
			pending = append(pending, taken...)
			if err != nil {
				return 0, nil, &reaperCommandStartError{status: ExitReaper, err: fmt.Errorf("test delivery gate: %w", err)}
			}
		}
		// The command runs whatever becomes of the notification: the reaper
		// still waits for it and ends what it leaves. A caller that stopped
		// waiting for the start (its deadline passed) closed the pipe.
		if err := notifyReapStart(startFile, started); err != nil && !errors.Is(err, syscall.EPIPE) {
			fmt.Fprintf(os.Stderr, "graft: reaper: notifying command start: %v\n", err)
		}
	}
	return pid, pending, nil
}

func notifyReapStart(startFile *os.File, started unix.Timespec) error {
	var data [16]byte
	binary.LittleEndian.PutUint64(data[:8], uint64(started.Sec))
	binary.LittleEndian.PutUint64(data[8:], uint64(started.Nsec))
	n, err := startFile.Write(data[:])
	if err != nil {
		return fmt.Errorf("writing start notification: %w", err)
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	if err := startFile.Close(); err != nil {
		return fmt.Errorf("closing start notification: %w", err)
	}
	return nil
}

// waitReaperCommand waits for the command to end; a SIGTERM the reaper takes
// ends a step in order and reaches the command of graft reap as it is.
// pending are signals taken before the command ran, handled first.
func waitReaperCommand(r *reaper, cmd *exec.Cmd, sigs chan os.Signal, pending []os.Signal) error {
	for !r.done {
		var sig os.Signal
		if len(pending) > 0 {
			sig, pending = pending[0], pending[1:]
		} else {
			sig = <-sigs
		}
		r.note(sig)
		switch {
		case sig != unix.SIGTERM:
		case r.stepGrace == 0:
			signalReaperCommand(r.child, cmd, unix.SIGTERM)
		case !r.ended:
			r.ended = true
			if err := r.end(stepStop(r.stepGrace), sigs); err != nil {
				fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
			}
		}
		if err := r.reapAll(); err != nil {
			return err
		}
	}
	return nil
}

func takeReapStartFile() (*os.File, error) {
	v, ok := os.LookupEnv(reapStartFDEnv)
	if !ok {
		return nil, nil
	}
	if err := os.Unsetenv(reapStartFDEnv); err != nil {
		return nil, fmt.Errorf("dropping %s: %w", reapStartFDEnv, err)
	}
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("%s=%q: want a descriptor above 2", reapStartFDEnv, v)
	}
	return os.NewFile(uintptr(fd), "reaper command start"), nil
}

const reapTestGateEnv = "GRAFT_REAP_TEST_GATE"
const reapTestDeliveryGateEnv = "GRAFT_REAP_TEST_DELIVERY_GATE"

// takeReapTestGate is the FIFO of a test gate the variable env names, ""
// for none; the variable is dropped so the command does not get it. Only Go
// test executables honor a gate: the services timing tests pause the reaper
// there, before ForkExec (GRAFT_REAP_TEST_GATE) or before it reports the
// command's start (GRAFT_REAP_TEST_DELIVERY_GATE), until the test writes a
// byte or closes the FIFO.
func takeReapTestGate(env string) (string, error) {
	path, ok := os.LookupEnv(env)
	if !ok {
		return "", nil
	}
	if err := os.Unsetenv(env); err != nil {
		return "", fmt.Errorf("dropping %s: %w", env, err)
	}
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("reading reaper executable path: %w", err)
	}
	if !strings.HasSuffix(filepath.Base(executable), ".test") {
		return "", nil
	}
	return path, nil
}

// waitReapTestGate waits at the test gate path ("" for none) and returns the
// signals the reaper took meanwhile. A signal other than SIGCHLD ends the
// wait: the gate stands for a reaper slow to get on, and such a reaper still
// gets on and then handles the signal (waitReaperCommand), so a stop that
// sends it SIGTERM is not held by the test past the stop's own deadline.
func waitReapTestGate(path string, sigs <-chan os.Signal) ([]os.Signal, error) {
	if path == "" {
		return nil, nil
	}
	released := make(chan error, 1)
	go func() {
		gate, err := os.Open(path)
		if err != nil {
			released <- fmt.Errorf("opening reaper test gate %s: %w", path, err)
			return
		}
		defer gate.Close()
		var release [1]byte
		_, err = io.ReadFull(gate, release[:])
		released <- err
	}()
	var taken []os.Signal
	for {
		select {
		case err := <-released:
			return taken, err
		case sig := <-sigs:
			taken = append(taken, sig)
			if sig != unix.SIGCHLD {
				return taken, nil
			}
		}
	}
}

// reapHoldEnv names, for the reaper only, the descriptor it holds and the
// command does not get (HoldInReaper).
const reapHoldEnv = "GRAFT_REAP_HOLD_FD"

// HoldInReaper passes f to cmd's reaper (Reap) and to no process below it:
// a lock f holds lives while the reaper does, however long what the command
// started (a daemon) lives on. Call it after Reap; a cmd Reap left as it
// was gets nothing.
func HoldInReaper(cmd *exec.Cmd, f *os.File) {
	if len(cmd.Args) == 0 || cmd.Args[0] != reapArg0 {
		return
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
		dropReapEnv(cmd)
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	cmd.Env = append(cmd.Env, reapHoldEnv+"="+strconv.Itoa(2+len(cmd.ExtraFiles)))
}

// keepHeld marks the descriptor reapHoldEnv names close-on-exec and drops
// the variable from the environment the command gets.
func keepHeld() error {
	v, ok := os.LookupEnv(reapHoldEnv)
	if !ok {
		return nil
	}
	if err := os.Unsetenv(reapHoldEnv); err != nil {
		return fmt.Errorf("dropping %s: %w", reapHoldEnv, err)
	}
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return fmt.Errorf("%s=%q: want a descriptor above 2", reapHoldEnv, v)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		return fmt.Errorf("keeping descriptor %d from the command: %w", fd, err)
	}
	return nil
}

// reapedName is the reaper's name once its command ended and only its
// orphans keep it: its thread runs init and stays locked, so the name is
// the process's in /proc.
const reapedName = "graft-reaped"

// nameReaped renames the reaper reapedName.
func nameReaped() error {
	name, err := unix.BytePtrFromString(reapedName)
	if err == nil {
		err = unix.Prctl(unix.PR_SET_NAME, uintptr(unsafe.Pointer(name)), 0, 0, 0)
	}
	if err != nil {
		return fmt.Errorf("naming itself %s: %w", reapedName, err)
	}
	return nil
}

// reaperEnded tells whether cmd is a reaper whose command already ended, so
// a signal to it ends only the orphans, not the command.
func reaperEnded(cmd *exec.Cmd) bool {
	if cmd.Process == nil || len(cmd.Args) == 0 || cmd.Args[0] != reapArg0 {
		return false
	}
	comm, err := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/comm")
	return err == nil && strings.TrimSpace(string(comm)) == reapedName
}

type reaper struct {
	child  int
	done   bool
	status unix.WaitStatus
	// stepGrace is how long a step has after its first signal; 0 for the
	// command of graft reap, which gets SIGTERM alone.
	stepGrace time.Duration
	// stop: a signal asked the reaper to stop; ended: the step had its
	// ordered stop.
	stop, ended bool
	// interrupts counts SIGINT: the terminal gave it to the command too.
	interrupts int
	// signalled: a signal other than SIGCHLD came before the command's end
	// was seen.
	signalled bool
	// childless: wait4 found no child, so no descendant is left at all.
	childless bool
	// unsent: processes the last signal round did not reach, with why; the
	// settle after it signals them again.
	unsent []unsentSignal
	// nested are the reapers the last round left to the graft they run under.
	nested []int
	// buildDirs are the build directories of the stopped go commands, with
	// when each go started.
	buildDirs map[string]time.Time
}

type unsentSignal struct {
	pid int
	sig unix.Signal
	err error
}

// note records sig: SIGTERM asks the reaper to stop, and after the command
// so does any other signal. While the command runs, SIGINT, SIGQUIT and
// SIGHUP are the command's own matter: the terminal sent them to its group.
func (r *reaper) note(sig os.Signal) {
	if sig == unix.SIGCHLD {
		return
	}
	r.signalled = true
	r.stop = r.stop || r.done || sig == unix.SIGTERM
	if sig == unix.SIGINT {
		r.interrupts++
	}
}

// reapAll waits for every child that has exited, the command's status kept.
func (r *reaper) reapAll() error {
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ECHILD):
			r.childless = true
			return nil
		case err == nil && pid == 0:
			return nil
		case err != nil:
			return fmt.Errorf("waiting for children: %w", err)
		}
		if pid == r.child {
			r.done, r.status = true, ws
		}
	}
}

// reapDying waits for the children that are ending already, whatever their
// session: only a process waited for adds its CPU time to its parent's, and
// graft reads what a command took from its reaper. bwrap exits without waiting
// for its pid 1, which holds the usage of what ended in the sandbox by itself.
// The kernel drops the usage of what it kills there along with pid 1, so a
// sandbox stopped by a signal or a time limit still counts next to nothing. A
// daemon is not ending and holds nothing up.
func (r *reaper) reapDying(sigs <-chan os.Signal) error {
	start := time.Now()
	for {
		if err := r.reapAll(); err != nil || r.childless {
			return err
		}
		kids, err := Children(os.Getpid())
		if err != nil {
			return err
		}
		ending := false
		for _, pid := range kids {
			one, err := isDying(pid)
			if err != nil {
				return err
			}
			ending = ending || one
		}
		limit := dyingWait
		if r.stop {
			limit = dyingStopWait
		}
		left := time.Until(start.Add(limit))
		if !ending || left <= 0 {
			return nil
		}
		select {
		case sig := <-sigs:
			r.note(sig)
		case <-time.After(min(orphanPoll, left)):
		}
	}
}

// orphans are this process's descendants still running in its session.
func orphans() ([]int, error) {
	sid, err := unix.Getsid(0)
	if err != nil {
		return nil, fmt.Errorf("own session: %w", err)
	}
	all, err := descendants(os.Getpid())
	if err != nil {
		return nil, err
	}
	var left []int
	for _, pid := range all {
		s, err := unix.Getsid(pid)
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("session of %d: %w", pid, err)
		}
		zombie, err := isZombie(pid)
		if err != nil {
			return nil, err
		}
		if s == sid && !zombie {
			left = append(left, pid)
		}
	}
	return left, nil
}

// isZombie tells whether pid has exited and waits to be reaped; a pid gone
// meanwhile counts as one, a process that lost only its main thread does not.
func isZombie(pid int) (bool, error) {
	stat, err := akitproc.ReadStat("/proc", pid)
	if Gone(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("state of process %d: %w", pid, err)
	}
	return stat.Ended(), nil
}
