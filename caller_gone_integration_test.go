package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/proc"
)

func callerCommand(t *testing.T, args ...string) (*exec.Cmd, *os.File, *os.File) {
	t.Helper()
	return pipedCommand(t, graftBin, args...)
}

// pipedCommand starts a command with both its outputs in pipes.
func pipedCommand(t *testing.T, name string, args ...string) (*exec.Cmd, *os.File, *os.File) {
	t.Helper()

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(name, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append([]string{}, testEnv...), "GRAFT_TEST_CALLER_GONE_INTERVAL=30ms")
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = stdoutW.Close()
	_ = stderrW.Close()
	t.Cleanup(func() {
		_ = stdoutR.Close()
		_ = stderrR.Close()
		if cmd.Process != nil {
			stopTestChild(cmd)
			_ = cmd.Wait()
		}
	})
	return cmd, stdoutR, stderrR
}

func waitProcess(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(4 * time.Second):
		stopTestChild(cmd)
		t.Fatal("graft did not exit")
		return nil
	}
}

func TestSignalStopsTheCommand(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Run("exec", func(t *testing.T) {
				pidFile := filepath.Join(t.TempDir(), "child.pid")
				cmd, out, errOut := callerCommand(t, "exec", "--", "sh", "-c", `trap 'kill "$child"; wait "$child"; exit 0' TERM; (sh -c 'echo "$$" > "$1"; exec sleep 20' sh "$1") & child=$!; while [ ! -s "$1" ]; do sleep 0.01; done; echo ready; wait "$child"`, "sh", pidFile)
				ready, err := bufio.NewReader(out).ReadString('\n')
				if err != nil || ready != "ready\n" {
					t.Fatalf("command did not start: %q, %v", ready, err)
				}
				time.Sleep(80 * time.Millisecond)
				if err := akitproc.SignalCmd(cmd, sig); err != nil {
					t.Fatal(err)
				}
				waitForEOF(t, out, errOut)
				if err := waitProcess(t, cmd); err == nil {
					t.Fatal("graft exited successfully after cancellation")
				} else if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 125 {
					t.Fatalf("graft exit = %v, want 125", err)
				}
				waitForProcessGone(t, pidFile)
			})
			t.Run("task", func(t *testing.T) {
				pidFile := filepath.Join(t.TempDir(), "child.pid")
				script := `trap 'kill "$child"; wait "$child"; exit 0' TERM; (sh -c 'echo "$$" > "$1"; exec sleep 20' sh ` + yamlQuote(pidFile) + `) & child=$!; while [ ! -s ` + yamlQuote(pidFile) + ` ]; do sleep 0.01; done; echo ready; wait "$child"`
				f := tasksRepo(t, "tasks:\n  wait:\n    run: [{sh: "+yamlQuote(script)+"}]\n", nil)
				cmd, out, errOut := startPiped(t, f.work, f.env, "wait")
				ready, err := bufio.NewReader(out).ReadString('\n')
				if err != nil || ready != "ready\n" {
					t.Fatalf("task step did not start: %q, %v", ready, err)
				}
				if err := akitproc.SignalCmd(cmd, sig); err != nil {
					t.Fatal(err)
				}
				if err := waitProcess(t, cmd); err == nil {
					t.Fatal("graft task exited successfully after cancellation")
				}
				waitForProcessGone(t, pidFile)
				_ = out.Close()
				_ = errOut.Close()
			})
		})
	}
}

func waitForProcessGone(t *testing.T, pidFile string) {
	t.Helper()
	pid := waitForProcessID(t, pidFile)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		err := signalProcessZero(pid)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if err != nil {
			t.Fatalf("check child process %d: %v", pid, err)
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("child process %d is still alive", pid)
		}
	}
}

func waitForProcessID(t *testing.T, pidFile string) int {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		// A shell's redirection creates the file before it writes the pid.
		data, err := os.ReadFile(pidFile)
		if err == nil && len(bytes.TrimSpace(data)) > 0 {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatalf("invalid child pid %q: %v", data, err)
			}
			return pid
		}
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("read child pid: %v", err)
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("child pid file %s was not written", pidFile)
		}
	}
}

func waitForEOF(t *testing.T, files ...*os.File) {
	t.Helper()
	done := make(chan struct{}, len(files))
	for _, file := range files {
		go func(file *os.File) {
			_, _ = io.Copy(io.Discard, file)
			done <- struct{}{}
		}(file)
	}
	for range files {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("output pipe stayed open after graft exited")
		}
	}
}

