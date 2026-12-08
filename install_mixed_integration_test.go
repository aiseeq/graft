package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// holdWhile is shell that waits while path exists, at most about a minute,
// then exits with code: a test that fails before it lets go leaves nothing
// waiting.
func holdWhile(path string, code int) string {
	return fmt.Sprintf(`i=0
while [ -e %s ]; do
  i=$((i + 1))
  if [ "$i" -gt 1200 ]; then exit %d; fi
  sleep 0.05
done
`, yamlQuote(path), code)
}

// shellQuoted quotes value for sh.
func shellQuoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// hold creates path; the returned function removes it, and the test's end
// does too.
func hold(t *testing.T, path string) func() {
	t.Helper()
	writeFile(t, path, "")
	letGo := func() {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	}
	t.Cleanup(letGo)
	return letGo
}

func removeIfThere(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// shortHash is what the step scripts of these tests write for a file: the
// first 16 hex digits of its SHA-256.
func shortHash(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data))[:16] }

// setRepo is a project of two binaries, tool and helper: build builds
// both, install-only installs them to dest.
func setRepo(t *testing.T, dest string) *fixture {
	t.Helper()
	f := tasksRepo(t, `lock:
  timeout: 1m
tasks:
  build:
    run:
      - [go, build, -o, bin/tool, .]
      - [go, build, -o, bin/helper, ./helper]
  install-only:
    run:
      - {install: bin/*, to: `+yamlQuote(dest)+`}
`, map[string]string{
		".gitignore":     "bin/\n",
		"go.mod":         "module example.com/tool\n\ngo 1.22\n",
		"main.go":        "package main\n\nfunc main() { println(\"tool 0\") }\n",
		"helper/main.go": "package main\n\nfunc main() { println(\"helper 0\") }\n",
	})
	f.git("add", "-A")
	f.git("commit", "-q", "-m", "tool and helper")
	return f
}

// setFixture is the project of setRepo installing to dest, with the user
// cache in cache, the old set here and on host pc, whose files lie under
// host, and state for the test's files.
type setFixture struct {
	f                  *fixture
	cache, dest, state string
	host               string
	// files are tool and helper here, then on the host.
	files []string
}

func newSetFixture(t *testing.T) *setFixture {
	t.Helper()
	s := &setFixture{cache: shortCache(t), dest: filepath.Join(t.TempDir(), "bin"), state: t.TempDir()}
	t.Setenv("XDG_CACHE_HOME", s.cache)
	s.f = setRepo(t, s.dest)
	s.host = filepath.Join(s.state, "host")
	s.files = []string{filepath.Join(s.dest, "tool"), filepath.Join(s.dest, "helper"), filepath.Join(s.host, s.dest, "tool"), filepath.Join(s.host, s.dest, "helper")}
	for _, file := range s.files {
		writeFile(t, file, "old "+filepath.Base(file)+"\n")
	}
	return s
}

// set is what the step scripts write for a set of tool and helper here and
// on the host.
func (s *setFixture) set(tool, helper []byte) string {
	return strings.Join([]string{shortHash(tool), shortHash(helper), shortHash(tool), shortHash(helper)}, " ")
}

