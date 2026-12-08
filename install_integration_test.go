package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/proc"
	"github.com/aiseeq/graft/v2/internal/deploystate"
)

func TestCommitWarnsForStaleInstalledGoBinary(t *testing.T) {
	f := tasksRepo(t, `gate: []
tasks:
  build:
    run: [[go, build, -o, bin/tool, .]]
  install:
    run: [{install: bin/tool}]
`, map[string]string{
		".gitignore": "bin/\n",
		"go.mod":     "module example.org/tool\n\ngo 1.22\n",
		"main.go":    "package main\n\nfunc main() { println(\"one\") }\n",
	})
	f.mustPlainCommit("install fixture")
	userBin, cfgHome := filepath.Join(f.base, "user-bin"), filepath.Join(f.base, "user-config")
	writeUserConfig(t, cfgHome, "tools:\n  bin_dir: "+yamlQuote(userBin)+"\n")
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgHome, "APPDATA="+cfgHome)
	f.mustGraft("build")
	f.mustGraft("install")
	f.write("main.go", "package main\n\nfunc main() { println(\"two\") }\n")
	out, code := f.graft("", "commit", "-m", "feat: update tool")
	if code != 0 {
		t.Fatalf("graft commit failed: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "tool is from ") || !strings.Contains(out, "1 commit behind") || !strings.Contains(out, "run graft install") {
		t.Fatalf("commit did not warn about the stale install: exit %d\n%s", code, out)
	}

	f.mustGraft("build")
	f.mustGraft("install")
	out, code = f.graft("", "release")
	if code != 0 || strings.Contains(out, "warning: tool is from") {
		t.Fatalf("fresh tagged binary was reported stale: exit %d\n%s", code, out)
	}

	f.write("main.go", "package main\n\nfunc main() { println(\"three\") }\n")
	out, code = f.graft("", "commit", "-m", "feat: another tool update")
	if code != 0 || !strings.Contains(out, "tool is from ") || !strings.Contains(out, "1 commit behind") {
		t.Fatalf("commit between tags should report stale build inputs: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "release")
	if code != 0 || !strings.Contains(out, "tool is from ") || !strings.Contains(out, "run graft install") {
		t.Fatalf("release did not report the older install: exit %d\n%s", code, out)
	}
}

func TestCommitSkipsInstalledGoBinaryWithoutVCSRevision(t *testing.T) {
	f := tasksRepo(t, `gate: []
tasks:
  build:
    run: [[go, build, -buildvcs=false, -o, bin/tool, .]]
  install:
    run: [{install: bin/tool}]
`, map[string]string{
		".gitignore": "bin/\n",
		"go.mod":     "module example.org/tool\n\ngo 1.22\n",
		"main.go":    "package main\n\nfunc main() {}\n",
	})
	f.mustPlainCommit("install fixture")
	userBin, cfgHome := filepath.Join(f.base, "user-bin"), filepath.Join(f.base, "user-config")
	writeUserConfig(t, cfgHome, "tools:\n  bin_dir: "+yamlQuote(userBin)+"\n")
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgHome, "APPDATA="+cfgHome)
	f.mustGraft("build")
	f.mustGraft("install")
	f.write("main.go", "package main\n\nfunc main() { println(1) }\n")
	out, code := f.graft("", "commit", "-m", "feat: update tool")
	if code != 0 || strings.Contains(out, "warning: tool is from") {
		t.Fatalf("binary without vcs.revision should be skipped: exit %d\n%s", code, out)
	}
}

// installRepo is a committed Go module whose task build writes bin/tool;
// the install tasks put it into dest. Its long lock message interval keeps
// output quiet while an install waits for a deploy under load.
func installRepo(t *testing.T, dest string) *fixture {
	t.Helper()
	return installRepoWaiting(t, dest, "1m")
}

// installRepoWaiting is installRepo with the lock message interval given.
func installRepoWaiting(t *testing.T, dest, timeout string) *fixture {
	t.Helper()
	f := tasksRepo(t, `lock:
  timeout: `+timeout+`
tasks:
  build:
    run:
      - [go, build, -o, bin/tool, .]
  install:
    deps: [build]
    run:
      - {install: bin/tool, to: `+yamlQuote(dest)+`}
  install-only:
    run:
      - {install: bin/tool, to: `+yamlQuote(dest)+`}
  install-script:
    run:
      - {install: scripts/*.sh, to: `+yamlQuote(dest)+`}
  install-script-then-step:
    run:
      - {install: scripts/*.sh, to: `+yamlQuote(dest)+`}
      - [echo, after-install]
  install-none:
    run:
      - {install: bin/absent*, to: `+yamlQuote(dest)+`}
  install-default:
    deps: [build]
    run:
      - install: bin/tool
`, map[string]string{
		".gitignore":     "bin/\n",
		"go.mod":         "module example.com/tool\n\ngo 1.22\n",
		"main.go":        "package main\n\nfunc main() { println(\"one\") }\n",
		"scripts/run.sh": "#!/bin/sh\necho run\n",
	})
	f.git("add", "-A")
	f.git("commit", "-q", "-m", "tool")
	return f
}

// foreignDeploy holds a deploy slot owned by a child of the test: a graft
// the test starts does not run under that deploy and waits for it.
func foreignDeploy(t *testing.T, project, target string) func() error {
	t.Helper()
	owner := exec.Command("sleep", "600")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestChild(owner) })
	release, err := deploystate.RegisterAs(t.Context(), owner.Process.Pid, project, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	return release
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func deployInstallFixture(t *testing.T, timeout string) (*fixture, string, string) {
	t.Helper()
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepoWaiting(t, dest, timeout)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	return f, filepath.Join(dest, "tool"), cache
}

// A held deployment keeps install from changing the binary until it ends.
func TestInstallWaitsForDeploy(t *testing.T) {
	skipWaitInShort(t)
	f, installed, _ := deployInstallFixture(t, "1m")
	release := foreignDeploy(t, f.work, "test")
	cmd, out := f.start(f.work, "install-only")
	waitFor(t, func() bool { return strings.Contains(out.String(), "waiting for deploy") })
	if _, err := os.Stat(installed); !os.IsNotExist(err) {
		t.Fatalf("install wrote before deploy ended: %v", err)
	}
	if !strings.Contains(out.String(), "project "+f.work+" target test") {
		t.Fatalf("wait output does not identify deployment:\n%s", out.String())
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("install: %v\n%s", err, out.String())
	}
	if !bytes.Equal(readBytes(t, installed), readBytes(t, f.path("bin/tool"))) {
		t.Fatal("install did not write the built binary")
	}
}

func TestInstallDeployWaitCountsAsTaskWait(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	dest := filepath.Join(t.TempDir(), "bin")
	f := tasksRepo(t, `limits:
  task: 500ms
lock:
  timeout: 1m
tasks:
  build:
    run: [[go, build, -o, bin/tool, .]]
  install:
    run:
      - {install: bin/tool, to: `+yamlQuote(dest)+`}
`, map[string]string{
		".gitignore": "bin/\n",
		"go.mod":     "module example.com/tool\n\ngo 1.22\n",
		"main.go":    "package main\n\nfunc main() {}\n",
	})
	f.git("add", "-A")
	f.git("commit", "-q", "-m", "tool")
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	projectA := filepath.Join(t.TempDir(), "projectA")
	release := foreignDeploy(t, projectA, "prod")
	cmd, out := f.start(f.work, "install")
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "waiting for deploy") {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for deploy log:\n%s", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The deploy wait starts before the log line is seen and ends once
	// install notices the release, so it lies between these two bounds; the
	// install's own work after the release stays out of both.
	waitStarted := time.Now()
	released := make(chan error, 1)
	var releasedAt time.Time
	time.AfterFunc(1200*time.Millisecond, func() {
		releasedAt = time.Now()
		released <- release()
	})
	waitErr := cmd.Wait()
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	heldWait := releasedAt.Sub(waitStarted).Seconds()
	if waitErr != nil {
		t.Fatalf("install: %v\n%s", waitErr, out.String())
	}
	if strings.Contains(out.String(), "over the limit") {
		t.Errorf("deploy wait was included in the task's own time:\n%s", out.String())
	}
	var task *statsLine
	for _, line := range readStats(t, filepath.Join(cache, "graft", "stats.jsonl")) {
		if line.Kind == "task" && line.Task == "install" {
			copy := line
			task = &copy
		}
	}
	if task == nil {
		t.Fatal("install task stats were not recorded")
	}
	// Below: the log poll may see the line up to 50ms late. Above: install
	// polls deploys every 100ms; the rest is slack for a loaded machine, still
	// well under a doubled wait (2 × 1.2s).
	low, high := heldWait-0.1, heldWait+0.9
	if task.WaitS < low || task.WaitS > high {
		t.Errorf("wait_s %.3fs is outside the deploy wait [%.3fs, %.3fs]: %+v", task.WaitS, low, high, *task)
	}
	if waited := task.WaitWhy["deploy"]; waited == 0 {
		t.Errorf("install stats lack the deploy wait: %+v", *task)
	} else if waited < low || waited > high {
		t.Errorf("wait_why[deploy] %.3fs is outside the deploy wait [%.3fs, %.3fs]: %+v", waited, low, high, *task)
	}
	if task.WaitS > task.WallS {
		t.Errorf("wait_s %.3fs exceeds wall_s %.3fs: %+v", task.WaitS, task.WallS, *task)
	}
	if own := task.WallS - task.WaitS; own >= 0.5 {
		t.Errorf("install without waits took %.3fs, want under 500ms: %+v", own, *task)
	}
}

func TestInstallWaitsPastMessageIntervalForDeploy(t *testing.T) {
	skipWaitInShort(t)
	f, installed, _ := deployInstallFixture(t, "400ms")
	before := []byte("old binary")
	if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, before, 0o755); err != nil {
		t.Fatal(err)
	}
	release := foreignDeploy(t, f.work, "release")
	cmd, out := f.start(f.work, "install-only")
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "still waiting for deploy") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	message := out.String()
	unchangedWhileWaiting := bytes.Equal(readBytes(t, installed), before)
	releaseErr := release()
	waitErr := cmd.Wait()
	if releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if waitErr != nil {
		t.Fatalf("install failed after deploy release: %v\n%s", waitErr, message)
	}
	if !strings.Contains(message, "project "+f.work+" target release") || !strings.Contains(message, "still waiting for deploy") {
		t.Fatalf("install did not report the active deployment before release:\n%s", message)
	}
	if !unchangedWhileWaiting {
		t.Fatal("install replaced the binary while the deployment was still active")
	}
	if bytes.Equal(readBytes(t, installed), before) {
		t.Fatal("install did not replace the binary after the deployment released")
	}
}

