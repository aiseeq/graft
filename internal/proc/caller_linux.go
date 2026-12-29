//go:build linux

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"
)

var callerGoneInterval = time.Second
var callerGonePoll = pollCallerGone

// unixPoll is unix.Poll; a test makes it fail with EINTR.
var unixPoll = unix.Poll

func CallerGoneInterval() (time.Duration, error) {
	const name = "GRAFT_TEST_CALLER_GONE_INTERVAL"
	if raw := os.Getenv(name); raw != "" {
		interval, err := time.ParseDuration(raw)
		if err != nil || interval <= 0 {
			if err == nil {
				err = fmt.Errorf("duration must be positive")
			}
			return 0, fmt.Errorf("%s=%q: %w", name, raw, err)
		}
		return interval, nil
	}
	return callerGoneInterval, nil
}

// WatchCaller cancels when both output streams have lost their reader, or
// stdout alone when it comes from sshd: of a client that is gone from a shared
// connection (ControlMaster) sshd closes only stdout, and keeps stderr open
// without reading it.
func WatchCaller(parent context.Context, interval time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	var polls []unix.PollFd
	var identities [][2]uint64
	piped := 0
	for _, f := range []*os.File{os.Stdout, os.Stderr} {
		var st syscall.Stat_t
		if f == nil || syscall.Fstat(int(f.Fd()), &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFIFO && st.Mode&syscall.S_IFMT != syscall.S_IFSOCK {
			continue
		}
		piped++
		id := [2]uint64{uint64(st.Dev), st.Ino}
		if slices.Contains(identities, id) {
			continue
		}
		identities = append(identities, id)
		polls = append(polls, unix.PollFd{Fd: int32(f.Fd()), Events: unix.POLLERR | unix.POLLHUP})
	}
	ssh, err := stdoutOfSSH()
	// A leader that is gone, or is somebody else's, gave no stdout of ours.
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
		_, _ = fmt.Fprintf(os.Stderr, "graft: caller watcher: %v\n", err)
	}
	switch {
	case ssh:
		polls = polls[:1]
	case piped < 2:
		return ctx, func() { cancel(context.Canceled) }
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				_, _ = fmt.Fprintf(os.Stderr, "graft: caller watcher: panic in poll: %v\n", r)
			}
		}()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			allGone, err := callerGonePoll(polls)
			if err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "graft: caller watcher poll: %v\n", err)
				return
			}
			if allGone {
				cancel(errorsCallerGone)
				return
			}
		}
	}()
	return ctx, func() { cancel(context.Canceled) }
}

// stdoutOfSSH reports whether stdout is the pipe sshd gave the command of
// this session: that of the session's leader, a child of sshd. Behind a pipe
// of the remote shell, as in graft | head, it is another one.
func stdoutOfSSH() (bool, error) {
	leader, err := unix.Getsid(0)
	if err != nil {
		return false, fmt.Errorf("the session: %w", err)
	}
	var own, its unix.Stat_t
	if err := unix.Fstat(int(os.Stdout.Fd()), &own); err != nil {
		return false, fmt.Errorf("stdout: %w", err)
	}
	if own.Mode&unix.S_IFMT != unix.S_IFIFO {
		return false, nil
	}
	if err := unix.Stat(fmt.Sprintf("/proc/%d/fd/1", leader), &its); err != nil {
		return false, fmt.Errorf("stdout of the session's leader: %w", err)
	}
	if own.Dev != its.Dev || own.Ino != its.Ino {
		return false, nil
	}
	stat, err := ReadProcessStat(leader)
	if err != nil {
		return false, fmt.Errorf("the session's leader: %w", err)
	}
	parent, err := akitproc.ReadStat("/proc", stat.Parent)
	if err != nil {
		return false, fmt.Errorf("the parent of the session's leader: %w", err)
	}
	if !strings.HasPrefix(parent.Comm, "sshd") { // sshd-session since OpenSSH 9.8
		return false, nil
	}
	// The leader may have given itself another stdout: exec > >(tee log).
	pipe, err := os.Readlink("/proc/self/fd/1")
	if err != nil {
		return false, fmt.Errorf("stdout: %w", err)
	}
	if !strings.HasPrefix(pipe, "pipe:[") { // a named one
		return false, nil
	}
	read, err := hasReader(leader, stat, pipe)
	return err == nil && !read, err
}

// hasReader reports whether a process younger than the session's leader reads
// the pipe; sshd is older. The time of the start tells the age: pids begin anew
// when they run out. The fds of a process of the session may be closed to us,
// as in >(sudo tee log): then it counts as a reader.
func hasReader(leader int, its ProcessStat, pipe string) (bool, error) {
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return false, fmt.Errorf("listing processes: %w", err)
	}
	for _, p := range procs {
		pid, err := strconv.Atoi(p.Name())
		if err != nil || pid == leader || pid == its.Parent { // or not a process: /proc/meminfo and the like
			continue
		}
		stat, err := ReadProcessStat(pid)
		if akitproc.Gone(err) || err == nil && stat.StartTime < its.StartTime {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("a process: %w", err)
		}
		reads, err := readsPipe(pid, pipe)
		if errors.Is(err, os.ErrPermission) {
			sid, sidErr := unix.Getsid(pid)
			reads, err = sidErr == nil && sid == leader, nil
		}
		if err != nil || reads {
			return reads, err
		}
	}
	return false, nil
}

// readsPipe reports whether pid has the pipe open for reading.
func readsPipe(pid int, pipe string) (bool, error) {
	dir := fmt.Sprintf("/proc/%d/fd/", pid)
	fds, err := os.ReadDir(dir)
	if akitproc.Gone(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("the open files of a process: %w", err)
	}
	for _, fd := range fds {
		to, err := os.Readlink(dir + fd.Name())
		if akitproc.Gone(err) || err == nil && to != pipe {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("an open file of a process: %w", err)
		}
		link, err := os.Lstat(dir + fd.Name())
		if akitproc.Gone(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("an open file of a process: %w", err)
		}
		if link.Mode()&0o400 != 0 { // the mode of the link is that of the open file
			return true, nil
		}
	}
	return false, nil
}

func pollCallerGone(polls []unix.PollFd) (bool, error) {
	for i := range polls {
		polls[i].Revents = 0
		_, err := unixPoll(polls[i:i+1], 0)
		if errors.Is(err, unix.EINTR) {
			// A signal interrupted the zero-timeout poll: no answer this
			// time, the next tick asks again. Asking again at once could
			// spin while signals keep coming.
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("fd %d: %w", polls[i].Fd, err)
		}
		if polls[i].Revents&(unix.POLLERR|unix.POLLHUP) == 0 {
			return false, nil
		}
	}
	return true, nil
}

var errorsCallerGone = callerGoneError("caller gone")

type callerGoneError string

func (e callerGoneError) Error() string { return string(e) }
