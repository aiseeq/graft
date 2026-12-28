package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
	"github.com/aiseeq/graft/v2/internal/testreport"
)

const maxReruns = 5

func (r *Runner) tryRerunPlace(name string, req *rerunRequest) *loadgate.RerunPlace {
	var place *loadgate.RerunPlace
	path, err := LoadLock()
	if err == nil {
		place, err = loadgate.TryRerun(path, r.kind(name))
	}
	// Reserve this definition before admission. The marker outlives both
	// the ten-minute place and a process that dies before it can record.
	if place != nil && !req.claim(r) {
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
			runs[i].selector = run.withPackage()
		}
	}
	return runs, len(seen) - len(runs)
}

func (s singleRun) withPackage() string { return s.tests[0][1] + "::" + s.title }

func rerunArgs(spec *config.Rerun, test taskcache.Test) []string {
	file, title := test[1], test[2]
	pattern := "^" + regexp.QuoteMeta(title) + "$"
	if test[0] == config.TestsPlaywright {
		// Playwright also treats its file argument as a regexp. Match
		// the reported path in the title to exclude same-named files.
		file = regexp.QuoteMeta(file)
		// The grep title ends with any tags attached to the test.
		pattern = "(?:^| )" + file + " " + regexp.QuoteMeta(title) + `(?: @\S+)*$`
	}
	fill := strings.NewReplacer("{package}", file, "{test_re}", pattern)
	args := slices.Clone(spec.Args)
	for i, arg := range args {
		args[i] = fill.Replace(arg)
	}
	return args
}

type workLine struct {
	runner           *Runner
	dir, head, whole string
	ancestors        map[[2]string]bool // the answers of isAncestor so far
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
	return l.isAncestor(e.Head, l.head)
}

func (l workLine) isAncestor(older, newer string) bool {
	pair := [2]string{older, newer}
	is, known := l.ancestors[pair]
	if !known {
		ok, err := l.runner.Repo.IsAncestor(older, newer)
		is = err == nil && ok
		l.ancestors[pair] = is
	}
	return is
}

// lastFailure is the run of task name that failed last on this line of work
// and is not settled by a full pass; of a task of verify.subsets, subsetFailure.
func (l workLine) lastFailure(name string) (taskcache.Entry, error) {
	if l.runner.onlySubset(name) {
		return l.subsetFailure(name)
	}
	var failure taskcache.Entry
	var passes []taskcache.Entry
	err := taskcache.VisitRuns(l.dir, name, l.runner.recordRepo(), func(e taskcache.Entry) bool {
		// A broken selector is not a new failure of the requested test.
		if len(e.RerunMissed) != 0 || e.RerunOf != "" && len(e.Failed) == 0 {
			return true
		}
		if !l.includes(e) {
			return true
		}
		if e.Full && e.Result == stats.ResultPass {
			passes = append(passes, e)
			return len(e.Skipped) > 0
		}
		if e.Result != stats.ResultFail {
			return true
		}
		// A whole pass settles the failures before it, also once the tree has
		// changed since, unless it skipped what had failed.
		if slices.ContainsFunc(passes, func(pass taskcache.Entry) bool {
			return !slices.ContainsFunc(e.Failed, func(test taskcache.Test) bool { return slices.Contains(pass.Skipped, test) })
		}) {
			return true
		}
		failure = e
		return false
	})
	return failure, err
}

// onlySubset says that verify asks for no run of task name: it is in
// verify.subsets, and no task of verify.full depends on it.
func (r *Runner) onlySubset(name string) bool {
	v := r.Config.Verify
	return v != nil && slices.Contains(v.Subsets, name) && !slices.Contains(r.verifyTasks(), name)
}

// subsetFailure is the last failed run of task name of verify.subsets, with
// all the tests of the task that failed on this line of work and did not pass
// since. A full run may never come, so the pass of a test itself settles it,
// alone or among others.
func (l workLine) subsetFailure(name string) (taskcache.Entry, error) {
	h := subsetHistory{line: l, passed: map[testRun]time.Time{}}
	var since time.Time
	err := taskcache.VisitRuns(l.dir, name, l.runner.recordRepo(), func(e taskcache.Entry) bool {
		h.note(e)
		// Every failure before a clean full pass of this tree, or of this
		// commit in this worktree, is settled.
		if e.Full && e.Result == stats.ResultPass && len(e.Skipped)+len(e.Flaky) == 0 &&
			(e.Content == l.whole || e.Head == l.head && e.Project == l.runner.project()) {
			since = e.Time
			return false
		}
		return true
	})
	if err != nil {
		return taskcache.Entry{}, err
	}
	if spec := l.runner.Config.Tasks[name].RerunTemplate(name); spec != nil && spec.Task != name {
		// The other runs of that task are not of this one.
		err := taskcache.VisitRuns(l.dir, spec.Task, l.runner.recordRepo(), func(e taskcache.Entry) bool {
			if e.RerunOf == name {
				h.note(e)
			}
			return e.Time.After(since)
		})
		if err != nil {
			return taskcache.Entry{}, err
		}
	}
	return h.failure(name), nil
}