// An install run under a deploy goes past that deploy's slot: the slot's
// owner, this test, is its ancestor. No name in the environment is needed.
func TestInstallInsideDeploySkipsItsOwnMarker(t *testing.T) {
	skipWaitInShort(t)
	f, installed, _ := deployInstallFixture(t, "1m")
	parentProject := filepath.Join(t.TempDir(), "projectA")
	parentRelease, err := deploystate.Register(t.Context(), parentProject, "parent")
	if err != nil {
		t.Fatal(err)
	}
	defer parentRelease()
	release, err := deploystate.Register(t.Context(), f.work, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	out := f.mustGraft("install-only")
	if !bytes.Equal(readBytes(t, installed), readBytes(t, f.path("bin/tool"))) {
		t.Fatal("install inside deploy did not write the binary")
	}
	if strings.Contains(out, "waiting for deploy") {
		t.Fatalf("install waited for its own deployment:\n%s", out)
	}
}

// A running deploy publishes its machine-wide marker before running its script.
func TestInstallWaitsForRealDeploy(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	releaseFile := filepath.Join(t.TempDir(), "release")
	deployInstall := filepath.Join(t.TempDir(), "deploy-bin")
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		cfg = strings.Replace(cfg, "    test:\n      env: local\n      run:", "    test:\n      env: local\n      deps: [install-step]\n      run:", 1)
		// Keep the lock wait message interval short so an unexpected wait is
		// visible promptly while debugging this integration test.
		return cfg + "\nlock:\n  timeout: 20s\ntasks:\n  install-step:\n    run:\n      - {install: deploy.sh, to: " + yamlQuote(deployInstall) + "}\n"
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache, "GRAFT_TEST_DEPLOY_RELEASE="+releaseFile)
	deploy := startGraft(t, d.fixture, "deploy", "test")
	letGo := releaseDeployScript(t, releaseFile)
	waitForFile(t, filepath.Join(d.state, "deploy-ready"))
	if _, err := os.Stat(filepath.Join(deployInstall, "deploy.sh")); err != nil {
		t.Fatalf("deploy's own install step did not finish before its script: %v\n%s", err, deploy.out.String())
	}

	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	installed := filepath.Join(dest, "tool")
	install := startGraft(t, f, "install-only")
	waitFor(t, func() bool { return strings.Contains(install.out.String(), "waiting for deploy") })
	if !strings.Contains(install.out.String(), "project "+d.work+" target test") {
		t.Fatalf("install did not name the active deploy:\n%s", install.out.String())
	}
	if _, err := os.Stat(installed); !os.IsNotExist(err) {
		t.Fatalf("install wrote while deploy was running: %v", err)
	}
	letGo()
	deploy.end(t)
	install.end(t)
	if !bytes.Equal(readBytes(t, installed), readBytes(t, f.path("bin/tool"))) {
		t.Fatal("install did not write the built binary after deploy")
	}
}

