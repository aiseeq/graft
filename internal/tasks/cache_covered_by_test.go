package tasks

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/taskcache"
)

const coveredByTasks = `tasks:
  quick:
    cache: {covered_by: [full]}
    run: [{sh: 'echo run >> .git/ran; test ! -e .git/broken'}]
  full:
    cache: {}
    run: [[true]]
`

// coveredByRun runs a task as a graft of its own would, and gives its output
// and error.
func coveredByRun(t *testing.T, p *recordProject, name string, args []string, configure func(*Runner)) (string, error) {
	t.Helper()
	var out strings.Builder
	r := NewRunner(p.root, p.cfg, &out, &out)
	r.GraftVersion = "1.0.0"
	if configure != nil {
		configure(r)
	}
	err := r.Run(t.Context(), name, args)
	if cerr := r.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	return out.String(), err
}

// wantCovered runs quick and tells whether a pass of full stood for it.
func wantCovered(t *testing.T, p *recordProject, want bool, configure func(*Runner)) {
	t.Helper()
	out, err := coveredByRun(t, p, "quick", nil, configure)
	if err != nil {
		t.Fatalf("quick: %v\n%s", err, out)
	}
	if got := strings.Contains(out, "quick: covered by full, passed on this tree "); got != want {
		t.Fatalf("covered %t, want %t:\n%s", got, want, out)
	}
}

// kept counts the entries of the project in the cache with a prefix.
func kept(t *testing.T, p *recordProject, prefix string) int {
	t.Helper()
	dir, err := taskcache.Dir()
	if err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob(filepath.Join(dir, prefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, name := range names {
		if strings.Contains(readTestFile(t, name), p.root) {
			n++
		}
	}
	return n
}

func TestCacheCoveredBy(t *testing.T) {
	t.Run("changed tree", func(t *testing.T) {
		p := newRecordProject(t, coveredByTasks)
		p.run("full", false, nil)
		wantCovered(t, p, true, nil)
		p.write("change", "changed\n")
		wantCovered(t, p, false, nil)
	})
	t.Run("--no-cache", func(t *testing.T) {
		p := newRecordProject(t, coveredByTasks)
		p.run("full", false, nil)
		wantCovered(t, p, true, nil)
		wantCovered(t, p, false, func(r *Runner) { r.NoCache = true })
	})
	t.Run("failed full", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(coveredByTasks, "run: [[true]]", "run: [{sh: 'test ! -e .git/fail'}]", 1))
		p.write(".git/fail", "")
		if out, err := coveredByRun(t, p, "full", nil, nil); err == nil {
			t.Fatalf("full passed:\n%s", out)
		}
		wantCovered(t, p, false, nil)
	})
	t.Run("arguments of full", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(coveredByTasks, "run: [[true]]", "run: [[true, '{args}']]", 1))
		if out, err := coveredByRun(t, p, "full", []string{"x"}, nil); err != nil {
			t.Fatalf("full: %v\n%s", err, out)
		}
		wantCovered(t, p, false, nil)
	})
	t.Run("input changed while full ran", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(strings.Replace(coveredByTasks, "run: [[true]]", "run: [{sh: 'echo 2 > .git/input'}]", 1),
			"covered_by: [full]", "covered_by: [full], files: [.git/input]", 1))
		p.write(".git/input", "1\n")
		p.run("full", false, nil)
		p.write(".git/input", "1\n")
		wantCovered(t, p, false, nil)
	})
	t.Run("ignored source", func(t *testing.T) {
		p := newRecordProject(t, coveredByTasks+"  put: {run: [{install: bin/tool, to: '~/bin/tool'}]}\n")
		p.write(".git/info/exclude", "hidden.go\n")
		p.run("full", false, nil)
		wantCovered(t, p, true, nil)
		p.write("hidden.go", "package hidden\n")
		wantCovered(t, p, false, nil)
	})
	t.Run("arguments", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(coveredByTasks, "run: [{sh: 'echo run >> .git/ran; test ! -e .git/broken'}]", "run: [[true, '{args}']]", 1))
		p.run("full", false, nil)
		wantCovered(t, p, true, nil)
		if out, err := coveredByRun(t, p, "quick", []string{"x"}, nil); err != nil || strings.Contains(out, "covered by") {
			t.Fatalf("a run with arguments: %v\n%s", err, out)
		}
	})
}

