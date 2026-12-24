//go:build linux

package proc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
)

// Detach makes cmd start in its own session, so it outlives graft and a
// Ctrl-C in graft's terminal does not reach it.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// StopOnCancel makes cmd end in order when its context does, in place of
// SIGKILL: its first signal, grace, SIGTERM, a short grace, SIGKILL with the
// processes it started (a child it did not stop would run on with the
// work). A command under a reaper (Reap, called before) gets that from the
// reaper, with its whole session; another one gets the signals alone. What
// fails goes to warn. Wait returns soon after the command's end.
func StopOnCancel(cmd *exec.Cmd, grace time.Duration, warn func(error)) {
	last := min(grace, termGrace)
	reaped := len(cmd.Args) > 0 && cmd.Args[0] == reapArg0
	if reaped {
		cmd.Env = append(cmd.Env, stepGraceEnv+"="+grace.String())
	}
	request := func(sig syscall.Signal) error {
		result, err := akitproc.SignalCmdWithResult(cmd, sig)
		if result.Degraded || errors.Is(err, akitproc.ErrPidfdUnavailable) {
			warn(fmt.Errorf("command %d was signaled directly because pidfd_open is unavailable", cmd.Process.Pid))
		}
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			warn(err)
		}
		return err
	}
	cmd.Cancel = func() error {
		ended := reaperEnded(cmd)
		err := request(firstSignal(cmd.Process.Pid))
		wait := grace
		switch {
		case errors.Is(err, os.ErrProcessDone):
			return err
		case reaped:
			wait += last + orphanKill + reaperSettle
		case !waitEnd(cmd, grace):
			_ = request(syscall.SIGTERM) //nolint:ignored-error // The bounded wait follows with a tree kill if the process remains.
			wait = last
		}
		if !waitEnd(cmd, wait) {
			killTree(cmd, warn)
		}
		if ended && err == nil {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = killSettle
}

// reaperSettle is what a reaper needs beyond the graces to end itself.
const reaperSettle = 2 * time.Second

// waitEnd waits up to d for the Wait of cmd to see its end.
func waitEnd(cmd *exec.Cmd, d time.Duration) bool {
	for deadline := time.Now().Add(d); ; time.Sleep(5 * time.Millisecond) { //nolint:sleep-without-context // exec.Cmd.Cancel has no context; this bounded poll runs inside its cancellation callback.
		if errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
	}
}

var stopChild = akitproc.StopChild
var stopCmd = akitproc.StopCmd

// killTree kills cmd with the processes it started.
func killTree(cmd *exec.Cmd, warn func(error)) {
	result, err := stopChild(cmd.Process.Pid, 0, func() error {
		return akitproc.SignalCmd(cmd, syscall.SIGKILL)
	})
	// StopChild cannot hold the command (no pidfd here, or no Linux): akit
	// stops it through its exec.Cmd instead.
	// It runs while Wait may: cmd.ProcessState is not to be read here, and
	// StopCmd answers os.ErrProcessDone for a command already reaped.
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, akitproc.ErrPidfdUnavailable) {
		result, err = stopCmd(cmd, 0, syscall.SIGKILL)
	}
	if result.Degraded {
		warn(fmt.Errorf("command %d was stopped directly because pidfd_open is unavailable", cmd.Process.Pid))
	}
	if err != nil && !akitproc.Gone(err) && !errors.Is(err, os.ErrProcessDone) {
		warn(err)
	}
}

// killSettle is how long Wait waits for output the ended command left open.
const killSettle = 5 * time.Second

// ConnRefused reports whether a dial failed because nothing listens.
func ConnRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}
