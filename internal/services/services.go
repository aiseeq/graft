// Package services starts and stops the project's long-running local
// processes: detached, logged to a file and tracked by a pid file.
package services

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/graft/v2/internal/atomicfile"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/fsx"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

var readServiceStat = akitproc.ReadStat
var readServiceCmdline = proc.Cmdline

// Manager runs the services of one project.
type Manager struct {
	Root   string
	Config *config.Config
	// Runner builds services and holds their locks.
	Runner *tasks.Runner
	Log    io.Writer
	lookup *dotenv.Lookup
	// logMu orders writes to the log: a service started here reports its
	// exit from its own goroutine while other commands write too. The
	// writer must not call back into the manager, and a writer that blocks
	// blocks the manager; graft sets Log once, tests may replace it between
	// commands.
	logMu sync.Mutex
}

// logWriter writes to the manager's log in turn with its other writes.
type logWriter struct{ m *Manager }

func (w logWriter) Write(p []byte) (int, error) {
	w.m.logMu.Lock()
	defer w.m.logMu.Unlock()
	return w.m.Log.Write(p)
}

// logf writes one line of the manager's log.
func (m *Manager) logf(format string, args ...any) {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	fmt.Fprintf(m.Log, format, args...)
}

// New prepares a manager.
func New(root string, cfg *config.Config, runner *tasks.Runner, log io.Writer) *Manager {
	return &Manager{Root: root, Config: cfg, Runner: runner, Log: log, lookup: dotenv.NewLookup(filepath.Join(root, cfg.DotEnv))}
}

// Names resolves the services a command acts on: the one named, or all.
func (m *Manager) Names(name string) ([]string, error) {
	if len(m.Config.Services) == 0 {
		return nil, errors.New("no services in .graft.yaml")
	}
	if name == "" {
		return slices.Sorted(maps.Keys(m.Config.Services)), nil
	}
	if _, ok := m.Config.Services[name]; !ok {
		return nil, fmt.Errorf("unknown service %q", name)
	}
	return []string{name}, nil
}

// State is what is known about a service.
type State struct {
	Name string
	// PID is the running process, 0 when the service is stopped.
	PID  int
	Addr string
	// Listening is whether Addr accepts connections.
	Listening bool
	// Log is the log file, or the journalctl command of a systemd unit.
	Log string
}

// State reports the state of a service, clearing a stale pid file.
func (m *Manager) State(ctx context.Context, name string) (State, error) {
	s := m.Config.Services[name]
	st := State{Name: name, Log: s.Log}
	var pid int
	var err error
	if s.SystemdUnit != "" {
		st.Log = "journalctl --user -u " + s.SystemdUnit
		pid, _, err = unitState(ctx, s.SystemdUnit)
	} else {
		pid, err = m.running(name)
	}
	if err != nil {
		return st, err
	}
	st.PID = pid
	if s.Addr != "" {
		addr, err := m.addr(s)
		if err != nil {
			return st, err
		}
		st.Addr = addr
		if st.Listening, err = listening(addr); err != nil {
			return st, err
		}
	}
	return st, nil
}

// Start starts a service unless it runs, and waits until it is ready: its
// address accepts connections, or, without an address, it is still alive
// after a second.
func (m *Manager) Start(ctx context.Context, name string) error {
	return m.locked(ctx, name, func() error { return m.start(ctx, name, true) })
}

// Stop asks the configured stop command first, then uses SIGTERM and SIGKILL
// after stop_timeout if the service is still running, and waits for its
// address to be released.
func (m *Manager) Stop(ctx context.Context, name string) error {
	return m.locked(ctx, name, func() error { return m.stop(ctx, name) })
}

// Restart stops a service if it runs and starts it. One that runs is built
// first: a build that is refused, waits or fails leaves it up.
func (m *Manager) Restart(ctx context.Context, name string) error {
	return m.locked(ctx, name, func() error {
		running, err := m.IsRunning(ctx, name)
		if err != nil {
			return err
		}
		if running {
			if err := m.build(ctx, name, m.Config.Services[name]); err != nil {
				return fmt.Errorf("%w\n%s still runs on its previous build. If the build has to write over the file that runs, use graft stop %s, then graft start %s", err, name, name, name)
			}
		}
		if err := m.stop(ctx, name); err != nil {
			return err
		}
		return m.start(ctx, name, !running)
	})
}

