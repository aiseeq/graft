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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// hide writes files that Git ignores by a rule outside the tree.
func (p *installVerify) hide(names ...string) {
	p.t.Helper()
	p.write(".git/info/exclude", "*.go\n")
	for _, name := range names {
		p.write(name, "package projecta\n")
	}
}

// unitRuns gives unit another check instead of its test for the red file.
func (p *installVerify) unitRuns(command string) {
	p.t.Helper()
	p.write(".graft.yaml", strings.Replace(p.read(".graft.yaml"), "test ! -e "+p.red, command, 1))
	p.mustPlainCommit("test: another check")
}

const ignoredSourceRefusal = "\n  unit: a run with ignored.go, a source Git ignores, does not count: commit the file (git add -f), remove it before the run, or name it in cache.files of the task\n"

// A green run may owe its result to a source Git ignores, at its start or its
// end, which the commit lacks: what became of the file since changes nothing.
func TestInstallVerifyFullRefusesRunWithIgnoredSource(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		unit    string
		before  bool // the file is there before the run
		since   func(p *installVerify) error
		present bool // and at the install
	}{
		"present":            {unit: "test -e ignored.go", before: true, present: true},
		"removed since":      {unit: "test -e ignored.go", before: true, since: func(p *installVerify) error { return os.Remove(p.path("ignored.go")) }},
		"removed by the run": {unit: "rm ignored.go", before: true},
		"made by the run":    {unit: "echo package projecta > ignored.go", since: func(p *installVerify) error { return os.Remove(p.path("ignored.go")) }},
	} {
		t.Run(name, func(t *testing.T) {
			p := newInstallVerify(t, "", "")
			p.unitRuns(tc.unit)
			p.hide()
			if tc.before {
				p.hide("ignored.go")
			}
			p.mustGraft("unit")
			p.wantRan("unit")
			if tc.since != nil {
				if err := tc.since(p); err != nil {
					t.Fatal(err)
				}
			}
			if out := p.refused("install"); !strings.Contains(out, ignoredSourceRefusal) {
				t.Errorf("the refusal does not name the file and the ways out:\n%s", out)
			}
			if _, err := os.Stat(p.path("ignored.go")); (err == nil) != tc.present {
				t.Errorf("the fixture left ignored.go: %v", err)
			}
		})
	}
}