// A deploy whose sudo confirmation waits for a person does not hold an
// install of another project: install says so in one line and goes on, and
// the deploy goes on once the person confirms.
func TestInstallSkipsDeployWaitingForConfirmation(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	d := deployRepo(t)
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	d.mustGraft("deploy", "test")
	confirmFile := filepath.Join(t.TempDir(), "confirm")
	// The stand-in sudo holds the confirmation until the test lets it go,
	// at most about a minute.
	d.fakeSudoScript(t, `i=0
while [ ! -e `+yamlQuote(confirmFile)+` ]; do
  i=$((i + 1))
  if [ "$i" -gt 1200 ]; then echo "Verification timed out"; exit 1; fi
  sleep 0.05
done
exit 0`)
	confirm := releaseDeployScript(t, confirmFile)
	deploy := startGraft(t, d.fixture, "deploy", "prod")
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "touch the fingerprint reader to confirm the deploy to prod")
	})

	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	install := startGraft(t, f, "install-only")
	select {
	case err := <-install.done:
		if err != nil {
			t.Fatalf("install: %v\n%s", err, install.out.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("install still waits for a deploy waiting for confirmation:\n%s\ndeploy:\n%s", install.out.String(), deploy.out.String())
	}
	out := install.out.String()
	if want := "graft: install: not waiting for deploy: project " + d.work + " target prod: it waits for a person to confirm it\n"; strings.Count(out, want) != 1 {
		t.Errorf("install output lacks one %q:\n%s", want, out)
	}
	if strings.Contains(out, "install: waiting for deploy") {
		t.Errorf("install waited for the deploy waiting for confirmation:\n%s", out)
	}
	if !bytes.Equal(readBytes(t, filepath.Join(dest, "tool")), readBytes(t, f.path("bin/tool"))) {
		t.Fatal("install did not write the built binary")
	}
	if d.stateExists("prod-run") {
		t.Fatal("the deploy script ran before the confirmation")
	}
	confirm()
	deploy.end(t)
	if !d.stateExists("prod-run") {
		t.Errorf("the deploy did not run after the confirmation:\n%s", deploy.out.String())
	}
}

// Once confirmed, a deploy runs its script and install waits for it to end.
func TestInstallWaitsForDeployAfterConfirmation(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	releaseFile := filepath.Join(t.TempDir(), "release")
	d := deployRepo(t)
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	d.mustGraft("deploy", "test")
	d.fakeSudo(t, 0)
	d.env = append(d.env, "GRAFT_TEST_DEPLOY_RELEASE="+releaseFile)
	deploy := startGraft(t, d.fixture, "deploy", "prod")
	letGo := releaseDeployScript(t, releaseFile)
	waitForFile(t, filepath.Join(d.state, "deploy-ready"))

	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	installed := filepath.Join(dest, "tool")
	install := startGraft(t, f, "install-only")
	waitFor(t, func() bool {
		return strings.Contains(install.out.String(), "graft: install: waiting for deploy: project "+d.work+" target prod\n")
	})
	if _, err := os.Stat(installed); !os.IsNotExist(err) {
		t.Fatalf("install wrote while the confirmed deploy ran its script: %v", err)
	}
	letGo()
	deploy.end(t)
	out := install.end(t)
	if strings.Contains(out, "not waiting for deploy") {
		t.Errorf("install took the confirmed deploy for one waiting for a person:\n%s", out)
	}
	if !bytes.Equal(readBytes(t, installed), readBytes(t, f.path("bin/tool"))) {
		t.Fatal("install did not write the built binary after the deploy")
	}
}

// confirmFixture is a deploy repository whose target test runs the leaf
// task prep and then the task guarded, which asks a person: when it asks,
// the deploy's slot is held. Its stand-in sudo holds the confirmation until
// the returned function lets it go, at most about a minute.
func confirmFixture(t *testing.T, cache string) (*deployFixture, func()) {
	t.Helper()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "    test:\n      env: local\n      run:", "    test:\n      env: local\n      deps: [prep, guarded]\n      run:", 1)
		return cfg + "tasks:\n  prep:\n    run: [[\"true\"]]\n  guarded:\n    confirm: sudo\n    run: [[\"true\"]]\n"
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	confirmFile := filepath.Join(t.TempDir(), "confirm")
	d.fakeSudoScript(t, `i=0
while [ ! -e `+yamlQuote(confirmFile)+` ]; do
  i=$((i + 1))
  if [ "$i" -gt 1200 ]; then echo "Verification timed out"; exit 1; fi
  sleep 0.05
done
exit 0`)
	return d, releaseDeployScript(t, confirmFile)
}

