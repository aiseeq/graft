package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCacheMissNamesTheChangedPart(t *testing.T) {
	t.Parallel()
	input := filepath.Join(t.TempDir(), "input")
	writeFile(t, input, "one\n")
	f, statsFile := statsRepo(t, "tasks:\n  verify:\n    cache:\n      files: ["+yamlQuote(input)+"]\n    run: ["+helperStep("ok")+"]\n")
	if _, code := f.graft("", "verify"); code != 0 {
		t.Fatal("first run failed")
	}
	writeFile(t, input, "two\n")
	if _, code := f.graft("", "verify"); code != 0 {
		t.Fatal("second run failed")
	}
	for _, line := range readStats(t, statsFile) {
		if line.Kind == "cache-miss" && line.Task == "verify" {
			if !slices.Contains(line.CacheChanged, "inputs") {
				t.Fatalf("cache miss did not name inputs: %+v", line)
			}
			return
		}
	}
	t.Fatal("no cache-miss stats record")
}

// cacheConfig is a task with cache, a dep, an inner task and inputs from
// outside the tree. .graft.yaml itself is excluded from the tree, so a
// change to a step, dep or inner task must count through the definition.
func cacheConfig(ext, cmdOut, out, check, prep, inner string) string {
	return `cache_exclude: ['docs/**', .graft.yaml]
dotenv: .env
tasks:
  verify:
    cache:
      env: [CACHE_ENV]
      files: [` + yamlQuote(ext) + `]
      commands: [[` + yamlQuote(helperBin) + `, cat, ` + yamlQuote(cmdOut) + `]]
    deps: [prep]
    env: {MODE: '${MODE_SRC}'}
    dotenv: [DOTKEY]
    run:
      - ` + helperStep("append", out, check) + `
      - task: inner
  prep:
    run: [` + helperStep("append", out, prep) + `]
  inner:
    run: [` + helperStep("append", out, inner) + `]
  flaky:
    cache: tree
    run: [` + helperStep("failif", ext) + `]
`
}

