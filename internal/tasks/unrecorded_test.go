package tasks

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

const unrecordedStack = `verify:
  full: [e2e]
  stack:
    tasks: [e2e]
    build: [stack-up]
    check: [sh, -c, 'grep -q ^Y .git/stack || { echo stack of another tree >&2; echo rebuild it >&2; exit 1; }']
    id: [cat, .git/stack]
tasks:
  stack-up: {run: [[true]]}
  e2e:
    cache: {skip: false}
    tests: playwright
    rerun: {task: e2e, args: ['{package}', --grep, '{test_re}']}
    run: [[sh, run.sh, '{args}']]
`

const (
	failingRun = "exit 1\n"
	passingRun = `echo '{"suites":[]}' > "$GRAFT_TEST_REPORT"` + "\n"
)

// runTask runs e2e as step does and returns what it printed.
func (p *recordProject) runTask(step string) string {
	p.t.Helper()
	p.write("run.sh", step)
	p.commitAny()
	var out bytes.Buffer
	r := NewRunner(p.root, p.cfg, &out, &out)
	defer r.Close()
	if err := r.Run(p.t.Context(), "e2e", nil); (err != nil) != (step != passingRun) {
		p.t.Fatalf("e2e: %v\n%s", err, out.String())
	}
	return out.String()
}

func (p *recordProject) git(args ...string) {
	p.t.Helper()
	gittest.Run(p.t, p.root, args...)
}

// commitAny commits the tree, also one that has not changed.
func (p *recordProject) commitAny() {
	p.t.Helper()
	p.git("add", "-A")
	p.git("commit", "-q", "--allow-empty", "-m", "PROJ-123")
}

// planOf is the error and the output of graft e2e --rerun before it runs.
func (p *recordProject) planOf() (int, string) {
	p.t.Helper()
	var out bytes.Buffer
	r := NewRunner(p.root, p.cfg, &out, &out)
	defer r.Close()
	plan, err := r.rerunPlan(p.t.Context(), "e2e", "")
	if err != nil {
		out.WriteString(err.Error())
	}
	return len(plan), out.String()
}