// locked holds the service's own lock, so two sessions never start it twice,
// and the lock the config names, so builds and tests can wait for it.
func (m *Manager) locked(ctx context.Context, name string, fn func() error) error {
	locks := []*config.TaskLock{{Name: "service-" + name, Mode: "write"}}
	if l := m.Config.Services[name].Lock; l != "" {
		locks = append(locks, &config.TaskLock{Name: l, Mode: "write"})
	}
	var releases []func() error
	releaseAll := func(err error) error {
		for _, release := range slices.Backward(releases) {
			err = errors.Join(err, release())
		}
		return err
	}
	for _, l := range locks {
		release, err := m.Runner.Hold(ctx, "service "+name, l)
		if err != nil {
			return releaseAll(err)
		}
		releases = append(releases, release)
	}
	return releaseAll(fn())
}

// start starts a service unless it runs; build says whether its build task
// has yet to run.
func (m *Manager) start(ctx context.Context, name string, build bool) error {
	s := m.Config.Services[name]
	pid, state, err := m.serviceState(ctx, name, s)
	if err != nil {
		return err
	}
	if state == "active" {
		m.logf("graft: %s is already running (%s, pid %d)\n", name, s.SystemdUnit, pid)
		return nil
	}
	if s.SystemdUnit != "" {
		return m.startUnit(ctx, name, s, build)
	}
	if pid != 0 {
		m.logf("graft: %s is already running (pid %d)\n", name, pid)
		return nil
	}
	if err := m.removeStalePID(name, s); err != nil {
		return err
	}
	addr, err := m.prepareStart(ctx, name, s, build)
	if err != nil {
		return err
	}
	cmd, logFile, err := m.command(name, s)
	if err != nil {
		return err
	}
	defer logFile.Close()
	if err := akitproc.BecomeChildSubreaper(); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("%s: becoming a child subreaper: %w", name, err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: starting %q: %w", name, s.Run.Source, err)
	}
	pid = cmd.Process.Pid
	stat, statErr := readServiceStat("/proc", pid)
	if statErr != nil && !errors.Is(statErr, errors.ErrUnsupported) {
		m.logf("graft: %s: warning: cannot read process start time: %v; recording PID only\n", name, statErr)
	}
	start := ""
	if statErr == nil {
		start = stat.Start
	}
	if err := writePID(m.path(s.PIDFile), pid, start); err != nil {
		_, stopErr := akitproc.StopCmd(cmd, time.Second, syscall.SIGTERM)
		waitErr := cmd.Wait()
		return errors.Join(fmt.Errorf("%s: %w", name, err), stopErr, waitErr)
	}
	waitResult := make(chan error, 1)
	if start == "" {
		go func() { waitResult <- cmd.Wait() }()
	}
	if err := m.waitStarted(ctx, s, addr, pid, start, waitResult); err != nil {
		_, stopErr := akitproc.StopCmd(cmd, time.Second, syscall.SIGTERM)
		var waitErr error
		if start == "" {
			waitErr = <-waitResult
		} else {
			waitErr = cmd.Wait()
		}
		return errors.Join(fmt.Errorf("%s: %w\n%s", name, err, tail(m.path(s.Log), 20)), stopErr, waitErr, fsx.Remove(m.path(s.PIDFile)), fsx.Remove(m.path(s.PIDFile)+".start"))
	}
	if start != "" {
		go func() { waitResult <- cmd.Wait() }()
	}
	// The exit is reported to the log of this start: the caller may point
	// m.Log elsewhere while the service runs.
	startLog := m.Log
	go func() {
		if waitErr := <-waitResult; waitErr != nil {
			m.logMu.Lock()
			defer m.logMu.Unlock()
			fmt.Fprintf(startLog, "graft: service %s exited: %v\n", name, waitErr)
		}
	}()
	m.logf("graft: started %s (pid %d), log %s\n", name, pid, s.Log)
	return nil
}

// IsRunning reports the state that start uses to decide whether a build is
// needed. Systemd services use the same ActiveState check as startUnit.
func (m *Manager) IsRunning(ctx context.Context, name string) (bool, error) {
	s := m.Config.Services[name]
	pid, state, err := m.serviceState(ctx, name, s)
	if s.SystemdUnit != "" {
		return state == "active", err
	}
	return pid != 0, err
}

