package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/pressure"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
)

const rushTicketStamp = "20260101-1000"

type rushFixture struct {
	t                    *testing.T
	project, path, cache string
}

func newRushFixture(t *testing.T, f *fixture) *rushFixture {
	t.Helper()
	// Keep the synthetic ticket out of the release and merge checks.
	f.write(".git/info/exclude", "/docs/tasks/"+rushTicketStamp+"-HIGH-ARCH-proj-123.md\n")
	return rushFixtureFor(t, f, f.work)
}

func newForeignRushFixture(t *testing.T, f *fixture) *rushFixture {
	t.Helper()
	project := filepath.Join(t.TempDir(), "projectA")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	f.run(project, "git", "init", "-q")
	return rushFixtureFor(t, f, project)
}

func rushFixtureFor(t *testing.T, f *fixture, project string) *rushFixture {
	t.Helper()
	base := t.TempDir()
	writeFile(t, filepath.Join(project, "docs", "tasks", rushTicketStamp+"-HIGH-ARCH-proj-123.md"),
		"# PROJ-123\n\nСтатус: в работе\n## Журнал\n")
	state, cache := filepath.Join(base, "state"), filepath.Join(base, "cache")
	f.env = append(f.env, "XDG_STATE_HOME="+state, "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache)
	return &rushFixture{t: t, project: project, path: filepath.Join(state, "akit", "rush"), cache: filepath.Join(cache, "graft")}
}

func (r *rushFixture) on() {
	r.t.Helper()
	if err := pressure.SetRush(r.path, pressure.Rush{Project: r.project, Ticket: "proj-123", TicketStamp: rushTicketStamp, Since: time.Now()}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rushFixture) off() {
	r.t.Helper()
	if err := pressure.ClearRush(r.path); err != nil {
		r.t.Fatal(err)
	}
}

// hold enables quiet mode during rush for the fixture's project.
func (r *rushFixture) hold() {
	r.t.Helper()
	r.on()
	if err := pressure.SetQuiet(r.quietPath(), pressure.QuietNote{Until: time.Now().Add(time.Hour)}); err != nil {
		r.t.Fatal(err)
	}
}

// release turns quiet mode off and leaves rush on.
func (r *rushFixture) release() {
	r.t.Helper()
	if err := os.Remove(r.quietPath()); err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
}

func (r *rushFixture) quietPath() string { return filepath.Join(filepath.Dir(r.path), "quiet-until") }

func newRushRepo(t *testing.T, body string) *fixture {
	t.Helper()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none, reason: 'no version'}\n" + body})
	nameRushProjectB(t, f)
	return f
}

func nameRushProjectB(t *testing.T, f *fixture) {
	t.Helper()
	dir := filepath.Join(f.base, "projectB")
	if err := os.Rename(f.work, dir); err != nil {
		t.Fatal(err)
	}
	f.work = dir
}

type rushCommand struct {
	cmd  *exec.Cmd
	out  *syncBuffer
	done chan struct{}
	err  error
}

func (r *rushFixture) start(f *fixture, args ...string) *rushCommand {
	r.t.Helper()
	cmd, out := f.start(f.work, args...)
	return r.watch(cmd, out)
}

func (r *rushFixture) watch(cmd *exec.Cmd, out *syncBuffer) *rushCommand {
	r.t.Helper()
	run := &rushCommand{cmd: cmd, out: out, done: make(chan struct{})}
	go func() {
		run.err = cmd.Wait()
		close(run.done)
	}()
	r.t.Cleanup(func() {
		r.off()
		r.release()
		select {
		case <-run.done:
		case <-time.After(20 * time.Second):
			r.t.Errorf("process %d still running after rush and quiet off: %s", run.cmd.Process.Pid, run.out.String())
		}
	})
	return run
}

func (c *rushCommand) success(t *testing.T) string {
	t.Helper()
	select {
	case <-c.done:
		if c.err != nil || c.cmd.ProcessState.Pid() != c.cmd.Process.Pid {
			t.Fatalf("process %d: %v\n%s", c.cmd.Process.Pid, c.err, c.out)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("process %d did not finish:\n%s", c.cmd.Process.Pid, c.out)
	}
	return c.out.String()
}

func (r *rushFixture) awaitHeld(pid int, run *rushCommand) {
	r.t.Helper()
	marker := fmt.Sprintf("rush-held.%d", pid)
	for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if run != nil {
			select {
			case <-run.done:
				r.t.Fatalf("process %d finished before quiet-off: %v\n%s", pid, run.err, run.out)
			default:
			}
		}
		// Read only after the diagnostic, which follows writing the marker.
		if run != nil && !strings.Contains(run.out.String(), "quiet mode, waiting") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(r.cache, marker))
		if os.IsNotExist(err) {
			continue
		}
		var row struct {
			PID     int
			Project string
			Ticket  string
		}
		if err != nil {
			r.t.Fatal(err)
		}
		if err := json.Unmarshal(data, &row); err != nil {
			if run == nil {
				continue
			}
			r.t.Fatalf("invalid marker %q: %v", data, err)
		}
		markers, err := lock.LiveData(r.cache, marker)
		if err != nil || len(markers) != 1 || row.PID != pid || row.Project != filepath.Base(r.project) || row.Ticket != "proj-123" {
			r.t.Fatalf("invalid live marker %q: %v, %v", data, markers, err)
		}
		stat, err := proc.ReadProcessStat(pid)
		if err != nil || stat.State == "Z" || stat.State == "X" {
			r.t.Fatalf("held process %d is gone: %v, %v", pid, stat, err)
		}
		return
	}
	if run != nil {
		r.t.Fatalf("process %d did not enter the quiet hold:\n%s", pid, run.out)
	}
	r.t.Fatalf("process %d did not enter the quiet hold", pid)
}

