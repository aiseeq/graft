package main

import (
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	akitproc "github.com/aiseeq/akit/proc"
)

// The pair tests run this graft beside the graft of the previous release on
// one machine: an install and a deploy of either kind never leave a step
// seeing a mixed set. The previous release is built from its tag; without
// the repository's history (a copy on a remote host) they skip.

// previousGraft is the graft of the tag before HEAD, built once per tag and
// machine into the user cache.
func previousGraft(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat(".git"); err != nil {
		t.Skip("no .git here: the pair test needs the tag")
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).Output()
		if err != nil {
			t.Fatalf("git %s: %v", strings.Join(args, " "), err)
		}
		return strings.TrimSpace(string(out))
	}
	tag := git("describe", "--tags", "--abbrev=0", "HEAD^")
	sha := git("rev-parse", tag+"^{commit}")
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(cache, "graft-test", "pair", sha, "graft")
	if _, err := os.Stat(bin); err == nil {
		return bin
	}
	src := t.TempDir()
	archive := exec.Command("sh", "-c", `git archive "$1" | tar -x -C "$2"`, "sh", tag, src)
	if out, err := archive.CombinedOutput(); err != nil {
		t.Fatalf("unpacking %s: %v\n%s", tag, err, out)
	}
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	// Built beside its place and renamed: two tests building at once leave
	// one whole binary.
	tmp := bin + ".tmp-" + rand.Text()
	build := exec.Command("go", "build", "-trimpath", "-ldflags", "-X main.buildVersion="+strings.TrimPrefix(tag, "v"), "-o", tmp, ".")
	build.Dir = src
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building graft %s: %v\n%s", tag, err, out)
	}
	if err := os.Rename(tmp, bin); err != nil {
		t.Fatal(err)
	}
	return bin
}

// startBinary runs bin, a graft, in the work tree in the background as
// startGraft runs this one.
func startBinary(t *testing.T, bin string, f *fixture, args ...string) *runningGraft {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = f.work
	cmd.Env = append(slices.Clone(testEnv), f.env...)
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	g := &runningGraft{args: append([]string{"(" + filepath.Base(filepath.Dir(bin)) + ")"}, args...), out: out, cmd: cmd, done: make(chan error, 1)}
	go func() { g.done <- cmd.Wait() }()
	t.Cleanup(func() { stopTestChild(cmd) })
	return g
}

// pairRsync is a stand-in rsync for both grafts: the previous one copies
// each file to host:file, this one the set to host:directory/. It holds
// the copy while rsync-hold exists.
func pairRsync(host, hold, started string) string {
	return "#!/bin/sh\n" +
		"if [ -e " + yamlQuote(hold) + " ]; then echo started > " + yamlQuote(started) + "; fi\n" +
		holdWhile(hold, 12) +
		`n=$#; i=0; skip=0; srcs=
for a; do
  i=$((i + 1))
  if [ $skip = 1 ]; then skip=0; continue; fi
  case "$a" in -e) skip=1; continue;; -*) continue;; esac
  if [ $i = $n ]; then dst=$a; else srcs="$srcs $a"; fi
done
to="` + host + `${dst#*:}"
case "$to" in
*/) mkdir -p "$to" || exit 1; for s in $srcs; do cp -p "$s" "$to" || exit 1; done ;;
*) mkdir -p "$(dirname "$to")" && cp -p $srcs "$to.rsync-tmp" && mv -f "$to.rsync-tmp" "$to" || exit 1 ;;
esac
`
}

