//go:build linux

package proc

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

// The end of a step, one order for every way a step is stopped (Ctrl-C,
// SIGTERM, a caller that left, graft cancel, a failed step beside it): the
// signal each process cleans up on, a grace, SIGTERM, a short grace, SIGKILL
// to what is left, then the build directories the step's go left behind.

// StopGrace is how long a stopped step has for its cleanup before SIGTERM.
// It is above the 30 s a client of a remote host may take to end its job
// there and to fetch the job's status.
const StopGrace = 45 * time.Second

// termGrace is how long what outlived the grace has after SIGTERM.
const termGrace = 10 * time.Second

// stepGraceEnv tells a step's reaper its grace (StopOnCancel).
const stepGraceEnv = "GRAFT_REAP_STEP_GRACE"

func takeStepGrace() (time.Duration, error) {
	v, ok := os.LookupEnv(stepGraceEnv)
	if !ok {
		return 0, nil
	}
	if err := os.Unsetenv(stepGraceEnv); err != nil {
		return 0, fmt.Errorf("dropping %s: %w", stepGraceEnv, err)
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s=%q: want a positive duration", stepGraceEnv, v)
	}
	return d, nil
}

// stopRound is one signal and how long the processes have after it; the
// signal 0 is each process's own first one (firstSignal).
type stopRound struct {
	sig   unix.Signal
	grace time.Duration
}

func stepStop(grace time.Duration) []stopRound {
	return []stopRound{{0, grace}, {unix.SIGTERM, min(grace, termGrace)}, {unix.SIGKILL, orphanKill}}
}

// firstSignal is the signal that asks pid to clean up: SIGINT, as Ctrl-C
// does; SIGTERM for a process that ignores SIGINT or handles only SIGTERM,
// and for a shell, which after a child that handled SIGINT runs its next
// command.
func firstSignal(pid int) unix.Signal {
	dir := "/proc/" + strconv.Itoa(pid)
	if argv, err := Cmdline(pid); err == nil && argv[0] == reapArg0 {
		return unix.SIGTERM
	}
	if exe, err := os.Readlink(dir + "/exe"); err == nil {
		switch filepath.Base(exe) {
		case "sh", "bash", "dash", "ash", "zsh", "ksh":
			return unix.SIGTERM
		}
	}
	// Of a process that is gone nothing is left to read or to signal.
	status, err := os.ReadFile(dir + "/status")
	reportUnread(err)
	has := func(set string, sig unix.Signal) bool {
		_, rest, _ := strings.Cut(string(status), "\n"+set+":")
		line, _, _ := strings.Cut(rest, "\n")
		mask, _ := strconv.ParseUint(strings.TrimSpace(line), 16, 64) //nolint:ignored-error // Missing or malformed procfs masks mean no signal bits are set.
		return mask&(1<<(sig-1)) != 0
	}
	if has("SigIgn", unix.SIGINT) || has("SigCgt", unix.SIGTERM) && !has("SigCgt", unix.SIGINT) {
		return unix.SIGTERM
	}
	return unix.SIGINT
}

// reportUnread tells err of reading a process, but of one that is gone or
// that this user may not read.
func reportUnread(err error) {
	if err != nil && !Gone(err) && !errors.Is(err, os.ErrPermission) {
		fmt.Fprintf(os.Stderr, "graft: reaper: %v\n", err)
	}
}

// firstSignal is pid's first signal, 0 when it has had it: the terminal's
// Ctrl-C went to every process of the reaper's group.
func (r *reaper) firstSignal(pid int) unix.Signal {
	sig := firstSignal(pid)
	if sig == unix.SIGINT && r.interrupts > 0 {
		if group, err := unix.Getpgid(pid); err == nil && group == unix.Getpgrp() {
			return 0
		}
	}
	return sig
}

// endOrphans ends the processes the command left in its session, after a
// settle in which a starting daemon leaves the session. A stop asked for by
// then gives them the time a step has; under graft reap it cuts their grace
// to none, its callers wait less than a step's grace before their SIGKILL.
func (r *reaper) endOrphans(sigs <-chan os.Signal) error {
	if r.ended {
		return nil
	}
	if !r.stop {
		left, err := r.settle(orphanSettle, sigs, func() bool { return r.stop })
		if err != nil || len(left) == 0 {
			return err
		}
	}
	if r.stop && r.stepGrace > 0 {
		return r.end(stepStop(r.stepGrace), sigs)
	}
	return r.end([]stopRound{{unix.SIGTERM, orphanGrace}, {unix.SIGKILL, orphanKill}}, sigs)
}

// end takes the reaper's session through rounds until no process is left. A
// further Ctrl-C ends a round's grace early.
func (r *reaper) end(rounds []stopRound, sigs <-chan os.Signal) error {
	left, err := r.left()
	for _, round := range rounds {
		if err != nil || len(left) == 0 {
			return err
		}
		r.noteBuildDirs(left)
		// Signal only the pids this scan selected: a descendant that leaves
		// the session during the grace stays untouched.
		r.signalAll(left, round.sig)
		interrupts := r.interrupts
		left, err = r.settle(round.grace, sigs, func() bool {
			return round.sig != unix.SIGKILL && (r.interrupts > interrupts || r.stop && r.stepGrace == 0)
		})
		r.reportUnsent()
	}
	if err != nil || len(left) == 0 {
		return err
	}
	return fmt.Errorf("processes %v outlived SIGKILL", left)
}