// installWithin runs install-only of a new tool repository and fails the
// test when it is still waiting after limit.
func installWithin(t *testing.T, cache string, limit time.Duration, why string) (*fixture, string, string) {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	install := startGraft(t, f, "install-only")
	select {
	case err := <-install.done:
		if err != nil {
			t.Fatalf("install: %v\n%s", err, install.out.String())
		}
	case <-time.After(limit):
		t.Fatalf("install still waits for %s after %s:\n%s", why, limit, install.out.String())
	}
	out := install.out.String()
	if strings.Contains(out, "install: waiting for deploy") {
		t.Errorf("install waited for %s:\n%s", why, out)
	}
	if !bytes.Equal(readBytes(t, filepath.Join(dest, "tool")), readBytes(t, f.path("bin/tool"))) {
		t.Fatal("install did not write the built binary")
	}
	return f, filepath.Join(dest, "tool"), out
}

// A task of the deploy asking a person, its earlier step done, lets the
// deploy's slot go: an install of another project goes on. Once confirmed,
// the task's step enters the slot again. Until 2.x the task's confirmation
// kept the deploy waited for (TestInstallWaitsForDeployWhoseTaskAsksForConfirmation).
func TestInstallPassesATaskConfirmInTheOwner(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	d, confirm := confirmFixture(t, cache)
	deploy := startGraft(t, d.fixture, "deploy", "test")
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "touch the fingerprint reader to confirm task guarded")
	})
	_, _, out := installWithin(t, cache, 30*time.Second, "a deploy whose task asks a person")
	if want := "graft: install: not waiting for deploy: project " + d.work + " target test: it waits for a person to confirm it\n"; strings.Count(out, want) != 1 {
		t.Errorf("install output lacks one %q:\n%s", want, out)
	}
	if d.stateExists("test-run") {
		t.Fatal("the deploy script ran before the confirmation")
	}
	confirm()
	deploy.end(t)
	if !d.stateExists("test-run") {
		t.Errorf("the deploy did not run after the confirmation:\n%s", deploy.out.String())
	}
}

// A take-back deploy keeps its journal open (a child process) while it asks
// a person to confirm the target: the install still goes on.
func TestInstallPassesAConfirmWithTakeBackJournal(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "    uat:\n      env: local\n      run: [sh, deploy.sh]\n", "    uat:\n      env: local\n      deps: [prep]\n      confirm: sudo\n      run: [sh, deploy.sh]\n", 1)
		return cfg + "tasks:\n  prep:\n    run: [[\"true\"]]\n"
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	head := d.git("rev-parse", "HEAD")
	d.write("deployed-later.txt", "already deployed\n")
	d.mustPlainCommit("feat: PROJ-9 deployed later")
	prev := d.git("rev-parse", "HEAD")
	d.git("push", "-q", "origin", prev+":refs/heads/hotfix/PROJ-9")
	writeFile(t, filepath.Join(d.state, "uat-sha"), prev+"\n")
	d.git("reset", "--hard", head)
	confirmFile := filepath.Join(t.TempDir(), "confirm")
	d.fakeSudoScript(t, `i=0
while [ ! -e `+yamlQuote(confirmFile)+` ]; do
  i=$((i + 1))
  if [ "$i" -gt 1200 ]; then echo "Verification timed out"; exit 1; fi
  sleep 0.05
done
exit 0`)
	confirm := releaseDeployScript(t, confirmFile)
	deploy := startGraft(t, d.fixture, "deploy", "--take-back", "--reason", "synthetic take-back", "uat")
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "touch the fingerprint reader to confirm the deploy to uat")
	})
	installWithin(t, cache, 30*time.Second, "a take-back deploy asking a person")
	confirm()
	deploy.end(t)
	if !d.stateExists("uat-run") {
		t.Errorf("the deploy did not run after the confirmation:\n%s", deploy.out.String())
	}
	if journal := readTakeBackJournal(t, d, "uat-sha"); !strings.Contains(journal, "synthetic take-back") {
		t.Errorf("take-back journal lacks the reason:\n%s", journal)
	}
}