// TestRushForeignHeavyRunsDuringRush: projectA's rush holds no heavy work of
// projectB; it is admitted by the usual rules while rush stays on.
func TestRushForeignHeavyRunsDuringRush(t *testing.T) {
	for _, args := range [][]string{
		{"exec", "--heavy", "--", "touch", "ran.txt"},
		{"gate"},
		{"verify"},
	} {
		t.Run(args[0], func(t *testing.T) {
			t.Parallel()
			f := newRushRepo(t, "gate: [{task: verify}]\ntasks:\n  verify:\n    heavy: true\n    run: [[touch, ran.txt]]\n")
			r := newForeignRushFixture(t, f)
			r.on()
			run := r.start(f, args...)
			out := run.success(t)
			if strings.Contains(out, "rush") {
				t.Errorf("projectB waited during projectA's rush:\n%s", out)
			}
			if _, err := os.Stat(f.path("ran.txt")); err != nil {
				t.Errorf("heavy work did not run: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(r.cache, fmt.Sprintf("rush-held.%d", run.cmd.Process.Pid))); !os.IsNotExist(err) {
				t.Errorf("projectB left a rush-held marker: %v", err)
			}
		})
	}
}

func TestRushAllowsLightAndCachedWork(t *testing.T) {
	t.Run("empty gate", func(t *testing.T) {
		f := newRushRepo(t, "gate: []\n")
		r := newRushFixture(t, f)
		r.hold()
		if out := r.start(f, "gate").success(t); !strings.Contains(out, "gate is empty") {
			t.Fatal(out)
		}
	})
	t.Run("historically light gate", func(t *testing.T) {
		f := newRushRepo(t, "gate: [{task: verify}]\ntasks:\n  verify:\n    heavy: true\n    run: [["+yamlQuote(helperBin)+", ok]]\n")
		r := newRushFixture(t, f)
		journal := filepath.Join(r.cache, "stats.jsonl")
		var rows strings.Builder
		for i := range stats.LightGateRuns {
			memory := 30.0
			row := stats.Record{
				Project: f.work, Kind: stats.KindTask, Task: stats.GateTask,
				Time: time.Now().Add(time.Duration(i+1) * time.Second), Steps: 1, TreeMemMB: &memory,
				Run: fmt.Sprintf("projectB-%d", i),
			}
			if err := json.NewEncoder(&rows).Encode(row); err != nil {
				t.Fatal(err)
			}
		}
		writeFile(t, journal, rows.String())
		r.hold()
		if out := r.start(f, "gate").success(t); !strings.Contains(out, "gate: light") || strings.Contains(out, "quiet mode, waiting") {
			t.Fatal(out)
		}
	})
	t.Run("cached heavy task", func(t *testing.T) {
		f := newRushRepo(t, "tasks:\n  verify:\n    heavy: true\n    cache: tree\n    run: [["+yamlQuote(helperBin)+", ok]]\n")
		r := newRushFixture(t, f)
		r.start(f, "verify").success(t)
		r.hold()
		if out := r.start(f, "verify").success(t); !strings.Contains(out, "skipped (cache") || strings.Contains(out, "quiet mode, waiting") {
			t.Fatal(out)
		}
	})
}

func TestRushReleaseGateDuringRush(t *testing.T) {
	for _, tc := range []struct{ flag, version string }{
		{"--patch", "1.0.1"},
		{"--minor", "1.1.0"},
		{"--major", "2.0.0"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			t.Parallel()
			f, gateRuns := checksFirstRepo(t, "")
			nameRushProjectB(t, f)
			head := f.git("rev-parse", "HEAD")
			rush := newRushFixture(t, f)
			rush.hold()
			run := rush.start(f, "release", tc.flag)
			rush.awaitHeld(run.cmd.Process.Pid, run)
			assertRushLocksFree(t, f.path(".git/graft.lock"), filepath.Join(rush.cache, "load.lock"))
			if n := gateRuns(); n != 0 {
				t.Errorf("release ran its gate during the hold %d times", n)
			}
			if got := f.git("rev-parse", "HEAD"); got != head || strings.TrimSpace(f.read("VERSION")) != "1.0.0" {
				t.Errorf("release changed HEAD or VERSION during the hold, HEAD %s", got)
			}
			rush.release()
			run.success(t)
			if n, got := gateRuns(), strings.TrimSpace(f.read("VERSION")); n != 1 || got != tc.version {
				t.Errorf("release after the hold ran %d gates and wrote version %q, want one gate and %s", n, got, tc.version)
			}
		})
	}
}

