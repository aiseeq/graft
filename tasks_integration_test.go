package main

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testutil"
	"golang.org/x/sys/unix"
)

// helperStep is a YAML flow list that runs the helper with args.
func helperStep(args ...string) string {
	parts := []string{yamlQuote(helperBin)}
	for _, a := range args {
		parts = append(parts, yamlQuote(a))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func tasksRepo(t *testing.T, config string, files map[string]string) *fixture {
	t.Helper()
	all := map[string]string{".graft.yaml": "schema: 1\nversion:\n  mode: git-tag\n" + config}
	maps.Copy(all, files)
	return newRepo(t, all)
}

func TestTaskPastLoadRejectsFlagAsReason(t *testing.T) {
	f := tasksRepo(t, `tasks:
  smoke:
    run: [`+helperStep("ok")+`]
`, nil)
	for _, reason := range []string{"--", "--future-option"} {
		out, code := f.graft("", "smoke", "--past-load", reason)
		if code != 2 || !strings.Contains(out, "--past-load REASON") {
			t.Errorf("graft smoke --past-load %s: exit %d, want usage 2\n%s", reason, code, out)
		}
	}
}

func (f *fixture) lines(name string) []string {
	f.t.Helper()
	return strings.Split(strings.TrimSpace(f.read(name)), "\n")
}

func (f *fixture) path(name string) string { return filepath.Join(f.work, name) }

func TestTaskDepsRunOnceInOrder(t *testing.T) {
	f := tasksRepo(t, "", nil)
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  a:
    desc: first
    run: [`+helperStep("append", out, "a")+`]
  b:
    deps: [a]
    run: [`+helperStep("append", out, "b")+`]
  c:
    desc: last
    deps: [a, b]
    run:
      - task: b
      - `+helperStep("append", out, "c")+`
`)
	f.mustGraft("c")
	if got := strings.Join(f.lines("out.txt"), ","); got != "a,b,c" {
		t.Errorf("ran %s, want a,b,c", got)
	}
	help := f.mustGraft("help")
	for _, want := range []string{"graft commit", "Tasks", "a  ", "first", "c  ", "last"} {
		if !strings.Contains(help, want) {
			t.Errorf("help lacks %q:\n%s", want, help)
		}
	}
}

func TestChangeDirectoryFlagRunsTaskInSelectedDirectory(t *testing.T) {
	f := tasksRepo(t, `tasks:
  working-directory:
    run: [`+helperStep("pwd", "task-pwd.txt")+`]
`, nil)
	if out, code := f.exec(f.base, "", graftBin, "-C", f.work, "working-directory"); code != 0 {
		t.Fatalf("task with -C: exit %d\n%s", code, out)
	}
	if got := strings.TrimSpace(f.read("task-pwd.txt")); got != f.work {
		t.Errorf("task working directory = %q, want %q", got, f.work)
	}
}

func TestTaskArguments(t *testing.T) {
	f := tasksRepo(t, "", nil)
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  echo:
    run: [`+helperStep("append", out, "x", "{args}", "y")+`]
  plain:
    run: [`+helperStep("append", out, "plain")+`]
`)
	f.mustGraft("echo", "--", "1", "two words")
	f.mustGraft("run", "echo")
	if got := f.lines("out.txt"); len(got) != 2 || got[0] != "x 1 two words y" || got[1] != "x y" {
		t.Errorf("lines = %q", got)
	}
	if out, code := f.graft("", "echo", "1"); code != 2 || !strings.Contains(out, "after --") {
		t.Errorf("args without --: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "plain", "--", "1"); code != 1 || !strings.Contains(out, "takes no arguments") {
		t.Errorf("args to a task without {args}: exit %d\n%s", code, out)
	}
	// A word that is another task was meant as the task: plain takes none.
	for args, want := range map[string]string{
		"plain echo -- 1": "graft echo -- 1",
		"plain echo 1":    "graft echo -- 1",
		"plain echo":      "graft echo",
		"run plain echo":  "graft echo",
		"echo plain":      "graft echo -- plain",
		"plain other":     "graft plain -- other",
	} {
		if out, code := f.graft("", strings.Fields(args)...); code != 2 || !strings.Contains(out, ": "+want+" (see") {
			t.Errorf("graft %s: exit %d, want the hint %s\n%s", args, code, want, out)
		}
	}
	if out, code := f.graft("", "nosuch"); code != 2 || !strings.Contains(out, "unknown command or task") {
		t.Errorf("unknown task: exit %d\n%s", code, out)
	}
}

func TestTaskShellStepQuotesArguments(t *testing.T) {
	f := tasksRepo(t, `tasks:
  sh:
    run:
      - sh: printf '%s|' {args} > out.txt
`, nil)
	f.mustGraft("sh", "--", "a b", "it's", "$HOME")
	if got := f.read("out.txt"); got != "a b|it's|$HOME|" {
		t.Errorf("out = %q", got)
	}
}

func TestTaskEnvironment(t *testing.T) {
	f := tasksRepo(t, "", map[string]string{".env": "A=1\nB=2\n"})
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  env:
    dotenv: [A]
    env: {C: '${B}-x'}
    run: [`+helperStep("env", out, "A", "B", "C", "GRAFT_COMMIT", "FROM_SHELL")+`]
`)
	f.env = []string{"GRAFT_COMMIT=1", "FROM_SHELL=yes"}
	f.mustGraft("env")
	want := "A=1,B unset,C=2-x,GRAFT_COMMIT unset,FROM_SHELL=yes"
	if got := strings.Join(f.lines("out.txt"), ","); got != want {
		t.Errorf("env = %s, want %s", got, want)
	}
}

func TestTestReportEnvironmentInTaskEnv(t *testing.T) {
	f := tasksRepo(t, "", nil)
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  reportenv:
    tests: playwright
    env: {PLAYWRIGHT_JSON_OUTPUT_FILE: '${GRAFT_TEST_REPORT}'}
    run: [`+helperStep("env", out, "PLAYWRIGHT_JSON_OUTPUT_FILE")+`]
`)
	f.mustGraft("reportenv")
	if got := strings.Split(strings.TrimSpace(f.read("out.txt")), "\n")[0]; !strings.HasPrefix(got, "PLAYWRIGHT_JSON_OUTPUT_FILE=") || !strings.HasSuffix(got, "/report.json") {
		t.Errorf("test report env = %q", got)
	}
}

func TestPreflightFindsMissingTaskEnvBeforeDeps(t *testing.T) {
	f := tasksRepo(t, "", nil)
	marker := f.path("dep-ran")
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  dep:
    run: [`+helperStep("touch", marker)+`]
  reportenv:
    tests: playwright
    deps: [dep]
    env: {PLAYWRIGHT_JSON_OUTPUT_FILE: '${MISSING_REPORT_PATH}'}
    run: [`+helperStep("env", out, "PLAYWRIGHT_JSON_OUTPUT_FILE")+`]
  reportenv-after-dep:
    tests: playwright
    deps: [dep]
    env: {PLAYWRIGHT_JSON_OUTPUT_FILE: '${GRAFT_TEST_REPORT}'}
    run: [`+helperStep("env", out, "PLAYWRIGHT_JSON_OUTPUT_FILE")+`]
`)
	if got, code := f.graft("", "reportenv"); code == 0 || !strings.Contains(got, "nothing was run") {
		t.Errorf("a missing key in task env was not caught in preflight (exit %d):\n%s", code, got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the dependency ran before the preflight failed: %v", err)
	}
	f.mustGraft("reportenv-after-dep")
	if got := strings.Split(strings.TrimSpace(f.read("out.txt")), "\n")[0]; !strings.HasSuffix(got, "/report.json") {
		t.Errorf("test report env after deps = %q", got)
	}
}

func TestTaskKeepGoing(t *testing.T) {
	f := tasksRepo(t, "", nil)
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  all:
    keep_going: true
    run:
      - `+helperStep("fail")+`
      - `+helperStep("append", out, "after")+`
  halt:
    run:
      - `+helperStep("fail")+`
      - `+helperStep("append", out, "never")+`
`)
	res, code := f.graft("", "all")
	if code != 1 || !strings.Contains(res, "1 of 2 steps failed") {
		t.Errorf("keep_going: exit %d\n%s", code, res)
	}
	if _, code := f.graft("", "halt"); code != 1 {
		t.Errorf("halt: exit %d", code)
	}
	if got := strings.Join(f.lines("out.txt"), ","); got != "after" {
		t.Errorf("ran %s", got)
	}
}

