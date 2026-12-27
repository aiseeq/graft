package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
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
//
// On Linux Start returns once exec has given the child its new memory and
// /proc/<pid>/exe already names the new executable, but the kernel records
// where the new environment lies only later, when it lays out the new stack
// (create_elf_tables): until then environ reads empty. A non-empty environ
// is the whole new one, since its end is set once, after every variable.
// Earlier in exec the kernel refuses the read (EACCES) for some microseconds,
// longer for a process descheduled there.
// So the read waits for that event: environ is non-empty and, when cmd was
// given a CLAUDE_PID, names it. The deadline only bounds a child that never
// gets there.
func claudePIDOf(cmd *exec.Cmd) (string, error) {
	env := cmd.Environ()
	if runtime.GOOS == "linux" {
		var err error
		if env, err = laidOutEnviron(cmd.Process.Pid, slices.ContainsFunc(env, isClaudePID)); err != nil {
			return "", err
		}
	}
	value := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "CLAUDE_PID="); ok {
			value = v
		}
	}
	return value, nil
}

func isClaudePID(kv string) bool { return strings.HasPrefix(kv, "CLAUDE_PID=") }

// laidOutEnviron is the environment of process pid once exec has laid it
// out (claudePIDOf): non-empty and, when withSession, holding CLAUDE_PID.
func laidOutEnviron(pid int, withSession bool) ([]string, error) {
	path := "/proc/" + strconv.Itoa(pid) + "/environ"
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(path)
		if err != nil && (!errors.Is(err, fs.ErrPermission) || time.Now().After(deadline)) {
			return nil, fmt.Errorf("reading environ of process %d: %w", pid, err)
		}
		env := strings.Split(string(data), "\x00")
		if len(data) > 0 && (!withSession || slices.ContainsFunc(env, isClaudePID)) {
			return env, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("process %d: environ not laid out after exec (%d bytes, CLAUDE_PID expected: %v)", pid, len(data), withSession)
		}
		<-ticker.C
	}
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
	t.Parallel()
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
			// Read once exec laid the environment out (claudePIDOf).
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

// TestLaidOutEnvironWaitsForAccess: a process that closed itself to others
// opens to them with exec, and its environment is read after that.
func TestLaidOutEnvironWaitsForAccess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	const closed = `import ctypes, os, sys
ctypes.CDLL(None).prctl(4, 0)
print(flush=True)
sys.stdin.readline()
os.execvp("sleep", ["sleep", "30"])`
	cmd := exec.Command("python3", "-c", closed)
	cmd.Env = append(os.Environ(), "CLAUDE_PID="+testClaudePID)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopTestChild(cmd)
		_ = cmd.Wait()
	})
	if _, err := out.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/environ"); !errors.Is(err, fs.ErrPermission) {
		t.Skipf("a closed process is readable here: %v", err)
	}
	release := time.AfterFunc(50*time.Millisecond, func() { _, _ = in.Write([]byte("\n")) })
	defer release.Stop()
	if got, err := claudePIDOf(cmd); err != nil || got != testClaudePID {
		t.Errorf("CLAUDE_PID = %q, %v; want %s", got, err, testClaudePID)
	}
}