func TestRushTagOnlyReleaseContinues(t *testing.T) {
	f, gateRuns := checksFirstRepo(t, "")
	nameRushProjectB(t, f)
	head := f.git("rev-parse", "HEAD")
	rush := newRushFixture(t, f)
	rush.on()
	run := rush.start(f, "release")
	if out := run.success(t); !strings.Contains(out, "tagged ") {
		t.Fatalf("tag-only release under rush:\n%s", out)
	}
	// The tag goes on a gated HEAD: one gate, which the rush does not hold.
	if n, got := gateRuns(), f.git("rev-parse", "HEAD"); n != 1 || got != head {
		t.Errorf("tag-only release ran %d gates and left HEAD at %s, want one gate and %s", n, got, head)
	}
}

func TestRushDeployMovesWaitBeforeGlint(t *testing.T) {
	for _, tc := range []struct {
		action, target, status, transition string
		args                               []string
	}{
		{"sweep", "sub", "Ready for release", "Done", []string{"deploy", "sweep", "sub", "--apply"}},
		{"handover", "test", "In Progress", "Testing", []string{"deploy", "handover", "test", "PROJ-123"}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			t.Parallel()
			d := glintRepo(t)
			nameRushProjectB(t, d.fixture)
			setup := filepath.Join(d.state, "setup-ran")
			projectConfig := strings.Replace(d.read(".graft.yaml"), "version: {mode: file}\n",
				"version: {mode: file}\ntasks:\n  setup: {heavy: true, run: [[touch, "+yamlQuote(setup)+"]]}\n"+
					"worktree:\n  link: [{key: [dependencies.lock], paths: [node_modules], setup: setup}]\n", 1)
			d.write(".graft.yaml", projectConfig)
			d.write("dependencies.lock", "deployed\n")
			d.jira.mu.Lock()
			d.jira.statuses["PROJ-123"] = tc.status
			d.jira.mu.Unlock()
			writeFile(t, filepath.Join(d.state, "found"), "2\n")
			d.mustFixtureCommit("feat: PROJ-123 update projectB")
			d.git("remote", "set-head", "origin", d.git("branch", "--show-current"))
			d.mustGraft("deploy", tc.target)
			d.write("dependencies.lock", "new\n")
			d.mustFixtureCommit("chore: update dependencies")
			writeFile(t, filepath.Join(d.state, "found"), "0\n")
			glintRuns := d.stateFile("glint-runs")

			rush := newRushFixture(t, d.fixture)
			rush.hold()
			run := rush.start(d.fixture, tc.args...)
			rush.awaitHeld(run.cmd.Process.Pid, run)
			assertRushLocksFree(t, d.path(".git/graft-locks/moves-"+tc.target+".lock"), filepath.Join(rush.cache, "load.lock"))
			if _, err := os.Stat(setup); !os.IsNotExist(err) || d.stateFile("glint-runs") != glintRuns {
				t.Errorf("setup or glint ran during the hold: %v", err)
			}

			rush.release()
			out := run.success(t)
			if _, err := os.Stat(setup); err != nil || !strings.Contains(out, "PROJ-123 moved to "+tc.transition) {
				t.Fatalf("setup or transition failed after quiet-off: %v\n%s", err, out)
			}
		})
	}
}

