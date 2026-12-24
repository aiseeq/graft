package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/gofrs/flock"
)

// TestWaitLimitsNeverFailARun exercises each wait through the built graft
// binary. TestInstallWaitsForDeploy covers the install wait's basic behavior;
// this case also holds it past the configured lock timeout. GATE_SCENARIOS
// keeps it out of the commit gate; test-race, which install requires, runs it,
// so no graft that fails a run on a spent wait gets installed.
//
// Most of its time is graft's own fixed waits (a guard held for a second, the
// pause before a busy reader is asked again), so the cases run side by side,
// each in its own repository. Two do not: the service's port is free only
// until another case listens, and the install case sets the environment.
func TestWaitLimitsNeverFailARun(t *testing.T) {
	t.Run("commit waits for repository lock", testWaitGuardCommitLock)
	t.Run("heavy task waits for load lock", testWaitGuardLoadLock)
	t.Run("commit waits for a release waiting for the load lock", testWaitGuardQueuedCommitLock)
	t.Run("deploy waits past load budget", testWaitGuardDeployLoad)
	t.Run("deploy completes when its budget lock times out", testWaitGuardBudgetLock)
	t.Run("deploy waits for a busy fingerprint reader after its deps", testWaitGuardFingerprint)
	t.Run("merge after task finishes past timeout", testWaitGuardMergeAfter)
	t.Run("service becomes ready past start timeout", testWaitGuardService)
	t.Run("install waits past deploy lock timeout", testWaitGuardInstall)
}

func waitGuardHoldLock(t *testing.T, path string) func() {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ready, release := filepath.Join(dir, "held"), filepath.Join(dir, "release")
	cmd := exec.Command("flock", path, "sh", "-c", `touch "$1"; n=0; while [ ! -e "$2" ] && [ $n -lt 6000 ]; do n=$((n+1)); sleep 0.01; done`, "sh", ready, release)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600) // ends the shell flock started
		stopTestChild(cmd)
	})
	waitFor(t, func() bool { return fileExists(ready) })
	return func() {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("lock holder: %v", err)
		}
	}
}

// awaitSaid waits until the graft says want: a line it prints only past the
// limit under test. A graft that ended before saying it failed the guard.
func awaitSaid(t *testing.T, g *runningGraft, want string) {
	t.Helper()
	waitFor(t, func() bool {
		if strings.Contains(g.out.String(), want) {
			return true
		}
		select {
		case err := <-g.done:
			t.Fatalf("%s ended (%v) before saying %q:\n%s", g.name(), err, want, g.out.String())
		default:
		}
		return false
	})
}

func testWaitGuardCommitLock(t *testing.T) {
	t.Parallel()
	f := tasksRepo(t, "lock:\n  timeout: 1ms\n", nil)
	f.mustPlainCommit("projectA setup")
	f.write("result.txt", "committed\n")
	path := filepath.Join(f.work, ".git", "graft.lock")
	release := waitGuardHoldLock(t, path)
	g := startGraft(t, f, "commit", "-m", "projectA change")
	awaitSaid(t, g, "still waiting for the write lock graft.lock")
	release()
	g.end(t)
	if strings.TrimSpace(f.git("show", "HEAD:result.txt")) != "committed" {
		t.Fatal("commit did not preserve its work")
	}
}

// testWaitGuardQueuedCommitLock: a commit in one worktree whose gate waits for
// the machine holds graft.lock, and the commit of another worktree waits for it
// past lock.timeout; both end committed.
// testWaitGuardQueuedCommitLock: a commit in another worktree waits past
// lock.timeout for the repository lock a file-mode release holds while its
// gate waits for the load lock. A light commit runs no gate, so the release
// is what holds the lock that long.
func testWaitGuardQueuedCommitLock(t *testing.T) {
	t.Parallel()
	cache := t.TempDir()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file, file: VERSION}\nlock: {timeout: 1ms}\ntasks:\n  build:\n    heavy: true\n    run: [[sh, -c, 'true']]\ngate:\n  - task: build\n",
		"VERSION":     "0.1.0\n",
	}, "origin")
	f.mustPlainCommit("projectA setup")
	f.git("branch", "-M", "main")
	f.git("push", "-u", "origin", "main")
	second := filepath.Join(f.base, "second")
	f.git("worktree", "add", "-q", "-b", "w/two", second)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, fakeMachine(t, filepath.Join(t.TempDir(), "proc"), 0))
	release := waitGuardHoldLock(t, filepath.Join(cache, "graft", "load.lock"))
	writeFile(t, filepath.Join(second, "b.txt"), "b\n")
	first := startGraft(t, f, "release", "--patch")
	awaitSaid(t, first, "load.lock")
	other, otherOut := f.start(second, "commit", "-m", "feat: projectA second")
	t.Cleanup(func() { stopTestChild(other) })
	waitFor(t, func() bool {
		return strings.Count(otherOut.String(), "still waiting for the write lock graft.lock") >= 2
	})
	select {
	case err := <-first.done:
		t.Fatalf("the release ended (%v) with load.lock held:\n%s", err, first.out.String())
	default:
	}
	release()
	first.end(t)
	if err := other.Wait(); err != nil {
		t.Fatalf("second commit: %v\n%s", err, otherOut.String())
	}
	if got := f.gitIn(second, "show", "HEAD:b.txt"); got != "b" {
		t.Errorf("second commit's b.txt = %q", got)
	}
	if got := f.git("show", "HEAD:VERSION"); got != "0.1.1" {
		t.Errorf("released VERSION = %q, want 0.1.1", got)
	}
}