// A deploy never sees the binaries of an install half replaced: the set is
// two different binaries here and their copies on the install's host. The
// deploy reads the set in its first step and in its script, with a task
// asking a person between them. In every order of the install and the
// deploy each read sees the whole old set or the whole new one:
//   - the install copying to its host, a deploy starting waits for it;
//   - a step of the deploy running, the install waits for the deploy;
//   - the deploy asking a person between its steps, the install writes, and
//     the script sees the new set;
//   - the deploy confirmed while the install copies to its host, its script
//     waits for the copy.
func TestDeployNeverSeesAMixedSet(t *testing.T) {
	skipWaitInShort(t)
	sf := newSetFixture(t)
	cache, f, state, host, files, set := sf.cache, sf.f, sf.state, sf.host, sf.files, sf.set

	rsyncHold, rsyncStarted := filepath.Join(state, "rsync-hold"), filepath.Join(state, "rsync-started")
	fake := filepath.Join(state, "fakebin")
	// The stand-in rsync holds the copy while rsync-hold exists, then copies
	// the sources into the host's directory; ssh renames them there.
	writeFile(t, filepath.Join(fake, "rsync"), "#!/bin/sh\n"+
		"if [ -e "+yamlQuote(rsyncHold)+" ]; then echo started > "+yamlQuote(rsyncStarted)+"; fi\n"+
		holdWhile(rsyncHold, 12)+
		fakeRsyncCopy(host))
	if err := os.Chmod(filepath.Join(fake, "rsync"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeSSH(t, fake, host, "")
	cfgDir := t.TempDir()
	writeUserConfig(t, cfgDir, "install: {hosts: [pc]}\n")
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "XDG_CONFIG_HOME="+cfgDir, "PATH="+fake+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	seen, script := filepath.Join(state, "seen"), filepath.Join(state, "look.sh")
	stepHold, ready := filepath.Join(state, "step-hold"), filepath.Join(state, "deploy-ready")
	askHold, asked := filepath.Join(state, "ask-hold"), filepath.Join(state, "asked")
	var paths []string
	for _, file := range files {
		paths = append(paths, yamlQuote(file))
	}
	// The step reads the set; the script, while step-hold exists, reads it
	// again once let go.
	writeFile(t, script, `look() { echo $(for p in `+strings.Join(paths, " ")+`; do sha256sum < "$p" | cut -c1-16; done) >> `+yamlQuote(seen)+`; }
look
if [ "$1" = run ] && [ -e `+yamlQuote(stepHold)+` ]; then
  echo ready > `+yamlQuote(ready)+`
`+holdWhile(stepHold, 3)+`  look
fi
`)
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "    test:\n      env: local\n      run: [sh, deploy.sh]", "    test:\n      env: local\n      deps: [first, guarded]\n      run: [sh, "+yamlQuote(script)+", run]", 1)
		return cfg + "tasks:\n  first:\n    run: [[sh, " + yamlQuote(script) + "]]\n  guarded:\n    confirm: sudo\n    run: [[\"true\"]]\n"
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	// The stand-in sudo holds the confirmation while ask-hold exists.
	d.fakeSudoScript(t, "if [ -e "+yamlQuote(askHold)+" ]; then echo asked > "+yamlQuote(asked)+"; fi\n"+holdWhile(askHold, 1)+"exit 0")

	deploys := 0
	startDeploy := func() *runningGraft {
		t.Helper()
		deploys++
		if deploys == 1 {
			return startGraft(t, d.fixture, "deploy", "test")
		}
		return startGraft(t, d.fixture, "deploy", "--redeploy", "test")
	}
	// next commits and builds a new version of both binaries: the set the
	// next install writes.
	next := func(n int) string {
		t.Helper()
		f.write("main.go", fmt.Sprintf("package main\n\nfunc main() { println(\"tool %d\") }\n", n))
		f.write("helper/main.go", fmt.Sprintf("package main\n\nfunc main() { println(\"helper %d\") }\n", n))
		f.git("commit", "-q", "-am", fmt.Sprintf("version %d", n))
		f.mustGraft("build")
		for _, path := range []string{seen, rsyncStarted, ready, asked} {
			removeIfThere(t, path)
		}
		return set(readBytes(t, f.path("bin/tool")), readBytes(t, f.path("bin/helper")))
	}
	check := func(order string, want ...string) {
		t.Helper()
		got := strings.Split(strings.TrimSpace(readFile(t, seen)), "\n")
		if !slices.Equal(got, want) {
			t.Fatalf("%s: the deploy saw %q, want %q", order, got, want)
		}
		if here := set(readBytes(t, files[0]), readBytes(t, files[1])); here != set(readBytes(t, files[2]), readBytes(t, files[3])) {
			t.Fatalf("%s: the host's set differs from the set here after the install", order)
		}
	}

	fresh := next(1)
	letCopyGo := hold(t, rsyncHold)
	install := startGraft(t, f, "install-only")
	waitForFile(t, rsyncStarted)
	deploy := startDeploy()
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "graft: waiting for install to finish replacing ")
	})
	letCopyGo()
	install.end(t)
	deploy.end(t)
	check("a deploy starting during the host copy", fresh, fresh)

	old, fresh := fresh, next(2)
	letStepGo := hold(t, stepHold)
	deploy = startDeploy()
	waitForFile(t, ready)
	install = startGraft(t, f, "install-only")
	waitFor(t, func() bool {
		return strings.Contains(install.out.String(), "graft: install: waiting for deploy: project "+d.work+" target test\n")
	})
	letStepGo()
	deploy.end(t)
	install.end(t)
	check("an install starting during a step", old, old, old)

	old, fresh = fresh, next(3)
	letAskGo := hold(t, askHold)
	deploy = startDeploy()
	waitForFile(t, asked)
	install = startGraft(t, f, "install-only")
	if out := install.end(t); strings.Contains(out, "install: waiting for deploy") {
		t.Errorf("the install waited for a deploy asking a person between its steps:\n%s", out)
	}
	letAskGo()
	deploy.end(t)
	check("an install while the deploy asks between its steps", old, fresh)

	old, fresh = fresh, next(4)
	letAskGo = hold(t, askHold)
	deploy = startDeploy()
	waitForFile(t, asked)
	letCopyGo = hold(t, rsyncHold)
	install = startGraft(t, f, "install-only")
	waitForFile(t, rsyncStarted)
	letAskGo()
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "graft: confirmed; waiting for install to finish replacing ")
	})
	letCopyGo()
	install.end(t)
	deploy.end(t)
	check("a deploy confirmed during the host copy", old, fresh)
}

