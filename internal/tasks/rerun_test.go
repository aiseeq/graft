package tasks

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

func (p *checkProject) record(name string, ago time.Duration, result string, args []string, tests ...taskcache.Test) {
	p.t.Helper()
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	defer r.Close()
	check, err := r.checkInputs(p.t.Context(), name, args, "")
	if err != nil {
		p.t.Fatal(err)
	}
	check.Result = result
	switch result {
	case stats.ResultFail:
		check.Failed = tests
	case stats.ResultSkip:
		check.Result, check.Skipped = stats.ResultPass, tests
	case stats.ResultPass:
		check.Passed = tests
	}
	check.Full = len(args) == 0 && result != stats.ResultSkip
	dir, err := taskcache.Dir()
	if err != nil {
		p.t.Fatal(err)
	}
	entry := taskcache.Entry{Task: name, Project: p.root, Time: time.Now().Add(-ago), Record: &check.Record}
	if err := taskcache.Store(dir, check.Key, entry); err != nil {
		p.t.Fatal(err)
	}
}

const webRerun = `verify: {full: [web-unit, e2e]}
tasks:
  web-unit: {run: [[true]]}
  e2e:
    tests: playwright
    rerun: {task: e2e, args: ['{package}', --grep, '{test}']}
    run: [[sh, run.sh, '{args}']]
`

func TestRerunVerifyOrder(t *testing.T) {
	p := newCheckProject(t, webRerun)
	x := taskcache.Test{"playwright", "e2e/login.spec.ts", "[browser] wrong code keeps status"}
	args := []string{x[1], "--grep", "wrong code keeps status"}
	p.record("e2e", 12*time.Minute, stats.ResultFail, nil, x)
	p.write("fix", "PROJ-123")
	const commands = "  1. graft e2e -- e2e/login.spec.ts --grep 'wrong code keeps status'\n  2. graft e2e\n  3. graft web-unit\n"
	if got := p.verify(false); !strings.HasSuffix(got, commands) || !strings.Contains(got, "and has not passed on this tree") {
		t.Fatalf("expected failure first:\n%s", got)
	}
	p.record("e2e", 5*time.Minute, stats.ResultPass, args, x)
	p.write("fix", "PROJ-123 revised")
	p.record("e2e", 4*time.Minute, stats.ResultPass, args)
	if got := p.verify(false); strings.Contains(got, "passed alone") || !strings.HasSuffix(got, commands) {
		t.Fatalf("other content or an empty report counted:\n%s", got)
	}
	p.record("e2e", 2*time.Minute, stats.ResultPass, args, x)
	if got := p.verify(false); !strings.Contains(got, "e2e: wrong code keeps status passed alone ") ||
		!strings.Contains(got, "ago; now the whole task: graft e2e") || strings.Contains(got, "--grep") ||
		!strings.HasSuffix(got, "  1. graft e2e\n  2. graft web-unit\n") {
		t.Fatalf("expected full task after single pass:\n%s", got)
	}
	p.record("e2e", time.Minute, stats.ResultSkip, args, x)
	if got := p.verify(false); !strings.Contains(got, "wrong code keeps status was failing, now skipped") || strings.Contains(got, "passed alone") {
		t.Fatalf("expected skipped test:\n%s", got)
	}
	p.record("e2e", 0, stats.ResultPass, nil, x)
	if got := p.verify(false); strings.Contains(got, "graft e2e") || strings.Contains(got, "was failing") {
		t.Fatalf("old failure after whole pass:\n%s", got)
	}
}

const goRerun = `verify: {full: [e2e]}
tasks:
  e2e: {heavy: true, remote: false, tests: go, run: [[go, test, -json, '{args}']]}
`

func TestRerunDefaultAndLimit(t *testing.T) {
	p := newCheckProject(t, goRerun)
	var failed []taskcache.Test
	for _, name := range []string{"X/a", "X/b", "B", "C", "D", "E", "F", "G"} {
		failed = append(failed, taskcache.Test{"go", "projectA", name})
	}
	p.record("e2e", time.Minute, stats.ResultFail, nil, failed...)
	got := p.verify(false)
	if strings.Count(got, " -- -run ") != 5 || !strings.Contains(got, "2 more failed tests") ||
		!strings.Contains(got, "1. graft e2e -- -run '^X$' projectA") || !strings.Contains(got, "5. graft e2e -- -run '^E$' projectA") ||
		!strings.Contains(got, "6. graft e2e\n") {
		t.Fatalf("expected first five:\n%s", got)
	}
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	defer r.Close()
	for _, name := range []string{"X", "E", "F"} {
		args := []string{"-run", "^" + name + "$", "projectA"}
		if r.matchesRerun("e2e", args) != (name != "F") || r.matchesRerun("e2e", append(args, "./...")) {
			t.Errorf("wrong eligibility for %v", args)
		}
	}
	p.record("e2e", 0, stats.ResultFail, []string{"-run", "B"}, failed[2])
	if r.matchesRerun("e2e", []string{"-run", "^X$", "projectA"}) || !r.matchesRerun("e2e", []string{"-run", "^B$", "projectA"}) {
		t.Error("only the latest failed record should count")
	}
}