func testWaitGuardLoadLock(t *testing.T) {
	t.Parallel()
	cache := t.TempDir()
	f := tasksRepo(t, "lock:\n  timeout: 1ms\n", map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nlock: {timeout: 1ms}\ntasks:\n  build:\n    heavy: true\n    run: [[sh, -c, 'echo completed > result.txt']]\n",
	})
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, fakeMachine(t, filepath.Join(t.TempDir(), "proc"), 0))
	path := filepath.Join(cache, "graft", "load.lock")
	release := waitGuardHoldLock(t, path)
	g := startGraft(t, f, "build")
	awaitSaid(t, g, "load.lock")
	// The queue reads no limit from the config; its own interval is a day,
	// which the loadgate tests shorten. Here lock.timeout, which a wait for a
	// lock once ended at, passes over a hundred times.
	select {
	case err := <-g.done:
		t.Fatalf("the heavy task ended (%v) with load.lock held:\n%s", err, g.out.String())
	case <-time.After(200 * time.Millisecond):
	}
	release()
	g.end(t)
	if got := strings.TrimSpace(f.read("result.txt")); got != "completed" {
		t.Fatalf("task result = %q", got)
	}
}

func testWaitGuardDeployLoad(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		cfg = strings.Replace(cfg, "  remote: origin\n", "  remote: origin\n  load_wait: {budget: 1ms, then: fail}\n", 1)
		cfg = strings.Replace(cfg, "    test:\n      env: local\n", "    test:\n      env: local\n      deps: [build-heavy]\n", 1)
		return cfg + `tasks:
  build-heavy:
    heavy: true
    run: [[sh, -c, 'echo completed > ` + filepath.Join(state, "heavy-result") + `']]
`
	})
	procDir := filepath.Join(d.state, "proc")
	d.env = append(d.env, fakeMachine(t, procDir, 40))
	g := startGraft(t, d.fixture, "deploy", "test")
	awaitSaid(t, g, "deploy.load_wait: budget exhausted")
	if said := g.out.String(); !strings.Contains(said, "deploy.load_wait.then") || !strings.Contains(said, "is ignored") {
		t.Fatalf("missing ignored then warning:\n%s", said)
	}
	setRunnable(t, procDir, 0)
	g.end(t)
	for _, mark := range []string{"heavy-result", "test-version"} {
		if _, err := os.Stat(filepath.Join(d.state, mark)); err != nil {
			t.Fatalf("deploy marker: %v", err)
		}
	}
}

func testWaitGuardBudgetLock(t *testing.T) {
	t.Parallel()
	cache := t.TempDir()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		cfg = strings.Replace(cfg, "    test:\n      env: local\n", "    test:\n      env: local\n      deps: [build-heavy]\n", 1)
		return cfg + `tasks:
  build-heavy:
    heavy: true
    run: [[sh, -c, 'echo completed > ` + filepath.Join(state, "heavy-result") + `']]
`
	})
	procDir := filepath.Join(d.state, "proc")
	d.env = append(d.env, fakeMachine(t, procDir, 0), "XDG_CACHE_HOME="+cache)

	budget, err := loadgate.NewBudget(t.TempDir(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	guard := flock.New(budget + ".lock")
	if err := guard.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = guard.Close() })
	d.env = append(d.env, "GRAFT_LOAD_PRIORITY=synthetic deploy", "GRAFT_LOAD_BUDGET="+budget)

	g := startGraft(t, d.fixture, "deploy", "test")
	awaitSaid(t, g, "warning: deploy.load_wait budget not counted")
	if err := guard.Unlock(); err != nil {
		t.Fatal(err)
	}
	said := g.end(t)
	if got := strings.Count(said, "warning: deploy.load_wait budget not counted"); got != 1 {
		t.Fatalf("budget lock warnings = %d; want one:\n%s", got, said)
	}
	if strings.Contains(said, "deploy.load_wait: budget exhausted") {
		t.Fatalf("budget lock timeout produced a spent-budget failure:\n%s", said)
	}
	for _, mark := range []string{"heavy-result", "test-version"} {
		if _, err := os.Stat(filepath.Join(d.state, mark)); err != nil {
			t.Fatalf("deploy marker %s: %v", mark, err)
		}
	}
}

