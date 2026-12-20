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
		return strings.HasPrefix(kv, reapHoldEnv+"=") || strings.HasPrefix(kv, reapStartFDEnv+"=")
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
// of the command. SIGTERM goes on to the command while it runs; SIGINT,
// SIGQUIT and SIGHUP do not, the terminal sends them to the command's
// process group itself; a SIGHUP or SIGINT the reaper was started ignoring
// stays ignored for the command (Go keeps no other signal ignored). Once the
// command ended, the processes left in its session get SIGTERM, then
// SIGKILL, at once when the reaper got SIGTERM or, after the command, one of
// those signals; those that left the session (daemons)
// stay and are not waited for. A command that could not start exits 127
// when it is missing, 126 otherwise.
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
	pid, pending, err := startReaperCommand(path, argv, startFile, reaperTestGates{gate, deliveryGate}, sigs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		var startErr *reaperCommandStartError
		if errors.As(err, &startErr) {
			return startErr.status
		}
		return ExitReaper
	}
	r := &reaper{child: pid}
	cmd := &exec.Cmd{Process: &os.Process{Pid: pid}}
	if err := waitReaperCommand(r, cmd, sigs, pending); err != nil {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
		return ExitReaper
	}
	// A signal sent to the group with the command (Ctrl-C) may still wait
	// behind the SIGCHLD of the command it ended; read after the command, it
	// hurries the orphans as one in the settle would.
	for drained := false; !drained; {
		select {
		case sig := <-sigs:
			if s, ok := sig.(unix.Signal); ok && s != unix.SIGCHLD {
				r.signalled, r.hurried = true, true
			}
		default:
			drained = true
		}
	}
	// The new name tells graft the command ended alone: a SIGTERM from now
	// on hurries the orphans and does not end the command (reaperEnded). A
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
	if err := r.endOrphans(sigs); err != nil {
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

// waitReaperCommand waits for the command to end, passing it a SIGTERM the
// reaper takes; pending are signals taken before the command ran, handled
// first.
func waitReaperCommand(r *reaper, cmd *exec.Cmd, sigs chan os.Signal, pending []os.Signal) error {
	for !r.done {
		var sig os.Signal
		if len(pending) > 0 {
			sig, pending = pending[0], pending[1:]
		} else {
			sig = <-sigs
		}
		if s, ok := sig.(unix.Signal); ok && r.note(s) {
			signalReaperCommand(r.child, cmd, s)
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
	// hurried: a signal asked the reaper to stop.
	hurried bool
	// signalled: a signal other than SIGCHLD came while the command ran.
	signalled bool
	// childless: wait4 found no child, so no descendant is left at all.
	childless bool
	// unsent: orphans the last signal round did not reach, with why, and
	// that round's signal; the settle after it sends it to them again.
	unsent    []unsentSignal
	unsentSig unix.Signal
}

type unsentSignal struct {
	pid int
	err error
}

// note records sig, which came while the command ran, and tells whether
// the reaper passes it on: SIGTERM, which asks the reaper to stop, so it
// ends the orphans at once after the command. SIGINT, SIGQUIT and SIGHUP
// the terminal sends to the command's group itself.
func (r *reaper) note(sig unix.Signal) bool {
	if sig == unix.SIGCHLD {
		return false
	}
	r.signalled = true
	if sig == unix.SIGTERM {
		r.hurried = true
		return true
	}
	return false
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

// endOrphans ends the processes the command left in its session: SIGTERM
// after a settle in which a starting daemon leaves the session, SIGKILL to
// those still there and those they started meanwhile. A signal that asks
// the reaper to stop meanwhile skips to SIGKILL.
func (r *reaper) endOrphans(sigs <-chan os.Signal) error {
	left, err := r.settle(orphanSettle, sigs)
	if err != nil || len(left) == 0 {
		return err
	}
	r.signalAll(left, unix.SIGTERM)
	left, err = r.settle(orphanGrace, sigs)
	r.reportUnsent()
	if err == nil && len(left) > 0 {
		r.signalAll(left, unix.SIGKILL)
		left, err = r.settleAfterSignal(orphanKill, sigs)
		r.reportUnsent()
	}
	if err != nil || len(left) == 0 {
		return err
	}
	return fmt.Errorf("processes %v outlived SIGKILL", left)
}

// settle reaps for up to d, until no orphan is left or a signal other than
// SIGCHLD hurries the reaper, and returns those left.
func (r *reaper) settle(d time.Duration, sigs <-chan os.Signal) ([]int, error) {
	return r.settleUntil(d, sigs, true)
}

func (r *reaper) settleAfterSignal(d time.Duration, sigs <-chan os.Signal) ([]int, error) {
	return r.settleUntil(d, sigs, false)
}

func (r *reaper) settleUntil(d time.Duration, sigs <-chan os.Signal, stopOnHurry bool) ([]int, error) {
	deadline := time.Now().Add(d)
	for {
		if err := r.reapAll(); err != nil {
			return nil, err
		}
		// Without a child no scan of /proc is needed: a command that ended
		// alone keeps its caller waiting no longer than it did.
		if r.childless {
			return nil, nil
		}
		left, err := orphans()
		if err == nil {
			r.resend(left)
		}
		if err != nil || len(left) == 0 || stopOnHurry && r.hurried || !time.Now().Before(deadline) {
			return left, err
		}
		select {
		case sig := <-sigs:
			r.hurried = r.hurried || sig != unix.SIGCHLD
		case <-time.After(min(orphanPoll, time.Until(deadline))):
		}
	}
}

// signalAll sends sig to the orphans in pids and keeps those it did not
// reach for the settle that follows. An orphan whose parent the same round
// ended is moved to the reaper while akit checks it, and akit refuses it as
// changed; once the move is over the check passes.
func (r *reaper) signalAll(pids []int, sig unix.Signal) {
	// Signal only the pids selected by the initial session comparison. A
	// descendant that leaves the session during grace must remain untouched.
	r.unsent, r.unsentSig = signalSelected(pids, sig), sig
}

// resend sends the last round's signal again to the orphans it did not
// reach that are still in left; one no longer there is not signalled.
func (r *reaper) resend(left []int) {
	if len(r.unsent) == 0 {
		return
	}
	var pids []int
	for _, u := range r.unsent {
		if slices.Contains(left, u.pid) {
			pids = append(pids, u.pid)
		}
	}
	r.unsent = signalSelected(pids, r.unsentSig)
}

// reportUnsent tells the orphans the round's signal never reached.
func (r *reaper) reportUnsent() {
	for _, u := range r.unsent {
		if !errors.Is(u.err, os.ErrProcessDone) {
			fmt.Fprintf(os.Stderr, "graft: reaper: sending %v to %d: %v\n", r.unsentSig, u.pid, u.err)
		}
	}
	r.unsent = nil
}

// signalSelected sends sig to pids and returns those it did not reach, for
// another try; one that cannot be signalled without pidfd_open is reported
// at once. One akit calls gone is kept too: akit says so also when a parent
// in its chain has just ended, and the next scan tells whether it is.
func signalSelected(pids []int, sig unix.Signal) []unsentSignal {
	var unsent []unsentSignal
	for _, pid := range pids {
		if err := akitproc.SignalDescendant(pid, sig); err != nil {
			if errors.Is(err, akitproc.ErrPidfdUnavailable) {
				fmt.Fprintf(os.Stderr, "graft: reaper: process %d was not stopped because pidfd_open is unavailable\n", pid)
			} else {
				unsent = append(unsent, unsentSignal{pid: pid, err: err})
			}
		}
	}
	return unsent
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
// meanwhile counts as one.
func isZombie(pid int) (bool, error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if Gone(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("state of process %d: %w", pid, err)
	}
	// The state follows the command name, which may hold ") ".
	i := strings.LastIndexByte(string(data), ')')
	if i < 0 || i+2 >= len(data) {
		return false, fmt.Errorf("/proc/%d/stat: no state in %q", pid, data)
	}
	return data[i+2] == 'Z', nil
}