// TestCacheCoveredByFailedQuickRuns: a quick task that failed, whole, by its
// arguments or in a dep, runs until it passes itself, whatever full does.
func TestCacheCoveredByFailedQuickRuns(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		args []string
	}{
		"whole":     {coveredByTasks, nil},
		"recorded":  {strings.Replace(strings.Replace(coveredByTasks, "  quick:\n", "  quick:\n    tests: go\n", 1), "sh: '", "sh: 'cat .git/events; ", 1), nil},
		"arguments": {strings.Replace(coveredByTasks, "test ! -e .git/broken'", "test ! -e .git/broken # {args}'", 1), []string{"x"}},
		"dep":       {strings.Replace(coveredByTasks, "  quick:\n", "  dep: {run: [{sh: 'test ! -e .git/broken'}]}\n  quick:\n    deps: [dep]\n", 1), nil},
	} {
		t.Run(name, func(t *testing.T) {
			p := newRecordProject(t, tc.body)
			p.write(".git/events", `{"Action":"pass","Package":"projectA/a","Test":"TestA"}
{"Action":"pass","Package":"projectA/a"}
`)
			p.write(".git/broken", "")
			if out, err := coveredByRun(t, p, "quick", tc.args, nil); err == nil {
				t.Fatalf("quick passed:\n%s", out)
			}
			p.run("full", false, nil)
			if n := kept(t, p, "cover-"); n != 0 {
				t.Fatalf("full covers a failed quick task %d times", n)
			}
			if out, err := coveredByRun(t, p, "quick", nil, nil); err == nil {
				t.Fatalf("a failed quick task is skipped:\n%s", out)
			}
			if err := os.Remove(filepath.Join(p.root, ".git", "broken")); err != nil {
				t.Fatal(err)
			}
			wantCovered(t, p, false, nil)
			p.run("quick", true, nil)
			if n := kept(t, p, "failed-"); n != 0 {
				t.Fatalf("a passed quick task keeps %d failures", n)
			}
		})
	}
}

// TestCacheCoveredByInputsOfQuick: what the quick task depends on undoes the
// pass of full, also what full neither reads nor declares.
func TestCacheCoveredByInputsOfQuick(t *testing.T) {
	quick := func(lines string) string {
		return strings.Replace(coveredByTasks, "    cache: {covered_by: [full]}\n", lines, 1)
	}
	for name, tc := range map[string]struct {
		body, change, data string
	}{
		"env":         {quick("    cache: {covered_by: [full], env: [QUICK_INPUT]}\n"), "", ""},
		"dotenv":      {quick("    env: {MODE: '${API}'}\n    cache: {covered_by: [full]}\n"), ".env", "API=2\n"},
		"verify.none": {"verify: {full: [full], none: ['docs/**']}\n" + coveredByTasks, "docs/f", "changed\n"},
		"nested paths": {strings.Replace(strings.Replace(quick("    cache: {covered_by: [full], paths: ['a/**']}\n"), "cache: {}", "cache: {paths: ['a/**']}", 1),
			"run: [{sh: 'echo run >> .git/ran; test ! -e .git/broken'}]", "run: [{task: part}]\n  part: {cache: {paths: ['b/**']}, run: [[true]]}", 1), "b/f", "changed\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("QUICK_INPUT", "1")
			p := newRecordProject(t, tc.body)
			p.write(".git/info/exclude", ".env\n")
			p.write(".env", "API=1\n")
			p.write("docs/f", "ok\n")
			p.write("a/f", "ok\n")
			p.write("b/f", "ok\n")
			p.run("full", false, nil)
			wantCovered(t, p, true, nil)
			if tc.change == "" {
				t.Setenv("QUICK_INPUT", "2")
			} else {
				p.write(tc.change, tc.data)
			}
			wantCovered(t, p, false, nil)
		})
	}
}

// TestCacheCoveredByFailureOnChangedInputs: full that changed the inputs while
// it ran failed on what it left, so no earlier pass counts there.
func TestCacheCoveredByFailureOnChangedInputs(t *testing.T) {
	p := newRecordProject(t, strings.Replace(coveredByTasks, "[true]", "{sh: 'test ! -e .git/broken-full || { echo one > in; exit 1; }'}", 1))
	p.write("in", "one\n")
	p.run("full", false, nil)
	wantCovered(t, p, true, nil)
	p.write("in", "two\n")
	p.write(".git/broken-full", "")
	if out, err := coveredByRun(t, p, "full", nil, nil); err == nil {
		t.Fatalf("full passed:\n%s", out)
	}
	wantCovered(t, p, false, nil)
}