func TestRerunSeparateTask(t *testing.T) {
	p := newCheckProject(t, `verify: {full: [e2e]}
tasks:
  e2e:
    tests: jest
    run: [[sh, run.sh]]
    rerun: {task: single, args: ['{package}', '--name={test_re}', '{test}']}
  single: {cache: tree, tests: jest, run: [[sh, run.sh, '{args}']]}
`)
	x := taskcache.Test{"jest", "login.test.js", "user's [a.b] {package}"}
	p.record("e2e", time.Minute, stats.ResultFail, nil, x)
	got := p.verify(false)
	_, cmd, ok := strings.Cut(got, "1. graft single -- ")
	cmd, _, _ = strings.Cut(cmd, "\n")
	args, err := config.SplitCommand(cmd)
	want := []string{x[1], `--name=^user's \[a\.b\] \{package\}$`, x[2]}
	if !ok || err != nil || !slices.Equal(args, want) {
		t.Fatalf("command did not round-trip: %v, %v\n%s", args, err, got)
	}
	r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
	defer r.Close()
	if !r.matchesRerun("single", args) || r.matchesRerun("e2e", args) {
		t.Fatal("wrong target")
	}
	p.record("single", 0, stats.ResultPass, args, x)
	if got := p.verify(false); !strings.Contains(got, "now the whole task: graft e2e") {
		t.Fatalf("separate task pass: %s", got)
	}
}

func TestRerunUndeclared(t *testing.T) {
	p := newCheckProject(t, `verify: {full: [e2e]}
tasks:
  e2e: {tests: go, run: [[go, test, -json], [sh, run.sh, '{args}']]}
`)
	p.record("e2e", 0, stats.ResultFail, nil, taskcache.Test{"go", "projectA", "X"})
	if got := p.verify(false); !strings.Contains(got, "rerun is not declared") || strings.Contains(got, "-run") || !strings.HasSuffix(got, "1. graft e2e\n") {
		t.Fatal(got)
	}
}

func TestRerunValidation(t *testing.T) {
	for _, spec := range []string{"task: missing, args: ['{test}']", "task: fixed, args: ['{test}']", "task: e2e, args: [-run, .]", "task: e2e, args: ['{test}', '{typo}']"} {
		body := fmt.Sprintf("schema: 1\nversion: {mode: file, file: VERSION}\ntasks:\n  fixed: {run: [[true]]}\n  e2e: {tests: go, run: [[go, test, '{args}']], rerun: {%s}}\n", spec)
		if _, err := config.Parse([]byte(body)); err == nil || !strings.Contains(err.Error(), "rerun") {
			t.Errorf("rerun %s: %v", spec, err)
		}
	}
}

func TestRerunWorkLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{{"ancestor", true}, {"unrelated", false}, {"other dirty worktree", false}, {"same dirty worktree", true}, {"same content", true}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCheckProject(t, goRerun)
			commit := func(root string) {
				gittest.Run(t, root, "add", "-A")
				gittest.Run(t, root, "commit", "-qm", "PROJ-123")
			}
			commit(p.root)
			other := &checkProject{t, filepath.Join(t.TempDir(), "other"), p.cfg}
			gittest.Run(t, p.root, "worktree", "add", "-q", "--detach", other.root, "HEAD")
			if tc.name != "ancestor" {
				other.write("fix", "X")
			}
			if tc.name == "unrelated" || tc.name == "same content" {
				commit(other.root)
			}
			other.record("e2e", time.Minute, stats.ResultFail, nil, taskcache.Test{"go", "projectA", "X"})
			switch tc.name {
			case "same dirty worktree":
				p = other
				p.write("fix", "changed")
			case "same content", "other dirty worktree":
				p.write("fix", "X")
			default:
				p.write("fix", "changed")
				commit(p.root)
			}
			r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
			defer r.Close()
			if r.matchesRerun("e2e", []string{"-run", "^X$", "projectA"}) != tc.want {
				t.Errorf("want priority %v", tc.want)
			}
			if got := p.verify(false); strings.Contains(got, " -- -run ") != tc.want {
				t.Errorf("wrong rerun advice:\n%s", got)
			}
		})
	}
}