// The deploy reads its record with sudo (a fingerprint) before its steps:
// it holds no slot yet, and an install of another project goes on.
func TestInstallPassesASudoRecordRead(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "deployed_sha: {path: "+q("test-sha")+"}", "deployed_sha: {path: "+q("test-sha")+", sudo: true}", 1)
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	state := t.TempDir()
	readHold, asked := filepath.Join(state, "read-hold"), filepath.Join(state, "asked")
	letGo := hold(t, readHold)
	// The stand-in sudo runs every command but holds the read of the record
	// while read-hold exists.
	d.fakeSudoScript(t, `case "$1" in -v) exit 0;; -n) shift;; esac
if [ "$1" = sh ] && [ "$2" = -c ]; then
  case "$3" in *"cat "*)
    echo asked > `+yamlQuote(asked)+`
`+holdWhile(readHold, 1)+`  ;; esac
fi
exec "$@"`)
	deploy := startGraft(t, d.fixture, "deploy", "test")
	waitForFile(t, asked)
	installWithin(t, cache, 30*time.Second, "a deploy reading its record")
	if d.stateExists("test-run") {
		t.Fatal("the deploy script ran before the record was read")
	}
	letGo()
	deploy.end(t)
	if !d.stateExists("test-run") {
		t.Errorf("the deploy did not run after reading its record:\n%s", deploy.out.String())
	}
}

// A task asking a person inside a {task: …} step of the deploy: the wrapper
// is no running step, so the deploy lets its slot go and an install of
// another project goes on.
func TestTaskWrapperIsNotARunningStep(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "    test:\n      env: local\n      run:", "    test:\n      env: local\n      deps: [prep, wrap]\n      run:", 1)
		return cfg + "tasks:\n  prep:\n    run: [[\"true\"]]\n  wrap:\n    run: [{task: guarded}]\n  guarded:\n    confirm: sudo\n    run: [[\"true\"]]\n"
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+cache)
	askHold := filepath.Join(t.TempDir(), "ask-hold")
	letGo := hold(t, askHold)
	d.fakeSudoScript(t, holdWhile(askHold, 1)+"exit 0")
	deploy := startGraft(t, d.fixture, "deploy", "test")
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "touch the fingerprint reader to confirm task guarded")
	})
	_, _, out := installWithin(t, cache, 30*time.Second, "a deploy whose wrapped task asks a person")
	if want := "graft: install: not waiting for deploy: project " + d.work + " target test: it waits for a person to confirm it\n"; strings.Count(out, want) != 1 {
		t.Errorf("install output lacks one %q:\n%s", want, out)
	}
	if strings.Contains(deploy.out.String(), "keeps installs waiting") {
		t.Errorf("the deploy took the wrapper for a running step:\n%s", deploy.out.String())
	}
	letGo()
	deploy.end(t)
	if !d.stateExists("test-run") {
		t.Errorf("the deploy did not run after the confirmation:\n%s", deploy.out.String())
	}
}

// askingChildren is a deploy whose target test runs a step that starts
// children asking a person and waits for them: a deploy of another project
// to its target prod (confirm: sudo) and, when task is set, a graft task
// with confirm: sudo. The step reads tool before and after into seen.
// Every sudo holds while the returned hold file exists; asked tells whether
// every child asks.
func askingChildren(t *testing.T, cache, tool string, task bool) (outer, inner *deployFixture, askHold, seen string, asked func() bool) {
	t.Helper()
	state := t.TempDir()
	askHold, seen = filepath.Join(state, "ask-hold"), filepath.Join(state, "seen")
	sudo := holdWhile(askHold, 1) + "exit 0"
	var calls []string
	script := filepath.Join(state, "children.sh")
	body := `look() { sha256sum < ` + yamlQuote(tool) + ` | cut -c1-16 >> ` + yamlQuote(seen) + `; }
look
pids=
`
	inner = deployRepo(t)
	inner.env = append(inner.env, "XDG_CACHE_HOME="+cache)
	inner.mustGraft("deploy", "test")
	calls = append(calls, inner.fakeSudoScript(t, sudo))
	var env []string
	for _, kv := range inner.env {
		env = append(env, shellQuoted(kv))
	}
	body += "(cd " + shellQuoted(inner.work) + " && exec env " + strings.Join(env, " ") + " graft deploy prod) & pids=\"$pids $!\"\n"
	outer = newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "    test:\n      env: local\n      run: [sh, deploy.sh]", "    test:\n      env: local\n      run: [sh, "+yamlQuote(script)+"]", 1)
		return cfg + "tasks:\n  guarded:\n    confirm: sudo\n    run: [[\"true\"]]\n"
	})
	outer.env = append(outer.env, "XDG_CACHE_HOME="+cache)
	if task {
		calls = append(calls, outer.fakeSudoScript(t, sudo))
		body += "(cd " + shellQuoted(outer.work) + " && exec graft guarded) & pids=\"$pids $!\"\n"
	}
	writeFile(t, script, body+`for p in $pids; do wait "$p" || exit 1; done
look
`)
	asked = func() bool {
		for _, file := range calls {
			data, err := os.ReadFile(file)
			if err != nil || !strings.Contains(string(data), "-v -p ") {
				return false
			}
		}
		return true
	}
	return outer, inner, askHold, seen, asked
}