// left are the processes a stop still has to end: the command until it
// ended, wherever it runs, and the descendants in the reaper's session.
func (r *reaper) left() ([]int, error) {
	left, err := orphans()
	if err == nil && !r.done && !slices.Contains(left, r.child) {
		left = append(left, r.child)
	}
	return left, err
}

// settle reaps for up to d, until nothing is left or early says to go on,
// and returns those left.
func (r *reaper) settle(d time.Duration, sigs <-chan os.Signal, early func() bool) ([]int, error) {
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
		left, err := r.left()
		if err == nil {
			r.resend(left)
			if r.stop {
				r.noteBuildDirs(left)
			}
		}
		if err != nil || len(left) == 0 || early() || !time.Now().Before(deadline) {
			return left, err
		}
		select {
		case sig := <-sigs:
			r.note(sig)
		case <-time.After(min(orphanPoll, time.Until(deadline))):
		}
	}
}

// signalAll sends sig, or each one's first signal for 0, to pids and keeps
// those it did not reach for the settle that follows. A process whose parent
// the same round ended is moved to the reaper while akit checks it, and akit
// refuses it as changed; once the move is over the check passes.
func (r *reaper) signalAll(pids []int, sig unix.Signal) {
	r.nested = nil
	if sig != unix.SIGKILL {
		pids, r.nested = splitNestedSteps(pids)
	}
	var round []unsentSignal
	for _, pid := range pids {
		own := sig
		if own == 0 {
			own = r.firstSignal(pid)
		}
		if own != 0 {
			round = append(round, unsentSignal{pid: pid, sig: own})
		}
	}
	r.unsent = signalSelected(round)
}

// splitNestedSteps parts pids from the steps of a graft that runs below,
// which stops them itself once it gets its signal; nested are the reapers of
// those steps. A reaper whose graft is gone is the reaper's child by now and
// gets the signal in its place.
func splitNestedSteps(pids []int) (own, nested []int) {
	below := map[int]bool{}
	for _, pid := range pids {
		argv, err := Cmdline(pid)
		reportUnread(err)
		if len(argv) == 0 || argv[0] != reapArg0 {
			continue
		}
		if !adopted(pid) {
			nested = append(nested, pid)
			below[pid] = true
		}
		kids, _ := descendants(pid) //nolint:ignored-error // on an error it is gone, its processes the reaper's by the next scan
		for _, kid := range kids {
			below[kid] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(pids), func(pid int) bool { return below[pid] }), nested
}

// adopted tells whether pid is this process's own child.
func adopted(pid int) bool {
	stat, err := ReadProcessStat(pid)
	return err == nil && stat.Parent == os.Getpid()
}

// resend signals again the processes the last round did not reach that are
// still in left, one no longer there is not signalled, and the nested steps
// whose graft ended meanwhile without stopping them.
func (r *reaper) resend(left []int) {
	round := slices.DeleteFunc(r.unsent, func(u unsentSignal) bool { return !slices.Contains(left, u.pid) })
	r.nested = slices.DeleteFunc(r.nested, func(pid int) bool {
		if !slices.Contains(left, pid) || !adopted(pid) {
			return false
		}
		round = append(round, unsentSignal{pid: pid, sig: unix.SIGTERM})
		return true
	})
	r.unsent = signalSelected(round)
}

// reportUnsent tells the processes the round's signal never reached.
func (r *reaper) reportUnsent() {
	for _, u := range r.unsent {
		if !errors.Is(u.err, os.ErrProcessDone) {
			fmt.Fprintf(os.Stderr, "graft: reaper: sending %v to %d: %v\n", u.sig, u.pid, u.err)
		}
	}
	r.unsent = nil
}

// signalSelected sends each its signal and returns those it did not reach,
// for another try; one that cannot be signalled without pidfd_open is
// reported at once. One akit calls gone is kept too: akit says so also when a
// parent in its chain has just ended, and the next scan tells whether it is.
func signalSelected(round []unsentSignal) []unsentSignal {
	var unsent []unsentSignal
	for _, u := range round {
		if err := akitproc.SignalDescendant(u.pid, u.sig); errors.Is(err, akitproc.ErrPidfdUnavailable) {
			fmt.Fprintf(os.Stderr, "graft: reaper: process %d was not stopped because pidfd_open is unavailable\n", u.pid)
		} else if err != nil {
			unsent = append(unsent, unsentSignal{u.pid, u.sig, err})
		}
	}
	return unsent
}

// goBuildDir is go's build directory in the path of a file a build has there.
var goBuildDir = regexp.MustCompile(`^(/.*/go-build[0-9]+)/b[0-9]+/`)

// goTool is the program of a tool go builds with, under its GOROOT.
var goTool = regexp.MustCompile(`^(/.*)/pkg/tool/[^/]+/(asm|cgo|compile|fix|link|vet)$`)

// noteBuildDirs keeps the build directories of the go commands among pids.
// go removes its own only when it ends by itself, and it handles no signal
// while it builds. A GOTMPDIR of the step's own would find them all, but it
// changes the environment tests are cached by.
func (r *reaper) noteBuildDirs(pids []int) {
	for _, pid := range pids {
		dir, since, err := goBuildOf(pid)
		reportUnread(err)
		if dir == "" {
			continue
		}
		if r.buildDirs == nil {
			r.buildDirs = map[string]time.Time{}
		}
		r.buildDirs[dir] = since
	}
}

// goBuildOf is the build directory of the go command that runs pid, one of
// its tools, and the time go started: go made its directory later, while one
// go was told of, by an argument or a variable, was there before. "" for any
// other process, whatever it names.
func goBuildOf(pid int) (dir string, since time.Time, err error) {
	exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	tool := goTool.FindStringSubmatch(exe)
	if err != nil || tool == nil {
		return "", since, err
	}
	stat, err := ReadProcessStat(pid)
	if err != nil {
		return "", since, err
	}
	parent, err := os.Readlink("/proc/" + strconv.Itoa(stat.Parent) + "/exe")
	if err != nil || parent != tool[1]+"/bin/go" {
		return "", since, err
	}
	goArgv, err := Cmdline(stat.Parent)
	if err != nil {
		return "", since, err
	}
	argv, err := Cmdline(pid)
	if err != nil {
		return "", since, err
	}
	if stat, err = ReadProcessStat(stat.Parent); err != nil {
		return "", since, err
	}
	var up unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &up); err != nil {
		return "", since, fmt.Errorf("reading the boot clock: %w", err)
	}
	// In whole ticks of 10 ms, rounded down: go makes its directory within
	// the next one.
	started := time.Duration(stat.StartTime) * 10 * time.Millisecond
	return goOutputDir(goArgv, argv), time.Now().Add(started - time.Duration(up.Nano())), nil
}

