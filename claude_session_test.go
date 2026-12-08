package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/proc"
)

// deadClaudeSession says why the process pid, by its CLAUDE_PID, is what a
// dead Claude Code session left behind, "" when its session is alive. That
// is akit's rule (proc.Snapshot.Holder): the process CLAUDE_PID names, of
// the same user, started before it. A machine's agent guardian stops such a
// process with SIGTERM, and graft takes that for a stop: a test's graft run
// under a made-up CLAUDE_PID ends with context canceled whenever the
// guardian's scan finds it running. A process without CLAUDE_PID, or whose
// environment could not be read, is an error: the tests give every process
// one (testClaudePID). Off Linux there is no /proc to read.
func deadClaudeSession(pid int) (string, error) {
	if runtime.GOOS != "linux" {
		return "", nil
	}
	boot, err := akitproc.BootTime("/proc")
	if err != nil {
		return "", fmt.Errorf("reading boot time: %w", err)
	}
	p, err := akitproc.Read("/proc", pid, os.Getuid(), boot)
	if err != nil {
		return "", fmt.Errorf("reading process %d: %w", pid, err)
	}
	if p.Partial != "" {
		return "", fmt.Errorf("process %d not read whole: %s", pid, p.Partial)
	}
	if p.Session == 0 {
		return "", fmt.Errorf("process %d has no CLAUDE_PID", pid)
	}
	s := &akitproc.Snapshot{Now: time.Now(), Procs: map[int]*akitproc.Proc{pid: p}}
	q, err := akitproc.Read("/proc", p.Session, os.Getuid(), boot)
	switch {
	case err == nil:
		s.Procs[q.Pid] = q
	case !akitproc.Gone(err):
		return "", fmt.Errorf("reading the session %d of process %d: %w", p.Session, pid, err)
	}
	switch holder := s.Holder(p); {
	case holder == nil:
		return fmt.Sprintf("CLAUDE_PID=%d names no process of this user", p.Session), nil
	case holder.Start > p.Start:
		return fmt.Sprintf("CLAUDE_PID=%d names a process started after process %d", p.Session, pid), nil
	}
	return "", nil
}

// claudePIDOf is the CLAUDE_PID cmd runs with, "" for none: on Linux from
// its /proc/<pid>/environ, elsewhere from the environment it was given.
// On Linux, wait for the executable mapping before reading the process's
// initial environment: a newly started child can briefly have an empty one.
func waitForProcessExec(cmd *exec.Cmd) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	want, err := filepath.EvalSymlinks(graftBin)
	if err != nil {
		return fmt.Errorf("resolving graft executable: %w", err)
	}
	exe := "/proc/" + strconv.Itoa(cmd.Process.Pid) + "/exe"
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		got, readErr := os.Readlink(exe)
		if readErr == nil && got == want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("process %d did not exec %s: %q, %v", cmd.Process.Pid, want, got, readErr)
		}
		<-ticker.C
	}
}

func claudePIDOf(cmd *exec.Cmd) (string, error) {
	env := cmd.Environ()
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/environ")
		if err != nil {
			return "", fmt.Errorf("reading environ of process %d: %w", cmd.Process.Pid, err)
		}
		env = strings.Split(string(data), "\x00")
	}
	value := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "CLAUDE_PID="); ok {
			value = v
		}
	}
	return value, nil
}

// freePid is a pid no process has: the highest one free below pid_max,
// which the kernel, handing pids out upward, reaches last.
func freePid(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile("/proc/sys/kernel/pid_max")
	if err != nil {
		t.Fatal(err)
	}
	limit, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	for pid := limit - 1; pid > 1; pid-- {
		if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); errors.Is(err, os.ErrNotExist) {
			return pid
		}
	}
	t.Fatal("no free pid below pid_max")
	return 0
}

// TestDeadClaudeSessionTellsAMadeUpSession: a CLAUDE_PID no process has is
// a dead session, the tests' own is alive, and a process without one is an
// error rather than a live session.
func TestDeadClaudeSessionTellsAMadeUpSession(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	var base []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CLAUDE_PID=") {
			base = append(base, kv)
		}
	}
	free := strconv.Itoa(freePid(t))
	for _, c := range []struct {
		name, env string
		dead, err bool
	}{
		{"a pid no process has", "CLAUDE_PID=" + free, true, false},
		{"the tests' session", "CLAUDE_PID=" + testClaudePID, false, false},
		{"no CLAUDE_PID", "", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command("sleep", "30")
			cmd.Env = base
			if c.env != "" {
				cmd.Env = append(cmd.Env, c.env)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				stopTestChild(cmd)
				_ = cmd.Wait()
			})
			// Read once exec laid the environment out.
			if _, err := claudePIDOf(cmd); err != nil {
				t.Fatal(err)
			}
			why, err := deadClaudeSession(cmd.Process.Pid)
			if (why != "") != c.dead || (err != nil) != c.err {
				t.Errorf("dead %q, error %v; want dead %v, error %v", why, err, c.dead, c.err)
			}
		})
	}
}