func TestCallerGoneIntervalRejectsInvalidValue(t *testing.T) {
	t.Setenv("GRAFT_TEST_CALLER_GONE_INTERVAL", "invalid")
	if _, err := proc.CallerGoneInterval(); err == nil || !strings.Contains(err.Error(), `GRAFT_TEST_CALLER_GONE_INTERVAL="invalid"`) {
		t.Fatalf("invalid interval error = %v", err)
	}
}

func TestIgnoredHangupKeepsRunning(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "finished")
	cmd := exec.Command("sh", "-c", "trap '' HUP; exec \"$1\" exec -- sh -c 'sleep 0.15; : > \"$1\"' sh \"$2\"", "sh", graftBin, marker)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append([]string{}, testEnv...), "GRAFT_TEST_CALLER_GONE_INTERVAL=30ms")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if err := akitproc.SignalCmd(cmd, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("graft: %v\n%s", err, output.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("command did not finish: %v", err)
	}
}

func TestCallerGoneStopsTheCommand(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd, out, errOut := callerCommand(t, "exec", "--", "sh", "-c", `trap 'kill "$child"; wait "$child"; exit 0' TERM; (sh -c 'echo "$$" > "$1"; exec sleep 20' sh "$1") & child=$!; while [ ! -s "$1" ]; do sleep 0.01; done; echo ready; wait "$child"`, "sh", pidFile)
	ready, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || ready != "ready\n" {
		t.Fatalf("command did not start: %q, %v", ready, err)
	}
	_ = out.Close()
	_ = errOut.Close()
	if err := waitProcess(t, cmd); err == nil {
		t.Fatal("graft exited successfully after both readers closed")
	}
	waitForProcessGone(t, pidFile)
}

func TestCallerGoneWaitingDoesNotStart(t *testing.T) {
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"})
	procDir, cfgDir := t.TempDir(), t.TempDir()
	writeTestPressure(t, cfgDir)
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgDir, fakeMachine(t, procDir, 30), "GRAFT_TEST_CALLER_GONE_INTERVAL=30ms")
	marker := filepath.Join(t.TempDir(), "started")
	cmd, out, errOut := startPiped(t, f.work, f.env, "exec", "--heavy", "--local", "--", "sh", "-c", ": > \"$1\"; sleep 20", "sh", marker)
	waitForPipeText(t, "runnable", out, errOut)
	_ = out.Close()
	_ = errOut.Close()
	_ = waitProcess(t, cmd)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("queued command started: %v", err)
	}
}

func TestCallerGoneOneChannelKeepsRunning(t *testing.T) {
	cmd, out, errOut := callerCommand(t, "exec", "--", "sh", "-c", "sleep 0.15; printf 'alive\\n'")
	_ = errOut.Close()
	// Read to the end: closing stdout too would make the caller gone,
	// racing the command's own end.
	data, _ := io.ReadAll(out)
	_ = out.Close()
	if err := waitProcess(t, cmd); err != nil || string(data) != "alive\n" {
		t.Fatalf("exit %v, stdout %q", err, data)
	}
}

// sshCommand starts the argv in a session of its own whose parent is called as
// sshd calls the process of a connection.
func sshCommand(t *testing.T, argv ...string) (*exec.Cmd, *os.File, *os.File) {
	t.Helper()
	shell, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	sshd := filepath.Join(t.TempDir(), "sshd-session")
	if err := os.Symlink(shell, sshd); err != nil {
		t.Fatal(err)
	}
	return pipedCommand(t, sshd, append([]string{"-c", `setsid "$@"; exit $?`, "sshd-session"}, argv...)...)
}

// TestCallerGoneOverSSH: of a client gone from a shared connection sshd closes
// stdout alone and reads stderr no more.
func TestCallerGoneOverSSH(t *testing.T) {
	const script = `sh -c 'echo "$$" > "$1"; echo ready; exec sleep 20' sh "$1"`
	for name, argv := range map[string][]string{
		"exec":  {graftBin, "exec", "--", "sh", "-c", script, "sh"},
		"shell": {"sh", "-c", `"$0" exec -- sh -c "$1" sh "$2"; exit $?`, graftBin, script},
	} {
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "child.pid")
			cmd, out, _ := sshCommand(t, append(argv, pidFile)...)
			if ready, err := bufio.NewReader(out).ReadString('\n'); ready != "ready\n" {
				t.Fatalf("the command did not start: %q, %v", ready, err)
			}
			_ = out.Close()
			if err := waitProcess(t, cmd); err == nil {
				t.Error("graft succeeded without its caller")
			}
			waitForProcessGone(t, pidFile)
		})
	}
}