// The first refusal warns of the file, before a full run is spent on a tree
// that has it. The run without it then counts, whatever appears later: the
// clone has none of it.
func TestInstallVerifyFullWarnsOfIgnoredSourceBeforeTheRun(t *testing.T) {
	t.Parallel()
	p := newInstallVerify(t, "", "")
	p.hide("ignored.go")
	if out := p.refused("install"); !strings.Contains(out, ignoredSourceRefusal) {
		t.Errorf("the refusal does not name the file:\n%s", out)
	}
	if err := os.Remove(p.path("ignored.go")); err != nil {
		t.Fatal(err)
	}
	if out := p.refused("install"); strings.Contains(out, "Git ignores") {
		t.Errorf("the refusal names a file nothing had:\n%s", out)
	}
	p.mustGraft("unit", "--no-cache")
	p.hide("ignored.go")
	p.ran()
	p.mustGraft("install")
	p.wantRan("gate build")
	// A run with the file neither counts nor takes the good one back, unless
	// it fails.
	p.mustGraft("unit", "--no-cache")
	p.ran()
	p.mustGraft("install")
	p.wantRan("build")
	if err := os.RemoveAll(p.dest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.red, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := p.graft("", "unit", "--no-cache"); code == 0 {
		t.Fatalf("the red run passed:\n%s", out)
	}
	p.ran()
	p.refused("install")
}

// An install from the tree itself builds what is there now.
func TestInstallVerifyFullRefusesIgnoredSourceInTheTreeItInstalls(t *testing.T) {
	t.Parallel()
	p := newInstallVerify(t, "", "")
	p.hide()
	linked := filepath.Join(p.base, "linked")
	p.git("worktree", "add", "-q", "-b", "side", linked)
	p.work = linked
	p.mustGraft("unit")
	p.wantRan("unit")
	p.write("ignored.go", "package projecta\n")
	if out := p.refused("install"); !strings.Contains(out, ignoredSourceRefusal) {
		t.Errorf("the refusal does not name the file:\n%s", out)
	}
	if err := os.Remove(p.path("ignored.go")); err != nil {
		t.Fatal(err)
	}
	p.mustGraft("install")
	p.wantRan("gate build")
}

// What the task or its dep names in cache.files is read in the main tree on
// purpose and is part of the key of the run.
func TestInstallVerifyFullTakesDeclaredIgnoredSource(t *testing.T) {
	t.Parallel()
	for name, linked := range map[string]bool{"clone": false, "tree": true} {
		t.Run(name, func(t *testing.T) {
			p := newInstallVerify(t, "    cache: {files: [./gen/own.go]}\n    deps: [dep]\n", "  dep:\n    cache: {files: [dep.go]}\n    run: [[true]]\n")
			p.hide()
			if linked {
				tree := filepath.Join(p.base, "linked")
				p.git("worktree", "add", "-q", "-b", "side", tree)
				p.work = tree
			}
			p.write("gen/own.go", "package gen\n")
			p.write("dep.go", "package projecta\n")
			p.mustGraft("unit")
			p.wantRan("unit")
			p.mustGraft("install")
			p.wantRan("gate build")
			if err := os.RemoveAll(p.dest); err != nil {
				t.Fatal(err)
			}
			p.write("ignored.go", "package projecta\n")
			p.mustGraft("unit", "--no-cache")
			p.ran()
			if err := os.Remove(p.path("gen/own.go")); err != nil {
				t.Fatal(err)
			}
			if out := p.refused("install"); !strings.Contains(out, ignoredSourceRefusal) {
				t.Errorf("a declared file hides an undeclared one:\n%s", out)
			}
		})
	}
}

// Only an install asks for a tree without such files, and only a project with
// an install task looks for them.
func TestIgnoredSourceLeavesOtherVerificationAlone(t *testing.T) {
	t.Parallel()
	p := newInstallVerify(t, "", "")
	cache := t.TempDir()
	p.env = append(p.env, "XDG_CACHE_HOME="+cache)
	marked := func() bool {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(cache, "graft", "passed", "run-*.json"))
		if err != nil || len(files) != 1 {
			t.Fatalf("want one record, got %q, %v", files, err)
		}
		data := string(readBytes(t, files[0]))
		if err := os.Remove(files[0]); err != nil {
			t.Fatal(err)
		}
		return strings.Contains(data, "ignored_source")
	}
	p.hide("ignored.go")
	p.mustGraft("unit")
	if out := p.mustGraft("verify", "--full"); strings.Contains(out, "Git ignores") {
		t.Errorf("graft verify --full does not take the run:\n%s", out)
	}
	if !marked() {
		t.Error("the record does not name the file")
	}
	config := p.read(".graft.yaml")
	before, _, _ := strings.Cut(config, "  install:\n")
	p.write(".graft.yaml", before)
	p.mustGraft("unit")
	if marked() {
		t.Error("a project without an install task looked for ignored sources")
	}
}

// probeTask writes the report of one passed test after the shell command.
func (p *installVerify) probeTask(command string) string {
	return `  probe:
    tests: jest
    cache: tree
    run:
      - ` + helperStep("append", p.log, "probe") + `
      - sh: '` + command + ` && printf "%s" "{\"testResults\":[{\"name\":\"$PWD/run.sh\",\"status\":\"passed\",\"assertionResults\":[{\"fullName\":\"works\",\"status\":\"passed\"}]}]}" > "$GRAFT_TEST_REPORT"'
`
}

// A cached pass is no better proof to an install than the gate's or the full
// run's: tests that need a source Git ignores fail in the clone, without
// verify: full as well.
func TestInstallRunsTestsPassedWithIgnoredSource(t *testing.T) {
	t.Parallel()
	p := newInstallVerify(t, "", "  plain:\n    cache: tree\n    run: [[true]]\n")
	p.write(".graft.yaml", strings.NewReplacer("    verify: full\n", "", "deps: [build]", "deps: [probe]").Replace(p.read(".graft.yaml"))+p.probeTask("test -e ignored.go"))
	p.mustPlainCommit("test: a tested dep")
	p.hide("ignored.go")
	for range 2 {
		if out := p.mustGraft("probe"); !strings.Contains(out, "graft: probe: passed with ignored.go, a source Git ignores, in the tree: neither the cache nor an install counts this run") {
			t.Errorf("the run does not say why it is not kept:\n%s", out)
		}
		p.wantRan("probe")
		if out := p.mustGraft("plain"); !strings.Contains(out, "graft: plain: passed with ignored.go, a source Git ignores") {
			t.Errorf("a task without tests is kept:\n%s", out)
		}
	}
	if err := os.Remove(p.path("ignored.go")); err != nil {
		t.Fatal(err)
	}
	if out, code := p.graft("", "install"); code == 0 || p.installed() {
		t.Fatalf("installed on a pass that owes its result to an ignored source, exit %d:\n%s", code, out)
	}
	p.wantRan("gate probe")
}

