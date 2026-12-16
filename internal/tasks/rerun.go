package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

const maxReruns = 5

func (r *Runner) tryRerunPlace(name string, req *rerunRequest) *loadgate.RerunPlace {
	var place *loadgate.RerunPlace
	path, err := loadLock()
	if err == nil {
		place, err = loadgate.TryRerun(path, r.kind(name))
	}
	// Check the previous holder's result while we own the place.
	if place != nil && !req.canPrioritize(r) {
		err = place.Release()
		place = nil
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: cannot take rerun priority: %v, using ordinary placement\n", name, err)
	}
	return place
}

func rerunTitle(test taskcache.Test) string {
	title := test[2]
	switch test[0] {
	case config.TestsGo:
		title, _, _ = strings.Cut(title, "/")
	case config.TestsPlaywright:
		if rest, ok := strings.CutPrefix(title, "["); ok {
			if _, plain, ok := strings.Cut(rest, "] "); ok {
				title = plain
			}
		}
		// Playwright joins describe titles with spaces for --grep.
		title = strings.ReplaceAll(title, " › ", " ")
	}
	return title
}

type singleRun struct {
	title, selector string
	args            []string
	tests           []taskcache.Test
}

// The report counts leaves and browser projects separately. One printed
// command may cover several of them. Keep the original IDs for later reports.
func singleRuns(spec *config.Rerun, failed []taskcache.Test) ([]singleRun, int) {
	var runs []singleRun
	seen := map[taskcache.Test]int{}
	titles := map[string]int{}
	for _, test := range failed {
		title := rerunTitle(test)
		if title == "" {
			continue
		}
		key := taskcache.Test{test[0], test[1], title}
		i, ok := seen[key]
		if !ok {
			i = len(seen)
			seen[key] = i
			titles[title]++
			if i < maxReruns {
				args := rerunArgs(spec, key)
				runs = append(runs, singleRun{title: title, args: args})
			}
		}
		if i < maxReruns {
			runs[i].tests = append(runs[i].tests, test)
		}
	}
	for i, run := range runs {
		runs[i].selector = run.title
		if titles[run.title] > 1 || run.title == "--" || run.title == "--rerun" {
			runs[i].selector = run.tests[0][1] + "::" + run.title
		}
	}
	return runs, len(seen) - len(runs)
}

func rerunArgs(spec *config.Rerun, test taskcache.Test) []string {
	title := test[2]
	pattern := "^" + regexp.QuoteMeta(title) + "$"
	if test[0] == config.TestsPlaywright {
		// Playwright also treats its file argument as a regexp. Match
		// the reported path in the title to exclude same-named files.
		pattern = "(?:^| )" + regexp.QuoteMeta(test[1]+" "+title) + "$"
	}
	fill := strings.NewReplacer("{package}", test[1], "{test}", title, "{test_re}", pattern)
	args := slices.Clone(spec.Args)
	for i, arg := range args {
		args[i] = fill.Replace(arg)
	}
	return args
}

type workLine struct {
	runner           *Runner
	dir, head, whole string
}

func (l workLine) includes(e taskcache.Entry) bool {
	if e.Dirty {
		return e.Project == l.runner.project()
	}
	if e.Content == l.whole {
		return true
	}
	if e.Head == "" || l.head == "" {
		return false
	}
	ok, err := l.runner.Repo.IsAncestor(e.Head, l.head)
	return err == nil && ok
}

func (l workLine) lastFailure(name string) (taskcache.Entry, error) {
	var failure taskcache.Entry
	err := taskcache.VisitRuns(l.dir, name, l.runner.recordRepo(), func(e taskcache.Entry) bool {
		// A broken selector is not a new failure of the requested test.
		if len(e.RerunMissed) != 0 || e.RerunOf != "" && len(e.Failed) == 0 {
			return true
		}
		if e.Result == stats.ResultFail && l.includes(e) {
			failure = e
			return false
		}
		return true
	})
	return failure, err
}

func (r *Runner) currentLine() (workLine, error) {
	dir, err := taskcache.Dir()
	if err != nil {
		return workLine{}, err
	}
	tree, err := r.content()
	if err != nil {
		return workLine{}, err
	}
	return r.lineOn(dir, tree)
}

func (r *Runner) lineOn(dir string, tree *gitx.Content) (workLine, error) {
	whole, err := r.wholeTree(tree)
	return workLine{runner: r, dir: dir, head: tree.Head, whole: whole}, err
}