// TestCallerGoneBeforeGraftOverSSH: the client left before the remote shell
// got to graft.
func TestCallerGoneBeforeGraftOverSSH(t *testing.T) {
	left, finished := filepath.Join(t.TempDir(), "left"), filepath.Join(t.TempDir(), "finished")
	cmd, out, _ := sshCommand(t, "sh", "-c", `while [ ! -e "$1" ]; do sleep 0.02; done; "$0" exec -- sh -c 'sleep 20; : > "$1"' sh "$2"`, graftBin, left, finished)
	_ = out.Close()
	if err := os.WriteFile(left, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := waitProcess(t, cmd); err == nil {
		t.Error("graft succeeded without its caller")
	}
	if _, err := os.Stat(finished); err == nil {
		t.Error("the command ran to its end")
	}
}

// TestHeadOverSSHKeepsRunning: behind a pipe of the remote shell a closed
// stdout is not that of sshd.
func TestHeadOverSSHKeepsRunning(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "finished")
	cmd, _, _ := sshCommand(t, "sh", "-c", `{ "$0" exec -- sh -c 'echo first; sleep 0.3; : > "$1"' sh "$1"; echo "$?" > "$1.code"; } | head -1; while [ ! -s "$1.code" ]; do sleep 0.02; done`, graftBin, marker)
	if err := waitProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	code, err := os.ReadFile(marker + ".code")
	if err != nil || string(code) != "0\n" {
		t.Errorf("graft behind head: exit %q, %v", code, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the command did not finish: %v", err)
	}
}

// TestLeaderWithItsOwnStdoutKeepsRunning: the shell of the ssh session gave
// itself another stdout, whose closed end says nothing of the client.
func TestLeaderWithItsOwnStdoutKeepsRunning(t *testing.T) {
	const undumpable = `python3 -c "import ctypes, sys; ctypes.CDLL(None).prctl(4, 0); print(file=sys.stderr, flush=True); sys.stdin.readline()"`
	for name, shell := range map[string]string{
		"in the session":     `exec > >(read -r _)`,
		"in another session": `exec > >(exec setsid sh -c "read -r _")`,
		"closed to others":   `mkfifo "$1.up"; exec > >(exec ` + undumpable + ` 2> "$1.up"); read -r _ < "$1.up"`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			marker := filepath.Join(t.TempDir(), "finished")
			cmd, _, _ := sshCommand(t, "bash", "-c", shell+`; "$0" exec -- sh -c 'echo first; sleep 0.3; : > "$1"' sh "$1"`, graftBin, marker)
			if err := waitProcess(t, cmd); err != nil {
				t.Error(err)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Errorf("the command did not finish: %v", err)
			}
		})
	}
}

// TestSigtermWithUnreadStderr: a full stderr does not keep a stopped graft
// from its end, and what its caller has not read yet stays there.
func TestSigtermWithUnreadStderr(t *testing.T) {
	const script = `echo "$$" > "$1"; exec sleep 20`
	config := "schema: 1\nversion: {mode: none}\ntasks:\n  slow: {run: [[sh, -c, '" + strings.ReplaceAll(script, "$", "$$") + "', sh, \"$PIDFILE\"]]}\n"
	for _, kind := range []string{"pipe", "socket", "nonblocking"} {
		for _, run := range []string{"exec", "exec again", "task", "waiting"} {
			t.Run(kind+"/"+run, func(t *testing.T) {
				t.Parallel()
				pidFile := filepath.Join(t.TempDir(), "child.pid")
				f := newRepo(t, map[string]string{".graft.yaml": strings.Replace(config, "$PIDFILE", pidFile, 1)})
				args, load := []string{"exec", "--", "sh", "-c", script, "sh", pidFile}, 1
				switch run {
				case "task":
					args = []string{"slow"}
				case "waiting":
					args, load = append([]string{"exec", "--heavy", "--local"}, args[1:]...), 30
				}
				cfgDir := t.TempDir()
				writeTestPressure(t, cfgDir)
				if run == "exec again" { // graft has a word on that
					cmd := exec.Command(graftBin, args...)
					cmd.Dir, cmd.Env = f.work, append(append(slices.Clone(testEnv), f.env...), "XDG_CONFIG_HOME="+cfgDir)
					if err := cmd.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { stopTestChild(cmd) })
					waitForProcessID(t, pidFile)
					if err := akitproc.SignalCmd(cmd, syscall.SIGTERM); err != nil {
						t.Fatal(err)
					}
					_ = waitProcess(t, cmd)
					if err := os.Remove(pidFile); err != nil {
						t.Fatal(err)
					}
				}
				reader, writer := streamEnds(t, kind)
				cmd := exec.Command(graftBin, args...)
				cmd.Dir, cmd.Stderr = f.work, writer
				cmd.Env = append(append(slices.Clone(testEnv), f.env...), "XDG_CONFIG_HOME="+cfgDir, fakeMachine(t, t.TempDir(), load), "GRAFT_TEST_CALLER_GONE_INTERVAL=30ms")
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { stopTestChild(cmd) })
				if run == "waiting" {
					for said := ""; !strings.Contains(said, "runnable"); {
						buf := make([]byte, 4096)
						n, err := reader.Read(buf)
						if err != nil {
							t.Fatal(err)
						}
						said += string(buf[:n])
					}
				} else {
					waitForProcessID(t, pidFile)
				}
				fill(t, writer)
				if err := akitproc.SignalCmd(cmd, syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				_ = waitProcess(t, cmd)
				if run == "waiting" {
					if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
						t.Error("the command started")
					}
				} else {
					waitForProcessGone(t, pidFile)
				}
				_ = writer.Close()
				kept, err := io.ReadAll(reader)
				if err != nil || len(kept) < 4096 || strings.Trim(string(kept[len(kept)-4096:]), "x") != "" {
					t.Errorf("the unread output is gone: %d bytes, %v", len(kept), err)
				}
			})
		}
	}
}

