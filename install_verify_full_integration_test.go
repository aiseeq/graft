package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const installVerifyRefusal = "install: full verification is missing on "

// installVerify is a project whose install task requires the full run of
// unit; the gate and the tasks write their names to a log outside it.
type installVerify struct {
	*fixture
	// While the file red exists, unit fails.
	log, dest, red string
}

// newInstallVerify commits the project. unit is the rest of the unit task
// after its step; more tasks follow the install task.
func newInstallVerify(t *testing.T, unit, more string) *installVerify {
	t.Helper()
	dir := t.TempDir()
	p := &installVerify{log: filepath.Join(dir, "log"), dest: filepath.Join(dir, "bin"), red: filepath.Join(dir, "red")}
	step := func(name string) string { return helperStep("append", p.log, name) }
	replace := strings.NewReplacer("DEST", yamlQuote(p.dest), "BUILD", step("build"), "UNIT", step("unit"), "RED", p.red)
	p.fixture = fileReleaseRepo(t, false, replace.Replace(`gate: [`+step("gate")+`]
verify: {full: [unit]}
tasks:
  unit:
    run: [UNIT, {sh: 'test ! -e RED'}]
`+unit+`  build:
    run: [BUILD]
  install:
    verify: full
    deps: [build]
    run: [{install: run.sh, to: DEST}]
`+more))
	p.write("run.sh", "#!/bin/sh\necho one\n")
	p.write(".gitignore", "input\n*.input\n")
	p.mustPlainCommit("feat: program")
	p.git("push", "-q", "origin", "main")
	return p
}

// ran is what the log holds, and empties it.
func (p *installVerify) ran() string {
	p.t.Helper()
	data, err := os.ReadFile(p.log)
	if os.IsNotExist(err) {
		return ""
	}
	if err == nil {
		err = os.Remove(p.log)
	}
	if err != nil {
		p.t.Fatal(err)
	}
	return strings.Join(strings.Fields(string(data)), " ")
}

func (p *installVerify) installed() bool {
	_, err := os.Stat(filepath.Join(p.dest, "run.sh"))
	return err == nil
}

// refused runs the command and wants the refusal before anything ran.
func (p *installVerify) refused(args ...string) string {
	p.t.Helper()
	out, code := p.graft("", args...)
	if code == 0 || !strings.Contains(out, installVerifyRefusal) || !strings.Contains(out, "\n  unit: run graft unit --no-cache") {
		p.t.Fatalf("graft %s should refuse and name the full run, exit %d:\n%s", strings.Join(args, " "), code, out)
	}
	if strings.Contains(out, "commit what it needs") {
		p.t.Errorf("the refusal blames the clean clone:\n%s", out)
	}
	if ran := p.ran(); ran != "" || p.installed() {
		p.t.Fatalf("the refused install ran %q, installed %v", ran, p.installed())
	}
	return out
}

func (p *installVerify) wantRan(want string) {
	p.t.Helper()
	if got := p.ran(); got != want {
		p.t.Fatalf("ran %q, want %q", got, want)
	}
}

func TestInstallVerifyFullRequiresRunOnTree(t *testing.T) {
	p := newInstallVerify(t, "", "")
	if out := p.refused("install"); strings.Contains(out, "uncommitted changes, which") {
		t.Errorf("a clean tree is said to have changes:\n%s", out)
	}
	p.mustGraft("unit", "--no-cache")
	p.wantRan("unit")
	p.mustGraft("install")
	p.wantRan("gate build")
	if !p.installed() {
		t.Fatal("the verified install put nothing in place")
	}
	// The gate is skipped by its pass, as in any install.
	p.mustGraft("install")
	p.wantRan("build")
}

// The version a release commits is masked, and what Git ignores is read in
// the main tree: the clean clone has neither the file nor its record.
func TestInstallVerifyFullCountsRunBeforeRelease(t *testing.T) {
	p := newInstallVerify(t, "    cache: {files: [input], commands: [[./tool.input], [cat, input]]}\n", "")
	p.write("input", "one\n")
	p.write("tool.input", "#!/bin/sh\necho tool\n")
	if err := os.Chmod(p.path("tool.input"), 0o755); err != nil {
		t.Fatal(err)
	}
	p.mustGraft("unit")
	p.mustGraft("release", "--patch")
	p.ran()
	head := p.git("rev-parse", "HEAD")
	p.mustGraft("install")
	if ran := p.ran(); strings.Contains(ran, "unit") || !p.installed() {
		t.Fatalf("install after the release ran %q, installed %v", ran, p.installed())
	}
	if got := p.git("rev-parse", "HEAD"); got != head || p.read("VERSION") != "0.7.1\n" {
		t.Fatalf("the fixture released nothing or the install moved HEAD: VERSION %q", p.read("VERSION"))
	}
	if err := os.RemoveAll(p.dest); err != nil {
		t.Fatal(err)
	}
	p.write("input", "two\n")
	p.refused("install")
}