func TestGateRunsTaskSteps(t *testing.T) {
	f := tasksRepo(t, "", nil)
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+`gate:
  - task: lint
tasks:
  lint:
    run: [`+helperStep("append", out, "lint")+`]
`)
	f.mustGraft("gate")
	if got := f.read("out.txt"); got != "lint\n" {
		t.Errorf("out = %q", got)
	}
}

func TestTaskLocks(t *testing.T) {
	f := tasksRepo(t, "", nil)
	log := f.path("log.txt")
	release := filepath.Join(f.base, "release")
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  slow:
    lock: write
    run: [`+helperStep("await", log, release)+`]
  outer:
    lock: write
    run: [{task: inner}]
  inner:
    lock: read
    run: [`+helperStep("ok")+`]
  reader:
    lock: read
    run: [{task: writer}]
  writer:
    lock: {name: work-tree, mode: write}
    run: [`+helperStep("ok")+`]
`)
	f.mustGraft("outer")
	if out, code := f.graft("", "reader"); code != 1 || !strings.Contains(out, "held for reading by an outer task") {
		t.Errorf("read to write upgrade: exit %d\n%s", code, out)
	}

	// The first slow holds the lock until release appears; the second
	// waits for it, and only then is release written.
	first, firstOut := f.start(f.work, "slow")
	waitForFile(t, log)
	locks := f.mustGraft("locks")
	if !strings.Contains(locks, "lock work-tree held by graft slow") {
		t.Errorf("locks while slow runs:\n%s", locks)
	}
	second, secondOut := f.start(f.work, "slow")
	waitFor(t, func() bool { return strings.Contains(secondOut.String(), "graft: waiting for the write lock") })
	writeFile(t, release, "")
	for _, run := range []struct {
		cmd *exec.Cmd
		out *testutil.SyncBuffer
	}{{first, firstOut}, {second, secondOut}} {
		if err := run.cmd.Wait(); err != nil {
			t.Fatalf("slow: %v\n%s", err, run.out.String())
		}
	}
	checkNoOverlap(t, f.read("log.txt"))
	for _, name := range []string{"locks", "queue"} {
		if locks := f.mustGraft(name); !strings.Contains(locks, "no locks held") {
			t.Errorf("%s after:\n%s", name, locks)
		}
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", path)
}

// checkNoOverlap parses "start|end pid nanos" lines and fails when two runs
// overlap.
func checkNoOverlap(t *testing.T, log string) {
	t.Helper()
	var open bool
	for line := range strings.SplitSeq(strings.TrimSpace(log), "\n") {
		event, _, _ := strings.Cut(line, " ")
		switch {
		case event == "start" && open:
			t.Fatalf("runs overlap:\n%s", log)
		case event == "start":
			open = true
		case event == "end":
			open = false
		}
	}
}

// shortCache is a user cache whose path leaves room for the socket of a
// test database under it, which that of t.TempDir does not.
func shortCache(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gdb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// socketDSN is the DSN graft gives the tests of a socket database.
func socketDSN(cache, container string) string {
	return "postgres://app:app@/app_test?host=" + url.QueryEscape(filepath.Join(cache, "graft", "testdb", container)) + "&sslmode=disable"
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

func listeningOn(port int) bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func serviceRepo(t *testing.T, mode string, extra string) (*fixture, int) {
	t.Helper()
	return serviceRepoAtPort(t, mode, extra, freePort(t))
}

func serviceRepoAtPort(t *testing.T, mode, extra string, port int) (*fixture, int) {
	t.Helper()
	f := tasksRepo(t, "", map[string]string{".env": fmt.Sprintf("PORT=%d\nSECRET=s\n", port)})
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  build:
    run: [`+helperStep("append", f.path("built.txt"), "built")+`]
services:
  web:
    desc: the web server
    build: build
    run: `+helperStep(mode, "127.0.0.1:${PORT}")+`
    dotenv: [PORT]
    addr: ':${PORT}'
    pidfile: tmp/web.pid
    log: tmp/web.log
`+extra)
	t.Cleanup(func() { f.graft("", "stop") })
	return f, port
}

func TestServiceStartStopRestart(t *testing.T) {
	f, port := serviceRepo(t, "serve", "")
	out := f.mustGraft("start")
	if !strings.Contains(out, "started web") || !listeningOn(port) {
		t.Fatalf("start:\n%s", out)
	}
	if f.read("built.txt") != "built\n" {
		t.Error("build task did not run")
	}
	pid := strings.TrimSpace(f.read("tmp/web.pid"))
	if out := f.mustGraft("start", "web"); !strings.Contains(out, "already running (pid "+pid+")") {
		t.Errorf("second start:\n%s", out)
	}
	status := f.mustGraft("status")
	if !strings.Contains(status, "web: running (pid "+pid+")") || !strings.Contains(status, "listening") {
		t.Errorf("status:\n%s", status)
	}
	if !strings.Contains(f.mustGraft("help"), "the web server") {
		t.Error("help does not list the service")
	}

	f.mustGraft("restart", "web")
	if newPID := strings.TrimSpace(f.read("tmp/web.pid")); newPID == pid || !listeningOn(port) {
		t.Errorf("restart kept pid %s or does not listen", newPID)
	}
	f.mustGraft("stop")
	if _, err := os.Stat(f.path("tmp/web.pid")); !os.IsNotExist(err) || listeningOn(port) {
		t.Errorf("after stop: pid file %v, listening %v", err, listeningOn(port))
	}
	if out := f.mustGraft("stop"); !strings.Contains(out, "web is not running") {
		t.Errorf("second stop:\n%s", out)
	}
	if !strings.Contains(f.read("tmp/web.log"), "listening on 127.0.0.1:"+strconv.Itoa(port)) {
		t.Errorf("log:\n%s", f.read("tmp/web.log"))
	}
}