func (m *Manager) serviceState(ctx context.Context, name string, s *config.Service) (int, string, error) {
	if s.SystemdUnit != "" {
		pid, state, err := unitState(ctx, s.SystemdUnit)
		return pid, state, err
	}
	pid, err := m.running(name)
	return pid, "", err
}

// prepareStart refuses an address something else listens on and, with build,
// runs the build task; it returns the address to wait for, empty without one.
func (m *Manager) prepareStart(ctx context.Context, name string, s *config.Service, build bool) (string, error) {
	var addr string
	if s.Addr != "" {
		var err error
		if addr, err = m.addr(s); err != nil {
			return "", err
		}
		busy, err := listening(addr)
		if err != nil {
			return "", err
		}
		if busy {
			return "", fmt.Errorf("%s: %s is already in use by a process graft did not start", name, addr)
		}
	}
	if build {
		if err := m.build(ctx, name, s); err != nil {
			return "", err
		}
	}
	return addr, nil
}

// build runs the service's build task, if it has one.
func (m *Manager) build(ctx context.Context, name string, s *config.Service) error {
	if s.Build == "" {
		return nil
	}
	if err := m.Runner.Run(ctx, s.Build, nil); err != nil {
		return fmt.Errorf("%s: build: %w", name, err)
	}
	return nil
}

// command prepares the detached process with its log and environment.
func (m *Manager) command(name string, s *config.Service) (*exec.Cmd, *os.File, error) {
	argv, err := dotenv.ExpandAll(s.Run.Argv, m.lookup)
	if err != nil {
		return nil, nil, fmt.Errorf("%s.run: %w", name, err)
	}
	env, err := m.env(s)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", name, err)
	}
	for _, p := range []string{s.Log, s.PIDFile} {
		if err := os.MkdirAll(filepath.Dir(m.path(p)), 0o755); err != nil {
			return nil, nil, fmt.Errorf("%s: creating the directory of %s: %w", name, p, err)
		}
	}
	logFile, err := os.OpenFile(m.path(s.Log), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: opening the log: %w", name, err)
	}
	fmt.Fprintf(logFile, "--- graft start %s at %s ---\n", name, time.Now().Format(time.RFC3339))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = m.Root, env
	cmd.Stdout, cmd.Stderr = logFile, logFile
	proc.Detach(cmd)
	return cmd, logFile, nil
}

// aliveGrace is how long a service without an address has to survive to be
// considered started: bad config usually kills a process sooner.
const aliveGrace = time.Second

var errServiceExitedBeforeReady = errors.New("service exited before readiness")

type serviceExitedBeforeReadyError struct{ message string }

func (e serviceExitedBeforeReadyError) Error() string { return e.message }
func (e serviceExitedBeforeReadyError) Unwrap() error { return errServiceExitedBeforeReady }

func (m *Manager) waitStarted(ctx context.Context, s *config.Service, addr string, pid int, start string, waitResult chan error) error {
	startedAt := time.Now()
	report := cmp.Or(s.StartTimeout, config.DefaultStartTimeout)
	deadline := time.NewTimer(report)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	// Without a start time Wait runs already: its end is the exit, seen at
	// once, as before. With one the start time tells, checked on each tick
	// and once more at the deadline, so a timeout shorter than a tick still
	// sees an early exit.
	var waited <-chan error
	if start == "" {
		waited = waitResult
	}
	lastErr := fmt.Errorf("still waiting for the service to start")
	if addr != "" {
		lastErr = fmt.Errorf("not listening on %s", addr)
	}
	for {
		select {
		case waitErr := <-waited:
			waitResult <- waitErr
			return fmt.Errorf("%w: %v", serviceStartExitError(addr), waitErr)
		case <-deadline.C:
			ready, err := checkServiceReadiness(pid, start, waited, waitResult, addr, startedAt)
			if errors.Is(err, errServiceExitedBeforeReady) {
				return err
			}
			if ready {
				return nil
			}
			if err != nil {
				lastErr = err
			}
			m.logf("graft: waiting for service readiness (%s): waited %s; last check: %v\n", addr, time.Since(startedAt).Round(100*time.Millisecond), lastErr)
			deadline.Reset(report)
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			ready, err := checkServiceReadiness(pid, start, waited, waitResult, addr, startedAt)
			if errors.Is(err, errServiceExitedBeforeReady) {
				return err
			}
			if ready {
				return nil
			}
			if err != nil {
				lastErr = err
			}
		}
	}
}