// The limits a busy reader once had are minutes: the deploy package's tests
// pass them on their own clock. Here the whole deploy goes on after the wait.
func testWaitGuardFingerprint(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		cfg = strings.Replace(cfg, "    test:\n      env: local\n", "    test:\n      env: local\n      confirm: sudo\n      deps: [count]\n", 1)
		return cfg + `tasks:
  count:
    run: [[sh, -c, 'echo ran >> ` + filepath.Join(state, "deps-ran") + `']]
`
	})
	calls := d.fakeSudoScript(t, `case "$*" in
-k) exit 0 ;;
"-n -v") exit 1 ;;
esac
[ "$(grep -c -- '^-v' "$(dirname "$0")/calls")" -gt 1 ] && exit 0
echo 'sudo: a terminal is required to read the password' >&2
exit 1`)
	list := filepath.Join(filepath.Dir(calls), "fprintd-list")
	writeFile(t, list, "#!/bin/sh\necho ' - #0: right-index-finger'\n")
	if err := os.Chmod(list, 0o755); err != nil {
		t.Fatal(err)
	}
	g := startGraft(t, d.fixture, "deploy", "test")
	awaitSaid(t, g, "the fingerprint reader looks busy")
	g.end(t)
	if got := readFile(t, filepath.Join(d.state, "deps-ran")); got != "ran\n" {
		t.Errorf("deps ran %q, want once", got)
	}
	if _, err := os.Stat(filepath.Join(d.state, "test-version")); err != nil {
		t.Errorf("the deploy did not finish after the wait: %v", err)
	}
}

func testWaitGuardMergeAfter(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
gate: []
merge:
  after: [finish]
  after_timeout: 1ms
tasks:
  finish:
    run: [[sh, -c, 'echo started > after-started; n=0; while [ ! -e after-release ] && [ $n -lt 6000 ]; do n=$((n+1)); sleep 0.01; done; echo finished > after-result']]
`,
	})
	f.mustPlainCommit("projectA base")
	base := strings.TrimSpace(f.git("branch", "--show-current"))
	f.git("checkout", "-q", "-b", "feature/PROJ-123")
	f.write("change.txt", "projectA\n")
	f.mustPlainCommit("projectA change")
	f.git("checkout", "-q", base)
	t.Cleanup(func() { _ = os.WriteFile(f.path("after-release"), nil, 0o600) })
	g := startGraft(t, f, "merge", "feature/PROJ-123")
	waitFor(t, func() bool { return fileExists(f.path("after-started")) })
	awaitSaid(t, g, "still running")
	f.write("after-release", "")
	g.end(t)
	if got := strings.TrimSpace(f.read("after-result")); got != "finished" {
		t.Fatalf("merge task result = %q", got)
	}
}

func testWaitGuardService(t *testing.T) {
	port := freePort(t)
	f := tasksRepo(t, "", map[string]string{".env": fmt.Sprintf("PORT=%d\n", port)})
	f.write("serve-late.sh", "#!/bin/sh\nn=0; while [ ! -e ready-now ] && [ $n -lt 6000 ]; do n=$((n+1)); sleep 0.01; done\nexec "+yamlQuote(helperBin)+" serve 127.0.0.1:${PORT}\n")
	f.write(".graft.yaml", f.read(".graft.yaml")+`services:
  web:
    run: [sh, serve-late.sh]
    dotenv: [PORT]
    addr: ':${PORT}'
    pidfile: tmp/web.pid
    log: tmp/web.log
    start_timeout: 1ms
`)
	t.Cleanup(func() { f.graft("", "stop") })
	t.Cleanup(func() { _ = os.WriteFile(f.path("ready-now"), nil, 0o600) })
	g := startGraft(t, f, "start")
	awaitSaid(t, g, "waiting for service readiness")
	f.write("ready-now", "")
	if said := g.end(t); !listeningOn(port) || !strings.Contains(said, "started web") {
		t.Fatalf("service did not become ready:\n%s", said)
	}
}

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }

func testWaitGuardInstall(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	dest := t.TempDir()
	f := installRepoWaiting(t, dest, "1ms")
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	release, err := deploystate.Register(f.work, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	g := startGraft(t, f, "install")
	awaitSaid(t, g, "still waiting for deploy")
	if err := release(); err != nil {
		t.Fatal(err)
	}
	g.end(t)
	if _, err := os.Stat(filepath.Join(dest, "tool")); err != nil {
		t.Fatalf("installed tool: %v", err)
	}
}