// TestTaskCacheSkipsOnlyAnUnchangedRun: a task with cache that passed is
// skipped, deps and inner tasks with it, while the tree, the definition and
// the declared inputs are what they were; a change to any of them runs it.
func TestTaskCacheSkipsOnlyAnUnchangedRun(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	ext, cmdOut, out := filepath.Join(state, "ext.txt"), filepath.Join(state, "cmd.txt"), filepath.Join(state, "out.txt")
	writeFile(t, ext, "ext 1\n")
	writeFile(t, cmdOut, "tool 1\n")
	f, statsFile := statsRepo(t, cacheConfig(ext, cmdOut, out, "check", "prep", "inner"))
	f.write(".gitignore", ".env\n")
	f.write(".env", "DOTKEY=one\n")
	f.write("a.txt", "a\n")
	f.env = append(f.env, "CACHE_ENV=e1", "MODE_SRC=m1")
	f.git("add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "init")

	runs := 0
	expect := func(what string, ran bool, args ...string) {
		t.Helper()
		got, code := f.graft("", append([]string{"verify"}, args...)...)
		if code != 0 {
			t.Fatalf("%s: exit %d\n%s", what, code, got)
		}
		lines := 0
		if data, err := os.ReadFile(out); err == nil {
			lines = strings.Count(string(data), "\n")
		}
		switch {
		case ran && lines != runs+3:
			t.Errorf("%s: want a run of check, prep and inner, %d lines after %d\n%s", what, lines, runs, got)
		case !ran && (lines != runs || !strings.Contains(got, "graft: verify: passed on this tree ")):
			t.Errorf("%s: want a skip, %d lines after %d\n%s", what, lines, runs, got)
		}
		runs = lines
	}
	expect("first run", true)
	expect("nothing changed", false)

	f.write("a.txt", "a2\n")
	expect("a tracked file", true)
	expect("after it", false)
	f.write("b.txt", "b\n")
	expect("an untracked file", true)
	f.write("docs/guide.md", "g\n")
	expect("an excluded path", false)
	f.write(".env", "DOTKEY=two\n")
	expect("a .env value the task gets", true)
	f.write(".env", "DOTKEY=two\nOTHER=x\n")
	expect("a .env value it does not get", false)
	f.env = append(f.env, "MODE_SRC=m2")
	expect("a value of the task's env", true)
	f.env = append(f.env, "CACHE_ENV=e2")
	expect("cache.env", true)
	writeFile(t, ext, "ext 2\n")
	expect("cache.files", true)
	writeFile(t, cmdOut, "tool 2\n")
	expect("cache.commands output", true)
	f.write(".graft.yaml", "schema: 1\nversion:\n  mode: git-tag\n"+cacheConfig(ext, cmdOut, out, "check2", "prep", "inner"))
	expect("a step", true)
	f.write(".graft.yaml", "schema: 1\nversion:\n  mode: git-tag\n"+cacheConfig(ext, cmdOut, out, "check2", "prep2", "inner"))
	expect("a dep", true)
	f.write(".graft.yaml", "schema: 1\nversion:\n  mode: git-tag\n"+cacheConfig(ext, cmdOut, out, "check2", "prep2", "inner2"))
	expect("an inner task", true)
	expect("unchanged again", false)
	expect("--no-cache", true, "--no-cache")

	// A failure is not kept: the task runs until it passes.
	if _, code := f.graft("", "flaky"); code == 0 {
		t.Fatal("flaky passed with the file present")
	}
	if got, code := f.graft("", "flaky"); code == 0 || strings.Contains(got, "passed on this tree") {
		t.Errorf("a failed run was kept:\n%s", got)
	}

	// The skips are in the stats with the time they saved.
	var hits int
	sawStepRepo, sawHitRepo := false, false
	wantRepo := filepath.Join(f.work, ".git")
	for _, l := range readStats(t, statsFile) {
		if l.Kind == "step" {
			if l.Repo != wantRepo {
				t.Errorf("step repo = %q, want %q", l.Repo, wantRepo)
			}
			sawStepRepo = true
		}
		if l.Kind == "cache-hit" {
			hits++
			if l.Task != "verify" || l.Profile == "" || l.WallS <= 0 {
				t.Errorf("cache-hit line: %+v", l)
			}
			if l.Repo != wantRepo {
				t.Errorf("cache-hit repo = %q, want %q", l.Repo, wantRepo)
			}
			sawHitRepo = true
		}
	}
	if hits != 5 {
		t.Errorf("want 5 cache-hit lines, got %d", hits)
	}
	if !sawStepRepo || !sawHitRepo {
		t.Errorf("stats lack repo identity: step=%t cache-hit=%t", sawStepRepo, sawHitRepo)
	}
	if report := f.mustGraft("stats"); !strings.Contains(report, "SAVED") || !strings.Contains(report, "5 runs skipped by the cache") {
		t.Errorf("graft stats:\n%s", report)
	}
	if report := f.mustGraft("stats", "--all", "--by", "repo"); !strings.Contains(report, " in 5") {
		t.Errorf("repository row did not include its cache-hit saves:\n%s", report)
	}
}

// TestTaskCacheIsSharedByWorktrees: a worktree holding the same content
// skips what another one passed.
func TestTaskCacheIsSharedByWorktrees(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "out.txt")
	f, _ := statsRepo(t, "tasks:\n  verify:\n    cache: tree\n    run: ["+helperStep("append", out, "check")+"]\n")
	f.write("a.txt", "a\n")
	f.git("add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "init")
	f.mustGraft("verify")
	other := filepath.Join(f.base, "other")
	f.git("worktree", "add", "-q", "--detach", other)
	got, code := f.exec(other, "", graftBin, "verify")
	if code != 0 || !strings.Contains(got, "passed on this tree") {
		t.Errorf("the other worktree: exit %d\n%s", code, got)
	}
	if data, _ := os.ReadFile(out); string(data) != "check\n" {
		t.Errorf("runs: %q", data)
	}
}

func TestCacheVersionSync(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "out.txt")
	f := tasksRepo(t, "", map[string]string{
		"VERSION":   "1.0.0\n",
		"lock.json": `{"version":"1.0.0","dependency":"old"}`,
	})
	f.write(".graft.yaml", `schema: 1
version:
  mode: file
  file: VERSION
  sync:
    - {path: lock.json, format: json, key: [version]}
tasks:
  verify:
    cache: tree
    run: [`+helperStep("append", out, "run")+`]
`)
	f.git("add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "init")

	expect := func(what string, ran bool) {
		t.Helper()
		before := 0
		if data, err := os.ReadFile(out); err == nil {
			before = strings.Count(string(data), "\n")
		}
		got, code := f.graft("", "verify")
		if code != 0 {
			t.Fatalf("%s: exit %d\n%s", what, code, got)
		}
		data, err := os.ReadFile(out)
		lines := 0
		if err == nil {
			lines = strings.Count(string(data), "\n")
		}
		if ran != (lines == before+1) || (!ran && !strings.Contains(got, "skipped (cache")) {
			t.Errorf("%s: want ran=%v, lines %d -> %d\n%s", what, ran, before, lines, got)
		}
	}

	expect("first run", true)
	expect("unchanged", false)
	f.write("lock.json", `{"version":"1.0.0","dependency":"new"}`)
	expect("dependency changed", true)
	f.write("lock.json", `{"version":"2.0.0","dependency":"new"}`)
	f.write("VERSION", "2.0.0\n")
	expect("version changed", false)
}

// TestTaskCacheRefusesSideEffects: a task that deploys, releases, pushes or
// acts on services must run every time.
func TestTaskCacheRefusesSideEffects(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"[graft, deploy, prod]", "[git, push]", "[docker, push, app]", "{sh: 'graft release'}"} {
		f := tasksRepo(t, "tasks:\n  ship:\n    cache: tree\n    run: ["+step+"]\n", nil)
		if out, code := f.graft("", "tasks"); code == 0 || !strings.Contains(out, "tasks.ship.cache") {
			t.Errorf("%s: exit %d\n%s", step, code, out)
		}
	}
}