// Only the check reads the ignored files of the main tree: a test in the deps
// runs in the clone, without them, so its pass from the main tree is another.
func TestInstallVerifyFullLeavesTheDepsInTheClone(t *testing.T) {
	p := newInstallVerify(t, "", "")
	probe := `  probe:
    tests: jest
    cache: {files: [input]}
    run:
      - ` + helperStep("append", p.log, "probe") + `
      - sh: 'printf "%s" "{\"testResults\":[{\"name\":\"$PWD/run.sh\",\"status\":\"passed\",\"assertionResults\":[{\"fullName\":\"works\",\"status\":\"passed\"}]}]}" > "$GRAFT_TEST_REPORT"'
  build:
`
	p.write(".graft.yaml", strings.NewReplacer("  build:\n", probe, "deps: [build]", "deps: [probe]").Replace(p.read(".graft.yaml")))
	p.mustPlainCommit("test: a tested dep")
	p.write("input", "one\n")
	p.mustGraft("unit")
	p.mustGraft("probe")
	p.mustGraft("probe")
	p.wantRan("unit probe")
	p.mustGraft("install")
	p.wantRan("gate probe")
}

func TestInstallVerifyFullRefusesUnreadableRecords(t *testing.T) {
	p := newInstallVerify(t, "", "")
	cache := t.TempDir()
	p.env = append(p.env, "XDG_CACHE_HOME="+cache)
	if err := os.MkdirAll(filepath.Join(cache, "graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "graft", "passed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := p.graft("", "install")
	if code == 0 || !strings.Contains(out, "install: looking for full verification: listing task cache records") {
		t.Fatalf("install should refuse without readable records, exit %d:\n%s", code, out)
	}
	p.wantRan("")
}

func TestInstallVerifyFullRefusesNewerRedRun(t *testing.T) {
	p := newInstallVerify(t, "", "")
	p.mustGraft("unit")
	if err := os.WriteFile(p.red, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := p.graft("", "unit"); code == 0 {
		t.Fatalf("the red run passed:\n%s", out)
	}
	p.ran()
	p.refused("install")
}

// HEAD is what gets installed: a run on other content does not count, and a
// run on HEAD counts whatever the tree has now.
func TestInstallVerifyFullGoesByHeadNotByTheTree(t *testing.T) {
	p := newInstallVerify(t, "", "")
	p.write("run.sh", "#!/bin/sh\necho two\n")
	p.mustGraft("unit")
	p.ran()
	out := p.refused("install")
	if !strings.Contains(out, "uncommitted changes, which the install leaves out: commit or clean the tree first") {
		t.Errorf("the refusal does not say why the run on this tree is not enough:\n%s", out)
	}
	p.mustPlainCommit("feat: second program")
	p.write("run.sh", "#!/bin/sh\necho three\n")
	p.mustGraft("install")
	p.wantRan("gate build")
	if data := readBytes(t, filepath.Join(p.dest, "run.sh")); !strings.Contains(string(data), "echo two") {
		t.Fatalf("installed %q, want HEAD's", data)
	}
}

// A linked worktree installs from the tree itself, not from a clone.
func TestInstallVerifyFullFromLinkedWorktree(t *testing.T) {
	p := newInstallVerify(t, "", "")
	linked := filepath.Join(p.base, "linked")
	p.git("worktree", "add", "-q", "-b", "side", linked)
	p.work = linked
	p.refused("install")
	p.mustGraft("unit")
	p.wantRan("unit")
	p.mustGraft("install")
	p.wantRan("gate build")
}

// A task below another install task, or a step of the gate, requires the run
// as well.
func TestInstallVerifyFullHoldsForNestedInstall(t *testing.T) {
	p := newInstallVerify(t, "", `  outer:
    deps: [install]
    run: [{install: run.sh, to: DEST}]
`)
	out, code := p.graft("", "outer")
	if code == 0 || !strings.Contains(out, installVerifyRefusal) || p.installed() {
		t.Fatalf("the nested install should refuse, exit %d:\n%s", code, out)
	}
	p.wantRan("gate")
	p.mustGraft("unit")
	p.ran()
	p.mustGraft("outer")

	p.write(".graft.yaml", strings.Replace(p.read(".graft.yaml"), "gate: [", "gate: [{task: install}, ", 1))
	p.mustPlainCommit("test: the gate installs")
	p.ran()
	if out, code := p.graft("", "gate"); code == 0 || !strings.Contains(out, installVerifyRefusal) {
		t.Fatalf("an install step of the gate should refuse, exit %d:\n%s", code, out)
	}
	p.wantRan("")
	p.mustGraft("unit")
	p.ran()
	// Bounded: a gate that started the gate of the install would wait for itself.
	startGraft(t, p.fixture, "gate").end(t)
	p.wantRan("build gate")
}

// A raise would put a tree in place that no full run has seen.
func TestInstallVerifyFullKeepsModules(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), latestConfig, "Old")
	f.prepareModuleInstall()
	f.write(".graft.yaml", strings.Replace(f.read(".graft.yaml"), "\ntasks:\n  install:\n", "\nverify: {full: [unit]}\ntasks:\n  unit:\n    run: ["+helperStep("ok")+"]\n  install:\n    verify: full\n", 1))
	f.mustPlainCommit("test: require the full run")
	head := f.git("rev-parse", "HEAD")
	out, code := f.graft("", "install")
	if code == 0 || !strings.Contains(out, installVerifyRefusal) || strings.Contains(out, "raised modules:") {
		t.Fatalf("install without a full run should refuse and raise nothing, exit %d:\n%s", code, out)
	}
	f.mustGraft("unit")
	out = f.mustGraft("install")
	if !strings.Contains(out, "graft: install: modules not raised: verify: full installs the tree the full run passed on") || strings.Contains(out, "raised modules:") {
		t.Errorf("the verified install does not say that it holds the modules:\n%s", out)
	}
	if got := f.git("rev-parse", "HEAD"); got != head {
		t.Errorf("install moved HEAD to %s, want %s", got, head)
	}
}