func checkServiceReadiness(pid int, start string, waited <-chan error, waitResult chan error, addr string, startedAt time.Time) (bool, error) {
	if start == "" {
		exited, err := serviceExitedWithoutStart(pid)
		if err != nil {
			return false, err
		}
		if exited {
			waitErr := <-waited
			waitResult <- waitErr
			return false, fmt.Errorf("%w: %v", serviceStartExitError(addr), waitErr)
		}
	} else {
		exited, err := serviceExited(pid, start)
		if err != nil {
			return false, err
		}
		if exited {
			return false, serviceStartExitError(addr)
		}
	}
	if addr == "" {
		return time.Since(startedAt) >= aliveGrace, nil
	}
	up, err := listening(addr)
	if err != nil {
		return false, err
	}
	if !up {
		return false, fmt.Errorf("not listening on %s", addr)
	}
	return true, nil
}

func serviceStartExitError(addr string) error {
	if addr == "" {
		return serviceExitedBeforeReadyError{message: "exited at start"}
	}
	return serviceExitedBeforeReadyError{message: fmt.Sprintf("exited before listening on %s", addr)}
}

func serviceExited(pid int, start string) (bool, error) {
	stat, err := readServiceStat("/proc", pid)
	if akitproc.Gone(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking process %d: %w", pid, err)
	}
	return stat.Start != start || stat.Ended(), nil
}

func (m *Manager) stop(ctx context.Context, name string) error {
	s := m.Config.Services[name]
	if s.SystemdUnit != "" {
		return m.stopUnit(ctx, name, s)
	}
	if handled, err := m.removeGoneLeader(name, s); handled {
		return err
	}
	pid, err := m.running(name)
	if err != nil {
		return err
	}
	if pid == 0 {
		if err := m.removeStalePID(name, s); err != nil {
			return err
		}
		m.logf("graft: %s is not running\n", name)
		return nil
	}
	start, err := m.serviceStartRecord(name, s, pid)
	if err != nil {
		return err
	}
	if s.Stop != "" {
		deadline, err := m.runStopCommand(ctx, s)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			m.logf("graft: %s: stop command did not succeed (%v); falling back to signals\n", name, err)
		} else {
			gone, waitErr := waitForUntil(ctx, deadline, func() (bool, error) { return dead(pid) })
			if waitErr != nil {
				return waitErr
			}
			if gone {
				return m.finishStop(ctx, name, s)
			}
			m.logf("graft: %s: stop command did not stop the service in %s; falling back to signals\n", name, s.StopTimeout)
		}
	}
	result, err := m.stopSession(ctx, name, pid, start, s)
	if err != nil {
		return err
	}
	if result.Degraded {
		m.logf("graft: %s: session processes were not stopped because pidfd_open is unavailable\n", name)
	}
	if result.Killed > 0 {
		m.logf("graft: %s did not stop in %s, killing it\n", name, s.StopTimeout)
	}
	gone, err := waitFor(ctx, s.StopTimeout, func() (bool, error) { return dead(pid) })
	if err != nil {
		return err
	}
	if !gone {
		return fmt.Errorf("%s: process %d survived session stop", name, pid)
	}
	return m.finishStop(ctx, name, s)
}