func assertRushLocksFree(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if holders, err := lock.Holders(path); err != nil || len(holders) != 0 {
			t.Errorf("lock %s during rush: %v, %v", path, holders, err)
		}
		if tickets, err := filepath.Glob(path + ".queue.*.lticket"); err != nil || len(tickets) != 0 {
			t.Errorf("tickets for %s during rush: %v, %v", path, tickets, err)
		}
	}
}

func TestRushServiceBuildDuringRush(t *testing.T) {
	for _, entry := range []struct {
		name string
		args []string
	}{
		{"start", []string{"start", "web"}},
		{"restart", []string{"restart", "web"}},
		{"start all", []string{"start"}},
		{"task start", []string{"launch"}},
		{"task restart all", []string{"relaunch"}},
	} {
		t.Run(entry.name, func(t *testing.T) {
			t.Parallel()
			f := newRushRepo(t, `tasks:
  build:
    heavy: true
    run: [[touch, built.txt]]
  prepare:
    run: [[touch, prepared.txt]]
  launch:
    heavy: true
    deps: [prepare]
    lock: {name: launch, mode: write}
    run: [{service: start web}]
  relaunch:
    heavy: true
    deps: [prepare]
    lock: {name: launch, mode: write}
    run: [{service: restart}]
services:
  helper:
    run: `+helperStep("await", "tmp/helper.events", "tmp/helper.stop")+`
    stop: touch tmp/helper.stop
    pidfile: tmp/helper.pid
    log: tmp/helper.log
  web:
    build: build
    lock: web-build
    run: `+helperStep("await", "tmp/web.events", "tmp/web.stop")+`
    stop: touch tmp/web.stop
    pidfile: tmp/web.pid
    log: tmp/web.log
`)
			rush := newRushFixture(t, f)
			t.Cleanup(func() { f.mustGraft("stop") })
			rush.hold()
			run := rush.start(f, entry.args...)
			rush.awaitHeld(run.cmd.Process.Pid, run)

			for _, name := range []string{"service-helper", "service-web", "web-build", "launch"} {
				path := f.path(".git/graft-locks/" + name + ".lock")
				if holders, err := lock.Holders(path); err != nil || len(holders) > 0 {
					t.Errorf("lock %s during the hold: %v, %v", name, holders, err)
				}
				if tickets, err := filepath.Glob(path + ".queue.*.lticket"); err != nil || len(tickets) > 0 {
					t.Errorf("tickets for %s during the hold: %v, %v", name, tickets, err)
				}
			}
			for _, name := range []string{"built.txt", "prepared.txt", "tmp/helper.pid", "tmp/web.pid"} {
				if _, err := os.Stat(f.path(name)); !os.IsNotExist(err) {
					t.Errorf("%s exists during the hold: %v", name, err)
				}
			}

			rush.release()
			log := run.success(t)
			if _, err := os.Stat(f.path("built.txt")); err != nil || !strings.Contains(log, "started web") {
				t.Fatalf("build and start after quiet-off: %v\n%s", err, log)
			}
		})
	}
}

