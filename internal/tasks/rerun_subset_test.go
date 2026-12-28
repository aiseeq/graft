package tasks

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

const subsetRerun = `verify: {full: [unit], subsets: [smoke, spec, quick]}
tasks:
  unit: {deps: [quick], run: [[true]]}
  quick: {cache: tree, tests: go, run: [[go, test, -json, -short, '{args}']]}
  smoke: {cache: tree, tests: go, run: [[go, test, -json, -short, '{args}']]}
  spec:
    cache: tree
    args: required
    tests: playwright
    rerun: {task: spec, args: ['{package}', --grep, '{test_re}']}
    run: [[sh, run.sh, '{args}']]
`

func (p *recordProject) commit() {
	p.t.Helper()
	gittest.Run(p.t, p.root, "add", "-A")
	gittest.Run(p.t, p.root, "commit", "-qm", "PROJ-123")
}

// recordArgs records a run with arguments of the caller, not one of --rerun.
func (p *recordProject) recordArgs(name string, ago time.Duration, passed, failed []taskcache.Test) {
	p.t.Helper()
	p.recordRun(name, ago, func(e *taskcache.Record) {
		e.Args, e.Passed, e.Failed = []string{"some"}, passed, failed
	})
}

func (p *recordProject) recordRun(name string, ago time.Duration, set func(*taskcache.Record)) {
	p.t.Helper()
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	defer r.Close()
	check, err := r.checkInputs(p.t.Context(), name, []string{"some"}, "")
	if err != nil {
		p.t.Fatal(err)
	}
	check.Result = stats.ResultPass
	if set(&check.Record); len(check.Failed) > 0 {
		check.Result = stats.ResultFail
	}
	dir, err := taskcache.Dir()
	if err != nil {
		p.t.Fatal(err)
	}
	if err := taskcache.Store(dir, check.Key, taskcache.Entry{Task: name, Project: p.root, Time: time.Now().Add(-ago), Record: &check.Record}); err != nil {
		p.t.Fatal(err)
	}
}

// A failed test of a task of verify.subsets is named until it passes itself:
// a full run of such a task is never asked for, and may never happen.
func TestRerunOfASubset(t *testing.T) {
	x, y := "X", "Y"
	for _, tc := range []struct {
		task string
		test func(name string) taskcache.Test
	}{
		{"smoke", func(name string) taskcache.Test { return taskcache.Test{"go", "projectA", name} }},
		{"spec", func(name string) taskcache.Test {
			return taskcache.Test{"playwright", "a.spec.ts", "[browser] " + name}
		}},
	} {
		for _, how := range []string{"rerun", "arguments"} {
			t.Run(tc.task+" "+how, func(t *testing.T) {
				p := newRecordProject(t, subsetRerun)
				p.commit()
				full := p.verify(true)
				tests := func(names ...string) (ids []taskcache.Test) {
					for _, name := range names {
						ids = append(ids, tc.test(name))
					}
					return ids
				}
				pass := func(ago time.Duration, name string) {
					if how == "rerun" {
						p.record(tc.task, ago, stats.ResultPass, []string{"some"}, tests(name)...)
					} else {
						p.recordArgs(tc.task, ago, tests(name), nil)
					}
				}
				want := func(when string, names ...string) {
					t.Helper()
					got := p.verify(false)
					for _, name := range []string{x, y} {
						if strings.Contains(got, "graft "+tc.task+" --rerun "+name+"\n") != slices.Contains(names, name) {
							t.Fatalf("%s: want the reruns of %v:\n%s", when, names, got)
						}
					}
					if strings.Contains(got, "graft "+tc.task+"\n") || strings.Contains(got, "whole task") {
						t.Fatalf("%s: the whole subset is asked for:\n%s", when, got)
					}
					if n := strings.Count(got, tc.task+" failed on "); n != min(1, len(names)) {
						t.Fatalf("%s: the failure is told %d times:\n%s", when, n, got)
					}
					r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
					defer r.Close()
					plan, err := r.rerunPlan(t.Context(), tc.task, "")
					if len(plan) != len(names) || (err == nil) != (len(names) > 0) {
						t.Fatalf("%s: --rerun runs %d tests, want %v: %v", when, len(plan), names, err)
					}
				}
				p.recordArgs(tc.task, 9*time.Minute, tests(y), tests(x))
				want("one failed", x)
				p.recordArgs(tc.task, 8*time.Minute, nil, tests(y))
				want("another failed later", x, y)
				if got := p.verify(true); got != full {
					t.Fatalf("--full tells of the subset:\n%s", got)
				}
				p.write("fix", "PROJ-123")
				pass(7*time.Minute, x)
				want("one passed", y)
				p.write("fix", "PROJ-123 again")
				p.commit()
				want("after a commit", y)
				pass(6*time.Minute, y)
				want("both passed")
				p.write("fix", "PROJ-123 more")
				p.commit()
				want("both passed, another commit")
				p.recordArgs(tc.task, 5*time.Minute, nil, tests(x))
				want("failed again", x)
				p.record(tc.task, 4*time.Minute, stats.ResultPass, nil)
				want("a full pass")
			})
		}
	}
}