// subsetHistory is what the runs of a task of verify.subsets tell of its tests.
type subsetHistory struct {
	line   workLine
	places []runPlace
	passed map[testRun]time.Time // the last pass of a test at a place
	whole  []taskcache.Entry     // the full passes
	failed []taskcache.Entry     // the failures on the line of work
}

// runPlace is the state of the tree that runs were made on.
type runPlace struct {
	head, project string
	same          bool // the content of the tree now
}

type testRun struct {
	test  taskcache.Test
	place int
}

// note keeps the failures of e and its passes. Those of another dirty worktree
// of this line of work count too: a fix is tested before it is committed.
func (h *subsetHistory) note(e taskcache.Entry) {
	on := h.line.includes(e)
	if !on && (!e.Dirty || !h.line.isAncestor(e.Head, h.line.head)) {
		return
	}
	// A broken selector is not a new failure of the requested test.
	light, record := e, *e.Record
	record.Passed, light.Record = nil, &record // it may list thousands
	if on && e.Result == stats.ResultFail && len(e.RerunMissed) == 0 && len(e.Failed) > 0 {
		h.failed = append(h.failed, light)
	}
	if e.Full && e.Result == stats.ResultPass {
		h.whole = append(h.whole, light)
	}
	place := runPlace{e.Head, e.Project, e.Content == h.line.whole}
	at := slices.Index(h.places, place)
	if at < 0 {
		at, h.places = len(h.places), append(h.places, place)
	}
	pass := func(test taskcache.Test) {
		if run := (testRun{test, at}); h.passed[run].Before(e.Time) {
			h.passed[run] = e.Time
		}
	}
	red := map[taskcache.Test]bool{}
	for _, id := range slices.Concat(e.Failed, e.Flaky) {
		for _, test := range append(goParents(id), id) {
			red[test] = true
		}
	}
	parts := goSubtestArgs(e.Args)
	for _, id := range e.Passed {
		if !red[id] {
			pass(id)
		}
		for _, parent := range goParents(id) {
			if !red[parent] && !parts {
				pass(parent)
			}
		}
	}
}

// goSubtestArgs says that args select some subtests of a Go test: the pass of
// these is not one of the test.
func goSubtestArgs(args []string) bool {
	for i, arg := range args {
		name, value, joined := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !strings.HasPrefix(arg, "-") || !slices.Contains([]string{"run", "test.run", "skip", "test.skip"}, name) {
			continue
		}
		if !joined && i+1 < len(args) {
			value = args[i+1]
		}
		if strings.Contains(value, "/") {
			return true
		}
	}
	return false
}

// failure is the last run of task name with a test that has not passed since,
// with all such tests, those of the last run first.
func (h *subsetHistory) failure(name string) taskcache.Entry {
	slices.SortStableFunc(h.failed, func(a, b taskcache.Entry) int { return b.Time.Compare(a.Time) })
	var last taskcache.Entry
	var open []taskcache.Test
	for _, e := range h.failed {
		for _, test := range e.Failed {
			if slices.Contains(open, test) || h.settled(test, e) {
				continue
			}
			open = append(open, test)
			if last.Record == nil {
				last = e
			}
		}
	}
	if last.Record != nil {
		last.Task, last.Failed = name, open
	}
	return last
}

func (h *subsetHistory) settled(test taskcache.Test, failure taskcache.Entry) bool {
	for i, place := range h.places {
		if h.passed[testRun{test, i}].After(failure.Time) && h.settles(place, failure) {
			return true
		}
	}
	return slices.ContainsFunc(h.whole, func(pass taskcache.Entry) bool {
		return pass.Time.After(failure.Time) && !slices.Contains(pass.Skipped, test) && !slices.Contains(pass.Flaky, test) &&
			h.settles(runPlace{pass.Head, pass.Project, pass.Content == h.line.whole}, failure)
	})
}