func TestRushLightRootStartedDuringRush(t *testing.T) {
	for _, entry := range []struct {
		name, taskSetting, childArgs string
	}{
		{"exec", "", ", exec, --heavy, --, sh, -c, " + yamlQuote(recordRushRoot)},
		{"gate", "", ", gate"},
		{"exec under task lock", "    lock: {name: wrapper, mode: write}\n", ", exec, --heavy, --, sh, -c, " + yamlQuote(recordRushRoot)},
	} {
		t.Run(entry.name, func(t *testing.T) {
			t.Parallel()
			f := newRushRepo(t, "gate: [[sh, -c, "+yamlQuote(recordRushRoot)+"]]\n"+
				"tasks:\n  wrap:\n"+entry.taskSetting+
				"    run: [[sh, record-child.sh, "+yamlQuote(graftBin)+entry.childArgs+"]]\n")
			f.write("record-child.sh", "echo \"$$\" > child.pid\nexec \"$@\"\n")
			rush := newRushFixture(t, f)
			rush.hold()
			run := rush.start(f, "wrap")
			pid := rushChildPID(t, f)
			rush.awaitHeld(pid, run)
			assertRushLocksFree(t, filepath.Join(rush.cache, "load.lock"), filepath.Join(rush.cache, "load.settle.lock"))
			if _, err := os.Stat(f.path("heavy-ran")); !os.IsNotExist(err) {
				t.Errorf("the child ran during the hold: %v", err)
			}
			rush.release()
			run.success(t)
			if got := f.read("heavy-ran"); !strings.HasPrefix(got, fmt.Sprintf("%d:", pid)) {
				t.Errorf("admitted child's root = %q, want PID %d", got, pid)
			}
		})
	}
}

const recordRushRoot = `printf '%s\n' "$GRAFT_ROOT" > heavy-ran`

func rushChildPID(t *testing.T, f *fixture) int {
	t.Helper()
	path := f.path("child.pid")
	waitFor(t, func() bool {
		data, err := os.ReadFile(path)
		return err == nil && strings.HasSuffix(string(data), "\n")
	})
	pid, err := strconv.Atoi(strings.TrimSpace(f.read("child.pid")))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func TestRushRootLiveOrDead(t *testing.T) {
	t.Run("live root of the rush project", func(t *testing.T) {
		f := newRushRepo(t, "gate: []\n")
		r := newForeignRushFixture(t, f)
		r.on()
		// A light command in projectA qualifies as a root. Its child in
		// projectB inherits that root even though it switches worktrees.
		run := r.start(f, "-C", r.project, "exec", "--", "sh", "-c",
			`cd "$2" && "$1" exec --heavy -- sh -c 'printf "root=%s\n" "$GRAFT_ROOT"'`, "sh", graftBin, f.work)
		got := run.success(t)
		if want := fmt.Sprintf("root=%d:", run.cmd.Process.Pid); !strings.Contains(got, want) {
			t.Fatalf("nested graft did not keep the outer root %s\n%s", want, got)
		}
	})
	t.Run("dead", func(t *testing.T) {
		f := newRushRepo(t, "gate: []\n")
		r := newRushFixture(t, f)
		setsid, err := exec.LookPath("setsid")
		if err != nil {
			t.Fatal(err)
		}
		base := t.TempDir()
		start := filepath.Join(base, "start")
		pidFile, done := filepath.Join(base, "pid"), filepath.Join(base, "done")
		// The shell that belongs to its own session can outlive the graft
		// it inherited GRAFT_ROOT from. It starts graft only after that root
		// exits. The exec keeps the descendant's PID.
		script := `"$1" sh -c '
  echo "$$" > "$1/daemon"
  printf "%s\n" "$GRAFT_ROOT" > "$1/root"
  n=0
  while [ ! -e "$1/start" ]; do
    n=$((n + 1))
    [ "$n" -le 600 ] || exit 2
    sleep .05
  done
  sh -c '"'"'echo "$$" > "$1/pid"; exec "$2" exec --heavy -- "$3" ok'"'"' sh "$1" "$2" "$3"
  echo "$?" > "$1/done"
' sh "$2" "$3" "$4" </dev/null >"$2/output" 2>&1 &`
		root := r.start(f, "exec", "--heavy", "--", "sh", "-c", script, "sh", setsid, base, graftBin, helperBin)
		defer func() {
			r.off()
			r.release()
			writeFile(t, start, "")
			daemon, err := os.ReadFile(filepath.Join(base, "daemon"))
			if err != nil {
				return
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(daemon)))
			if err != nil {
				t.Error(err)
				return
			}
			waitFor(t, func() bool {
				reaped, err := syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
				return reaped == pid || err == syscall.ECHILD
			})
		}()
		root.success(t)
		data, err := os.ReadFile(filepath.Join(base, "root"))
		if err != nil || !strings.HasPrefix(string(data), fmt.Sprintf("%d:", root.cmd.Process.Pid)) {
			t.Fatalf("descendant inherited root %q, %v", data, err)
		}
		r.hold()
		writeFile(t, start, "")
		waitFor(t, func() bool {
			data, err := os.ReadFile(pidFile)
			return err == nil && strings.HasSuffix(string(data), "\n")
		})
		pidText, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(pidText)))
		if err != nil {
			t.Fatal(err)
		}
		r.awaitHeld(pid, nil)
		r.release()
		waitFor(t, func() bool {
			data, err := os.ReadFile(done)
			return err == nil && strings.HasSuffix(string(data), "\n")
		})
		code, err := os.ReadFile(done)
		if err != nil || strings.TrimSpace(string(code)) != "0" {
			out, _ := os.ReadFile(filepath.Join(base, "output"))
			t.Fatalf("descendant exit %q, %v:\n%s", code, err, out)
		}
	})
	t.Run("wrong start time", func(t *testing.T) {
		f := newRushRepo(t, "gate: []\n")
		r := newRushFixture(t, f)
		r.hold()
		pid := os.Getpid()
		stat, err := proc.ReadProcessStat(pid)
		if err != nil {
			t.Fatal(err)
		}
		f.env = append(f.env, fmt.Sprintf("GRAFT_ROOT=%d:%d", pid, stat.StartTime+1))
		run := r.start(f, "exec", "--heavy", "--", helperBin, "ok")
		r.awaitHeld(run.cmd.Process.Pid, run)
		r.release()
		run.success(t)
	})
}

