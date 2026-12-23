package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/proc"
)

func eventually(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s", what, limit)
		}
	}
}

// A session lists and stops its own run whose starter is gone, waiting for
// the machine or running; the run's processes and its place in the queue go
// with it. Another session's run is left alone, its owner named.
func TestCancelOwnOrphanedRun(t *testing.T) {
	// The runs below are adopted by the test, not by the session manager.
	if err := akitproc.BecomeChildSubreaper(); err != nil {
		t.Skip(err)
	}
	for state, load := range map[string]int{"waiting": 30, "running": 1} {
		t.Run(state, func(t *testing.T) {
			f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"})
			dir, cache, cfg := t.TempDir(), t.TempDir(), t.TempDir()
			writeTestPressure(t, cfg)
			own, other := "own-"+filepath.Base(dir), "other-"+filepath.Base(dir)
			f.env = append(f.env, "XDG_CONFIG_HOME="+cfg, "XDG_CACHE_HOME="+cache, fakeMachine(t, t.TempDir(), load))
			env := append([]string(nil), f.env...)
			as := func(session string) { f.env = append(env, "CLAUDE_CODE_SESSION_ID="+session) }

			starter := exec.Command("sh", "-c", `"$1" exec --heavy --local -- sh -c 'sleep 60 & echo $! > "$1/step"; wait' sh "$2" > "$2/log" 2>&1 & echo $! > "$2/pid"`, "sh", graftBin, dir)
			starter.Dir = f.work
			starter.Env = append(append(append([]string{}, testEnv...), env...), "CLAUDE_CODE_SESSION_ID="+own)
			if err := starter.Run(); err != nil {
				t.Fatal(err)
			}
			pid := waitForProcessID(t, filepath.Join(dir, "pid"))
			t.Cleanup(func() {
				_ = akitproc.SignalDescendant(pid, syscall.SIGKILL)
				_, _ = unix.Wait4(pid, nil, 0, nil)
			})
			queue := func() []string {
				tickets, _ := filepath.Glob(filepath.Join(cache, "graft", "load.lock.queue.*.lticket"))
				admitted, _ := filepath.Glob(filepath.Join(cache, "graft", "*.admitted"))
				return append(tickets, admitted...)
			}
			step := 0
			if state == "running" {
				eventually(t, "the step's start", 20*time.Second, func() bool {
					log, _ := os.ReadFile(filepath.Join(dir, "log"))
					t.Logf("%s", log)
					data, _ := os.ReadFile(filepath.Join(dir, "step"))
					step, _ = strconv.Atoi(strings.TrimSpace(string(data)))
					return step != 0
				})
			} else {
				eventually(t, "a place in the queue", 10*time.Second, func() bool { return len(queue()) > 0 })
			}

			as(own)
			listed := regexp.MustCompile(fmt.Sprintf(`(?m)^graft: %d %s \S+ in .*: graft exec --heavy`, pid, state))
			if out := f.mustGraft("cancel"); !listed.MatchString(out) {
				t.Fatalf("the list lacks the %s run %d:\n%s", state, pid, out)
			}
			as(other)
			if out := f.mustGraft("cancel"); strings.Contains(out, strconv.Itoa(pid)+" ") {
				t.Errorf("another session lists the run:\n%s", out)
			}
			if out, code := f.graft("", "cancel", strconv.Itoa(pid)); code == 0 || !strings.Contains(out, "belongs to session "+own) {
				t.Errorf("another session's cancel: exit %d\n%s", code, out)
			}
			f.env = env
			if out, code := f.graft("", "cancel", strconv.Itoa(pid)); code == 0 || !strings.Contains(out, "belongs to session "+own) {
				t.Errorf("a cancel outside a session: exit %d\n%s", code, out)
			}
			if stat, err := proc.ReadProcessStat(pid); err != nil || stat.State == "Z" {
				t.Fatalf("the refused cancel ended the run: %+v, %v", stat, err)
			}

			as(own)
			if out := f.mustGraft("cancel", strconv.Itoa(pid)); !strings.Contains(out, "cancelled "+strconv.Itoa(pid)) {
				t.Errorf("own cancel:\n%s", out)
			}
			if stat, err := proc.ReadProcessStat(pid); err == nil && stat.State != "Z" {
				t.Errorf("the run is still there: %+v", stat)
			}
			if step != 0 && !errors.Is(signalProcessZero(step), syscall.ESRCH) {
				t.Errorf("its step %d is still there", step)
			}
			if left := queue(); len(left) > 0 {
				t.Errorf("its place in the queue is still there: %v", left)
			}
		})
	}
}

func TestCancelRefusesWhatIsNoRun(t *testing.T) {
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"})
	if out, code := f.graft("", "cancel", strconv.Itoa(os.Getpid())); code == 0 || !strings.Contains(out, "not a running command of graft") {
		t.Errorf("cancel of a test binary: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "cancel", "abc"); code != 2 {
		t.Errorf("cancel abc: exit %d, want 2\n%s", code, out)
	}
}

// The command ended, its output found no reader (a dead ssh session holds
// the pipe): SIGTERM still ends graft within seconds.
func TestSignalEndsGraftWithUnreadOutput(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	done := filepath.Join(t.TempDir(), "done")
	cmd := exec.Command(graftBin, "exec", "--", "sh", "-c", `head -c 120000 /dev/zero; echo > "$1"`, "sh", done)
	cmd.Dir, cmd.Env = t.TempDir(), testEnv
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestChild(cmd) })
	w.Close()
	eventually(t, "the command's end", 10*time.Second, func() bool {
		_, statErr := os.Stat(done)
		kids, err := proc.Children(cmd.Process.Pid)
		return statErr == nil && err == nil && len(kids) == 0
	})
	if err := akitproc.SignalCmd(cmd, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var exitErr *exec.ExitError
	if err := waitProcess(t, cmd); !errors.As(err, &exitErr) || exitErr.ExitCode() != 125 {
		t.Errorf("graft exit = %v, want 125", err)
	}
}