// settles says that a later pass at place tells of failure: a pass on an older
// commit does not, what broke the test may have come after it.
func (h *subsetHistory) settles(place runPlace, failure taskcache.Entry) bool {
	return place.same || failure.Dirty && place.project == failure.Project || h.line.isAncestor(failure.Head, place.head)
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
	return workLine{runner: r, dir: dir, head: tree.Head, whole: whole, ancestors: map[[2]string]bool{}}, err
}

// Only Rerun constructs this request. Ordinary task arguments never grant
// priority, even if they happen to run exactly the same tests.
type rerunRequest struct {
	source  string
	target  string
	block   string
	claimed bool
	watch   string
	singleRun
}

func (r *Runner) rerunPlan(ctx context.Context, name, selector string) ([]rerunRequest, error) {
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
	failure, historyErr := line.lastFailure(name)
	if historyErr != nil && failure.Record == nil {
		return nil, historyErr
	}
	if err := line.tellUnrecorded(ctx, name, failure); err != nil {
		return nil, err
	}
	block, err := r.rerunBlockPath(line.dir, name, spec)
	if err != nil {
		return nil, err
	}
	if spec.Task != name && historyErr == nil {
		historyErr = taskcache.VisitRuns(line.dir, spec.Task, r.recordRepo(), func(e taskcache.Entry) bool {
			return e.Time.After(failure.Time)
		})
	}
	if historyErr != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: incomplete run history, using ordinary placement: %v\n", name, historyErr)
		block = ""
	}
	runs, _ := singleRuns(spec, failure.Failed)
	var plan []rerunRequest
	for _, run := range runs {
		// A command with the package was printed while the name was not alone.
		if selector == "" || run.selector == selector || run.withPackage() == selector {
			plan = append(plan, rerunRequest{source: name, target: spec.Task, block: block, singleRun: run})
		}
	}
	if len(plan) == 0 || selector != "" && len(plan) != 1 {
		return nil, fmt.Errorf("%s: no unique failed test %q among the first %d reruns (see graft verify)", name, selector, maxReruns)
	}
	return plan, nil
}

// tellUnrecorded tells of a failed run without a record that came after failure.
// It is an error when failure has no tests to repeat.
func (l workLine) tellUnrecorded(ctx context.Context, name string, failure taskcache.Entry) error {
	r := l.runner
	var since time.Time
	if failure.Record != nil {
		since = failure.Time
	}
	lost, err := l.unrecorded(ctx, name, since)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: %v\n", name, err)
	}
	switch known := failure.Record != nil && len(failure.Failed) > 0; {
	case !known && lost != "":
		return fmt.Errorf("%s: no recorded failed tests on this line of work; %s", name, lost)
	case !known:
		return fmt.Errorf("%s: no failed tests on this line of work", name)
	case lost != "":
		fmt.Fprintf(r.Stderr, "graft: %s: these are the failed tests of an earlier run; %s\n", name, lost)
	}
	return nil
}

// Rerun snapshots the failure once so one unsuccessful attempt cannot
// change which tests the rest of the command selects.
func (r *Runner) Rerun(ctx context.Context, name, selector string) error {
	plan, err := r.rerunPlan(ctx, name, selector)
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
	data, err := json.Marshal([]any{r.recordRepo(), source, spec, t.Tests, t.Run, t.Deps, t.Dir, t.Env, t.Cache})
	if err != nil {
		return "", fmt.Errorf("encode %s rerun definition: %w", source, err)
	}
	return filepath.Join(filepath.Dir(dir), "rerun-blocked", fmt.Sprintf("%x", sha256.Sum256(data))), nil
}

func (req *rerunRequest) claim(r *Runner) bool {
	if req.block == "" {
		return false
	}
	err := os.MkdirAll(filepath.Dir(req.block), 0o700)
	if err == nil {
		err = os.Mkdir(req.block, 0o700)
	}
	if err == nil {
		req.claimed = true
		return true
	}
	if errors.Is(err, os.ErrExist) {
		fmt.Fprintf(r.Stderr, "graft: %s: rerun priority disabled for this task definition\n", req.source)
	} else {
		fmt.Fprintf(r.Stderr, "graft: %s: cannot reserve rerun priority, using ordinary placement: %v\n", req.source, err)
	}
	return false
}

func (req *rerunRequest) releaseClaim(r *Runner) {
	if !req.claimed {
		return
	}
	req.claimed = false
	if err := os.Remove(req.block); err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: cannot restore rerun priority: %v\n", req.source, err)
	}
}