// The subtests of a Go test stand for it; one that fails keeps it failed.
func TestRerunOfASubsetGoParent(t *testing.T) {
	p := newRecordProject(t, subsetRerun)
	parent, one, two := taskcache.Test{"go", "projectA", "X"}, taskcache.Test{"go", "projectA", "X/one"}, taskcache.Test{"go", "projectA", "X/two"}
	p.recordArgs("smoke", 5*time.Minute, nil, []taskcache.Test{parent})
	p.recordArgs("smoke", 4*time.Minute, []taskcache.Test{one}, []taskcache.Test{two})
	if got := p.verify(false); strings.Count(got, "  failed: ") != 2 {
		t.Fatalf("the parent of a failed subtest counts as passed:\n%s", got)
	}
	p.recordArgs("smoke", 3*time.Minute, []taskcache.Test{one, two}, nil)
	if got := p.verify(false); strings.Contains(got, "smoke") {
		t.Fatalf("passed subtests did not settle their parent:\n%s", got)
	}
}

// A test fixed in a dirty worktree does not come back once the fix is merged,
// and a task that verify shows for verify.full is not told of twice.
func TestRerunOfASubsetElsewhere(t *testing.T) {
	p := newRecordProject(t, subsetRerun)
	p.commit()
	x := taskcache.Test{"go", "projectA", "X"}
	other := &recordProject{t, filepath.Join(t.TempDir(), "other"), p.cfg}
	gittest.Run(t, p.root, "worktree", "add", "-q", "--detach", other.root, "HEAD")
	other.recordArgs("smoke", 5*time.Minute, nil, []taskcache.Test{x})
	if got := p.verify(false); !strings.Contains(got, "graft smoke --rerun X\n") {
		t.Fatalf("a failure on an ancestor is not told of:\n%s", got)
	}
	other.write("fix", "PROJ-123")
	stale := &recordProject{t, filepath.Join(t.TempDir(), "stale"), p.cfg}
	gittest.Run(t, p.root, "worktree", "add", "-q", "--detach", stale.root, "HEAD")
	stale.write("other", "PROJ-124")
	p.write("later", "PROJ-125")
	p.commit()
	p.recordArgs("smoke", 270*time.Second, nil, []taskcache.Test{x})
	stale.recordArgs("smoke", 260*time.Second, []taskcache.Test{x}, nil)
	if got := p.verify(false); !strings.Contains(got, "graft smoke --rerun X\n") {
		t.Fatalf("a pass on a commit before the failure settled it:\n%s", got)
	}
	gittest.Run(t, other.root, "merge", "-q", "--ff-only", strings.TrimSpace(gittest.Run(t, p.root, "rev-parse", "HEAD")))
	other.recordArgs("smoke", 4*time.Minute, []taskcache.Test{x}, nil)
	other.commit()
	gittest.Run(t, p.root, "merge", "-q", "--ff-only", strings.TrimSpace(gittest.Run(t, other.root, "rev-parse", "HEAD")))
	if got := p.verify(false); strings.Contains(got, "smoke") {
		t.Fatalf("the failure came back with the merge:\n%s", got)
	}
	p.record("quick", time.Minute, stats.ResultFail, nil, x)
	if got := p.verify(false); strings.Count(got, "graft quick --rerun X\n") != 1 || strings.Count(got, "quick failed on ") != 1 {
		t.Fatalf("a dependency of verify.full:\n%s", got)
	}
}