// Only Rerun constructs this request. Ordinary task arguments never grant
// priority, even if they happen to run exactly the same tests.
type rerunRequest struct {
	source string
	target string
	block  string
	singleRun
}

func (r *Runner) rerunPlan(name, selector string) ([]rerunRequest, error) {
	t := r.Config.Tasks[name]
	if t == nil {
		return nil, fmt.Errorf("unknown task %q", name)
	}
	if !r.Config.RecordsRuns(name) {
		return nil, fmt.Errorf("%s: no run records, configure verify.full or cache with tests", name)
	}
	spec := t.RerunTemplate(name)
	if spec == nil {
		return nil, fmt.Errorf("%s: rerun is not declared", name)
	}
	line, err := r.currentLine()
	if err != nil {
		return nil, err
	}
	failure, err := line.lastFailure(name)
	if err != nil {
		return nil, err
	}
	if failure.Record == nil || len(failure.Failed) == 0 {
		return nil, fmt.Errorf("%s: no failed tests on this line of work", name)
	}
	block, err := r.rerunBlockPath(line.dir, name, spec)
	if err != nil {
		return nil, err
	}
	runs, _ := singleRuns(spec, failure.Failed)
	var plan []rerunRequest
	for _, run := range runs {
		if selector == "" || run.selector == selector {
			plan = append(plan, rerunRequest{name, spec.Task, block, run})
		}
	}
	if len(plan) == 0 || selector != "" && len(plan) != 1 {
		return nil, fmt.Errorf("%s: no unique failed test %q among the first %d reruns (see graft verify)", name, selector, maxReruns)
	}
	return plan, nil
}

// Rerun snapshots the failure once so one unsuccessful attempt cannot
// change which tests the rest of the command selects.
func (r *Runner) Rerun(ctx context.Context, name, selector string) error {
	plan, err := r.rerunPlan(name, selector)
	if err != nil {
		return err
	}
	if r.ForceHeavyTask == name {
		r.ForceHeavyTask = plan[0].target
		defer func() { r.ForceHeavyTask = name }()
	}
	var failures []error
	for i := range plan {
		req := &plan[i]
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), errors.Join(failures...))
		}
		fmt.Fprintf(r.Stderr, "graft: %s: rerunning %s\n", name, req.selector)
		if err := r.runChecked(ctx, req.target, req.args, req); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// A bad selector must stay disabled across worktrees, edits and expiry
// of individual run records. Only the definition, not the tree, is hashed.
func (r *Runner) rerunBlockPath(dir, source string, spec *config.Rerun) (string, error) {
	t := r.Config.Tasks[spec.Task]
	data, err := json.Marshal([]any{r.recordRepo(), source, spec, t.Tests, t.Run})
	if err != nil {
		return "", fmt.Errorf("encode %s rerun definition: %w", source, err)
	}
	return filepath.Join(filepath.Dir(dir), "rerun-blocked", fmt.Sprintf("%x", sha256.Sum256(data))), nil
}

func (req *rerunRequest) canPrioritize(r *Runner) bool {
	_, err := os.Stat(req.block)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: cannot check rerun priority: %v\n", req.source, err)
	} else {
		fmt.Fprintf(r.Stderr, "graft: %s: rerun priority disabled until the template or steps change\n", req.source)
	}
	return false
}

// Check the actual report before releasing the priority place. A failing
// test is a valid selection. Skips and empty reports are not executions.
func (r *Runner) checkRerun(f *frame) {
	req := f.rerun
	if req == nil || f.check == nil {
		return
	}
	c := f.check
	c.RerunOf = req.source
	executed := slices.Concat(c.Passed, c.Failed, c.Flaky)
	if req.sameTests(executed) {
		return
	}
	// Remember the requested IDs even if the report lists none of them.
	c.RerunMissed = req.tests
	if !f.rerunPriority {
		return
	}
	if len(executed) == 0 {
		fmt.Fprintf(r.Stderr, "graft: warning: rerun template for %s selected 0 tests for %s\n", req.source, req.title)
	} else {
		fmt.Fprintf(r.Stderr, "graft: warning: rerun template for %s selected more or different tests than %s: %d\n", req.source, req.title, len(executed))
	}
	if err := req.disablePriority(); err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: cannot disable rerun priority: %v\n", req.source, err)
	}
}

func (req *rerunRequest) disablePriority() error {
	if err := os.MkdirAll(filepath.Dir(req.block), 0o755); err != nil {
		return fmt.Errorf("create rerun priority directory: %w", err)
	}
	return os.WriteFile(req.block, []byte("rerun selection mismatch\n"), 0o600)
}