func TestRushGateRefreshesPlan(t *testing.T) {
	f := newRushRepo(t, "gate:\n"+gateStep("ok"))
	r := newRushFixture(t, f)
	r.hold()
	run := r.start(f, "gate")
	r.awaitHeld(run.cmd.Process.Pid, run)
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none, reason: 'no version'}\ngate: []\n")
	r.release()
	if out := run.success(t); !strings.Contains(out, "gate is empty") {
		t.Fatal(out)
	}
}

func TestRushQuietExecOutsideGitUsesLoadQueue(t *testing.T) {
	f := newRushRepo(t, "gate: []\n")
	r := newRushFixture(t, f)
	r.hold()
	f.work = t.TempDir()
	run := r.start(f, "exec", "--heavy", "--local", "--", helperBin, "ok")
	waitFor(t, func() bool { return strings.Contains(run.out.String(), "quiet mode until") })
	r.release()
	if out := run.success(t); strings.Contains(out, "quiet mode, waiting") {
		t.Fatalf("entry outside Git was held by rush:\n%s", out)
	}
}

func TestRushEntryPointsWaitBeforeLocks(t *testing.T) {
	for _, name := range []string{"merge", "deploy", "gate", "task", "task deps", "exec", "exec graft"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRushRepo(t, "gate:\n"+gateStep("ok")+
				"tasks:\n  outer:\n    heavy: true\n    deps: [prepare]\n    lock: {name: outer, mode: write}\n    run: [{task: nested}]\n"+
				"  prepare:\n    run: [[touch, prepared.txt]]\n  nested:\n    heavy: true\n    run: [[touch, ran.txt]]\n"+
				"  with-deps:\n    heavy: true\n    deps: [nested]\n    run: [[touch, prepared.txt]]\n")
			args := []string{"exec", "--heavy", "--", helperBin, "ok"}
			var deployed string
			switch name {
			case "commit":
				f.write("work.txt", "change\n")
				args = []string{"commit", "-m", "feat: projectB"}
			case "amend":
				f.mustPlainCommit("feat: projectB\n\nPROJ-123")
				f.write("work.txt", "change\n")
				args = []string{"amend"}
			case "merge":
				f.mustPlainCommit("chore: base")
				f.git("branch", "-m", "main")
				f.git("switch", "-q", "-c", "feature/PROJ-123")
				f.write("work.txt", "change\n")
				f.mustPlainCommit("feat: projectB")
				f.git("switch", "-q", "main")
				args = []string{"merge", "feature/PROJ-123"}
			case "deploy":
				d := deployRepo(t)
				f = d.fixture
				nameRushProjectB(t, f)
				deployed = filepath.Join(d.state, "test-run")
				args = []string{"deploy", "test"}
			case "gate":
				args = []string{"gate"}
			case "task":
				args = []string{"outer"}
			case "task deps":
				args = []string{"with-deps"}
			case "exec graft":
				args = []string{"exec", "--heavy", "--", graftBin, "outer"}
			}
			rush := newRushFixture(t, f)
			rush.hold()
			repo := f.work
			run := rush.start(f, args...)
			rush.awaitHeld(run.cmd.Process.Pid, run)
			paths := []string{
				filepath.Join(repo, ".git", "graft.lock"),
				filepath.Join(repo, ".git", "graft-locks", "deploy-test.lock"),
				filepath.Join(repo, ".git", "graft-locks", "outer.lock"),
				filepath.Join(rush.cache, "load.lock"),
				filepath.Join(rush.cache, "load.settle.lock"),
			}
			for _, path := range paths {
				if holders, err := lock.Holders(path); err != nil || len(holders) > 0 {
					t.Errorf("pre-entry lock %s: %v, %v", path, holders, err)
				}
				if tickets, err := filepath.Glob(path + ".queue.*.lticket"); err != nil || len(tickets) > 0 {
					t.Errorf("pre-entry tickets for %s: %v, %v", path, tickets, err)
				}
			}
			for _, path := range []string{filepath.Join(repo, "prepared.txt"), filepath.Join(repo, "ran.txt"), deployed} {
				if path != "" {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Errorf("work started during hold: %s, %v", path, err)
					}
				}
			}
			rush.release()
			out := run.success(t)
			if !strings.Contains(out, "`busy --quiet-off` ends it") || strings.Contains(out, "rush-off") {
				t.Errorf("want the quiet-off help alone:\n%s", out)
			}
			if _, err := os.Stat(filepath.Join(rush.cache, fmt.Sprintf("rush-held.%d", run.cmd.Process.Pid))); !os.IsNotExist(err) {
				t.Errorf("marker remains after completion: %v", err)
			}
			if name == "task" || name == "task deps" || name == "exec graft" {
				if _, err := os.Stat(filepath.Join(repo, "ran.txt")); err != nil {
					t.Errorf("heavy step did not run: %v", err)
				}
			}
		})
	}
}