func streamEnds(t *testing.T, kind string) (reader, writer *os.File) {
	t.Helper()
	var fds [2]int
	var err error
	if kind == "socket" {
		fds, err = syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	} else {
		err = syscall.Pipe2(fds[:], syscall.O_CLOEXEC)
	}
	if err != nil {
		t.Fatal(err)
	}
	reader, writer = os.NewFile(uintptr(fds[0]), "reader"), os.NewFile(uintptr(fds[1]), "writer")
	if kind == "nonblocking" {
		if err := syscall.SetNonblock(fds[1], true); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	return reader, writer
}

// fill leaves a writer of the stream no room.
func fill(t *testing.T, stream *os.File) {
	t.Helper()
	fd := int(stream.Fd())
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	for size := 4096; size > 0; {
		_, err := syscall.Write(fd, []byte(strings.Repeat("x", size)))
		switch {
		case errors.Is(err, syscall.EAGAIN):
			size /= 2
		case err != nil:
			t.Fatal(err)
		}
	}
	if err := syscall.SetNonblock(fd, flags&unix.O_NONBLOCK != 0); err != nil {
		t.Fatal(err)
	}
}

// TestSlowReaderOfAStoppedGraft: a reader that takes little at a time, for
// longer than a stopped graft waits for one, gets all of the output. A pipe has
// room for moments then, a socket none until most of it is read.
func TestSlowReaderOfAStoppedGraft(t *testing.T) {
	for kind, pause := range map[string]time.Duration{"pipe": 50 * time.Millisecond, "socket": 100 * time.Millisecond} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			out, writer := streamEnds(t, kind)
			cmd := exec.Command(graftBin, "exec", "--", "sh", "-c", `trap 'seq 100000; echo summary; exit 1' INT TERM; echo ready; while :; do sleep 0.05; done`)
			cmd.Dir, cmd.Env, cmd.Stdout = t.TempDir(), testEnv, writer
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			_ = writer.Close()
			t.Cleanup(func() { stopTestChild(cmd) })
			page := make([]byte, 4096)
			if n, err := out.Read(page); err != nil || string(page[:n]) != "ready\n" {
				t.Fatalf("the command did not start: %q, %v", page[:n], err)
			}
			if err := akitproc.SignalCmd(cmd, syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
			for start := time.Now(); time.Since(start) < 6*time.Second; time.Sleep(pause) {
				if _, err := io.ReadFull(out, page); err != nil {
					t.Fatal(err)
				}
			}
			rest, err := io.ReadAll(out)
			if err != nil || !strings.HasSuffix(string(rest), "\n100000\nsummary\n") {
				t.Errorf("the output ends with %q, %v", rest[max(0, len(rest)-40):], err)
			}
			_ = waitProcess(t, cmd)
		})
	}
}

// TestSigtermWithStderrFullFromTheStart: graft waits for room for its first
// message when the signal comes.
func TestSigtermWithStderrFullFromTheStart(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	writeTestPressure(t, cfgDir)
	_, writer := streamEnds(t, "pipe")
	fill(t, writer)
	cmd := exec.Command(graftBin, "exec", "--heavy", "--local", "--", "true")
	cmd.Dir, cmd.Stderr = t.TempDir(), writer
	cmd.Env = append(slices.Clone(testEnv), "XDG_CONFIG_HOME="+cfgDir, fakeMachine(t, t.TempDir(), 30))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestChild(cmd) })
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		threads, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/wchan", cmd.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(threads, func(path string) bool {
			wchan, err := os.ReadFile(path)
			return err == nil && strings.Contains(string(wchan), "pipe_write")
		}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("graft does not wait for room in its stderr")
		}
	}
	if err := akitproc.SignalCmd(cmd, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = waitProcess(t, cmd)
}

