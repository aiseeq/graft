package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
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
	release, err := deploystate.Register(f.work, "test")
	if err != nil {
		t.Fatal(err)
	}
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
	// The task limit sits between install's own time and the deploy hold
	// below: install alone took up to 0.515s on a loaded machine, so 2s
	// leaves it about four times the room, while a deploy wait of 4s counted
	// as own time crosses the limit by 2s.
	f := tasksRepo(t, `limits:
  task: 2s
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
	release, err := deploystate.Register(projectA, "prod")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})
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
	time.AfterFunc(4*time.Second, func() {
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
	// well under a doubled wait (2 × 4s).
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
	if own := task.WallS - task.WaitS; own >= 2 {
		t.Errorf("install without waits took %.3fs, want under 2s: %+v", own, *task)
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
	release, err := deploystate.Register(f.work, "release")
	if err != nil {
		t.Fatal(err)
	}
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

func TestInstallInsideDeploySkipsItsOwnMarker(t *testing.T) {
	skipWaitInShort(t)
	f, installed, _ := deployInstallFixture(t, "1m")
	parentProject := filepath.Join(t.TempDir(), "projectA")
	parentRelease, err := deploystate.Register(parentProject, "parent")
	if err != nil {
		t.Fatal(err)
	}
	defer parentRelease()
	identity := deploystate.ChildIdentity(deploystate.Identity(parentProject, "parent"), f.work, "test")
	release, err := deploystate.Register(f.work, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	f.env = append(f.env, deploystate.Env+"="+identity)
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

// A deploy confirmed while an install still copies to its hosts starts its
// script only once the copy ends, here a failed one.
// A task's confirmation inside a deploy marks nothing: install waits for
// the deploy while the task asks, as for any running deploy.
func TestInstallWaitsForDeployWhoseTaskAsksForConfirmation(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "    test:\n      env: local\n      run:", "    test:\n      env: local\n      deps: [guarded]\n      run:", 1)
		return cfg + "tasks:\n  guarded:\n    confirm: sudo\n    run: [[\"true\"]]\n"
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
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
	deploy := startGraft(t, d.fixture, "deploy", "test")
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "touch the fingerprint reader to confirm task guarded")
	})

	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	installed := filepath.Join(dest, "tool")
	install := startGraft(t, f, "install-only")
	waitFor(t, func() bool {
		return strings.Contains(install.out.String(), "graft: install: waiting for deploy: project "+d.work+" target test\n")
	})
	if _, err := os.Stat(installed); !os.IsNotExist(err) {
		t.Fatalf("install wrote while a task of the deploy asked for confirmation: %v", err)
	}
	confirm()
	deploy.end(t)
	out := install.end(t)
	if strings.Contains(out, "not waiting for deploy") {
		t.Errorf("install went past a deploy whose task asked for confirmation:\n%s", out)
	}
	if !bytes.Equal(readBytes(t, installed), readBytes(t, f.path("bin/tool"))) {
		t.Fatal("install did not write the built binary after the deploy")
	}
}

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

// A tree dirty only in the ticket journal builds in place and keeps HEAD's version.
func TestInstallFromJournalDirtyTreeStampsCleanVersion(t *testing.T) {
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
	if strings.Contains(out, "in a clean clone") {
		t.Errorf("journal-only changes must build in place:\n%s", out)
	}
	if ran, err := exec.Command(filepath.Join(dest, "tool")).CombinedOutput(); err != nil || strings.TrimSpace(string(ran)) != "v1.0.0" {
		t.Errorf("journal-only dirt changed the installed version: %v %q", err, ran)
	}
}

// A source tree dirty outside docs/tasks builds in a clean clone and stamps HEAD.
func TestInstallFromDirtyTreeStampsHeadVersion(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "bin")
	f := tasksRepo(t, `tasks:
  build:
    run: [[go, build, -ldflags, '-X main.version=${GRAFT_VERSION}', -o, bin/tool, .]]
  install:
    deps: [build]
    run: [{install: bin/tool, to: `+yamlQuote(dest)+`}]
`, map[string]string{
		".gitignore": "bin/\n",
		"go.mod":     "module example.com/tool\n\ngo 1.22\n",
		"main.go":    "package main\n\nvar version string\n\nfunc main() { println(version) }\n",
	})
	f.mustPlainCommit("tool")
	f.git("tag", "-a", "v1.0.0", "-m", "v1.0.0")
	f.write("local.txt", "outside journal\n")
	out := f.mustGraft("install")
	if !strings.Contains(out, "in a clean clone") {
		t.Errorf("dirty source tree did not build in a clean clone:\n%s", out)
	}
	if ran, err := exec.Command(filepath.Join(dest, "tool")).CombinedOutput(); err != nil || strings.TrimSpace(string(ran)) != "v1.0.0" {
		t.Errorf("the installed binary's version is not HEAD's: %v %q", err, ran)
	}
}