// The deploy records its commit (sudo tee, a fingerprint) after its steps:
// an install of another project goes on meanwhile.
func TestInstallPassesTheDeployedSHAWrite(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	var record string
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		record = filepath.Join(state, "test-sha")
		return strings.Replace(deployConfig(state, q), "deployed_sha: {path: "+q("test-sha")+"}", "deployed_sha: {path: "+q("test-sha")+", sudo: true}", 1)
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	asked, confirmFile := filepath.Join(t.TempDir(), "asked"), filepath.Join(t.TempDir(), "confirm")
	// The stand-in sudo runs every command but holds the write of the
	// record until the test lets it go, at most about a minute.
	d.fakeSudoScript(t, `case "$1" in -v) exit 0;; -n) shift;; esac
if [ "$1" = tee ] && [ "$2" = `+yamlQuote(record)+` ]; then
  echo asked > `+yamlQuote(asked)+`
  i=0
  while [ ! -e `+yamlQuote(confirmFile)+` ]; do
    i=$((i + 1))
    if [ "$i" -gt 1200 ]; then echo "Verification timed out" >&2; exit 1; fi
    sleep 0.05
  done
fi
exec "$@"`)
	confirm := releaseDeployScript(t, confirmFile)
	deploy := startGraft(t, d.fixture, "deploy", "test")
	waitForFile(t, asked)
	installWithin(t, cache, 30*time.Second, "a deploy writing its record")
	confirm()
	deploy.end(t)
	if got := strings.TrimSpace(readFile(t, record)); got != d.git("rev-parse", "HEAD") {
		t.Errorf("record = %q, want HEAD", got)
	}
}

// A deploy script in Python runs graft install with subprocess.run, which
// closes every inherited descriptor, here with the deploy's name taken out
// of the environment too: the install still knows its deploy (the slot's
// owner is its ancestor) and does not wait for it.
func TestNestedInstallUnderPythonCloseFds(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	script := filepath.Join(t.TempDir(), "nested.py")
	writeFile(t, script, `import os, subprocess
env = {k: v for k, v in os.environ.items() if k != "`+deploystate.Env+`"}
subprocess.run(["graft", "install-only"], cwd=`+strconv.Quote(f.work)+`, env=env, check=True)
`)
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "    test:\n      env: local\n      run: [sh, deploy.sh]", "    test:\n      env: local\n      run: [python3, "+yamlQuote(script)+"]", 1)
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	deploy := startGraft(t, d.fixture, "deploy", "test")
	out := deploy.end(t)
	if strings.Contains(out, "waiting for deploy") {
		t.Errorf("the nested install waited for its own deploy:\n%s", out)
	}
	if !bytes.Equal(readBytes(t, filepath.Join(dest, "tool")), readBytes(t, f.path("bin/tool"))) {
		t.Fatalf("the nested install did not write the built binary:\n%s", out)
	}
}