// A service that runs stays up while its build waits or runs, and when the
// build is refused or fails.
func TestServiceRestartBuildsBeforeStop(t *testing.T) {
	f, port := serviceRepo(t, "serve", "")
	build := func(command string) {
		cfg := f.read(".graft.yaml")
		from := strings.Index(cfg, "  build:\n    run: ")
		to := from + strings.Index(cfg[from:], "services:")
		f.write(".graft.yaml", cfg[:from]+"  build:\n    run: [{sh: "+yamlQuote(command)+"}]\n"+cfg[to:])
	}
	pidOf := func() string { return strings.TrimSpace(f.read("tmp/web.pid")) }
	f.mustGraft("start")
	pid := pidOf()

	build("exit 3")
	if out, code := f.graft("", "restart", "web"); code == 0 || !strings.Contains(out, "web: build: ") || strings.Contains(out, "stopped web") {
		t.Errorf("restart with a failed build: exit %d\n%s", code, out)
	}
	if got := pidOf(); got != pid || !listeningOn(port) {
		t.Fatalf("a failed build took the service down: pid %s, was %s, listening %v", got, pid, listeningOn(port))
	}
	if out, _ := f.graft("", "restart", "web"); !strings.Contains(out, "web still runs on its previous build") || !strings.Contains(out, "graft stop web, then graft start web") {
		t.Errorf("the failed build does not say what runs now and what to do:\n%s", out)
	}

	build("cp tmp/web.pid during; kill -0 $(cat tmp/web.pid) && echo x >> builds")
	f.mustGraft("restart", "web")
	if got := pidOf(); got == pid || !listeningOn(port) {
		t.Errorf("restart kept pid %s or does not listen", got)
	}
	if during, builds := strings.TrimSpace(f.read("during")), f.read("builds"); during != pid || builds != "x\n" {
		t.Errorf("built %q beside pid %s, want once beside %s", builds, during, pid)
	}

	f.mustGraft("stop")
	build("echo x >> builds")
	f.mustGraft("restart", "web")
	if builds := f.read("builds"); builds != "x\nx\n" || !listeningOn(port) {
		t.Errorf("restart of a stopped service: builds %q, listening %v", builds, listeningOn(port))
	}
}

// The restart whose own build makes the task heavy by its history goes on, and
// the next one, refused for that, leaves the service up.
func TestServiceRestartRefusedByHistoryKeepsService(t *testing.T) {
	f, port := serviceRepo(t, "serve", "")
	cfg, state := t.TempDir(), t.TempDir()
	writeUserConfig(t, cfg, "limits: {light: 1ms}\n")
	f.env = append(f.env, "XDG_CACHE_HOME="+filepath.Join(state, "cache"), "XDG_CONFIG_HOME="+cfg, fakeMachine(t, filepath.Join(state, "proc"), 1))
	f.mustGraft("start")
	for range 20 {
		out, code := f.graft("", "restart", "web")
		if !listeningOn(port) {
			t.Fatalf("restart, exit %d, left the service down:\n%s", code, out)
		}
		if code != 0 {
			if !strings.Contains(out, "heavy by its history") {
				t.Errorf("exit %d:\n%s", code, out)
			}
			return
		}
	}
	t.Error("no restart was refused")
}

func TestServiceStartFailures(t *testing.T) {
	reservation, err := testutil.ReserveRefusedTCPAddr()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reservation.Close() })
	f, port := serviceRepoAtPort(t, "fail", "", reservation.Port())
	out, code := f.graft("", "start")
	if code != 1 || !strings.Contains(out, "exited before listening") || !strings.Contains(out, "failing on purpose") {
		t.Errorf("dying service: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(f.path("tmp/web.pid")); !os.IsNotExist(err) {
		t.Errorf("pid file left behind: %v", err)
	}

	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if out, code := f.graft("", "start"); code != 1 || !strings.Contains(out, "already in use by a process graft did not start") {
		t.Errorf("busy address: exit %d\n%s", code, out)
	}
}

func TestServiceStubbornIsKilled(t *testing.T) {
	f, port := serviceRepo(t, "stubborn", "    stop_timeout: 200ms\n")
	f.mustGraft("start")
	out := f.mustGraft("stop")
	if !strings.Contains(out, "did not stop in 200ms, killing it") || listeningOn(port) {
		t.Errorf("stop:\n%s", out)
	}
}