// TestPairOfGrafts: the set is two binaries here and on host pc. With the
// previous graft beside this one:
//  1. an install of the previous graft copying to its host: a deploy of
//     this one waits for it and sees the new set;
//  2. a step of a deploy of this graft running: an install of the previous
//     one waits for the deploy, the step sees the old set (M3 of adversary
//     4);
//  3. an install of this graft cut short on the host in the middle of its
//     renames, then an install of the previous graft over it: the next
//     deploy of this graft finds the set overtaken here and on the host,
//     leaves it as is and sees it whole (M2 of adversary 4);
//  4. a deploy of the previous graft whose step runs an install of this
//     one, beside a deploy of this graft whose step runs one too: neither
//     stands on the other for good, and the set ends whole (HIGH of review
//     2, scenario 3 of the design);
//  5. a deploy of this graft inside a deploy of the previous one, its step
//     running: an install of this graft waits for it, and the step sees
//     the old set (scenario 4 of the design).
//
// Every graft here, the deploys' steps included, finds the stand-in ssh
// and rsync first on PATH: none reaches a real host.
func TestPairOfGrafts(t *testing.T) {
	previous := previousGraft(t)
	sf := newSetFixture(t)
	cache, f, state, host, files, set := sf.cache, sf.f, sf.state, sf.host, sf.files, sf.set

	rsyncHold, rsyncStarted := filepath.Join(state, "rsync-hold"), filepath.Join(state, "rsync-started")
	mvKill, shell := filepath.Join(state, "mv-kill"), filepath.Join(state, "shell")
	fake := filepath.Join(state, "fakebin")
	writeFile(t, filepath.Join(fake, "rsync"), pairRsync(host, rsyncHold, rsyncStarted))
	// The host's mv: while mv-kill exists, the mv of tool in this graft's
	// renames on the host names the shell of the renames, which the test
	// kills, and moves nothing.
	writeFile(t, filepath.Join(fake, "mv"), "#!/bin/sh\n"+
		"if [ -e "+yamlQuote(mvKill)+" ]; then case \"$2$3$4\" in *.graft-install-*/tool*)\n"+
		"  echo $PPID > "+yamlQuote(shell+".tmp")+" && PATH=/usr/bin:/bin mv "+yamlQuote(shell+".tmp")+" "+yamlQuote(shell)+"\n"+
		holdWhile(mvKill, 1)+"  exit 1;; esac; fi\n"+
		"PATH=/usr/bin:/bin exec mv \"$@\"\n")
	for _, name := range []string{"rsync", "mv"} {
		if err := os.Chmod(filepath.Join(fake, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFakeSSH(t, fake, host, "")
	cfgDir := t.TempDir()
	writeUserConfig(t, cfgDir, "install: {hosts: [pc]}\n")
	pathEnv := "PATH=" + fake + string(os.PathListSeparator) + binDir + string(os.PathListSeparator) + os.Getenv("PATH")
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "XDG_CONFIG_HOME="+cfgDir, pathEnv)

	seen, script := filepath.Join(state, "seen"), filepath.Join(state, "look.sh")
	stepHold, ready := filepath.Join(state, "step-hold"), filepath.Join(state, "deploy-ready")
	var paths []string
	for _, file := range files {
		paths = append(paths, yamlQuote(file))
	}
	writeFile(t, script, `look() { echo $(for p in `+strings.Join(paths, " ")+`; do sha256sum < "$p" | cut -c1-16; done) >> `+yamlQuote(seen)+`; }
look
if [ "$1" = run ] && [ -e `+yamlQuote(stepHold)+` ]; then
  echo ready > `+yamlQuote(ready)+`
`+holdWhile(stepHold, 3)+`  look
fi
`)
	// inst.sh is the step of the deploys inst and inst2: an install of this
	// graft of the set; inst holds first while inst-hold exists.
	instHold, instReady, inst2Ready := filepath.Join(state, "inst-hold"), filepath.Join(state, "inst-ready"), filepath.Join(state, "inst2-ready")
	instScript := filepath.Join(state, "inst.sh")
	writeFile(t, instScript, `if [ "$1" = inst ]; then
  echo ready > `+yamlQuote(instReady)+`
`+holdWhile(instHold, 3)+`else
  echo ready > `+yamlQuote(inst2Ready)+`
fi
cd `+yamlQuote(f.work)+` && XDG_CONFIG_HOME=`+yamlQuote(cfgDir)+` exec graft install-only
`)
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(deployConfig(state, q), "    test:\n      env: local\n      run: [sh, deploy.sh]", "    test:\n      env: local\n      deps: [first]\n      run: [sh, "+yamlQuote(script)+", run]", 1)
		cfg = strings.Replace(cfg, "  targets:\n", "  targets:\n"+
			"    inst: {env: local, run: [sh, "+yamlQuote(instScript)+", inst], deployed_sha: {path: "+q("inst-sha")+"}}\n"+
			"    inst2: {env: local, run: [sh, "+yamlQuote(instScript)+", inst2], deployed_sha: {path: "+q("inst2-sha")+"}}\n"+
			"    outer: {env: local, run: [graft, deploy, --redeploy, test], deployed_sha: {path: "+q("outer-sha")+"}}\n", 1)
		return cfg + "tasks:\n  first:\n    run: [[sh, " + yamlQuote(script) + "]]\n"
	})
	// The deploys and the grafts their steps run take the stand-ins first
	// too: without them a step on the host would reach a real one.
	d.env = append(d.env, "XDG_CACHE_HOME="+cache, pathEnv)

	deploys := 0
	startDeploy := func() *runningGraft {
		t.Helper()
		if deploys++; deploys == 1 {
			return startGraft(t, d.fixture, "deploy", "test")
		}
		return startGraft(t, d.fixture, "deploy", "--redeploy", "test")
	}
	next := func(n int) string {
		t.Helper()
		f.write("main.go", fmt.Sprintf("package main\n\nfunc main() { println(\"tool %d\") }\n", n))
		f.write("helper/main.go", fmt.Sprintf("package main\n\nfunc main() { println(\"helper %d\") }\n", n))
		f.git("commit", "-q", "-am", fmt.Sprintf("version %d", n))
		f.mustGraft("build")
		for _, path := range []string{seen, rsyncStarted, ready, instReady, inst2Ready} {
			removeIfThere(t, path)
		}
		return set(readBytes(t, f.path("bin/tool")), readBytes(t, f.path("bin/helper")))
	}
	now := func() string {
		t.Helper()
		return set(readBytes(t, files[0]), readBytes(t, files[1]))
	}
	check := func(order string, want ...string) {
		t.Helper()
		got := strings.Split(strings.TrimSpace(readFile(t, seen)), "\n")
		if !slices.Equal(got, want) {
			t.Fatalf("%s: the deploy saw %q, want %q", order, got, want)
		}
		if here := now(); here != set(readBytes(t, files[2]), readBytes(t, files[3])) {
			t.Fatalf("%s: the host's set differs from the set here", order)
		}
	}

	fresh := next(1)
	letCopyGo := hold(t, rsyncHold)
	install := startBinary(t, previous, f, "install-only")
	waitForFile(t, rsyncStarted)
	deploy := startDeploy()
	waitFor(t, func() bool {
		return strings.Contains(deploy.out.String(), "graft: waiting for install to finish replacing ") && strings.Contains(deploy.out.String(), " (an older graft)\n")
	})
	letCopyGo()
	install.end(t)
	deploy.end(t)
	check("a deploy starting while the previous graft copies to its host", fresh, fresh)

	old, fresh := fresh, next(2)
	letStepGo := hold(t, stepHold)
	deploy = startDeploy()
	waitForFile(t, ready)
	install = startBinary(t, previous, f, "install-only")
	waitFor(t, func() bool {
		return strings.Contains(install.out.String(), "graft: install: waiting for deploy: project ") && strings.Contains(install.out.String(), " target test")
	})
	letStepGo()
	deploy.end(t)
	install.end(t)
	check("an install of the previous graft starting during a step", old, old, old)
	if now() != fresh {
		t.Fatal("the install of the previous graft did not write after the deploy")
	}

	next(3)
	letKill := hold(t, mvKill)
	install = startGraft(t, f, "install-only")
	waitForFile(t, shell)
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, shell)))
	if err != nil {
		t.Fatal(err)
	}
	if err := akitproc.SignalDescendant(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	letKill()
	out := install.end(t)
	if !strings.Contains(out, "pc may hold part of the set helper, tool") {
		t.Fatalf("the install cut short on the host did not say so:\n%s", out)
	}
	if host := set(readBytes(t, files[2]), readBytes(t, files[3])); host == now() {
		t.Fatal("the renames on the host were not cut short")
	}
	third := next(4)
	install = startBinary(t, previous, f, "install-only")
	install.end(t)
	if now() != third {
		t.Fatal("the install of the previous graft did not write")
	}
	deploy = startDeploy()
	said := deploy.end(t)
	for _, want := range []string{"graft: an install of helper, tool cut short was overtaken: ", "graft: install to pc: the set there was overtaken ("} {
		if !strings.Contains(said, want) {
			t.Errorf("the deploy did not say %q:\n%s", want, said)
		}
	}
	check("a deploy after the previous graft wrote over an install cut short", third, third)
	if entries, err := os.ReadDir(filepath.Join(host, sf.dest)); err != nil {
		t.Fatal(err)
	} else {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".graft-install-") {
				t.Errorf("left on the host: %s", e.Name())
			}
		}
	}

	sixth := next(6)
	letInstGo := hold(t, instHold)
	outerInst := startBinary(t, previous, d.fixture, "deploy", "inst")
	waitForFile(t, instReady)
	besideInst := startGraft(t, d.fixture, "deploy", "inst2")
	waitForFile(t, inst2Ready)
	waitFor(t, func() bool { return strings.Contains(besideInst.out.String(), "graft: install: ") })
	letInstGo()
	outerInst.end(t)
	besideInst.end(t)
	if now() != sixth || set(readBytes(t, files[2]), readBytes(t, files[3])) != sixth {
		t.Fatal("the installs inside a deploy of each graft did not leave the new set whole here and on the host")
	}

	old, fresh = sixth, next(7)
	letStepGo = hold(t, stepHold)
	outer := startBinary(t, previous, d.fixture, "deploy", "outer")
	waitForFile(t, ready)
	install = startGraft(t, f, "install-only")
	waitFor(t, func() bool {
		return strings.Contains(install.out.String(), "graft: install: waiting for deploy: ") && strings.Contains(install.out.String(), " target test")
	})
	letStepGo()
	outer.end(t)
	install.end(t)
	check("a deploy of this graft inside one of the previous, an install during its step", old, old, old)
	if now() != fresh {
		t.Fatal("the install did not write after the deploy inside the previous one")
	}
}
