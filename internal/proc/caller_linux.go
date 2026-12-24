//go:build linux

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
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

// unreadTicks is for how many ticks in a row a pipe has no room before a
// stopped graft reads it itself: longer than the output of a stopped step
// waits for its reader (tasks.unreadOutputWait).
const unreadTicks = 3

// WatchCaller cancels when both output streams have lost their reader, or
// stdout alone when it comes from sshd: of a client that is gone from a shared
// connection (ControlMaster) sshd closes only stdout, and keeps stderr open
// without reading it.
//
// Once the context ends, by a signal say, a full pipe nobody reads does not
// keep graft from its last message and its end: the watcher empties it.
func WatchCaller(parent context.Context, interval time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	var polls, pipes []unix.PollFd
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
		if st.Mode&syscall.S_IFMT == syscall.S_IFIFO {
			pipes = append(pipes, unix.PollFd{Fd: int32(f.Fd()), Events: unix.POLLOUT})
		}
	}
	var callers []unix.PollFd
	ssh, err := stdoutOfSSH()
	// A leader that is gone, or is somebody else's, gave no stdout of ours.
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
		_, _ = fmt.Fprintf(os.Stderr, "graft: caller watcher: %v\n", err)
	}
	switch {
	case ssh:
		callers = polls[:1:1]
	case piped == 2:
		callers = slices.Clone(polls)
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				_, _ = fmt.Fprintf(os.Stderr, "graft: caller watcher: panic in poll: %v\n", r)
			}
		}()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		if len(callers) > 0 {
			watchCallers(ctx, cancel, ticker.C, callers)
		}
		<-ctx.Done()
		if !errors.Is(context.Cause(ctx), errWatchEnd) {
			if err := emptyUnread(ticker.C, pipes); err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "graft: output nobody reads: %v\n", err)
			}
		}
	}()
	return ctx, func() { cancel(errWatchEnd) }
}

// watchCallers cancels once every one of polls has lost its reader.
func watchCallers(ctx context.Context, cancel context.CancelCauseFunc, tick <-chan time.Time, polls []unix.PollFd) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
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
	stat, err := akitproc.ReadStat("/proc", leader)
	if err != nil {
		return false, fmt.Errorf("the session's leader: %w", err)
	}
	parent, err := akitproc.ReadStat("/proc", stat.Ppid)
	if err != nil {
		return false, fmt.Errorf("the parent of the session's leader: %w", err)
	}
	return strings.HasPrefix(parent.Comm, "sshd"), nil // sshd-session since OpenSSH 9.8
}

// emptyUnread reads what is in those of pipes that stay without room for
// unreadTicks, until the process ends.
func emptyUnread(tick <-chan time.Time, pipes []unix.PollFd) error {
	full := make([]int, len(pipes))
	for range tick {
		for i := range pipes {
			n, err := unix.Poll(pipes[i:i+1], 0)
			if err != nil && !errors.Is(err, unix.EINTR) {
				return fmt.Errorf("fd %d: %w", pipes[i].Fd, err)
			}
			if n != 0 {
				full[i] = 0
				continue
			}
			if full[i]++; full[i] < unreadTicks {
				continue
			}
			if err := emptyPipe(int(pipes[i].Fd)); err != nil {
				return err
			}
		}
	}
	return nil
}

// emptyPipe drops what the pipe holds now.
func emptyPipe(fd int) error {
	r, err := unix.Open(fmt.Sprintf("/proc/self/fd/%d", fd), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("fd %d: opening it to read: %w", fd, err)
	}
	defer unix.Close(r)
	buf := make([]byte, 64<<10)
	for {
		n, err := unix.Read(r, buf)
		switch {
		case errors.Is(err, unix.EINTR):
		case errors.Is(err, unix.EAGAIN), err == nil && n == 0:
			return nil
		case err != nil:
			return fmt.Errorf("fd %d: reading it: %w", fd, err)
		}
	}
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

// errWatchEnd is the cause of a watch its own caller ended.
var errWatchEnd = callerGoneError("the watch of the caller ended")

type callerGoneError string

func (e callerGoneError) Error() string { return string(e) }