func TestServiceStalePIDFile(t *testing.T) {
	f, _ := serviceRepo(t, "serve", "")
	// A live process with no start record cannot safely be identified.
	f.write("tmp/web.pid", strconv.Itoa(os.Getpid())+"\n")
	if out, code := f.graft("", "status"); code != 1 || !strings.Contains(out, "cannot confirm process "+strconv.Itoa(os.Getpid())+" is web: no start record") {
		t.Fatalf("unconfirmed PID: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(f.path("tmp/web.pid")); err != nil {
		t.Fatalf("unconfirmed PID file removed: %v", err)
	}
	// A matching PID with a different start time proves it was reused.
	f.write("tmp/web.pid.start", fmt.Sprintf("%d 0\n", os.Getpid()))
	out := f.mustGraft("status")
	if strings.Contains(out, "removing stale pid file") || !strings.Contains(out, "web: stopped") {
		t.Errorf("status:\n%s", out)
	}
	if _, err := os.Stat(f.path("tmp/web.pid")); err != nil {
		t.Fatalf("status removed stale pid file: %v", err)
	}
}

func TestServiceStopReportsOrphanedSessionProcess(t *testing.T) {
	f, _ := serviceRepo(t, "serve", "")
	for _, withChild := range []bool{true, false} {
		name := "without session processes"
		if withChild {
			name = "with live session process"
		}
		t.Run(name, func(t *testing.T) {
			if err := os.MkdirAll(f.path("tmp"), 0o700); err != nil {
				t.Fatal(err)
			}
			workerFile := f.path("tmp/worker.pid")
			leader := exec.Command("sh", "-c", `if [ "$1" = child ]; then sleep 60 & echo $! > "$2"; wait; else exec sleep 60; fi`, "sh", map[bool]string{true: "child", false: "alone"}[withChild], workerFile)
			leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := leader.Start(); err != nil {
				t.Fatal(err)
			}
			childPID := 0
			leaderWaited := false
			reapTestOrphanAtCleanup(t, leader, &leaderWaited, &childPID)
			if withChild {
				deadline := time.Now().Add(2 * time.Second)
				for childPID == 0 && time.Now().Before(deadline) {
					data, _ := os.ReadFile(workerFile)
					childPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
					if childPID == 0 {
						time.Sleep(10 * time.Millisecond)
					}
				}
				if childPID == 0 {
					t.Fatal("service session worker did not start")
				}
			}
			if err := os.WriteFile(f.path("tmp/web.pid"), []byte(strconv.Itoa(leader.Process.Pid)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := akitproc.SignalCmd(leader, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			waitErr := leader.Wait()
			leaderWaited = true
			if waitErr != nil {
				if _, ok := waitErr.(*exec.ExitError); !ok {
					t.Fatal(waitErr)
				}
			}
			out, code := f.graft("", "stop", "web")
			pidFileErr := func() error { _, err := os.Stat(f.path("tmp/web.pid")); return err }()
			if withChild {
				if code == 0 || !strings.Contains(out, strconv.Itoa(childPID)) {
					t.Errorf("stop with live process: exit %d, want nonzero and child PID %d:\n%s", code, childPID, out)
				}
				if pidFileErr != nil {
					t.Errorf("stop removed PID file: %v", pidFileErr)
				}
			} else if code != 0 || !os.IsNotExist(pidFileErr) {
				t.Errorf("stop without session processes: exit %d, PID file stat %v:\n%s", code, pidFileErr, out)
			}
		})
	}
}

func reapTestOrphanAtCleanup(t *testing.T, leader *exec.Cmd, leaderWaited *bool, descendantPID *int) {
	t.Helper()
	t.Cleanup(func() {
		if !*leaderWaited {
			stopTestChild(leader)
			_ = leader.Wait()
			*leaderWaited = true
		}
		pid := *descendantPID
		if pid == 0 {
			return
		}
		if testProcessRunning(pid) {
			if err := akitproc.SignalDescendant(pid, syscall.SIGKILL); err != nil && !akitproc.Gone(err) {
				t.Errorf("stop test descendant %d: %v", pid, err)
				return
			}
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var status unix.WaitStatus
			reaped, err := unix.Wait4(pid, &status, unix.WNOHANG, nil)
			if reaped == pid {
				return
			}
			if err != nil {
				t.Errorf("wait for test descendant %d: %v", pid, err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("test descendant %d was not reaped before cleanup deadline", pid)
	})
}

func testProcessRunning(pid int) bool {
	stat, err := akitproc.ReadStat("/proc", pid)
	return err == nil && stat.State != "Z" && stat.State != "X"
}

func TestServiceStopAllContinuesAfterOrphanError(t *testing.T) {
	f := tasksRepo(t, `services:
  a:
    run: `+helperStep("sleep")+`
    pidfile: tmp/a.pid
    log: tmp/a.log
  z:
    run: `+helperStep("sleep")+`
    pidfile: tmp/z.pid
    log: tmp/z.log
`, nil)
	t.Cleanup(func() { f.graft("", "stop") })
	if out, code := f.graft("", "start", "a"); code != 0 {
		t.Fatalf("start service a: exit %d\n%s", code, out)
	}
	aPID, err := strconv.Atoi(strings.TrimSpace(f.read("tmp/a.pid")))
	if err != nil {
		t.Fatalf("read service a PID: %v", err)
	}

	workerFile := f.path("tmp/z-worker.pid")
	leader := exec.Command("sh", "-c", `sleep 60 & echo $! > "$1"; wait`, "sh", workerFile)
	leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	workerPID := 0
	leaderWaited := false
	reapTestOrphanAtCleanup(t, leader, &leaderWaited, &workerPID)
	for deadline := time.Now().Add(2 * time.Second); workerPID == 0 && time.Now().Before(deadline); {
		data, _ := os.ReadFile(workerFile)
		workerPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		if workerPID == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if workerPID == 0 {
		t.Fatal("service z worker did not start")
	}
	if err := os.WriteFile(f.path("tmp/z.pid"), []byte(strconv.Itoa(leader.Process.Pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := akitproc.SignalCmd(leader, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitErr := leader.Wait()
	leaderWaited = true
	if waitErr != nil {
		if _, ok := waitErr.(*exec.ExitError); !ok {
			t.Fatal(waitErr)
		}
	}

	out, code := f.graft("", "stop")
	if code == 0 || !strings.Contains(out, strconv.Itoa(workerPID)) {
		t.Fatalf("stop all services: exit %d, want orphan PID %d:\n%s", code, workerPID, out)
	}
	if _, err := os.Stat(f.path("tmp/a.pid")); !os.IsNotExist(err) {
		t.Errorf("service a PID file remains after stop all: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for testProcessRunning(aPID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if testProcessRunning(aPID) {
		t.Errorf("service a is still running after stop all")
	}
}

func TestTools(t *testing.T) {
	f := tasksRepo(t, `tools:
  linter:
    go_install: example.com/linter/cmd/linter@v1.2.0
    check: `+helperStep("print", "rules: fallback-return")+`
    expect: fallback-return
  old:
    go_install: example.com/old
    check: `+helperStep("print", "old v1.0.0")+`
    expect: v2.0.0
`, nil)
	out, code := f.graft("", "tools")
	if code != 1 || !strings.Contains(out, "linter: ok") || !strings.Contains(out, `does not print "v2.0.0": old v1.0.0`) ||
		!strings.Contains(out, "tools not ready: old") {
		t.Errorf("tools: exit %d\n%s", code, out)
	}

	// A go that installs nothing: the check still fails and graft says PATH
	// finds another copy before the install directory.
	fakeBin, gobin := t.TempDir(), t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in\ninstall) echo \"$GOBIN $*\" >> " + f.path("go.txt") + " ;;\nenv) echo " + gobin + "; echo /nowhere ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = []string{"PATH=" + fakeBin + string(os.PathListSeparator) + binDir + string(os.PathListSeparator) + os.Getenv("PATH")}
	out, code = f.graft("", "tools", "install")
	if code != 1 || !strings.Contains(out, "installed into "+gobin+", but PATH finds "+helperBin+" first") {
		t.Errorf("tools install: exit %d\n%s", code, out)
	}
	// Unpinned, the tool is installed at its latest release.
	if got := f.read("go.txt"); got != gobin+" install example.com/old@latest\n" {
		t.Errorf("go install calls:\n%s", got)
	}

	// tools.bin_dir from the user config, on PATH ahead of the copy in use:
	// graft warns that the install would shadow it.
	userBin, cfgHome := t.TempDir(), t.TempDir()
	writeUserConfig(t, cfgHome, "tools:\n  bin_dir: "+userBin+"\n")
	list := string(os.PathListSeparator)
	f.env = []string{"XDG_CONFIG_HOME=" + cfgHome, "PATH=" + fakeBin + list + userBin + list + binDir + list + os.Getenv("PATH")}
	out, _ = f.graft("", "tools", "install")
	if !strings.Contains(out, "installing into "+userBin+" puts it on PATH ahead of "+helperBin) {
		t.Errorf("no shadowing warning:\n%s", out)
	}
	if got := f.lines("go.txt"); got[len(got)-1] != userBin+" install example.com/old@latest" {
		t.Errorf("GOBIN not set to bin_dir: %q", got)
	}
}

// buildGoTool builds the package example.com/tool/cmd/tool from a throwaway
// git module tagged v1.2.0 into out: go build stamps that tag as the main
// module version, as go install stamps the version it fetched.
func (f *fixture) buildGoTool(out string, tags ...string) {
	f.t.Helper()
	mod := f.t.TempDir()
	if err := os.MkdirAll(filepath.Join(mod, "cmd", "tool"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	writeFile(f.t, filepath.Join(mod, "go.mod"), "module example.com/tool\n\ngo 1.22\n")
	writeFile(f.t, filepath.Join(mod, "cmd", "tool", "main.go"), "package main\n\nfunc main() { println(\"dev\") }\n")
	f.run(mod, "git", "init", "-q")
	f.run(mod, "git", "add", "-A")
	f.run(mod, "git", "commit", "-q", "-m", "tool")
	f.run(mod, "git", "tag", "v1.2.0")
	args := []string{"build", "-o", out}
	if len(tags) > 0 {
		args = append(args, "-tags", strings.Join(tags, ","))
	}
	f.run(mod, "go", append(args, "./cmd/tool")...)
}

// A go_install tool without check and expect is verified by the Go build
// info of the program PATH finds.
func TestToolsBuildInfo(t *testing.T) {
	skipGoToolchainInShort(t)

	f := tasksRepo(t, `tools:
  tool:
    go_install: example.com/tool/cmd/tool@v1.2.0
    tags: [postgres]
  newer:
    go_install: example.com/tool/cmd/tool@v1.3.0
    binary: tool
  foreign:
    go_install: example.com/other/cmd/tool@v1.2.0
    binary: tool
  untagged:
    go_install: example.com/tool/cmd/tool@v1.2.0
    tags: [postgres]
    binary: plain
  script:
    go_install: example.com/script/cmd/script@v1.0.0
  absent:
    go_install: example.com/absent@v1.0.0
`, nil)
	bin := t.TempDir()
	f.buildGoTool(filepath.Join(bin, "tool"), "postgres")
	f.buildGoTool(filepath.Join(bin, "plain"))
	if err := os.WriteFile(filepath.Join(bin, "script"), []byte("#!/bin/sh\necho dev\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	out, code := f.graft("", "tools")
	for _, want := range []string{
		"tool: ok (" + filepath.Join(bin, "tool") + ")",
		"newer: built from example.com/tool/cmd/tool@v1.2.0, pinned v1.3.0",
		"foreign: built from example.com/tool/cmd/tool@v1.2.0, go_install example.com/other/cmd/tool@v1.2.0",
		"untagged: built without tags postgres",
		"script: " + filepath.Join(bin, "script") + " has no Go build info",
		"absent: absent is not on PATH",
		"tools not ready: absent, foreign, newer, script, untagged",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("tools lacks %q: exit %d\n%s", want, code, out)
		}
	}

	// install runs go install as before, then checks the build info again.
	g := tasksRepo(t, `tools:
  tool:
    go_install: example.com/tool/cmd/tool@v1.2.0
    tags: [postgres]
`, nil)
	built := filepath.Join(t.TempDir(), "tool")
	g.buildGoTool(built, "postgres")
	fakeBin, gobin := t.TempDir(), t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in\ninstall) echo \"$*\" >> " + g.path("go.txt") + "; cp " + built + " \"$GOBIN/tool\" ;;\nenv) echo " + gobin + "; echo /nowhere ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	list := string(os.PathListSeparator)
	g.env = []string{"PATH=" + fakeBin + list + gobin + list + os.Getenv("PATH")}
	if out, code := g.graft("", "tools"); code != 1 || !strings.Contains(out, "tool: tool is not on PATH") {
		t.Errorf("before install: exit %d\n%s", code, out)
	}
	if out := g.mustGraft("tools", "install"); !strings.Contains(out, "tool: installed") {
		t.Errorf("install:\n%s", out)
	}
	if got := g.read("go.txt"); got != "install -tags postgres example.com/tool/cmd/tool@v1.2.0\n" {
		t.Errorf("go install calls:\n%s", got)
	}
}

// A tool go install cannot provide (a system package) is checked the same
// way; graft prints how to install it and never runs that command.
func TestToolsManual(t *testing.T) {
	f := tasksRepo(t, `tools:
  shellcheck:
    manual: sudo dnf install ShellCheck
    check: `+helperStep("print", "version: 0.10.0")+`
    expect: 'version: 0.11.0'
`, nil)
	out, code := f.graft("", "tools")
	if code != 1 || !strings.Contains(out, `does not print "version: 0.11.0"`) ||
		!strings.Contains(out, "install it yourself: sudo dnf install ShellCheck") {
		t.Errorf("tools: exit %d\n%s", code, out)
	}

	fakeBin := t.TempDir()
	script := "#!/bin/sh\necho \"$*\" >> " + f.path("go.txt") + "\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = []string{"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")}
	cache := filepath.Join(f.base, "cache")
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache)
	out, code = f.graft("", "tools", "install")
	if code != 1 || !strings.Contains(out, "install it yourself: sudo dnf install ShellCheck") ||
		!strings.Contains(out, "tools not ready: shellcheck") {
		t.Errorf("tools install: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(f.path("go.txt")); !os.IsNotExist(err) {
		t.Errorf("go called for a manual tool: %v", err)
	}
}

func TestTestDBRefusesForeignDSN(t *testing.T) {
	f := tasksRepo(t, "", nil)
	f.write(".graft.yaml", f.read(".graft.yaml")+`test_db:
  image: postgres:18-alpine
  container: graft-never-created
  port: 1
  database: app_test
  user: app
  password: app
tasks:
  test:
    test_db: true
    run: [`+helperStep("ok")+`]
`)
	f.env = []string{"TEST_DB_DSN=postgres://app:app@127.0.0.1:5432/app_prod"}
	out, code := f.graft("", "test")
	if code != 1 || !strings.Contains(out, `TEST_DB_DSN points at database "app_prod", not the test database "app_test"`) {
		t.Errorf("exit %d\n%s", code, out)
	}
}

// testDBContainer names this run's container and removes it at the end. A run
// killed outright leaves its container behind, restarting forever: the next
// run's first step is to remove those.
func testDBContainer(t *testing.T, stem string) string {
	t.Helper()
	out, err := exec.Command("docker", "ps", "-a", "--filter", "name=graft-it-testdb", "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatalf("listing test containers: %v", err)
	}
	dead, err := deadTestDBContainers(strings.Fields(string(out)), proc.Alive)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range dead {
		if out, err := exec.Command("docker", "rm", "-f", "-v", name).CombinedOutput(); err != nil {
			t.Fatalf("removing %s: %v: %s", name, err, out)
		}
	}
	container := fmt.Sprintf("%s-%d", stem, os.Getpid())
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", "-v", container).Run() })
	return container
}

var testDBContainerName = regexp.MustCompile(`^graft-it-testdb(?:-sets|-fresh|-tmpfs|-free|-broken)?-(\d+)$`)

// deadTestDBContainers picks the containers of runs whose process is gone.
func deadTestDBContainers(names []string, alive func(int) (bool, error)) ([]string, error) {
	var dead []string
	for _, name := range names {
		m := testDBContainerName.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		pid, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, fmt.Errorf("container %s: %w", name, err)
		}
		up, err := alive(pid)
		if err != nil {
			return nil, fmt.Errorf("container %s: %w", name, err)
		}
		if !up {
			dead = append(dead, name)
		}
	}
	return dead, nil
}

func TestDeadTestDBContainers(t *testing.T) {
	alive := func(pid int) (bool, error) { return pid == 100, nil }
	names := []string{"graft-it-testdb-100", "graft-it-testdb-200", "graft-it-testdb-sets-200", "graft-it-testdb-fresh-100", "graft-it-testdb-tmpfs-300", "graft-test-pg", "graft-it-testdb-sets-x"}
	got, err := deadTestDBContainers(names, alive)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"graft-it-testdb-200", "graft-it-testdb-sets-200", "graft-it-testdb-tmpfs-300"}
	if !slices.Equal(got, want) {
		t.Errorf("dead = %v, want %v", got, want)
	}
	boom := errors.New("cannot tell")
	if _, err := deadTestDBContainers([]string{"graft-it-testdb-100"}, func(int) (bool, error) { return false, boom }); !errors.Is(err, boom) {
		t.Errorf("err = %v, want the failed check", err)
	}
}

// A container of a dead run goes, one of a live run stays.
func TestTestDBContainerSweep(t *testing.T) {
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead := fmt.Sprintf("graft-it-testdb-sets-%d", gone.Process.Pid)
	live := fmt.Sprintf("graft-it-testdb-tmpfs-%d", os.Getppid())
	for _, name := range []string{dead, live} {
		t.Cleanup(func() { exec.Command("docker", "rm", "-f", "-v", name).Run() })
		if out, err := exec.Command("docker", "create", "--name", name, "postgres:18-alpine").CombinedOutput(); err != nil {
			t.Fatalf("creating %s: %v: %s", name, err, out)
		}
	}
	testDBContainer(t, "graft-it-testdb-fresh")
	out, err := exec.Command("docker", "ps", "-a", "--filter", "name=graft-it-testdb", "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	left := strings.Fields(string(out))
	if slices.Contains(left, dead) || !slices.Contains(left, live) {
		t.Errorf("containers after the sweep: %v, want %s gone and %s kept", left, dead, live)
	}
}

// TestTestDB needs docker and the postgres image; graft test enables it.
func TestTestDB(t *testing.T) {
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	container := testDBContainer(t, "graft-it-testdb")
	f := tasksRepo(t, "", map[string]string{".env": "OTHER=1\nAPP_DSN=old\n"})
	cache := shortCache(t)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache)
	out := f.path("out.txt")
	psql := fmt.Sprintf("[docker, exec, %s, psql, -U, app, -d, app_test, -Atc, %%q]", container)
	f.write(".graft.yaml", f.read(".graft.yaml")+fmt.Sprintf(`test_db:
  image: postgres:18-alpine
  container: %s
  socket: true
  database: app_test
  user: app
  password: app
  dsn_var: APP_DSN
  migrate: %s
tasks:
  test:
    test_db: true
    run: [%s, %s, %s]
`, container, helperStep("append", out, "migrate", "${APP_DSN}"), helperStep("env", out, "APP_DSN"),
		fmt.Sprintf(psql, "show jit"), fmt.Sprintf(psql, "select count(*) from generate_series(1, 5000000)")))
	if got := f.mustGraft("test"); !strings.Contains(got, "\noff\n") {
		t.Errorf("jit is not off by default:\n%s", got)
	}
	// The task's line carries what PostgreSQL in the container cost.
	var task *statsLine
	for _, l := range readStats(t, filepath.Join(cache, "graft", "stats.jsonl")) {
		if l.Kind == "task" && l.Task == "test" {
			task = &l
		}
	}
	if task == nil || task.DBCPUS == nil || *task.DBCPUS <= 0 || task.DBMemMB == nil || *task.DBMemMB <= 0 {
		t.Errorf("the task line has no database usage: %+v", task)
	}
	dsn := socketDSN(cache, container)
	// ${APP_DSN} in migrate is the fresh DSN, not the stale one in .env.
	if got := strings.Join(f.lines("out.txt"), ","); got != "migrate "+dsn+",APP_DSN="+dsn {
		t.Errorf("out = %s", got)
	}
	if env := f.read(".env"); env != "OTHER=1\nAPP_DSN="+dsn+"\n" {
		t.Errorf(".env:\n%s", env)
	}
	// No network: docker adds no veth to the host for the container. And a
	// cluster initialized without syncing, which nothing needs.
	if out, err := exec.Command("docker", "inspect", "--format", "{{.HostConfig.NetworkMode}} {{json .Config.Env}}", container).Output(); err != nil ||
		!strings.HasPrefix(string(out), "none ") || !strings.Contains(string(out), `"POSTGRES_INITDB_ARGS=--no-sync"`) {
		t.Errorf("network mode and env %q: %v", out, err)
	}
	if st := f.mustGraft("testdb", "status"); !strings.Contains(st, container+" is running") {
		t.Errorf("status:\n%s", st)
	}
	f.mustGraft("testdb", "down")
	if st := f.mustGraft("testdb", "status"); !strings.Contains(st, "does not exist") {
		t.Errorf("status after down:\n%s", st)
	}
}

// TestTestDBPerMigrationSet: with test_db.migrations each set of migration
// files gets a source database of its own, so branches and worktrees that
// share the container never see each other's migrations; a source unused for
// a week is dropped with the databases made from it.
func TestTestDBPerMigrationSet(t *testing.T) {
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	container := testDBContainer(t, "graft-it-testdb-sets")
	f := tasksRepo(t, "", map[string]string{"migrations/001_init.up.sql": "create table a();\n"})
	f.env = append(f.env, "XDG_CACHE_HOME="+shortCache(t))
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+fmt.Sprintf(`test_db:
  image: postgres:18-alpine
  container: %s
  socket: true
  database: app_test_source
  user: app
  password: app
  migrations: migrations
  migrate: %s
`, container, helperStep("append", out, "${TEST_DB_DSN}")))
	name := regexp.MustCompile(`/(app_test_[0-9a-f]{8}_source)\?`)
	up := func() string {
		t.Helper()
		f.mustGraft("testdb", "up")
		lines := f.lines("out.txt")
		m := name.FindStringSubmatch(lines[len(lines)-1])
		if m == nil {
			t.Fatalf("migrate got %q", lines[len(lines)-1])
		}
		return m[1]
	}
	psql := func(db, sql string) string {
		t.Helper()
		out, err := exec.Command("docker", "exec", container, "psql", "-U", "app", "-d", db, "-tAc", sql).CombinedOutput()
		if err != nil {
			t.Fatalf("psql %s: %v\n%s", sql, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	branchA := up()
	psql(branchA, "create table only_a()")
	f.write("migrations/002_more.up.sql", "create table b();\n")
	branchB := up()
	if branchB == branchA {
		t.Fatalf("another migration set reuses %s", branchA)
	}
	if got := psql(branchB, "select to_regclass('only_a')"); got != "" {
		t.Errorf("branch B sees branch A's table: %q", got)
	}
	if err := os.Remove(f.path("migrations/002_more.up.sql")); err != nil {
		t.Fatal(err)
	}
	if again := up(); again != branchA || psql(branchA, "select to_regclass('only_a')") != "only_a" {
		t.Errorf("back on branch A: %s", again)
	}

	// Branch B's source, unused for a week, goes with its template.
	stem := strings.TrimSuffix(branchB, "_source")
	psql(branchA, "create database "+stem+"_template")
	psql(branchA, "comment on database "+branchB+" is 'graft used 2020-01-01T00:00:00Z'")
	psql(branchA, "comment on database app_test_source is null")
	up()
	if got := psql(branchA, "select string_agg(datname, ',' order by datname) from pg_database where datname like 'app_test%'"); got != branchA {
		t.Errorf("databases left: %s", got)
	}
}

// TestTestDBMigrateOnFreshClone: without a .env file, ${dsn_var} in migrate
// still resolves to the DSN of the database just brought up.
func TestTestDBMigrateOnFreshClone(t *testing.T) {
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	container := testDBContainer(t, "graft-it-testdb-fresh")
	f := tasksRepo(t, "", nil)
	cache := shortCache(t)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+fmt.Sprintf(`test_db:
  image: postgres:18-alpine
  container: %s
  socket: true
  database: app_test
  user: app
  password: app
  migrate: %s
`, container, helperStep("append", out, "migrate", "--dsn=${TEST_DB_DSN}")))
	f.mustGraft("testdb", "up")
	dsn := socketDSN(cache, container)
	if got := f.read("out.txt"); got != "migrate --dsn="+dsn+"\n" {
		t.Errorf("migrate got %q", got)
	}
	if _, err := os.Stat(f.path(".env")); !os.IsNotExist(err) {
		t.Errorf("testdb up created .env: %v", err)
	}
}

// TestTestDBTmpfs: with tmpfs the data lives in RAM only, and a restarted
// container (an empty cluster again) is migrated by the next testdb up.
func TestTestDBTmpfs(t *testing.T) {
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	container := testDBContainer(t, "graft-it-testdb-tmpfs")
	f := tasksRepo(t, "", nil)
	f.env = append(f.env, "XDG_CACHE_HOME="+shortCache(t))
	base := f.read(".graft.yaml")
	// migrate connects over TCP in the container, which has its loopback
	// without a network, and fails on a table that survived: it proves
	// both readiness and an empty cluster.
	conf := func(tmpfs string) string {
		return base + fmt.Sprintf(`test_db:
  image: postgres:18-alpine
  container: %s
  socket: true
  database: app_test
  user: app
  password: app
%s  migrate: [docker, exec, %s, psql, -h, 127.0.0.1, -U, app, -d, app_test, -v, ON_ERROR_STOP=1, -c, 'create table marker ()']
`, container, tmpfs, container)
	}
	f.write(".graft.yaml", conf("  tmpfs: 256m\n"))
	f.mustGraft("testdb", "up")
	inspect := func(format string) string {
		out, err := exec.Command("docker", "inspect", "--format", format, container).Output()
		if err != nil {
			t.Fatalf("docker inspect: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	// The socket's directory is the only mount besides the tmpfs: no data
	// volume on disk.
	if got := inspect("{{json .HostConfig.Tmpfs}} {{range .Mounts}}{{.Type}}{{end}}"); got != `{"/var/lib/postgresql":"rw,size=256m"} bind` {
		t.Errorf("tmpfs and mounts: %s", got)
	}
	if out, err := exec.Command("docker", "restart", container).CombinedOutput(); err != nil {
		t.Fatalf("docker restart: %v\n%s", err, out)
	}
	f.mustGraft("testdb", "up")
	if out, err := exec.Command("docker", "stop", container).CombinedOutput(); err != nil {
		t.Fatalf("docker stop: %v\n%s", err, out)
	}
	if out := f.mustGraft("testdb", "up"); !strings.Contains(out, "starting "+container) {
		t.Errorf("up after stop:\n%s", out)
	}
	for tmpfs, want := range map[string]string{
		"  tmpfs: 512m\n": "tmpfs (/var/lib/postgresql:rw,size=256m, the config asks for 512m)",
		"":                "tmpfs (/var/lib/postgresql:rw,size=256m, the config asks for none)",
	} {
		f.write(".graft.yaml", conf(tmpfs))
		if out := f.mustGraft("testdb", "status"); !strings.Contains(out, "warning: created with other "+want+"; graft testdb recreate applies the config") {
			t.Errorf("status with tmpfs %q:\n%s", tmpfs, out)
		}
	}
}

// TestGoTestPackagesFromArgs: packages after -- replace the ./... a tests: go
// step names itself, so graft test -- ./cmd/x tests ./cmd/x alone; flags
// after -- keep the step's packages, and so do the values of flags.
func TestGoTestPackagesFromArgs(t *testing.T) {
	f := tasksRepo(t, `tasks:
  test:
    tests: go
    run: ['go test -p 2 -json {args} ./...']
`, nil)
	fakeBin := t.TempDir()
	script := "#!/bin/sh\n[ \"$1\" = env ] && { if [ \"$2\" = -json ]; then printf '{\"GOFLAGS\":\"%s\",\"GOROOT\":\"/fake/goroot\"}\\n' \"$GOFLAGS\"; else printf '%s\\n' \"$GOFLAGS\"; fi; exit 0; }\necho \"$*\" >> " + f.path("go.txt") + "\ncase \"$*\" in *TestGone*) name=TestReal ;; *) name=TestFake ;; esac\nprintf '{\"Action\":\"run\",\"Package\":\"projectA/pkg\",\"Test\":\"%s\"}\\n' \"$name\"\nprintf '{\"Action\":\"pass\",\"Package\":\"projectA/pkg\",\"Test\":\"%s\"}\\n' \"$name\"\nprintf '{\"Action\":\"pass\",\"Package\":\"projectA/pkg\"}\\n'\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = []string{"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")}
	cache := shortCache(t)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache)
	out := f.mustGraft("test", "--", "-run", "./x", "./cmd/worker/")
	if !strings.Contains(out, "graft: the packages after -- replace ./... of the step") {
		t.Errorf("no line on the replaced packages:\n%s", out)
	}
	f.mustGraft("test", "--", "-v", "-coverprofile", "c.out")
	if out, code := f.graft("", "test", "--", "-run", "TestGone"); code == 0 || !strings.Contains(out, "-run names TestGone, which no package ran") {
		t.Errorf("removed test passed or had no reason (exit %d):\n%s", code, out)
	}
	records, _, err := stats.LoadTail(filepath.Join(cache, "graft", "stats.jsonl"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	var missingRunStep *stats.Record
	for i := range records {
		rec := &records[i]
		if rec.Kind == stats.KindStep && strings.Contains(rec.Step, "go test -p 2 -json") && strings.Contains(rec.Reason, "-run names TestGone, which no package ran") {
			missingRunStep = rec
		}
	}
	if missingRunStep == nil || missingRunStep.Exit == 0 {
		t.Fatalf("stats have no failed go test step for the missing name: %+v", missingRunStep)
	}
	want := "test -trimpath -p 2 -json -run ./x ./cmd/worker/,test -trimpath -p 2 -json -v -coverprofile c.out ./...,test -trimpath -p 2 -json -run TestGone ./..."
	if got := strings.Join(f.lines("go.txt"), ","); got != want {
		t.Errorf("go got\n%s\nwant\n%s", got, want)
	}
	f.env = append(f.env, "GOFLAGS=-skip=TestOther")
	if out, code := f.graft("", "test", "--", "-run", "TestGone"); code == 0 || !strings.Contains(out, "-run names TestGone, which no package ran (the step has -skip TestOther)") {
		t.Errorf("a -skip of GOFLAGS passed a missing name or went unnamed (exit %d):\n%s", code, out)
	}
	f.env = append(f.env[:len(f.env)-1], "GOFLAGS=-bench=.")
	if out, code := f.graft("", "test", "--", "-run", "TestGone"); code != 0 {
		t.Errorf("a -bench of GOFLAGS left the -run check on (exit %d):\n%s", code, out)
	}
	// A switch in GOFLAGS is a flag of its own, set to true: the check holds.
	f.env = append(f.env[:len(f.env)-1], "GOFLAGS=-p=1 -modcacherw")
	if out, code := f.graft("", "test", "--", "-run", "TestGone"); code == 0 || !strings.Contains(out, "-run names TestGone, which no package ran") {
		t.Errorf("a switch of GOFLAGS passed a missing name (exit %d):\n%s", code, out)
	}
}

// With the real go: a test -skip takes emits no run event, so asking for it by
// name is no more green than a mistyped name, and the tests left still pass.
func TestGoTestRunCheckWithSkipInStep(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test")
	}
	f := tasksRepo(t, "tasks:\n  test:\n    tests: go\n    run:\n      - go test -json -skip ^TestLocal {args} ./...\n", map[string]string{
		"go.mod":    "module projecta\n\ngo 1.22\n",
		"a_test.go": "package projecta\n\nimport \"testing\"\n\nfunc TestLocalData(t *testing.T) {}\nfunc TestReal(t *testing.T) {}\n",
	})
	f.env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GOFLAGS=", "GOCACHE=" + t.TempDir(), "XDG_CACHE_HOME=" + shortCache(t)}
	for name, words := range map[string][]string{
		"mistyped":      {"-run", "TestNoSuch"},
		"taken by skip": {"-run", "TestLocalData"},
	} {
		if out, code := f.graft("", append([]string{"test", "--"}, words...)...); code == 0 || !strings.Contains(out, "(the step has -skip ^TestLocal)") {
			t.Errorf("%s: went green or did not name the -skip (exit %d):\n%s", name, code, out)
		}
	}
	if out, code := f.graft("", "test", "--", "-run", "TestReal"); code != 0 {
		t.Errorf("a test the -skip leaves failed the check (exit %d):\n%s", code, out)
	}
}

func TestGoTestRunCheckOnlyUsesDirectArgv(t *testing.T) {
	f := tasksRepo(t, "tasks:\n  test:\n    tests: go\n    run:\n      - sh: \"go test -json -run '^TestGone$' ./...\"\n      - sh: go test -json -run TestGone ./...\n      - [sh, script.sh, -run, TestGone, --, go, test, -json, ./...]\n", map[string]string{"script.sh": strings.Join([]string{
		`echo '{"Action":"run","Package":"projectA/pkg","Test":"TestReal"}'`,
		`echo '{"Action":"pass","Package":"projectA/pkg","Test":"TestReal"}'`,
		`echo '{"Action":"pass","Package":"projectA/pkg"}'`,
	}, "\n") + "\n"})
	fakeBin := t.TempDir()
	goScript := strings.Join([]string{
		"#!/bin/sh",
		`echo '{"Action":"run","Package":"projectA/pkg","Test":"TestReal"}'`,
		`echo '{"Action":"pass","Package":"projectA/pkg","Test":"TestReal"}'`,
		`echo '{"Action":"pass","Package":"projectA/pkg"}'`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(goScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cache := shortCache(t)
	f.env = []string{"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"), "XDG_CACHE_HOME=" + cache, "LOCALAPPDATA=" + cache}
	if out, code := f.graft("", "test"); code != 0 || strings.Contains(out, "-run names") {
		t.Fatalf("shell or wrapper step was checked (exit %d):\n%s", code, out)
	}
}

func TestGoTestRunCheckNeedsEventsAndSuccessfulProcess(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		wantWarning bool
	}{
		{"no events", "NoEvents", true},
		{"process failed", "ExitOne", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tasksRepo(t, "tasks:\n  test:\n    tests: go\n    run: ['go test -json {args} ./...']\n", nil)
			fakeBin := t.TempDir()
			goScript := strings.Join([]string{
				"#!/bin/sh",
				`if [ "$1" = env ]; then if [ "$2" = -json ]; then printf '{"GOFLAGS":"%s","GOROOT":"%s"}\n' "$GOFLAGS" "$GOROOT"; else printf '%s\n' "$GOFLAGS"; fi; exit 0; fi`,
				`case "$*" in *NoEvents*) exit 0 ;; esac`,
				`echo '{"Action":"run","Package":"projectA/pkg","Test":"TestReal"}'`,
				`echo '{"Action":"pass","Package":"projectA/pkg","Test":"TestReal"}'`,
				`echo '{"Action":"pass","Package":"projectA/pkg"}'`,
				`case "$*" in *ExitOne*) exit 1 ;; esac`,
			}, "\n") + "\n"
			if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(goScript), 0o755); err != nil {
				t.Fatal(err)
			}
			cache := shortCache(t)
			f.env = []string{"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"), "XDG_CACHE_HOME=" + cache, "LOCALAPPDATA=" + cache}
			out, code := f.graft("", "test", "--", "-run", "TestGone", tc.extra)
			if tc.name == "no events" && code != 0 || tc.name == "process failed" && code == 0 {
				t.Fatalf("unexpected exit %d:\n%s", code, out)
			}
			if strings.Contains(out, "-run names") || strings.Contains(out, "go test printed no -json events") != tc.wantWarning {
				t.Fatalf("unexpected run check message:\n%s", out)
			}
		})
	}
}

// TestGoBuildsTrimPaths: go build, install, run and test in steps and in
// graft exec get -trimpath, so the worktrees of a repository share the build
// cache; go vet and go fix do not, and neither does a command whose words or
// GOFLAGS name -trimpath, =false too.
func TestGoBuildsTrimPaths(t *testing.T) {
	f := tasksRepo(t, `tasks:
  build:
    run: ['go build -o bin/ ./...', 'go vet ./...', 'go fix -diff ./...', 'go test -trimpath=false ./...']
  off:
    env: {GOFLAGS: -trimpath=false}
    run: ['go install ./cmd/x']
  own:
    env: {GOROOT: /own/goroot}
    run: ['go test ./...']
`, nil)
	fakeBin := t.TempDir()
	// go env answers GOFLAGS and GOROOT; the rest log their words and GOROOT.
	script := "#!/bin/sh\nif [ \"$1\" = env ]; then\n  if [ \"$2\" = -json ]; then printf '{\"GOFLAGS\":\"%s\",\"GOROOT\":\"/fake/goroot\"}\\n' \"$GOFLAGS\"; else printf '%s\\n' \"$GOFLAGS\"; fi\n  exit 0\nfi\necho \"$*${GOROOT:+ GOROOT=$GOROOT}\" >> " + f.path("go.txt") + "\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = []string{"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"), "GOROOT="}
	f.mustGraft("build")
	f.mustGraft("off")
	f.mustGraft("exec", "--", "go", "run", "./cmd/x", "-trimpath")
	f.mustGraft("own")
	want := []string{"build -trimpath -o bin/ ./...", "vet ./...", "fix -diff ./...", "test -trimpath=false ./...", "install ./cmd/x", "run -trimpath ./cmd/x -trimpath GOROOT=/fake/goroot", "test -trimpath ./... GOROOT=/own/goroot"}
	if got := f.lines("go.txt"); !slices.Equal(got, want) {
		t.Errorf("go got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestTaskGoFlagsKeepTheUsers: GOFLAGS in a task's env comes after the
// user's, from the environment or else from the go env file, which a GOFLAGS
// of its own would drop; ${GOFLAGS} in the value, which sees the environment
// only, does not lose the go env file's.
func TestTaskGoFlagsKeepTheUsers(t *testing.T) {
	f := tasksRepo(t, `tasks:
  tags:
    env: {GOFLAGS: -tags=special}
    run: [[sh, -c, 'echo "tags $GOFLAGS" >> out']]
  own:
    env: {GOFLAGS: '-tags=own ${GOFLAGS}'}
    run: [[sh, -c, 'echo "own $GOFLAGS" >> out']]
`, nil)
	goenv := filepath.Join(t.TempDir(), "go.env")
	writeFile(t, goenv, "GOFLAGS=-p=2\n")
	f.env = []string{"GOENV=" + goenv, "GOFLAGS=-p=3 -mod=mod"}
	f.mustGraft("tags")
	f.mustGraft("own")
	f.env = []string{"GOENV=" + goenv, "GOFLAGS="}
	f.mustGraft("tags")
	f.mustGraft("own")
	want := []string{"tags -p=3 -mod=mod -tags=special", "own -p=3 -mod=mod -tags=own -p=3 -mod=mod", "tags -p=2 -tags=special", "own -p=2 -tags=own"}
	if got := f.lines("out"); !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