// A step reports through either stdout or a file. The zero value describes
// a step without a reporter.
type stepReport struct {
	stream  *testreport.GoTest
	file    string
	readErr error
}

// Only a completed report accounts for a started step. A later report,
// including one containing only skips, cannot fill an earlier gap.
func (r *Runner) observeStepReport(cmd *exec.Cmd, report stepReport) {
	if len(r.frames) == 0 {
		return
	}
	if cmd != nil {
		status := r.remoteStatuses[cmd]
		if cmd.ProcessState == nil || status.valid && !status.status.Started {
			return
		}
	}
	complete := report.stream != nil && report.stream.Complete() ||
		report.file != "" && report.readErr == nil
	if !complete {
		r.frames[len(r.frames)-1].rerunUnknownReport = true
	}
}

// Check the actual report before releasing the priority place. A failing
// test is a valid selection. Skips and empty reports are not executions.
func (r *Runner) checkRerun(f *frame) {
	req := f.rerun
	if req == nil {
		return
	}
	if f.check == nil {
		if f.rerunPriority {
			fmt.Fprintf(r.Stderr, "graft: %s: no run record, rerun priority disabled\n", req.source)
		}
		return
	}
	c := f.check
	c.RerunOf = req.source
	executed := slices.Concat(c.Passed, c.Failed, c.Flaky)
	nested := req.hasNestedTests(r)
	if !f.rerunUnknownReport && !nested && req.sameTests(executed) {
		return
	}
	// Remember the requested IDs even if the report lists none of them.
	c.RerunMissed = req.tests
	if !f.rerunPriority {
		return
	}
	if f.rerunUnknownReport {
		fmt.Fprintf(r.Stderr, "graft: warning: rerun of %s had a missing or incomplete step report, rerun priority disabled\n", req.source)
		// Even a partial report can prove that too many tests ran.
		if _, extra := req.compare(executed); extra == 0 {
			return
		}
	}
	if nested {
		fmt.Fprintf(r.Stderr, "graft: warning: rerun of %s also ran dependency or nested tests, rerun priority disabled\n", req.source)
	} else if len(executed) == 0 {
		fmt.Fprintf(r.Stderr, "graft: warning: rerun template for %s selected 0 tests for %s\n", req.source, req.title)
	} else {
		fmt.Fprintf(r.Stderr, "graft: warning: rerun template for %s selected more or different tests than %s: %d\n", req.source, req.title, len(executed))
	}
}

// Reports stay with their own task. Share just the fact that another test
// ran, including when a step starts a separate graft through a shell.
const rerunWatchEnv = "GRAFT_RERUN_WATCH"

// openWatch makes the directory where nested test runs leave their evidence.
func (req *rerunRequest) openWatch() (leave func(), err error) {
	parentWatch := os.Getenv(rerunWatchEnv)
	req.watch, err = os.MkdirTemp(parentWatch, "graft-rerun-")
	if err != nil {
		return nil, fmt.Errorf("prepare rerun observation: %w", err)
	}
	if parentWatch == "" {
		return func() { _ = os.RemoveAll(req.watch) }, nil //nolint:ignored-error // Temporary evidence cleanup must not change the rerun's result.
	}
	// A nested --rerun may itself run dependencies. Only remove an
	// empty watch, leaving any evidence for the outermost rerun.
	return func() { _ = os.Remove(req.watch) }, nil //nolint:ignored-error // A watch with evidence is not empty and stays.
}

// Leave evidence before running the first test step. A crash or missing
// report must not let the parent claim a single pass. Cache hits never
// reach this point. An observed run of only skips clears its own marker.
func (r *Runner) watchNestedTests(f *frame) (func(), error) {
	dir := os.Getenv(rerunWatchEnv)
	if len(r.frames) > 1 && r.frames[0].rerun != nil {
		dir = r.frames[0].rerun.watch
	}
	if dir == "" {
		return nil, nil
	}
	marker, err := os.MkdirTemp(dir, "tests-")
	if err != nil {
		return nil, fmt.Errorf("mark nested test run: %w", err)
	}
	return func() {
		if !f.rerunUnknownReport && f.check != nil && f.check.Tests == 0 && f.check.SkipCount > 0 {
			if err := os.Remove(marker); err != nil {
				fmt.Fprintf(r.Stderr, "graft: cannot clear nested skip marker: %v\n", err)
			}
		}
	}, nil
}

func (req *rerunRequest) hasNestedTests(r *Runner) bool {
	files, err := os.ReadDir(req.watch)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: cannot verify nested tests: %v\n", err)
	}
	return err != nil || len(files) > 0
}