// A deploy never sees the binaries of an install half replaced: here the
// set is the local copy and the host's. The install copying to its host,
// a deploy starting waits for it; a deploy running, the install waits for
// it, and the deploy sees the same set before and after.
func TestDeployNeverSeesAMixedSet(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	state := t.TempDir()
	host := filepath.Join(state, "host")
	local, remote := filepath.Join(dest, "tool"), filepath.Join(host, dest, "tool")
	writeFile(t, local, "old\n")
	writeFile(t, remote, "old\n")
	started, letGo := filepath.Join(state, "rsync-started"), filepath.Join(state, "rsync-go")
	fake := filepath.Join(state, "fakebin")
	// The stand-in rsync holds the copy until the test lets it go, at most
	// about a minute, then copies the sources into the host's directory.
	writeFile(t, filepath.Join(fake, "rsync"), "#!/bin/sh\n"+
		"echo started > "+yamlQuote(started)+"\n"+
		"i=0\n"+
		"while [ ! -e "+yamlQuote(letGo)+" ]; do\n"+
		"  i=$((i + 1))\n"+
		"  if [ \"$i\" -gt 1200 ]; then exit 12; fi\n"+
		"  sleep 0.05\n"+
		"done\n"+
		"n=$#; i=0; skip=0; srcs=; to=\n"+
		"for a do\n"+
		"  i=$((i + 1))\n"+
		"  if [ $skip = 1 ]; then skip=0; continue; fi\n"+
		"  case \"$a\" in -e) skip=1; continue;; -*) continue;; esac\n"+
		"  if [ $i = $n ]; then to=$a; else srcs=\"$srcs $a\"; fi\n"+
		"done\n"+
		"dir="+yamlQuote(host)+"${to#pc:}\n"+
		"mkdir -p \"$dir\"\n"+
		"for s in $srcs; do cp \"$s\" \"$dir/\"; done\n")
	if err := os.Chmod(filepath.Join(fake, "rsync"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgDir := t.TempDir()
	writeUserConfig(t, cfgDir, "install: {hosts: [pc]}\n")
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "XDG_CONFIG_HOME="+cfgDir, "PATH="+fake+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.mustGraft("build")

	seen := filepath.Join(state, "seen")
	script := filepath.Join(state, "look.sh")
	// The deploy's step reads the set; with a release file it reads it again
	// once let go.
	writeFile(t, script, `look() { echo "$(cksum < `+yamlQuote(local)+` | cut -d' ' -f1) $(cksum < `+yamlQuote(remote)+` | cut -d' ' -f1)" >> `+yamlQuote(seen)+`; }
look
if [ -n "$GRAFT_TEST_DEPLOY_RELEASE" ]; then
  echo ready > `+yamlQuote(filepath.Join(state, "deploy-ready"))+`
  n=0
  while [ ! -e "$GRAFT_TEST_DEPLOY_RELEASE" ]; do
    n=$((n + 1))
    if [ "$n" -gt 1200 ]; then exit 3; fi
    sleep 0.05
  done
  look
fi
`)
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "    test:\n      env: local\n      run: [sh, deploy.sh]", "    test:\n      env: local\n      run: [sh, "+yamlQuote(script)+"]", 1)
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	sets := func() []string {
		data, err := os.ReadFile(seen)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}

	// The install copies to its host; a deploy starting waits for it.
	install := startGraft(t, f, "install-only")
	waitForFile(t, started)
	deploy := startGraft(t, d.fixture, "deploy", "test")
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "graft: waiting for install to finish replacing "+local+"\n")
	})
	releaseDeployScript(t, letGo)()
	install.end(t)
	deploy.end(t)
	got := sets()
	if len(got) != 1 || strings.Count(got[0], " ") != 1 {
		t.Fatalf("sets seen = %q, want one", got)
	}
	if pair := strings.Fields(got[0]); pair[0] != pair[1] {
		t.Fatalf("the deploy saw a mixed set: %q", got)
	}

	// A deploy runs; an install of a new build waits for it, and the deploy
	// sees the same set throughout.
	f.write("main.go", "package main\n\nfunc main() { println(\"two\") }\n")
	f.git("commit", "-q", "-am", "two")
	f.mustGraft("build")
	releaseFile := filepath.Join(state, "release")
	d.env = append(d.env, "GRAFT_TEST_DEPLOY_RELEASE="+releaseFile)
	deploy = startGraft(t, d.fixture, "deploy", "--redeploy", "test")
	letDeployGo := releaseDeployScript(t, releaseFile)
	waitForFile(t, filepath.Join(state, "deploy-ready"))
	install = startGraft(t, f, "install-only")
	waitFor(t, func() bool {
		return strings.Contains(install.out.String(), "graft: install: waiting for deploy: project "+d.work+" target test\n")
	})
	letDeployGo()
	deploy.end(t)
	install.end(t)
	got = sets()
	if len(got) != 3 || got[1] != got[0] || got[2] != got[0] {
		t.Fatalf("sets seen = %q, want the first set throughout the second deploy", got)
	}
	if !bytes.Equal(readBytes(t, local), readBytes(t, f.path("bin/tool"))) || !bytes.Equal(readBytes(t, remote), readBytes(t, f.path("bin/tool"))) {
		t.Fatal("the install after the deploy did not write the new build here and on the host")
	}
}

// A deploy confirmed while an install still copies to its hosts starts its
// script only once the copy ends, here a failed one.
func TestDeployConfirmedDuringInstallHostCopyWaitsForIt(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	d := deployRepo(t)
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	d.mustGraft("deploy", "test")
	d.fakeSudo(t, 0)

	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	state := t.TempDir()
	started, letGo := filepath.Join(state, "rsync-started"), filepath.Join(state, "rsync-go")
	fake := filepath.Join(state, "fakebin")
	// The stand-in rsync holds the copy until the test lets it go, at most
	// about a minute, then fails as a host down does.
	writeFile(t, filepath.Join(fake, "rsync"), "#!/bin/sh\n"+
		"echo started > "+yamlQuote(started)+"\n"+
		"i=0\n"+
		"while [ ! -e "+yamlQuote(letGo)+" ]; do\n"+
		"  i=$((i + 1))\n"+
		"  if [ \"$i\" -gt 1200 ]; then break; fi\n"+
		"  sleep 0.05\n"+
		"done\n"+
		"echo \"ssh: connect to host pc: No route to host\" >&2\n"+
		"exit 255\n")
	if err := os.Chmod(filepath.Join(fake, "rsync"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgDir := t.TempDir()
	writeUserConfig(t, cfgDir, "install: {hosts: [pc]}\n")
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "XDG_CONFIG_HOME="+cfgDir, "PATH="+fake+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.mustGraft("build")
	release := releaseDeployScript(t, letGo)
	install := startGraft(t, f, "install-only")
	waitForFile(t, started)

	deploy := startGraft(t, d.fixture, "deploy", "prod")
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "graft: confirmed; waiting for install to finish replacing "+filepath.Join(dest, "tool")+"\n")
	})
	if d.stateExists("prod-run") {
		t.Fatalf("the deploy script ran while install copied to its host:\n%s", deploy.out.String())
	}
	release()
	out := install.end(t)
	deploy.end(t)
	if !strings.Contains(out, "warning: install to pc") || !strings.Contains(out, "No route to host") {
		t.Errorf("install did not report the failed host copy:\n%s", out)
	}
	if !d.stateExists("prod-run") {
		t.Errorf("the deploy did not run after the host copy ended:\n%s", deploy.out.String())
	}
}