// The source may come after the pass, into the tree that is installed itself.
// A nested repository is no source of this one.
func TestCachedPassDoesNotStandForTreeWithIgnoredSource(t *testing.T) {
	t.Parallel()
	p := newInstallVerify(t, "", "")
	p.write(".graft.yaml", p.read(".graft.yaml")+p.probeTask("true"))
	p.write(".gitignore", "nested/\n*.go\n")
	p.mustPlainCommit("test: a cached task")
	p.git("init", "-q", "nested")
	p.write("nested/main.go", "package main\n")
	p.mustGraft("probe")
	p.wantRan("probe")
	p.mustGraft("probe")
	p.wantRan("")
	p.write("ignored.go", "package projecta\n")
	p.mustGraft("probe")
	p.wantRan("probe")
	if err := os.Remove(p.path("ignored.go")); err != nil {
		t.Fatal(err)
	}
	p.git("commit", "-q", "--allow-empty", "-m", "test: the tree is the same")
	p.mustGraft("probe", "--no-cache")
	p.wantRan("probe")
	p.mustGraft("probe")
	p.wantRan("")
}

// The cache.files of a dep are no part of the key of a task outside
// verify.full, so its pass does not answer for them.
func TestCacheFilesOfADepDoNotExcuseAnIgnoredSource(t *testing.T) {
	t.Parallel()
	p := newInstallVerify(t, "", "  gen:\n    cache: {files: [ignored.go]}\n    run: [[true]]\n")
	p.write(".graft.yaml", strings.NewReplacer("    verify: full\n", "", "deps: [build]", "deps: [probe]").Replace(p.read(".graft.yaml"))+
		strings.Replace(p.probeTask("test -e ignored.go"), "    run:", "    deps: [gen]\n    run:", 1))
	p.mustPlainCommit("test: a dep names the source")
	p.hide("ignored.go")
	if out := p.mustGraft("probe"); !strings.Contains(out, "graft: probe: passed with ignored.go, a source Git ignores") {
		t.Errorf("the run does not say why it is not kept:\n%s", out)
	}
	p.wantRan("probe")
	if out, code := p.graft("", "install"); code == 0 || p.installed() {
		t.Fatalf("installed on a pass whose key lacks the source, exit %d:\n%s", code, out)
	}
}

// A run of the heavy dep would leave no pass while the source is there, so the
// refusal does not send for one.
func TestRefusalOfAHeavyDepWithIgnoredSourceNamesTheWayThatWorks(t *testing.T) {
	t.Parallel()
	p := newInstallVerify(t, "", "  slow:\n    heavy: true\n    cache: tree\n    run: [[true]]\n  light:\n    deps: [slow]\n    run: [[true]]\n")
	out, code := p.graft("", "light")
	if code != 75 || !strings.Contains(out, "Run it explicitly") {
		t.Fatalf("without the source, exit %d:\n%s", code, out)
	}
	p.hide("ignored.go")
	out, code = p.graft("", "light")
	if code != 75 || strings.Contains(out, "Run it explicitly") || !strings.Contains(out, "slow cannot be skipped. Run all of it as heavy: graft light --heavy") {
		t.Fatalf("with the source, exit %d:\n%s", code, out)
	}
}

// A pass from before the install step was kept without the search.
func TestPassFromBeforeTheInstallStepIsNotTaken(t *testing.T) {
	t.Parallel()
	p := newInstallVerify(t, "", "")
	installing := p.read(".graft.yaml")
	probe := strings.Replace(p.probeTask("true"), "cache: tree", "cache: {paths: [run.sh]}", 1)
	p.write(".graft.yaml", dropTask(installing, "install")+probe)
	p.mustPlainCommit("test: no install step")
	p.mustGraft("probe")
	p.wantRan("probe")
	p.mustGraft("probe")
	p.wantRan("")
	p.write(".graft.yaml", installing+probe)
	p.mustPlainCommit("test: an install step")
	p.mustGraft("probe")
	p.wantRan("probe")
}

// dropTask is the config without the task.
func dropTask(cfg, name string) string {
	var kept []string
	drop := false
	for _, line := range strings.SplitAfter(cfg, "\n") {
		if line == "  "+name+":\n" {
			drop = true
			continue
		}
		drop = drop && (strings.HasPrefix(line, "   ") || strings.TrimSpace(line) == "")
		if !drop {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "")
}