func (m *Manager) runStopCommand(ctx context.Context, s *config.Service) (time.Time, error) {
	env, err := m.env(s)
	if err != nil {
		return time.Time{}, err
	}
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "sh", "-c", s.Stop)
	cmd.Dir, cmd.Env = m.Root, env
	// A log file goes to the command as is: a pipe could outlive the
	// command in a detached descendant. Any other writer is copied in turn
	// with the manager's own writes.
	var out io.Writer = logWriter{m}
	if f, ok := m.Log.(*os.File); ok {
		out = f
	}
	cmd.Stdout, cmd.Stderr = out, out
	proc.Detach(cmd)
	startEvent := proc.ReapWithStart(cmd)
	proc.StopOnCancel(cmd, stopCommandGrace, func(err error) {
		m.logf("graft: warning stopping stop command: %v\n", err)
	})
	if err := cmd.Start(); err != nil {
		startEvent.Close()
		return time.Time{}, fmt.Errorf("running stop command: %w", err)
	}
	// Bound a missing start notification from the reaper launch. Once it
	// arrives, replace this provisional deadline with the command's start
	// deadline, including the time spent delivering the notification.
	afterStopCommandLaunch()
	deadline := time.Now().Add(s.StopTimeout)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	markCtx, cancelMark := context.WithDeadline(ctx, deadline)
	defer cancelMark()
	receivedAt, elapsed, err := startEvent.Wait(markCtx)
	if err != nil {
		if ctx.Err() != nil {
			return time.Time{}, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return endUnmarkedStopCommand(ctx, cancel, waitDone, deadline)
		}
		select {
		case waitErr := <-waitDone:
			if waitErr != nil {
				return time.Time{}, fmt.Errorf("running stop command: %w", waitErr)
			}
			return time.Time{}, fmt.Errorf("waiting for stop command start: %w", err)
		case <-timer.C:
			return endUnmarkedStopCommand(ctx, cancel, waitDone, deadline)
		case <-ctx.Done():
			return time.Time{}, ctx.Err()
		}
	}
	deadline = receivedAt.Add(s.StopTimeout - elapsed)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	if remaining := time.Until(deadline); remaining > 0 {
		timer.Reset(remaining)
		select {
		case err := <-waitDone:
			if err != nil {
				return deadline, fmt.Errorf("running stop command: %w", err)
			}
			return deadline, nil
		case <-timer.C:
		case <-ctx.Done():
			return time.Time{}, ctx.Err()
		}
	}
	return endStopCommand(ctx, cancel, waitDone, deadline)
}

// endStopCommand ends a stop command whose deadline passed after it started.
// cancel gives its reaper SIGTERM, and the reaper ends the command and what
// it left in its session before it exits, so a child of the command does not
// outlive the stop. A command that had already ended alone keeps its own
// status: only its orphans were late (StopOnCancel). The wait is bounded by
// the stop grace and WaitDelay.
func endStopCommand(ctx context.Context, cancel context.CancelFunc, waitDone <-chan error, deadline time.Time) (time.Time, error) {
	cancel()
	select {
	case err := <-waitDone:
		if err != nil {
			return deadline, fmt.Errorf("stop command timed out: %w", err)
		}
		return deadline, nil
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	}
}

// endUnmarkedStopCommand ends a stop command whose reaper reported no start
// by the provisional deadline. The command may already run, so it is ended
// as one past its deadline (endStopCommand): stop goes on once the reaper
// has ended what the command left. The stop counts as timed out whatever the
// reaper's status.
func endUnmarkedStopCommand(ctx context.Context, cancel context.CancelFunc, waitDone <-chan error, deadline time.Time) (time.Time, error) {
	timedOut := fmt.Errorf("waiting for stop command start: %w", context.DeadlineExceeded)
	ended, err := endStopCommand(ctx, cancel, waitDone, deadline)
	if ended.IsZero() {
		return ended, err
	}
	return deadline, errors.Join(timedOut, err)
}

const stopCommandGrace = time.Second

// afterStopCommandLaunch runs once the reaper of a stop command has been
// launched, before the provisional stop deadline is taken: a test holds it
// until the reaper stands at its test gate, so the deadline cannot run out
// before the reaper got there.
var afterStopCommandLaunch = func() {}

func (m *Manager) finishStop(ctx context.Context, name string, s *config.Service) error {
	if err := errors.Join(fsx.Remove(m.path(s.PIDFile)), fsx.Remove(m.path(s.PIDFile)+".start")); err != nil {
		return err
	}
	return m.stopped(ctx, name, s)
}