func TestRushNestedHeavyContinuesAfterEntry(t *testing.T) {
	for _, entry := range []string{"heavy-task"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			script := `"$1" await parent-ready child-go && exec "$2" exec --heavy -- sh -c "$3"`
			step := "[sh, -c, " + yamlQuote(script) + ", sh, " + yamlQuote(helperBin) + ", " + yamlQuote(graftBin) + ", " + yamlQuote(recordRushRoot) + "]"
			f := newRushRepo(t, "gate: ["+step+"]\ntasks:\n  heavy-task: {heavy: true, run: ["+step+"]}\n")
			rush := newRushFixture(t, f)
			args := []string{entry}
			if entry == "commit" {
				f.write("change.txt", "a change\n")
				args = append(args, "-m", "feat: projectB")
			}
			run := rush.start(f, args...)
			t.Cleanup(func() { f.write("child-go", "") })
			waitFor(t, func() bool {
				_, err := os.Stat(f.path("parent-ready"))
				return err == nil
			})
			rush.hold()
			f.write("child-go", "")
			if log := run.success(t); strings.Contains(log, "quiet mode, waiting") {
				t.Fatal(log)
			}
			if got := f.read("heavy-ran"); !strings.HasPrefix(got, fmt.Sprintf("%d:", run.cmd.Process.Pid)) {
				t.Fatalf("child inherited root %q, want PID %d", got, run.cmd.Process.Pid)
			}
		})
	}
}