// goOutputDir is the build directory where argv, a tool run by the go command
// goArgv, has its output or its vet.cfg; "" when go runs no build of its own
// or argv names another build directory too.
func goOutputDir(goArgv, argv []string) string {
	command := goArgv[1:]
	if len(command) > 1 && command[0] == "-C" {
		command = command[2:]
	} else if len(command) > 0 && strings.HasPrefix(command[0], "-C=") {
		command = command[1:]
	}
	if len(command) == 0 || !slices.Contains([]string{"build", "fix", "install", "list", "run", "test", "vet"}, command[0]) {
		return ""
	}
	dir, output := "", false
	for i, arg := range argv[1:] {
		if goTool.MatchString(arg) {
			return "" // the user's -toolexec, before go's own tool
		}
		m := goBuildDir.FindStringSubmatch(arg)
		if m == nil {
			continue
		}
		if dir != "" && m[1] != dir {
			return ""
		}
		dir = m[1]
		output = output || argv[i] == "-o" || argv[i] == "-objdir" || i == len(argv)-2 && filepath.Base(arg) == "vet.cfg"
	}
	if !output {
		return ""
	}
	return dir
}

// removeBuildDirs removes the noted directories made since their go started,
// once no process of the step can use them. One reached through a symbolic
// link stays.
func (r *reaper) removeBuildDirs() error {
	if len(r.buildDirs) == 0 {
		return nil
	}
	// A process just killed takes a moment before it can be reaped.
	for deadline := time.Now().Add(orphanKill); ; time.Sleep(5 * time.Millisecond) {
		if err := r.reapAll(); err != nil {
			return err
		}
		if r.childless {
			break
		}
		pids, err := descendants(os.Getpid())
		if err != nil {
			return err
		}
		for _, pid := range pids {
			if zombie, err := isZombie(pid); err != nil || !zombie {
				return err // a daemon of the step
			}
		}
		if time.Now().After(deadline) {
			return nil
		}
	}
	var errs []error
	dirs := slices.Sorted(maps.Keys(r.buildDirs))
	for _, dir := range dirs {
		since := r.buildDirs[dir]
		resolved, err := filepath.EvalSymlinks(dir)
		var st unix.Statx_t
		if err == nil {
			err = unix.Statx(unix.AT_FDCWD, dir, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st)
		}
		if errors.Is(err, os.ErrNotExist) {
			continue // go removed it
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("looking at %s: %w", dir, err))
			continue
		}
		if resolved != dir || st.Mode&unix.S_IFMT != unix.S_IFDIR ||
			st.Mask&unix.STATX_BTIME == 0 || time.Unix(st.Btime.Sec, int64(st.Btime.Nsec)).Before(since) {
			continue
		}
		errs = append(errs, os.RemoveAll(dir))
	}
	return errors.Join(errs...)
}