func (m *Manager) removeGoneLeader(name string, s *config.Service) (bool, error) {
	data, err := os.ReadFile(m.path(s.PIDFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the pid file: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false, fmt.Errorf("%s: not a pid: %q", s.PIDFile, strings.TrimSpace(string(data)))
	}
	start, err := readStartRecord(m.path(s.PIDFile), pid)
	if err != nil {
		return false, fmt.Errorf("reading the process start time: %w", err)
	}
	if start == "" {
		gone, err := dead(pid)
		if err != nil {
			alive, probeErr := proc.Alive(pid)
			if probeErr != nil {
				return false, probeErr
			}
			gone = !alive
		}
		if !gone {
			return false, nil
		}
		members, scanErr := sessionMembers(pid)
		if scanErr != nil || len(members) == 0 {
			return false, scanErr
		}
		m.logf("graft: %s: session leader %d is gone; remaining session processes were not stopped: %v; inspect SID %d and stop them manually\n", name, pid, members, pid)
		return true, fmt.Errorf("%s: session leader %d is gone; remaining session processes were not stopped: %v; stop them manually", name, pid, members)
	}
	exited, err := serviceExited(pid, start)
	if err != nil {
		return false, err
	}
	if !exited {
		return false, nil
	}
	// The kernel gives a number out again only when no session is named by
	// it, so another program under this pid means the service left nothing.
	free, err := dead(pid)
	if err != nil || !free {
		return false, err
	}
	members, err := sessionMembers(pid)
	if err != nil || len(members) == 0 {
		return false, err
	}
	m.logf("graft: %s: session leader %d is gone; remaining session processes were not stopped: %v; inspect SID %d and stop them manually\n", name, pid, members, pid)
	removeErr := errors.Join(fsx.Remove(m.path(s.PIDFile)), fsx.Remove(m.path(s.PIDFile)+".start"))
	return true, errors.Join(fmt.Errorf("%s: session leader %d is gone; remaining session processes were not stopped: %v", name, pid, members), removeErr)
}

func (m *Manager) serviceStartRecord(name string, s *config.Service, pid int) (string, error) {
	start, err := readStartRecord(m.path(s.PIDFile), pid)
	if err != nil {
		return "", fmt.Errorf("%s: reading the process start time: %w", name, err)
	}
	if start == "" {
		return "", m.unconfirmedService(name, s, pid)
	}
	return start, nil
}

// readStartRecord accepts the old start-time-only format and the new format
// binding the start time to the PID named by the PID file.
func readStartRecord(path string, pid int) (string, error) {
	data, err := os.ReadFile(path + ".start")
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading %s.start: %w", path, err)
	}
	fields := strings.Fields(string(data))
	if len(fields) == 1 && validStartTime(fields[0]) {
		return fields[0], nil
	}
	if len(fields) != 2 {
		return "", nil
	}
	if !sameRecordedPID(fields[0], pid) || !validStartTime(fields[1]) {
		return "", nil
	}
	return fields[1], nil
}

func sameRecordedPID(record string, pid int) bool {
	got, err := strconv.Atoi(record)
	return err == nil && got == pid
}

func validStartTime(start string) bool {
	_, err := strconv.ParseUint(start, 10, 64)
	return err == nil
}

func (m *Manager) unconfirmedService(name string, s *config.Service, pid int) error {
	return fmt.Errorf("cannot confirm process %d is %s: no start record; check it and remove %s", pid, name, m.path(s.PIDFile))
}

func (m *Manager) stopSession(ctx context.Context, name string, pid int, start string, s *config.Service) (akitproc.StopResult, error) {
	result, err := akitproc.StopSession(akitproc.SessionRecord{Pid: pid, Start: start}, s.StopTimeout, syscall.SIGTERM)
	if errors.Is(err, akitproc.ErrNoStartRecord) {
		return result, fmt.Errorf("%s: pid file has no valid process start time; stop the service manually, then remove %s", name, m.path(s.PIDFile))
	}
	if errors.Is(err, akitproc.ErrSessionLeaderGone) {
		gone, waitErr := waitFor(ctx, s.StopTimeout, func() (bool, error) {
			members, scanErr := sessionMembers(pid)
			return len(members) == 0, scanErr
		})
		if waitErr != nil {
			return result, fmt.Errorf("%s: checking remaining session processes: %w", name, waitErr)
		}
		if !gone {
			members, scanErr := sessionMembers(pid)
			if scanErr != nil {
				return result, scanErr
			}
			m.logf("graft: %s: session leader %d is gone; remaining session processes were not stopped: %v; inspect SID %d and stop them manually\n", name, pid, members, pid)
			return result, fmt.Errorf("%s: session leader %d is gone; remaining session processes were not stopped: %v; stop them manually", name, pid, members)
		}
		err = nil
	}
	if errors.Is(err, akitproc.ErrPidfdUnavailable) {
		m.logf("graft: %s: session processes were not stopped because pidfd_open is unavailable\n", name)
	}
	if err != nil {
		return result, fmt.Errorf("%s: stopping session: %w", name, err)
	}
	return result, nil
}