func TestInstallIgnoresKilledDeployProcess(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	releaseFile := filepath.Join(t.TempDir(), "release")
	d := newDeployFixture(t, deployConfig)
	d.env = append(d.env, "XDG_CACHE_HOME="+cache, "GRAFT_TEST_DEPLOY_RELEASE="+releaseFile)
	deploy := startGraft(t, d.fixture, "deploy", "test")
	letGo := releaseDeployScript(t, releaseFile)
	waitForFile(t, filepath.Join(d.state, "deploy-ready"))
	if err := akitproc.SignalCmd(deploy.cmd, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// The deploy script outlives graft killed under it and holds its output
	// open: install runs while it lives, and only then is it let go and
	// graft waited for.
	f := installRepo(t, filepath.Join(t.TempDir(), "bin"))
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	out := f.mustGraft("install-only")
	letGo()
	deploy.kill()
	if strings.Contains(out, "waiting for deploy") {
		t.Fatalf("the marker of a killed deploy still blocks install:\n%s\ndeploy:\n%s", out, deploy.out.String())
	}
}

// releaseDeployScript returns what lets the stand-in deploy script, waiting
// for releaseFile, go on; it also lets it go when the test ends, so a test
// that fails first leaves no script waiting.
func releaseDeployScript(t *testing.T, releaseFile string) func() {
	t.Helper()
	letGo := func() {
		if err := os.WriteFile(releaseFile, nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(letGo)
	return letGo
}

// The install step puts a binary built from HEAD into its directory
// atomically and says which revision; it leaves an identical one alone and
// refuses a build from uncommitted changes or from another revision.
func TestInstallStep(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	installed := filepath.Join(dest, "tool")
	head := f.git("rev-parse", "--short=7", "HEAD")

	out := f.mustGraft("install")
	if !strings.Contains(out, "graft: install: tool "+head+" -> "+installed) {
		t.Errorf("install output lacks the revision and the path:\n%s", out)
	}
	if !bytes.Equal(readBytes(t, installed), readBytes(t, f.path("bin/tool"))) {
		t.Errorf("%s is not bin/tool", installed)
	}

	if fi, err := os.Stat(installed); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("installed mode: %v %v", fi, err)
	}

	if left, _ := filepath.Glob(filepath.Join(dest, ".*")); len(left) > 0 {
		t.Errorf("temporary files left in %s: %q", dest, left)
	}

	// The same build again: nothing is written.
	if out := f.mustGraft("install"); !strings.Contains(out, "unchanged") {
		t.Errorf("second install does not say unchanged:\n%s", out)
	}

	// A new commit without a rebuild: bin/tool is of the old revision.
	before := readBytes(t, installed)
	f.write("main.go", "package main\n\nfunc main() { println(\"two\") }\n")
	f.git("commit", "-q", "-am", "two")
	newHead := f.git("rev-parse", "--short=7", "HEAD")
	out, code := f.graft("", "install-only")
	if code == 0 || !strings.Contains(out, head) || !strings.Contains(out, newHead) {
		t.Errorf("a stale build is installed or not named by both revisions: exit %d\n%s", code, out)
	}
	if !bytes.Equal(readBytes(t, installed), before) {
		t.Errorf("a refused install changed %s", installed)
	}

	// Uncommitted changes: a prebuilt bin/tool is not in the clean clone of
	// HEAD, so install-only refuses and the installed one stays; install
	// builds HEAD there and installs it, without the change.
	f.write("main.go", "package main\n\nfunc main() { println(\"three\") }\n")
	f.mustGraft("build")
	out, code = f.graft("", "install-only")
	if code == 0 || !strings.Contains(out, "clean clone of HEAD "+newHead) {
		t.Errorf("a build from uncommitted changes is installed: exit %d\n%s", code, out)
	}
	if !bytes.Equal(readBytes(t, installed), before) {
		t.Errorf("a refused install changed %s", installed)
	}
	out = f.mustGraft("install")
	if !strings.Contains(out, "building HEAD "+newHead+" in a clean clone") || !strings.Contains(out, "graft: install: tool "+newHead+" -> "+installed) {
		t.Errorf("install did not build HEAD in a clean clone:\n%s", out)
	}
	if ran, err := exec.Command(installed).CombinedOutput(); err != nil || strings.TrimSpace(string(ran)) != "two" {
		t.Errorf("the installed binary is not HEAD's: %v %q", err, ran)
	}
	f.git("checkout", "--", "main.go")

	// A glob that matches nothing is an error, not an empty install.
	if out, code := f.graft("", "install-none"); code == 0 || !strings.Contains(out, "bin/absent*") {
		t.Errorf("an empty match passes: exit %d\n%s", code, out)
	}
}

// A file without Go build info has no revision of its own: it installs
// from a clean work tree and is named by HEAD; from a dirty one it is HEAD's
// copy, taken from a clean clone of HEAD.
func TestInstallStepNonGoFile(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	head := f.git("rev-parse", "--short=7", "HEAD")
	out := f.mustGraft("install-script")
	if !strings.Contains(out, "graft: install: run.sh "+head+" -> "+filepath.Join(dest, "run.sh")) {
		t.Errorf("script install output:\n%s", out)
	}
	f.write("notes.txt", "draft\n")
	f.write("scripts/run.sh", "#!/bin/sh\necho edited\n")
	out = f.mustGraft("install-script")
	if !strings.Contains(out, "building HEAD "+head+" in a clean clone") {
		t.Errorf("a non-Go file from a dirty tree did not come from a clean clone:\n%s", out)
	}
	if got := string(readBytes(t, filepath.Join(dest, "run.sh"))); got != "#!/bin/sh\necho run\n" {
		t.Errorf("installed run.sh is not HEAD's: %q", got)
	}
}

// Without to: the step installs where graft tools install puts binaries,
// tools.bin_dir of the user config.
func TestInstallStepDefaultDir(t *testing.T) {
	f := installRepo(t, filepath.Join(t.TempDir(), "unused"))
	userBin, cfgHome := t.TempDir(), t.TempDir()
	writeUserConfig(t, cfgHome, "tools:\n  bin_dir: "+userBin+"\n")
	f.env = []string{"XDG_CONFIG_HOME=" + cfgHome, "APPDATA=" + cfgHome}
	f.mustGraft("install-default")
	if _, err := os.Stat(filepath.Join(userBin, "tool")); err != nil {
		t.Errorf("not installed into tools.bin_dir: %v", err)
	}
}

// to: must say where on its own: a relative path is a config error.
func TestInstallStepRelativeTo(t *testing.T) {
	f := tasksRepo(t, `tasks:
  install:
    run:
      - {install: bin/tool, to: bin2}
`, nil)
	if out, code := f.graft("", "install"); code == 0 || !strings.Contains(out, "to:") {
		t.Errorf("a relative to: passes: exit %d\n%s", code, out)
	}
}

// A destination that is a symlink to the built file (an older install
// scheme) has the same bytes, but the next build would change it behind
// the step: it is replaced with a file, never called unchanged.
func TestInstallStepReplacesSymlink(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	f.mustGraft("build")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(dest, "tool")
	if err := os.Symlink(f.path("bin/tool"), installed); err != nil {
		t.Fatal(err)
	}
	out := f.mustGraft("install")
	if strings.Contains(out, "unchanged") {
		t.Errorf("a symlink to the build is called unchanged:\n%s", out)
	}
	fi, err := os.Lstat(installed)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("%s is not a regular file: %v %v", installed, fi, err)
	}
	if !bytes.Equal(readBytes(t, installed), readBytes(t, f.path("bin/tool"))) {
		t.Errorf("%s is not bin/tool", installed)
	}
}

// TestInstallStepRefusesLinkedWorktreeGoBinary: go build stamps no revision
// in a linked worktree, so install from there refuses a Go binary and names
// the main tree; the main tree still installs, and so does a file that is not
// a Go binary from the linked worktree.
func TestInstallStepRefusesLinkedWorktreeGoBinary(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	linked := filepath.Join(f.base, "linked")
	f.git("worktree", "add", "-q", "-b", "side", linked)

	out, code := f.exec(linked, "", graftBin, "install")
	if code == 0 {
		t.Fatalf("a Go binary without a revision installed from a linked worktree:\n%s", out)
	}
	main, err := filepath.EvalSymlinks(f.work)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "worktree") || !strings.Contains(out, main) {
		t.Errorf("the refusal must say linked worktree and name the main tree %s:\n%s", main, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(err) {
		t.Errorf("a refused install wrote %s: %v", filepath.Join(dest, "tool"), err)
	}

	if out, code := f.exec(linked, "", graftBin, "install-script"); code != 0 {
		t.Errorf("a non-Go file from a linked worktree must install as before, exit %d:\n%s", code, out)
	}

	f.mustGraft("install")
	if _, err := os.Stat(filepath.Join(dest, "tool")); err != nil {
		t.Errorf("the main tree must still install: %v", err)
	}
}

// From a dirty tree the build runs in a clean clone of HEAD: its
// GRAFT_VERSION is HEAD's tag, without -dirty.
func TestInstallFromDirtyTreeStampsHeadVersion(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "bin")
	f := tasksRepo(t, `tasks:
  build:
    run: [[go, build, -ldflags, '-X main.version=${GRAFT_VERSION}', -o, bin/tool, .]]
  install:
    deps: [build]
    run: [{install: bin/tool, to: `+yamlQuote(dest)+`}]
`, map[string]string{
		".gitignore":      "bin/\n",
		"go.mod":          "module example.com/tool\n\ngo 1.22\n",
		"main.go":         "package main\n\nvar version string\n\nfunc main() { println(version) }\n",
		"docs/tasks/x.md": "# PROJ-123\n",
	})
	f.git("add", "-A")
	f.git("commit", "-q", "-m", "tool")
	f.git("tag", "-a", "v1.0.0", "-m", "v1.0.0")
	f.write("docs/tasks/x.md", "# PROJ-123\n- note\n")
	out := f.mustGraft("install")
	if !strings.Contains(out, "in a clean clone") {
		t.Errorf("install did not build in a clean clone:\n%s", out)
	}
	if ran, err := exec.Command(filepath.Join(dest, "tool")).CombinedOutput(); err != nil || strings.TrimSpace(string(ran)) != "v1.0.0" {
		t.Errorf("the installed binary's version is not HEAD's: %v %q", err, ran)
	}
}