// TestCacheCoveredByGateBase: full judges no change against the base of the
// gate, so a quick task that does is never covered.
func TestCacheCoveredByGateBase(t *testing.T) {
	p := newRecordProject(t, strings.Replace(coveredByTasks, "echo run", "echo $GRAFT_GATE_BASE", 1))
	base := func(r *Runner) { r.GateBase = "v1.0.0" }
	p.run("full", false, base)
	wantCovered(t, p, false, base)
}

// TestCacheCoveredByFullOfNow: the pass of full counts until full fails with
// the same inputs of quick, whatever only full depends on.
func TestCacheCoveredByFullOfNow(t *testing.T) {
	t.Run("full failed since", func(t *testing.T) {
		for _, tests := range []string{"", "    tests: go\n"} {
			p := newRecordProject(t, strings.Replace(coveredByTasks, "  full:\n    cache: {}\n    run: [[true]]", "  full:\n"+tests+"    cache: {}\n    run: [{sh: 'cat .git/events; test ! -e .git/fail'}]", 1))
			p.write(".git/events", `{"Action":"pass","Package":"projectA/a","Test":"TestA"}
{"Action":"pass","Package":"projectA/a"}
`)
			p.run("full", false, nil)
			wantCovered(t, p, true, nil)
			p.write(".git/fail", "")
			if out, err := coveredByRun(t, p, "full", nil, func(r *Runner) { r.NoCache = true }); err == nil {
				t.Fatalf("full passed:\n%s", out)
			}
			wantCovered(t, p, false, nil)
		}
	})
	t.Run("input of full", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(coveredByTasks, "cache: {}", "cache: {env: [ONLY]}", 1))
		t.Setenv("ONLY", "a")
		p.run("full", false, nil)
		wantCovered(t, p, true, nil)
		t.Setenv("ONLY", "")
		wantCovered(t, p, true, nil)
	})
	t.Run("pass of full with other inputs of both", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(strings.Replace(coveredByTasks, "cache: {}", "cache: {env: [ONLY]}", 1),
			"covered_by: [full]", "covered_by: [full], env: [QUICK_INPUT]", 1))
		for _, run := range [][2]string{{"a", "1"}, {"b", "2"}} {
			t.Setenv("ONLY", run[0])
			t.Setenv("QUICK_INPUT", run[1])
			p.run("full", false, nil)
			wantCovered(t, p, true, nil)
		}
		t.Setenv("QUICK_INPUT", "1")
		wantCovered(t, p, true, nil)
		t.Setenv("QUICK_INPUT", "3")
		wantCovered(t, p, false, nil)
	})
	t.Run("full failed with another input of its own", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(coveredByTasks, "cache: {}\n    run: [[true]]", "cache: {env: [ONLY]}\n    run: [{sh: 'test \"$ONLY\" = a'}]", 1))
		t.Setenv("ONLY", "a")
		p.run("full", false, nil)
		t.Setenv("ONLY", "b")
		if out, err := coveredByRun(t, p, "full", nil, nil); err == nil {
			t.Fatalf("full passed:\n%s", out)
		}
		wantCovered(t, p, false, nil)
	})
	t.Run("full reads the base of the gate", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(coveredByTasks, "run: [[true]]", "run: [{sh: 'echo $GRAFT_GATE_BASE'}]", 1))
		base := func(r *Runner) { r.GateBase = "v1.0.0" }
		p.run("full", false, base)
		wantCovered(t, p, false, base)
	})
}

// TestCacheCoveredBySpoiledSource: full may read an ignored source on purpose;
// the quick task does not name it, and its pass would not count.
func TestCacheCoveredBySpoiledSource(t *testing.T) {
	p := newRecordProject(t, strings.Replace(coveredByTasks, "cache: {}", "cache: {files: [hidden.go]}", 1)+"  put: {run: [{install: bin/tool, to: '~/bin/tool'}]}\n")
	p.write(".git/info/exclude", "hidden.go\n")
	p.write("hidden.go", "package hidden\n")
	p.run("full", false, nil)
	if n := kept(t, p, "cover-"); n != 0 {
		t.Fatalf("a pass with an ignored source covers %d tasks", n)
	}
	wantCovered(t, p, false, nil)
}