// stopped waits for the service's address to be released and reports.
func (m *Manager) stopped(ctx context.Context, name string, s *config.Service) error {
	if s.Addr != "" {
		addr, err := m.addr(s)
		if err != nil {
			return err
		}
		released, err := waitFor(ctx, s.StopTimeout, func() (bool, error) {
			up, err := listening(addr)
			return !up, err
		})
		if err != nil {
			return err
		}
		if !released {
			return fmt.Errorf("%s stopped, but %s is still in use (a child it left behind?)", name, addr)
		}
	}
	m.logf("graft: stopped %s\n", name)
	return nil
}

// Logs prints the last lines of a service's log; with follow it goes on
// printing what is appended until ctx ends (Ctrl-C).
func (m *Manager) Logs(ctx context.Context, name string, lines int, follow bool, w io.Writer) error {
	s := m.Config.Services[name]
	if s.SystemdUnit != "" {
		args := []string{"--user", "-u", s.SystemdUnit, "-n", strconv.Itoa(lines), "--no-pager"}
		if follow {
			args = append(args, "-f")
		}
		cmd, err := execx.CommandContext(ctx, execx.ShortGrace, "journalctl", args...)
		if err != nil {
			return err
		}
		cmd.Stdout, cmd.Stderr = w, w
		if err := cmd.Run(); err != nil && ctx.Err() == nil {
			return fmt.Errorf("journalctl --user -u %s: %w", s.SystemdUnit, err)
		}
		return nil
	}
	path := m.path(s.Log)
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("service log: %w", err)
	}
	text, err := lastLines(path, lines)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(w, text); err != nil {
		return fmt.Errorf("printing the service log: %w", err)
	}
	if !follow {
		return nil
	}
	return followFile(ctx, path, info.Size(), w)
}

// followFile copies what is appended to path after offset until ctx ends.
// A file that shrank was truncated or replaced: it is read from the start.
func followFile(ctx context.Context, path string, offset int64, w io.Writer) error {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("following the log: %w", err)
		}
		if info.Size() < offset {
			offset = 0
		}
		if info.Size() > offset {
			n, err := copyFrom(path, offset, w)
			if err != nil {
				return err
			}
			offset += n
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func copyFrom(path string, offset int64, w io.Writer) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("reading the log: %w", err)
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, fmt.Errorf("reading the log: %w", err)
	}
	return io.Copy(w, f)
}

// running reads the pid of the running service or returns 0. It never mutates
// PID files because callers such as the heavy graph check hold no service lock.
func (m *Manager) running(name string) (int, error) {
	s := m.Config.Services[name]
	path := m.path(s.PIDFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("%s: reading the pid file: %w", name, err)
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, fmt.Errorf("%s: not a pid: %q", s.PIDFile, strings.TrimSpace(string(data)))
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("%s: not a pid: %q", s.PIDFile, strings.TrimSpace(string(data)))
	}
	alive, err := proc.Alive(pid)
	if err != nil {
		return 0, err
	}
	if alive {
		same, err := m.isService(name, s, pid)
		if err != nil {
			return 0, err
		}
		if same {
			return pid, nil
		}
	}
	return 0, nil
}

// removeStalePID is called by start and stop while holding the service lock.
func (m *Manager) removeStalePID(name string, s *config.Service) error {
	path := m.path(s.PIDFile)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("%s: checking the pid file: %w", name, err)
	}
	m.logf("graft: %s: removing stale pid file\n", name)
	return errors.Join(fsx.Remove(path), fsx.Remove(path+".start"))
}

// isService uses a matching start record, or checks the command line if
// there is no record. A different program without a record is ambiguous.
func (m *Manager) isService(name string, s *config.Service, pid int) (bool, error) {
	start, err := readStartRecord(m.path(s.PIDFile), pid)
	if err != nil {
		return false, fmt.Errorf("reading the process start time: %w", err)
	}
	if start != "" {
		stat, err := readServiceStat("/proc", pid)
		if akitproc.Gone(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("checking process %d start time: %w", pid, err)
		}
		return stat.Start == start && !stat.Ended(), nil
	}
	cmdline, err := readServiceCmdline(pid)
	if errors.Is(err, errors.ErrUnsupported) {
		return false, m.unconfirmedService(name, s, pid)
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // exited meanwhile
	}
	if err != nil {
		return false, err
	}
	argv0, err := dotenv.Expand(s.Run.Argv[0], m.lookup)
	if err != nil {
		return false, err
	}
	// A script started through its #! line shows as [interpreter, (arg),
	// script]: the program may be any of the first three words.
	if !slices.Contains(cmdline[:min(3, len(cmdline))], argv0) {
		// A process can exit after Alive: a zombie has an empty cmdline but
		// still responds to signal 0. Do not leave its PID file as ambiguous.
		if gone, err := dead(pid); err == nil && gone {
			return false, nil
		}
		return false, m.unconfirmedService(name, s, pid)
	}
	return true, nil
}

