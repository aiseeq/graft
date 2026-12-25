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
		t.Fatal(err)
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
			if out := f.mustGraft("cancel", strconv.Itoa(pid)); !strings.Contains(out, "ended "+strconv.Itoa(pid)) {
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

// A run that does its work to the end after the signal is not called
// cancelled.
func TestCancelOfARunThatFinishes(t *testing.T) {
	t.Parallel()
	f, dir := newRepo(t, map[string]string{"f": ""}), t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+t.TempDir(), "STATE="+dir, "CLAUDE_CODE_SESSION_ID=own-"+filepath.Base(dir))
	run := exec.Command(graftBin, "exec", "--", "sh", "-c", `trap 'echo > "$STATE/done"; exit 0' INT TERM
echo > "$STATE/started"
while :; do sleep 0.05; done`)
	run.Dir, run.Env = f.work, append(append([]string{}, testEnv...), f.env...)
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestChild(run) })
	eventually(t, "the step's start", 20*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(dir, "started"))
		return err == nil
	})
	out := f.mustGraft("cancel", strconv.Itoa(run.Process.Pid))
	if _, err := os.Stat(filepath.Join(dir, "done")); err != nil {
		t.Fatalf("the step did not finish: %v", err)
	}
	if !strings.Contains(out, "ended "+strconv.Itoa(run.Process.Pid)) || strings.Contains(out, "cancelled") {
		t.Errorf("cancel of a run that finished:\n%s", out)
	}
}

// A run inside a live deploy, one whose starter is gone and one that dropped
// the deploy's mark too, and a run the deploy itself is inside are listed with the reason and not stopped: the
// deploy would break off halfway. Once the deploy ended, what it left is an
// ordinary run.
func TestCancelLeavesDeployAlone(t *testing.T) {
	t.Parallel()
	// The orphan below is adopted by the test, not by the session manager.
	if err := akitproc.BecomeChildSubreaper(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
envs:
  local: {}
deploy:
  remote: origin
  targets:
    box:
      env: local
      run: [sh, deploy.sh]
`,
		"deploy.sh": `setsid -f sh -c '"$1" exec -- sleep 60 >/dev/null 2>&1 & echo $! > "$2/orphan"; exit' sh "$GRAFT_UNDER_TEST" "$STATE"
"$GRAFT_UNDER_TEST" exec -- sh -c 'echo > "$STATE/started"; while [ ! -e "$STATE/go" ]; do sleep 0.05; done' &
child=$!
env -u GRAFT_DEPLOY_ACTIVE "$GRAFT_UNDER_TEST" exec -- sh -c 'echo > "$STATE/unmarked-started"; while [ ! -e "$STATE/go" ]; do sleep 0.05; done' &
unmarked=$!
echo $child > "$STATE/child"
echo $unmarked > "$STATE/unmarked"
wait $child && wait $unmarked && echo > "$STATE/deployed"
`,
	}, "origin")
	f.mustPlainCommit("feat: base")
	f.git("push", "-u", "origin", "HEAD")
	f.env = append(f.env, "XDG_CACHE_HOME="+t.TempDir(), "GRAFT_UNDER_TEST="+graftBin, "STATE="+dir, "CLAUDE_CODE_SESSION_ID=own-"+filepath.Base(dir))

	log, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	outer := exec.Command(graftBin, "exec", "--", graftBin, "deploy", "box")
	outer.Dir, outer.Env = f.work, append(append([]string{}, testEnv...), f.env...)
	outer.Stdout, outer.Stderr = log, log
	if err := outer.Start(); err != nil {
		t.Fatal(err)
	}
	ended := false
	t.Cleanup(func() {
		if !ended {
			stopTestChild(outer)
		}
	})
	eventually(t, "the deploy's script", 30*time.Second, func() bool {
		started, _ := filepath.Glob(filepath.Join(dir, "*started"))
		return len(started) == 2
	})
	orphan, child := waitForProcessID(t, filepath.Join(dir, "orphan")), waitForProcessID(t, filepath.Join(dir, "child"))
	t.Cleanup(func() { _ = akitproc.SignalDescendant(orphan, syscall.SIGKILL) })
	unmarked := waitForProcessID(t, filepath.Join(dir, "unmarked"))

	list := f.mustGraft("cancel")
	deploys := regexp.MustCompile(`(?m)^graft: (\d+) running .*: graft deploy box; not to be cancelled: it is a deploy$`).FindStringSubmatch(list)
	if deploys == nil {
		t.Fatalf("the list lacks the deploy:\n%s", list)
	}
	inside := "it runs inside the deploy of " + f.work + " to box"
	for pid, why := range map[string]string{
		deploys[1]:                      "it is a deploy",
		strconv.Itoa(child):             inside,
		strconv.Itoa(orphan):            inside,
		strconv.Itoa(unmarked):          "it runs inside the deploy " + deploys[1],
		strconv.Itoa(outer.Process.Pid): "the deploy " + deploys[1] + " runs inside it",
	} {
		if !regexp.MustCompile(`(?m)^graft: ` + pid + ` running .*; not to be cancelled: ` + regexp.QuoteMeta(why) + `$`).MatchString(list) {
			t.Errorf("the list lacks %s with %q:\n%s", pid, why, list)
		}
		if out, code := f.graft("", "cancel", pid); code == 0 || !strings.Contains(out, pid+" not cancelled: "+why) {
			t.Errorf("cancel %s: exit %d, want %q\n%s", pid, code, why, out)
		}
	}
	writeFile(t, filepath.Join(dir, "go"), "")
	err = waitProcess(t, outer)
	ended = true
	out, _ := os.ReadFile(log.Name())
	if err != nil {
		t.Errorf("the deploy ended with %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "deployed")); err != nil {
		t.Errorf("the deploy broke off: %v\n%s", err, out)
	}

	if out := f.mustGraft("cancel", strconv.Itoa(orphan)); !strings.Contains(out, "ended "+strconv.Itoa(orphan)) {
		t.Errorf("cancel of what the ended deploy left:\n%s", out)
	}
}

func TestCancelRefusesWhatIsNoRun(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Full before the command starts, as the kernel gives a user with many pipes
	// small ones and what a command may write ahead of the reader varies.
	fillPipe(t, w)
	done := filepath.Join(t.TempDir(), "done")
	cmd := exec.Command(graftBin, "exec", "--", "sh", "-c", `echo unread; echo > "$1"`, "sh", done)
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

// fillPipe writes to w until it takes no more.
func fillPipe(t *testing.T, w *os.File) {
	t.Helper()
	if err := w.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{4096, 1} {
		var err error
		for err == nil {
			_, err = w.Write(make([]byte, size))
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal(err)
		}
	}
	if err := w.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
}