// What passed says nothing of a test that did not run whole, that broke later,
// or that another task ran.
func TestRerunOfASubsetNotSettled(t *testing.T) {
	x, one := taskcache.Test{"go", "projectA", "X"}, taskcache.Test{"go", "projectA", "X/one"}
	for _, tc := range []struct {
		name string
		runs func(p *recordProject)
	}{
		{"a subtest alone", func(p *recordProject) {
			p.recordArgs("smoke", 5*time.Minute, nil, []taskcache.Test{x})
			p.recordRun("smoke", 4*time.Minute, func(e *taskcache.Record) {
				e.Args, e.Passed = []string{"-run", "^X$/^one$"}, []taskcache.Test{one}
			})
		}},
		{"flaky in a full pass", func(p *recordProject) {
			p.recordArgs("smoke", 5*time.Minute, nil, []taskcache.Test{x})
			p.recordRun("smoke", 4*time.Minute, func(e *taskcache.Record) { e.Full, e.Flaky = true, []taskcache.Test{x} })
		}},
		{"passed in one step and flaky in another", func(p *recordProject) {
			p.recordArgs("smoke", 5*time.Minute, nil, []taskcache.Test{x})
			p.recordRun("smoke", 4*time.Minute, func(e *taskcache.Record) {
				e.Args, e.Passed, e.Flaky = []string{"some"}, []taskcache.Test{x}, []taskcache.Test{x}
			})
		}},
		{"a full pass elsewhere after an amended commit", func(p *recordProject) {
			p.write("fix", "PROJ-124")
			p.commit()
			p.write("more", "PROJ-124")
			p.recordArgs("smoke", 5*time.Minute, nil, []taskcache.Test{x})
			gittest.Run(p.t, p.root, "commit", "-q", "--amend", "-m", "PROJ-124")
			other := &recordProject{p.t, filepath.Join(p.t.TempDir(), "other"), p.cfg}
			gittest.Run(p.t, p.root, "worktree", "add", "-q", "--detach", other.root, "HEAD")
			other.write("their", "PROJ-125")
			other.record("smoke", 4*time.Minute, stats.ResultPass, nil)
		}},
		{"a clean pass on an older commit", func(p *recordProject) {
			older := &recordProject{p.t, filepath.Join(p.t.TempDir(), "older"), p.cfg}
			gittest.Run(p.t, p.root, "worktree", "add", "-q", "--detach", older.root, "HEAD")
			p.write("later", "PROJ-124")
			p.commit()
			p.recordArgs("smoke", 5*time.Minute, nil, []taskcache.Test{x})
			older.recordArgs("smoke", 4*time.Minute, []taskcache.Test{x}, nil)
			older.record("smoke", 3*time.Minute, stats.ResultPass, nil)
		}},
		{"the task of the reruns on its own", func(p *recordProject) {
			p.recordArgs("smoke", 5*time.Minute, nil, []taskcache.Test{x})
			p.recordArgs("single", 4*time.Minute, []taskcache.Test{x}, nil)
		}},
		{"a rerun that failed after a full pass", func(p *recordProject) {
			p.recordArgs("smoke", 5*time.Minute, nil, []taskcache.Test{x})
			p.record("smoke", 4*time.Minute, stats.ResultPass, nil)
			p.recordRun("single", 3*time.Minute, func(e *taskcache.Record) {
				e.Args, e.RerunOf, e.Failed = []string{"-run", "^X$"}, "smoke", []taskcache.Test{one}
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRecordProject(t, `verify: {full: [unit], subsets: [smoke]}
tasks:
  unit: {run: [[true]]}
  single: {cache: tree, tests: go, run: [[go, test, -json, '{args}']]}
  smoke: {cache: tree, tests: go, rerun: {task: single, args: [-run, '{test_re}', '{package}']}, run: [[go, test, -json, -short, '{args}']]}
`)
			p.commit()
			tc.runs(p)
			if got := p.verify(false); strings.Count(got, "graft smoke --rerun X\n") != 1 {
				t.Fatalf("the failure is not told of:\n%s", got)
			}
			p.recordRun("single", time.Minute, func(e *taskcache.Record) {
				e.Args, e.RerunOf, e.Passed = []string{"-run", "^X$"}, "smoke", []taskcache.Test{one}
			})
			if got := p.verify(false); strings.Contains(got, "smoke") {
				t.Fatalf("the rerun did not settle the failure:\n%s", got)
			}
		})
	}
}

// Of two failed tests with one name the first passes: the command printed for
// the second, with its package, still runs it, and so does the short new one.
func TestRerunSameNameAfterOnePassed(t *testing.T) {
	p := newRecordProject(t, subsetRerun)
	p.commit()
	a, b := taskcache.Test{"go", "projectA", "X"}, taskcache.Test{"go", "projectA/sub", "X"}
	p.recordArgs("smoke", 2*time.Minute, nil, []taskcache.Test{a, b})
	const long = "projectA/sub::X"
	if got := p.verify(false); !strings.Contains(got, "graft smoke --rerun "+long+"\n") {
		t.Fatalf("the package is not named:\n%s", got)
	}
	p.recordArgs("smoke", time.Minute, []taskcache.Test{a}, nil)
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	defer r.Close()
	for selector, want := range map[string]int{long: 1, "X": 1, "projectA::X": 0, "sub::X": 0} {
		plan, err := r.rerunPlan(t.Context(), "smoke", selector)
		if len(plan) != want || (err == nil) != (want == 1) || want == 1 && !slices.Equal(plan[0].tests, []taskcache.Test{b}) {
			t.Errorf("%s: %v, %v, want %d runs of the second test", selector, plan, err, want)
		}
	}
}
