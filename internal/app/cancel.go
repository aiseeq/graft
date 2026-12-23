package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/proc"
)

// sessionEnv is the agent session a process was started in.
const sessionEnv = "CLAUDE_CODE_SESSION_ID"

// cancelWait covers the graces of a stopped step (proc.StopGrace) and
// graft's own end after it.
const cancelWait = proc.StopGrace + 20*time.Second

// graftRun is a process of graft that runs or queues work.
type graftRun struct {
	pid      int
	args     []string
	stat     proc.ProcessStat
	env      map[string]string
	envErr   error
	dir      string
	waiting  bool
	duration time.Duration
}

// errNoRun is a pid that runs something else.
var errNoRun = errors.New("not a running command of graft")

func readGraftRun(pid int) (graftRun, error) {
	run := graftRun{pid: pid}
	argv, err := proc.Cmdline(pid)
	if err != nil {
		return run, err
	}
	if filepath.Base(argv[0]) != "graft" || len(argv) < 2 {
		return run, errNoRun
	}
	run.args = argv[1:]
	if name := commandName(run.args); name == "" || name == "cancel" || name == "reap" {
		return run, errNoRun
	}
	if run.stat, err = proc.ReadProcessStat(pid); err != nil {
		return run, err
	}
	base := "/proc/" + strconv.Itoa(pid)
	run.dir, _ = os.Readlink(base + "/cwd")
	data, err := os.ReadFile(base + "/environ")
	run.envErr, run.env = err, map[string]string{}
	for kv := range strings.SplitSeq(string(data), "\x00") {
		name, value, _ := strings.Cut(kv, "=")
		run.env[name] = value
	}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err == nil {
		// /proc gives the start in the kernel's 100 Hz user clock.
		run.duration = time.Duration(now.Nano()) - time.Duration(run.stat.StartTime)*10*time.Millisecond
	}
	return run, nil
}

// commandName is the command of args, after any -C.
func commandName(args []string) string {
	for len(args) > 1 && args[0] == "-C" {
		args = args[2:]
	}
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

// owner says who started the run, "" for the caller: the run of the same
// agent session, or, called outside one, a run outside any session from the
// same terminal or the same parent process.
func (run graftRun) owner() (string, error) {
	if run.envErr != nil {
		return "another user", nil
	}
	mine, theirs := os.Getenv(sessionEnv), run.env[sessionEnv]
	if mine == theirs && mine != "" {
		return "", nil
	}
	if theirs != "" {
		return "session " + theirs, nil
	}
	if mine == "" {
		me, err := proc.ReadProcessStat(os.Getpid())
		if err != nil {
			return "", err
		}
		if me.TTY != 0 && me.TTY == run.stat.TTY || me.Parent == run.stat.Parent && !adoptsOrphans(me.Parent) {
			return "", nil
		}
	}
	if job := run.env["WORKER_JOB"]; job != "" {
		return "worker job " + job, nil
	}
	parent, err := proc.Cmdline(run.stat.Parent)
	if err != nil {
		return "process " + strconv.Itoa(run.stat.Parent), nil
	}
	return fmt.Sprintf("process %d (%s)", run.stat.Parent, shorten(strings.Join(parent, " "))), nil
}

// adoptsOrphans reports init and the session manager: their children share
// a parent without sharing an owner.
func adoptsOrphans(pid int) bool {
	argv, err := proc.Cmdline(pid)
	return pid <= 1 || err != nil || filepath.Base(argv[0]) == "systemd"
}

func shorten(s string) string {
	if r := []rune(strings.Join(strings.Fields(s), " ")); len(r) > 100 {
		return string(r[:99]) + "…"
	}
	return strings.Join(strings.Fields(s), " ")
}

func (run graftRun) String() string {
	state := "running"
	if run.waiting {
		state = "waiting"
	}
	return fmt.Sprintf("%d %s %s in %s: graft %s", run.pid, state, run.duration.Round(time.Second), run.dir, shorten(strings.Join(run.args, " ")))
}

// Cancel stops the caller's own runs pids, waiting or running, as
// Ctrl-C in their terminal would, and waits for their end; without pids it
// lists them. A run of somebody else is not touched, its owner is named.
func (a *App) Cancel(ctx context.Context, pids []int) error {
	if len(pids) == 0 {
		return a.listOwnRuns(ctx)
	}
	var errs []error
	for _, pid := range pids {
		errs = append(errs, a.cancelRun(ctx, pid))
	}
	return errors.Join(errs...)
}

func (a *App) cancelRun(ctx context.Context, pid int) error {
	// The descriptor keeps meaning this process, should the pid be reused.
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return fmt.Errorf("%d: %w", pid, errNoRun)
	}
	defer unix.Close(fd)
	run, err := readGraftRun(pid)
	if proc.Gone(err) || errors.Is(err, errNoRun) {
		return fmt.Errorf("%d: %w", pid, errNoRun)
	}
	if err != nil {
		return err
	}
	owner, err := run.owner()
	if err != nil {
		return err
	}
	if owner != "" {
		return fmt.Errorf("%d belongs to %s, not cancelled: graft %s", pid, owner, shorten(strings.Join(run.args, " ")))
	}
	if commandName(run.args) == "deploy" {
		return fmt.Errorf("%d is a deploy, not cancelled: stop it in its own terminal", pid)
	}
	// SIGINT is the one signal every graft command stops on.
	if err := unix.PidfdSendSignal(fd, unix.SIGINT, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("cancelling %d: %w", pid, err)
	}
	for deadline := time.Now().Add(cancelWait); ; {
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		if n, err := unix.Poll(poll, 100); err != nil && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("waiting for %d: %w", pid, err)
		} else if n > 0 {
			a.printf("cancelled %s", run)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d still runs %s after the cancel", pid, cancelWait)
		}
	}
}

var holderPID = regexp.MustCompile(`\bpid ([0-9]+)\b`)

// listOwnRuns prints the caller's runs, those a listed one started
// left out: they end with it.
func (a *App) listOwnRuns(ctx context.Context) error {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return fmt.Errorf("listing processes: %w", err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("locating the load queue: %w", err)
	}
	queued, err := lock.QueueDetails(ctx, filepath.Join(cache, "graft", "load.lock"))
	if err != nil {
		return err
	}
	waiting := map[string]bool{}
	for _, item := range queued {
		if m := holderPID.FindStringSubmatch(item.Holder); m != nil {
			waiting[m[1]] = true
		}
	}
	var runs []graftRun
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		run, err := readGraftRun(pid)
		if err != nil {
			continue // gone, or something else
		}
		if owner, err := run.owner(); err != nil || owner != "" {
			continue
		}
		run.waiting = waiting[entry.Name()]
		runs = append(runs, run)
	}
	own := map[int]bool{}
	for _, run := range runs {
		own[run.pid] = true
	}
	runs = slices.DeleteFunc(runs, func(run graftRun) bool { return startedBy(run.stat.Parent, own) })
	if len(runs) == 0 {
		a.printf("nothing of yours runs or waits")
	}
	slices.SortFunc(runs, func(x, y graftRun) int { return int(y.duration - x.duration) })
	for _, run := range runs {
		a.printf("%s", run)
	}
	return nil
}

// startedBy reports whether pid or a process above it is in own.
func startedBy(pid int, own map[int]bool) bool {
	for pid > 1 {
		if own[pid] {
			return true
		}
		stat, err := proc.ReadProcessStat(pid)
		if err != nil {
			return false
		}
		pid = stat.Parent
	}
	return false
}