// waitingInstall is a tool repository with a new build, to install over an
// old file at tool.
func waitingInstall(t *testing.T, cache string) (*fixture, string) {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "bin")
	f := installRepo(t, dest)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	tool := filepath.Join(dest, "tool")
	writeFile(t, tool, "old\n")
	return f, tool
}

// A deploy nested in a step of another deploy asks a person: the outer
// deploy's step runs meanwhile, so the outer slot stays, and an install
// waits for it, naming what asks inside it. Once the person confirms and
// the outer deploy ends, the install writes.
func TestNestedConfirmHoldsTheChainAndSaysSo(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	f, tool := waitingInstall(t, cache)
	outer, inner, askHold, _, asked := askingChildren(t, cache, tool, false)
	letGo := hold(t, askHold)
	deploy := startGraft(t, outer.fixture, "deploy", "test")
	waitFor(t, asked)
	install := startGraft(t, f, "install-only")
	want := "graft: install: the deploy to prod (project " + inner.work + ") waits for a person to confirm it inside a step of deploy project " + outer.work + " target test\n"
	waitFor(t, func() bool { return strings.Contains(install.out.String(), want) })
	if out := install.out.String(); !strings.Contains(out, "graft: install: waiting for deploy: project "+outer.work+" target test\n") {
		t.Errorf("the install does not wait for the outer deploy:\n%s", out)
	}
	select {
	case err := <-install.done:
		t.Fatalf("the install went on under a nested confirmation (%v):\n%s", err, install.out.String())
	default:
	}
	letGo()
	deploy.end(t)
	install.end(t)
	if got := readBytes(t, tool); string(got) != string(readBytes(t, f.path("bin/tool"))) {
		t.Error("the install did not write once the outer deploy ended")
	}
}

// A task of a deploy run as a graft of its own and a deploy nested in it
// ask a person while the parent deploy's step runs: an install waits for
// the parent, names both, and the parent's step sees the old file before
// and after; the install writes once the parent ends.
func TestInstallWaitsForAParentWhileItsChildrenAsk(t *testing.T) {
	skipWaitInShort(t)
	cache := shortCache(t)
	t.Setenv("XDG_CACHE_HOME", cache)
	f, tool := waitingInstall(t, cache)
	old := shortHash(readBytes(t, tool))
	outer, inner, askHold, seen, asked := askingChildren(t, cache, tool, true)
	letGo := hold(t, askHold)
	deploy := startGraft(t, outer.fixture, "deploy", "test")
	waitFor(t, asked)
	install := startGraft(t, f, "install-only")
	inside := " waits for a person to confirm it inside a step of deploy project " + outer.work + " target test"
	for _, what := range []string{"task guarded", "the deploy to prod (project " + inner.work + ")"} {
		waitFor(t, func() bool { return strings.Contains(install.out.String(), what+inside) })
	}
	if out := install.out.String(); !strings.Contains(out, "graft: install: waiting for deploy: project "+outer.work+" target test\n") || strings.Contains(out, "not waiting") {
		t.Errorf("the install does not wait for the parent alone:\n%s", out)
	}
	select {
	case err := <-install.done:
		t.Fatalf("the install went on while the parent's children ask (%v):\n%s", err, install.out.String())
	default:
	}
	letGo()
	deploy.end(t)
	install.end(t)
	if got := strings.Split(strings.TrimSpace(readFile(t, seen)), "\n"); !slices.Equal(got, []string{old, old}) {
		t.Errorf("the parent's step saw %q, want the old file %s before and after", got, old)
	}
	if got := readBytes(t, tool); string(got) != string(readBytes(t, f.path("bin/tool"))) {
		t.Error("the install did not write once the parent ended")
	}
}
