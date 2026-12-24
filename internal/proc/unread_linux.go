//go:build linux

package proc

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// unreadLimit is how long a stopped graft waits for a reader of its output.
const unreadLimit = 3 * time.Second

// DiscardUnread points stdout and stderr of a stopped graft to /dev/null, each
// once it has had no room for unreadLimit: a caller may keep a stream open and
// read it no more, as a dead ssh session does. A write that waits for room
// goes on into /dev/null.
func DiscardUnread() {
	for _, f := range []*os.File{os.Stdout, os.Stderr} {
		go func() {
			waitUnread(f)
			if err := discard(f); err != nil {
				fmt.Fprintf(os.Stderr, "graft: discarding unread output: %v\n", err)
			}
		}()
	}
}

// waitUnread returns once nobody has read f for unreadLimit while it had no
// room. A socket says it has room only when three quarters of it are read, so
// what is queued in it counts too.
func waitUnread(f *os.File) {
	held := -1
	for roomy := time.Now(); time.Since(roomy) < unreadLimit; {
		poll := []unix.PollFd{{Fd: int32(f.Fd()), Events: unix.POLLOUT}}
		// Of a stream without a reader the poll says so, and a write fails.
		if n, err := unix.Poll(poll, 100); n > 0 || err != nil && !errors.Is(err, unix.EINTR) {
			time.Sleep(100 * time.Millisecond)
			roomy = time.Now()
		}
		if now := queued(f); now != held {
			held, roomy = now, time.Now()
		}
	}
}

// queued is how much of f waits for its reader, -1 when f does not tell.
func queued(f *os.File) int {
	for _, request := range []uint{unix.TIOCOUTQ, unix.TIOCINQ} { // a socket or a terminal, a pipe
		if n, err := unix.IoctlGetInt(int(f.Fd()), request); err == nil {
			return n
		}
	}
	return -1
}

func discard(f *os.File) error {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("opening %s: %w", os.DevNull, err)
	}
	if err := errors.Join(unix.Dup3(int(null.Fd()), int(f.Fd()), 0), null.Close()); err != nil {
		return fmt.Errorf("%s: %w", os.DevNull, err)
	}
	// For room in a non-blocking stream Go waits itself.
	if err := f.SetWriteDeadline(time.Unix(1, 0)); err != nil && !errors.Is(err, os.ErrNoDeadline) {
		return fmt.Errorf("ending the wait for room: %w", err)
	}
	// The kernel starts a write anew after a signal, and finds the new file.
	// Go sends its threads SIGURG all the time.
	threads, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return fmt.Errorf("listing threads: %w", err)
	}
	for _, thread := range threads {
		tid, err := strconv.Atoi(thread.Name())
		if err == nil {
			err = unix.Tgkill(os.Getpid(), tid, unix.SIGURG)
		}
		if err != nil && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("waking thread %s: %w", thread.Name(), err)
		}
	}
	return nil
}