// TestCacheCoveredByFailureKeys: a failure is of the inputs the quick task ran
// with, also when it wrote into the tree, and only a pass that counts ends it.
func TestCacheCoveredByFailureKeys(t *testing.T) {
	fails := func(t *testing.T, p *recordProject, name string, args ...string) {
		t.Helper()
		p.write(".git/broken", "")
		if out, err := coveredByRun(t, p, name, args, nil); err == nil {
			t.Fatalf("%s passed:\n%s", name, out)
		}
	}
	remove := func(t *testing.T, p *recordProject, name string) {
		t.Helper()
		if err := os.Remove(filepath.Join(p.root, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, report := range []bool{false, true} {
		t.Run(fmt.Sprintf("the task writes into the tree, its file left %t", report), func(t *testing.T) {
			p := newRecordProject(t, strings.Replace(coveredByTasks, "echo run >> .git/ran", "echo trace > report.txt", 1))
			fails(t, p, "quick")
			if !report {
				remove(t, p, "report.txt")
			}
			p.run("full", false, nil)
			remove(t, p, ".git/broken")
			wantCovered(t, p, false, nil)
		})
	}
	t.Run("a pass that does not count", func(t *testing.T) {
		p := newRecordProject(t, coveredByTasks+"  put: {run: [{install: bin/tool, to: '~/bin/tool'}]}\n")
		p.write(".git/info/exclude", "hidden.go\n")
		fails(t, p, "quick")
		remove(t, p, ".git/broken")
		p.write("hidden.go", "package hidden\n")
		wantCovered(t, p, false, nil)
		remove(t, p, "hidden.go")
		p.run("full", false, nil)
		wantCovered(t, p, false, nil)
	})
	t.Run("a failure after the pass of full", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(coveredByTasks, "test ! -e .git/broken'", "test ! -e .git/broken # {args}'", 1))
		p.run("full", false, nil)
		wantCovered(t, p, true, nil)
		fails(t, p, "quick", "x")
		remove(t, p, ".git/broken")
		wantCovered(t, p, false, nil)
	})
	t.Run("a passed part", func(t *testing.T) {
		p := newRecordProject(t, strings.Replace(coveredByTasks, "test ! -e .git/broken'", "test ! -e .git/broken # {args}'", 1))
		fails(t, p, "quick")
		remove(t, p, ".git/broken")
		if out, err := coveredByRun(t, p, "quick", []string{"x"}, nil); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		p.run("full", false, nil)
		wantCovered(t, p, false, nil)
	})
	t.Run("a failed test the command hid", func(t *testing.T) {
		p := newRecordProject(t, `tasks:
  quick: {tests: go, cache: {covered_by: [full]}, run: [{sh: 'cat .git/events # {args}'}]}
  full: {cache: {}, run: [[true]]}
`)
		p.write(".git/events", `{"Action":"fail","Package":"projectA/a","Test":"TestA"}
{"Action":"fail","Package":"projectA/a"}
`)
		if out, err := coveredByRun(t, p, "quick", []string{"x"}, nil); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		p.run("full", false, nil)
		wantCovered(t, p, false, nil)
	})
	t.Run("two choices of one task", func(t *testing.T) {
		p := newRecordProject(t, `tasks:
  quick: {run: [['{task}', plain, part, '{args}']]}
  other: {run: [['{task}', plain, piece, '{args}']]}
  plain: {cache: {covered_by: [full]}, run: [{sh: 'test ! -e .git/broken'}]}
  part: {run: [[true, '{args}']]}
  piece: {run: [[true, '{args}']]}
  full: {cache: {}, run: [[true]]}
`)
		fails(t, p, "other")
		p.run("full", false, nil)
		remove(t, p, ".git/broken")
		wantCovered(t, p, false, nil)
	})
	for name, args := range map[string][]string{"quick": {"x"}, "quick-full": nil} {
		t.Run("choice, "+name, func(t *testing.T) {
			p := newRecordProject(t, `tasks:
  quick: {run: [['{task}', quick-full, quick-selected, '{args}']]}
  quick-full: {cache: {covered_by: [full]}, run: [{sh: 'test ! -e .git/broken'}]}
  quick-selected: {run: [{sh: 'test ! -e .git/broken # {args}'}]}
  full: {cache: {}, run: [[true]]}
`)
			fails(t, p, name, args...)
			p.run("full", false, nil)
			remove(t, p, ".git/broken")
			wantCovered(t, p, false, nil)
			if out, err := coveredByRun(t, p, "quick-full", nil, nil); err != nil || strings.Contains(out, "covered by") {
				t.Fatalf("quick-full: %v\n%s", err, out)
			}
		})
	}
}

// TestCacheCoveredByPartialFull: a run of full that did not run every test
// covers nothing.
func TestCacheCoveredByPartialFull(t *testing.T) {
	for events, want := range map[string]bool{
		`{"Action":"pass","Package":"projectA/a","Test":"TestA"}
{"Action":"pass","Package":"projectA/a"}
{"Action":"pass","Package":"projectA/b","Test":"TestB"}
{"Action":"pass","Package":"projectA/b"}
`: true,
		`{"Action":"output","Package":"projectA/a","Output":"ok  \tprojectA/a\t(cached)\n"}
{"Action":"pass","Package":"projectA/a"}
`: false,
	} {
		p := newRecordProject(t, strings.Replace(coveredByTasks, "cache: {}\n    run: [[true]]", "tests: go\n    cache: {}\n    run: [[cat, .git/events]]", 1))
		p.write(".git/events", events)
		p.run("full", false, nil)
		if full := p.records("full")[0].Full; full != want {
			t.Fatalf("full run recorded as full=%t, want %t", full, want)
		}
		wantCovered(t, p, want, nil)
	}
}

// TestCacheCoveredByChoice: a choice by arguments keeps the pass of its plain
// task under its own name, the one covered_by has to give.
func TestCacheCoveredByChoice(t *testing.T) {
	for covering, want := range map[string]bool{"race": true, "race-full": false} {
		p := newRecordProject(t, `tasks:
  quick:
    tests: go
    cache: {covered_by: [`+covering+`]}
    run: [[true]]
  race:
    run: [['{task}', race-full, race-selected, '{args}']]
  race-full:
    cache: {}
    run: [[true]]
  race-selected:
    run: [[true, '{args}']]
`)
		p.run("race", false, nil)
		if out, err := coveredByRun(t, p, "quick", nil, nil); err != nil || strings.Contains(out, "covered by "+covering) != want {
			t.Errorf("covered_by %s after race: %v, want covered %t\n%s", covering, err, want, out)
		}
	}
}

// TestCacheCoveredByProbe: admission answers as the run does, and in the clean
// clone of an install only a task of tests may be skipped.
func TestCacheCoveredByProbe(t *testing.T) {
	p := newRecordProject(t, coveredByTasks+`  quick-tests:
    tests: go
    cache: {covered_by: [full]}
    run: [[true]]
`)
	p.run("full", false, nil)
	for _, clone := range []bool{false, true} {
		var out strings.Builder
		r := NewRunner(p.root, p.cfg, &out, &out)
		if clone {
			r.snapshot = &installSnapshot{}
		}
		for name, want := range map[string]bool{"quick": !clone, "quick-tests": true} {
			probe, err := r.cacheProbe(t.Context(), name, nil, p.cfg.Tasks[name])
			run := probe
			if !clone {
				_, run = r.taskCache(t.Context(), name, nil, p.cfg.Tasks[name])
			}
			if err != nil || probe != want || run != want {
				t.Errorf("clone %t, %s: probe %t (%v), run %t, want %t\n%s", clone, name, probe, err, run, want, out.String())
			}
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestNoCacheReachesTheHost: a graft that a step starts on the host runs
// everything as one here would.
func TestNoCacheReachesTheHost(t *testing.T) {
	const body = `remote_heavy: {host: hostA, up: [/bin/true], run: [env, -i], when: always}
tasks:
  outer: {heavy: true, remote: true, run: [{sh: 'echo "nested no-cache: <$GRAFT_NO_CACHE>"'}]}
`
	for name, tc := range map[string]struct {
		flag      bool
		env, want string
	}{
		"plain":       {false, "", "<>"},
		"--no-cache":  {true, "", "<1>"},
		"environment": {false, "true", "<true>"},
		"task":        {true, "", "<0>"},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv(NoCacheEnv, tc.env)
			}
			config := body
			if name == "task" {
				config = strings.Replace(body, "{heavy: true,", "{env: {GRAFT_NO_CACHE: '0'}, heavy: true,", 1)
			}
			p := newRecordProject(t, config)
			out, err := coveredByRun(t, p, "outer", nil, func(r *Runner) { r.NoCache, r.NoCacheInSteps = tc.flag, tc.flag })
			if err != nil || !strings.Contains(out, "nested no-cache: "+tc.want) {
				t.Fatalf("%v, want %s:\n%s", err, tc.want, out)
			}
		})
	}
}