// --rerun takes the failed tests from the records: when the last failed run has
// none, it says so and why.
func TestRerunTellsOfAnUnrecordedFailure(t *testing.T) {
	const (
		none = "e2e: no failed tests on this line of work"
		lost = "is not recorded, so its failed tests are unknown"
	)
	for _, tc := range []struct {
		name  string
		steps func(p *recordProject)
		want  []string
		not   string
		plan  int
	}{
		{name: "no run", steps: func(p *recordProject) { p.commitAny() }, want: []string{none}, not: lost},
		{name: "another stack", steps: func(p *recordProject) {
			p.write(".git/stack", "Z")
			p.runTask(failingRun)
		}, want: []string{"e2e: no recorded failed tests", lost, "stack of another tree; rebuild it", "rebuild with graft stack-up, then run the whole task: graft e2e"}},
		{name: "another stack, rebuilt since", steps: func(p *recordProject) {
			p.write(".git/stack", "Z")
			p.runTask(failingRun)
			p.write(".git/stack", "Y")
		}, want: []string{lost, "stack of another tree; rebuild it"}},
		{name: "the stack changed during the run", steps: func(p *recordProject) {
			p.runTask("echo Y2 > .git/stack; exit 1\n")
		}, want: []string{lost, "stack changed during the run. To have them, rebuild with graft stack-up, then"}},
		{name: "the tree changed during the run", steps: func(p *recordProject) {
			p.runTask("echo more > source.txt; exit 1\n")
		}, want: []string{lost, "changed while it ran. To have them, run the whole task: graft e2e"}, not: "stack-up"},
		{name: "a pass on another stack", steps: func(p *recordProject) {
			p.write(".git/stack", "Z")
			p.runTask(passingRun)
		}, want: []string{none}, not: lost},
		{name: "recorded later", steps: func(p *recordProject) {
			p.write(".git/stack", "Z")
			p.runTask(failingRun)
			p.write(".git/stack", "Y")
			p.record("e2e", 0, stats.ResultPass, nil)
		}, want: []string{none}, not: lost},
		{name: "recorded later with arguments", steps: func(p *recordProject) {
			p.write(".git/stack", "Z")
			p.runTask(failingRun)
			p.write(".git/stack", "Y")
			p.record("e2e", 0, stats.ResultPass, []string{"some"})
		}, want: []string{lost}},
		{name: "an earlier recorded failure", steps: func(p *recordProject) {
			p.commitAny()
			p.record("e2e", time.Minute, stats.ResultFail, nil, taskcache.Test{"playwright", "a.spec.ts", "[browser] X"})
			p.write(".git/stack", "Z")
			p.runTask(failingRun)
		}, want: []string{"these are the failed tests of an earlier run", lost}, plan: 1},
		{name: "a later recorded failure", steps: func(p *recordProject) {
			p.write(".git/stack", "Z")
			p.runTask(failingRun)
			p.write(".git/stack", "Y")
			p.record("e2e", 0, stats.ResultFail, nil, taskcache.Test{"playwright", "a.spec.ts", "[browser] X"})
		}, not: lost, plan: 1},
		{name: "on another branch", steps: func(p *recordProject) {
			p.commitAny()
			p.git("checkout", "-qb", "other")
			p.write(".git/stack", "Z")
			p.runTask(failingRun)
			p.git("checkout", "-q", "-")
		}, want: []string{none}, not: lost},
		{name: "here and then on another branch", steps: func(p *recordProject) {
			p.write(".git/stack", "Z")
			p.runTask(failingRun)
			p.git("checkout", "-qb", "other")
			p.runTask(failingRun)
			p.git("checkout", "-q", "-")
		}, want: []string{lost, "stack of another tree"}},
		{name: "the branch changed during the run", steps: func(p *recordProject) {
			p.runTask("git checkout -q --detach && git commit -q --allow-empty -m PROJ-123 && echo Y2 > .git/stack; exit 1\n")
			p.git("checkout", "-q", "-")
		}, want: []string{lost}},
		{name: "a later recorded failure with arguments", steps: func(p *recordProject) {
			p.write(".git/stack", "Z")
			p.runTask(failingRun)
			p.write(".git/stack", "Y")
			p.record("e2e", 0, stats.ResultFail, []string{"some"}, taskcache.Test{"playwright", "a.spec.ts", "[browser] X"})
		}, not: lost, plan: 1},
		{name: "a rerun on another stack", steps: func(p *recordProject) {
			p.commitAny()
			p.record("e2e", time.Minute, stats.ResultFail, nil, taskcache.Test{"playwright", "a.spec.ts", "[browser] X"})
			p.write("run.sh", failingRun)
			p.commitAny()
			p.write(".git/stack", "Z")
			r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
			defer r.Close()
			if err := r.Rerun(p.t.Context(), "e2e", ""); err == nil {
				p.t.Fatal("the rerun passed")
			}
		}, not: lost, plan: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRecordProject(t, unrecordedStack)
			p.write(".git/stack", "Y")
			p.write("run.sh", passingRun)
			tc.steps(p)
			plan, got := p.planOf()
			if plan != tc.plan {
				t.Errorf("%d reruns, want %d", plan, tc.plan)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("no %q in:\n%s", want, got)
				}
			}
			if tc.not != "" && strings.Contains(got, tc.not) {
				t.Errorf("%q in:\n%s", tc.not, got)
			}
		})
	}
}

// A task whose passes are cached runs again only with --no-cache.
func TestUnrecordedFailureOfACachedTask(t *testing.T) {
	p := newRecordProject(t, strings.Replace(unrecordedStack, "cache: {skip: false}", "cache: tree", 1))
	p.write(".git/stack", "Z")
	p.runTask(failingRun)
	if _, got := p.planOf(); !strings.Contains(got, "run the whole task: graft e2e --no-cache") {
		t.Errorf("a pass in the cache would skip the run:\n%s", got)
	}
}

// A run cut short tells nothing of the tests.
func TestInterruptedRunIsNoUnrecordedFailure(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		p := newRecordProject(t, unrecordedStack)
		p.commitAny()
		r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
		ctx, cancel := context.WithCancel(t.Context())
		if interrupted {
			cancel()
		}
		f := &frame{task: "e2e", unrecorded: r.notRecordedHere(notRecorded{reason: "PROJ-123"})}
		r.keepResult(ctx, f, taskKey{}, nil, stats.Usage{}, errors.New("failed"))
		cancel()
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if _, got := p.planOf(); strings.Contains(got, "is not recorded") == interrupted {
			t.Errorf("interrupted %t:\n%s", interrupted, got)
		}
	}
}

// The first commit continues the tree that had none.
func TestUnrecordedFailureBeforeTheFirstCommit(t *testing.T) {
	p := newRecordProject(t, unrecordedStack)
	p.commitAny()
	p.git("update-ref", "-d", "HEAD")
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	r.noteUnrecorded("e2e", r.notRecordedHere(notRecorded{reason: "another stack"}))
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"unborn", "committed"} {
		if _, got := p.planOf(); !strings.Contains(got, "another stack") {
			t.Errorf("%s:\n%s", state, got)
		}
		p.commitAny()
	}
}