func TestCallerGoneHeadWithStderrFile(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "finished")
	stderrPath := filepath.Join(t.TempDir(), "stderr")
	out, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(graftBin, "exec", "--", "sh", "-c", "echo first; sleep 0.15; : > \"$1\"", "sh", marker)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append([]string{}, testEnv...), "GRAFT_TEST_CALLER_GONE_INTERVAL=30ms")
	cmd.Stdout, cmd.Stderr = writer, stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	_ = stderr.Close()
	line, _ := bufio.NewReader(out).ReadString('\n')
	_ = out.Close()
	if line != "first\n" {
		t.Fatalf("first line %q", line)
	}
	if err := waitProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("command did not finish: %v", err)
	}
}

// TestSigtermWhileWaitingDoesNotStart: a cancel that lands at admission
// itself needs no check of graft's: exec.Cmd.Start of a cancelled context
// starts nothing, and a started one StopOnCancel stops.
func TestSigtermWhileWaitingDoesNotStart(t *testing.T) {
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"})
	procDir, cfgDir := t.TempDir(), t.TempDir()
	writeTestPressure(t, cfgDir)
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgDir, fakeMachine(t, procDir, 30), "GRAFT_TEST_CALLER_GONE_INTERVAL=30ms")
	marker := filepath.Join(t.TempDir(), "started")
	cmd, out, errOut := startPiped(t, f.work, f.env, "exec", "--heavy", "--local", "--", "sh", "-c", ": > \"$1\"", "sh", marker)
	waitForPipeText(t, "runnable", out, errOut)
	if err := akitproc.SignalCmd(cmd, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = out.Close()
	_ = errOut.Close()
	_ = waitProcess(t, cmd)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("command unexpectedly started")
	}
}

func TestLocalStepTreeKilledAfterGrace(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "sh", "-c", `trap '' TERM; (sh -c 'echo "$$" > "$1"; exec sleep 20' sh "$1") & wait`, "sh", pidFile)
	proc.StopOnCancel(cmd, 200*time.Millisecond, func(error) {})
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForProcessID(t, pidFile)
	cancel()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if err := <-done; err == nil {
		t.Fatal("cancelled step returned successfully")
	}
	waitForProcessGone(t, pidFile)
}

func TestDeployKeepsTodaysSignals(t *testing.T) {
	t.Setenv(loadgate.EnvPriority, "")
	got := signalSet([]string{"deploy", "prod"})
	if len(got) != 1 || got[0] != os.Interrupt {
		t.Fatalf("deploy signals = %v", got)
	}
	t.Setenv(loadgate.EnvPriority, "task")
	got = signalSet([]string{"exec", "--", "true"})
	if len(got) != 1 || got[0] != os.Interrupt || callerGoneWatch([]string{"exec"}) {
		t.Fatalf("priority signals/watch = %v/%v", got, callerGoneWatch([]string{"exec"}))
	}
	if callerGoneWatch([]string{"build"}) {
		t.Fatal("priority task enabled caller watcher")
	}
}

func startPiped(t *testing.T, dir string, env []string, args ...string) (*exec.Cmd, *os.File, *os.File) {
	t.Helper()
	r1, w1, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	r2, w2, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command(graftBin, args...)
	cmd.Dir = dir
	cmd.Env = append(append([]string{}, testEnv...), env...)
	cmd.Stdout = w1
	cmd.Stderr = w2
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	_ = w1.Close()
	_ = w2.Close()
	t.Cleanup(func() {
		_ = r1.Close()
		_ = r2.Close()
		if cmd.Process != nil {
			stopTestChild(cmd)
			_ = cmd.Wait()
		}
	})
	return cmd, r1, r2
}

func waitForPipeText(t *testing.T, text string, files ...*os.File) {
	t.Helper()
	lines := make(chan string, len(files)*8)
	for _, file := range files {
		go func(file *os.File) {
			scanner := bufio.NewScanner(file)
			for scanner.Scan() {
				lines <- scanner.Text()
			}
		}(file)
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	var seen []string
	for {
		select {
		case line := <-lines:
			seen = append(seen, line)
			if strings.Contains(line, text) {
				return
			}
		case <-timer.C:
			t.Fatalf("did not see %q while waiting for queue admission; output: %s", text, strings.Join(seen, "\n"))
		}
	}
}