func TestTaskCacheRefusesHiddenPush(t *testing.T) {
	t.Parallel()
	for _, script := range []string{"git -C sub push", "(git push)", "./retry.sh git push"} {
		f := tasksRepo(t, "tasks:\n  ship:\n    cache: tree\n    run:\n      - sh: "+yamlQuote(script)+"\n", nil)
		if out, code := f.graft("", "tasks"); code == 0 || !strings.Contains(out, "tasks.ship.cache") {
			t.Errorf("%q: exit %d\n%s", script, code, out)
		}
	}
}

// TestTaskCacheInTheMessageGate checks that a release gate reuses a check
// from the same base and tree, and that a message-aware task runs for the new
// message. A check that reads the change base takes no result of a standalone
// task or an older base; one that does not read it runs once for them all.
func TestTaskCacheInTheMessageGate(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "out.txt")
	stop := out + ".stop"
	f, _ := statsRepo(t, "cache_exclude: [VERSION, notes.txt]\ngate:\n  - task: verify\n  - task: plain\n  - task: message\n"+
		"  - sh: "+yamlQuote("test ! -f '"+stop+"'")+"\ntasks:\n"+
		"  verify:\n    cache: {env: [GRAFT_GATE_BASE]}\n    run: ["+helperStep("append", out, "verify")+"]\n"+
		"  plain:\n    cache: tree\n    run: ["+helperStep("append", out+".plain", "plain")+"]\n"+
		"  message:\n    cache: tree\n    run: ["+helperStep("copyenv", "GRAFT_COMMIT_MESSAGE_FILE", out+".msg")+"]\n")
	releasable(t, f)
	// The trunk must be known, or every release gate falls back to the
	// empty tree and the base change after a release goes untested.
	f.git("remote", "set-head", "origin", "main")
	f.mustGraft("verify")
	f.mustGraft("plain")
	writeFile(t, stop, "stop\n")
	got, code := f.graft("", "release", "--minor")
	if code == 0 || !strings.Contains(got, "graft: verify:") || strings.Contains(got, "graft: verify: passed on this tree") {
		t.Fatalf("first release should run verify with its own base, then fail:\n%s", got)
	}
	if data, _ := os.ReadFile(out + ".msg"); !strings.Contains(string(data), "chore(release): v0.2.0") {
		t.Errorf("first release message = %q", data)
	}

	if err := os.Remove(stop); err != nil {
		t.Fatal(err)
	}
	got = f.mustGraft("release", "--patch")
	if !strings.Contains(got, "graft: verify: passed on this tree") || strings.Contains(got, "graft: message: passed") {
		t.Errorf("release with the same base and a different message:\n%s", got)
	}
	if data, _ := os.ReadFile(out + ".msg"); !strings.Contains(string(data), "chore(release): v0.1.1") {
		t.Errorf("second release message = %q", data)
	}

	// A release needs new work. The previous release tagged v0.1.1, so the
	// gate base moves there and the tree cache entry from v0.1.0 is not reused.
	f.write("notes.txt", "n\n")
	f.mustPlainCommit("docs: notes")
	f.git("push", "-q", "origin", "main")
	got = f.mustGraft("release", "--patch")
	if !strings.Contains(got, "graft: verify:") || strings.Contains(got, "graft: verify: passed on this tree") || strings.Contains(got, "graft: message: passed") {
		t.Errorf("release with a new base but the same cache inputs:\n%s", got)
	}
	if data, _ := os.ReadFile(out); string(data) != "verify\nverify\nverify\n" {
		t.Errorf("verify ran %q", data)
	}
	if data, _ := os.ReadFile(out + ".plain"); string(data) != "plain\n" {
		t.Errorf("plain, which reads no base, ran %q", data)
	}
	if data, _ := os.ReadFile(out + ".msg"); !strings.Contains(string(data), "chore(release): v0.1.2") {
		t.Errorf("third release message = %q", data)
	}
}

func TestLightTaskCacheInTheGate(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "out.txt")
	f, _ := statsRepo(t, "gate:\n  - task: verify\ntasks:\n"+
		"  verify:\n    cache: tree\n    run: ["+helperStep("append", out, "verify")+"]\n")
	f.write("a.txt", "a\n")
	first := f.mustGraft("gate")
	if !strings.Contains(first, "verify") {
		t.Fatalf("first gate did not run verify:\n%s", first)
	}
	second := f.mustGraft("gate")
	if !strings.Contains(second, "passed on this tree") {
		t.Fatalf("second gate did not use task cache:\n%s", second)
	}
	if data, err := os.ReadFile(out); err != nil || string(data) != "verify\n" {
		t.Fatalf("verify ran repeatedly: output=%q err=%v", data, err)
	}
}