func sessionMembers(sid int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("reading /proc: %w", err)
	}
	var members []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == sid {
			continue
		}
		stat, err := readServiceStat("/proc", pid)
		if akitproc.Gone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading process %d: %w", pid, err)
		}
		if stat.Sid != sid || stat.Ended() {
			continue
		}
		members = append(members, pid)
	}
	slices.Sort(members)
	return members, nil
}

func dead(pid int) (bool, error) {
	stat, err := readServiceStat("/proc", pid)
	if akitproc.Gone(err) {
		return true, nil
	}
	if err == nil {
		return stat.Ended(), nil
	}
	if errors.Is(err, errors.ErrUnsupported) {
		alive, aliveErr := proc.Alive(pid)
		return !alive, aliveErr
	}
	return false, err
}

// env is the base environment plus the service's .env keys and variables.
func (m *Manager) env(s *config.Service) ([]string, error) {
	env, err := tasks.BaseEnv()
	if err != nil {
		return nil, err
	}
	keys := s.Keys
	if s.DotEnv.All {
		f, err := dotenv.Load(filepath.Join(m.Root, m.Config.DotEnv))
		if err != nil {
			return nil, fmt.Errorf("dotenv: all: %w", err)
		}
		keys = nil
		for _, k := range f.Keys() {
			keys = append(keys, config.DotEnvKey{Name: k})
		}
	}
	values, err := tasks.KeyValues(m.lookup, keys)
	if err != nil {
		return nil, err
	}
	env = append(env, values...)
	names := slices.Sorted(maps.Keys(s.Env))
	for _, k := range names {
		v, err := dotenv.Expand(s.Env[k], m.lookup)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		env = append(env, k+"="+v)
	}
	return env, nil
}

func (m *Manager) addr(s *config.Service) (string, error) {
	addr, err := dotenv.Expand(s.Addr, m.lookup)
	if err != nil {
		return "", fmt.Errorf("addr: %w", err)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("addr %q: %w", addr, err)
	}
	if host == "" {
		host = "localhost"
	}
	return net.JoinHostPort(host, port), nil
}

func (m *Manager) path(p string) string {
	return filepath.Join(m.Root, filepath.FromSlash(p))
}

// listening reports whether addr accepts connections. Only a refused
// connection means no: a timeout or a name that does not resolve is an
// error, not a free port.
func listening(addr string) (bool, error) {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if proc.ConnRefused(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("probing %s: %w", addr, err)
	}
	return true, c.Close()
}

func waitFor(ctx context.Context, timeout time.Duration, done func() (bool, error)) (bool, error) {
	return waitForUntil(ctx, time.Now().Add(timeout), done)
}

func waitForUntil(ctx context.Context, deadline time.Time, done func() (bool, error)) (bool, error) {
	for {
		ok, err := done()
		if err != nil || ok {
			return ok, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, nil
		}
		timer := time.NewTimer(min(remaining, 100*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-timer.C:
		}
	}
}

func writePID(path string, pid int, start string) error {
	if start != "" {
		if err := atomicfile.Write(path+".start", fmt.Appendf(nil, "%d %s\n", pid, start), 0o644); err != nil {
			return fmt.Errorf("writing the process start time: %w", err)
		}
	} else {
		if err := fsx.Remove(path + ".start"); err != nil {
			return err
		}
	}
	if err := atomicfile.Write(path, []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		return errors.Join(fmt.Errorf("writing the pid file: %w", err), fsx.Remove(path+".start"))
	}
	return nil
}

// tail returns the last n lines of a log for an error message.
func tail(path string, n int) string {
	text, err := lastLines(path, n)
	if err != nil {
		return "(log unreadable: " + err.Error() + ")"
	}
	return "last lines of " + path + ":\n" + text
}

// lastLines returns the last n lines of a file.
func lastLines(path string, n int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("reading the log: %w", err)
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("reading the log %s: %w", path, err)
	}
	if len(lines) == 0 {
		return "", nil
	}
	return strings.Join(lines, "\n") + "\n", nil
}
