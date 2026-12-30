package tasks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

// Verify reports on the cache without running tasks or recording hits.
func (r *Runner) Verify(ctx context.Context, full bool) error {
	_, err := r.verify(ctx, full, false, r.Stdout)
	return err
}

// VerifyTasks fails unless each named task has a pass that stands for a run
// without arguments on this tree, also with cache.skip: false, and no recorded
// run of its deps and inner tasks failed after that. It starts none of them.
func (r *Runner) VerifyTasks(ctx context.Context, names []string) error {
	dir, err := taskcache.Dir()
	if err != nil {
		return err
	}
	var missing, inner []string
	for _, name := range names {
		t := r.Config.Tasks[name]
		if t == nil {
			return fmt.Errorf("no task %s", name)
		}
		if t.Cache == nil && !r.Config.RecordsRuns(name) || r.Config.StackBuild(name) || r.Config.HasInstallInGraph(name) {
			return fmt.Errorf("task %s keeps no passes: name one that tests, with cache", name)
		}
		for _, ref := range r.Config.StartedBy(name) {
			if r.Config.StackTask(ref) && !r.Config.StackTask(name) {
				return fmt.Errorf("task %s starts %s, and its pass does not tell on which stack: name %s", name, ref, ref)
			}
			if !slices.Contains(names, ref) && !slices.Contains(inner, ref) {
				inner = append(inner, ref)
			}
		}
		passed, why, err := r.passOf(ctx, dir, name)
		switch {
		case err != nil:
			missing = append(missing, fmt.Sprintf("%s: %v; then run %s", name, err, r.verifyCommand(ctx, name, false)))
		case passed == "":
			missing = append(missing, name+": "+why+"run "+r.verifyCommand(ctx, name, false))
		default:
			fmt.Fprintf(r.Stdout, "%s: passed %s\n", name, passed)
		}
	}
	failed, err := r.failedInner(ctx, dir, inner)
	if err != nil {
		return err
	}
	if missing = append(failed, missing...); len(missing) > 0 {
		return fmt.Errorf("not passed on this tree:\n  %s", strings.Join(missing, "\n  "))
	}
	return nil
}

// failedInner names the tasks of inner whose last run on this tree failed,
// with what to run.
func (r *Runner) failedInner(ctx context.Context, dir string, inner []string) ([]string, error) {
	failed, err := r.FailedUnpassed(ctx, inner)
	if err != nil {
		return nil, err
	}
	// A run that failed without naming a test, as a build does, is not in failed.
	for _, ref := range inner {
		again := r.verifyCommand(ctx, ref, true)
		if !r.Config.RecordsRuns(ref) || slices.ContainsFunc(failed, func(f string) bool { return strings.HasSuffix(f, ": run "+again) }) {
			continue
		}
		key, err := r.cacheKey(ctx, ref, nil)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref, err)
		}
		runs, err := taskcache.Runs(dir, ref, key.id, 1)
		if err != nil {
			return nil, err
		}
		if len(runs) > 0 && runs[0].Result == stats.ResultFail {
			failed = append(failed, ref+": the last run failed; run "+again)
		}
	}
	return failed, nil
}

// passOf tells when task name passed as it is now and, for a task without such
// a pass, why the last run does not count when that is known.
func (r *Runner) passOf(ctx context.Context, dir, name string) (passed, why string, err error) {
	if _, err := r.stackID(ctx, name); err != nil {
		return "", "", fmt.Errorf("%w; %s", err, r.rebuildHint(ctx))
	}
	key, err := r.cacheKey(ctx, name, nil)
	if err != nil {
		return "", "", err
	}
	e, hit, coveredBy, err := r.lookupTaskPass(ctx, dir, name, nil, key)
	if err != nil {
		return "", "", err
	}
	if hit {
		passed = e.Time.Local().Format(time.RFC3339)
		if coveredBy != "" {
			passed += " by " + coveredBy
		}
		return passed, "", nil
	}
	file, err := r.spoilingSource(name)
	switch {
	case err != nil:
		return "", "", err
	case file != "":
		why = "a run with " + file + ", a source Git ignores, does not count; "
	case e.Record == nil:
	case e.Result == stats.ResultFail:
		why = "the last run failed; "
	case r.Config.CheckingTask(name) && !e.Full:
		why = "the last run was partial; "
	}
	return "", why, nil
}

// FullMissing names the tasks that do not have a clean full run on this tree
// with what to run, in the order Verify lists it, and why a pass could not be
// looked up, once for all the tasks it holds for. The items are for a list
// indented by two spaces.
func (r *Runner) FullMissing(ctx context.Context) ([]string, error) {
	return r.fullMissing(ctx, false)
}

// fullMissing is FullMissing, for an install by the runs that prove something
// to it (installRuns).
func (r *Runner) fullMissing(ctx context.Context, install bool) ([]string, error) {
	next, err := r.verify(ctx, true, install, io.Discard)
	unread := map[string][]string{}
	for _, n := range next {
		if n.why != "" {
			unread[n.why] = append(unread[n.why], n.task)
		}
	}
	missing := make([]string, 0, len(next))
	for _, n := range next {
		if names := unread[n.why]; len(names) > 0 {
			missing = append(missing, strings.Join(names, ", ")+": "+strings.ReplaceAll(n.why, "\n", "\n    "))
			delete(unread, n.why)
		}
		missing = append(missing, n.task+": run "+n.command)
	}
	return missing, err
}

// FailedUnpassed names what to run before the tasks deps start again: the tests
// of these tasks that failed on this line of work and have not passed since,
// one by one as --rerun takes them, then the whole tasks. The items are for a
// list indented by two spaces.
func (r *Runner) FailedUnpassed(ctx context.Context, deps []string) ([]string, error) {
	var names []string
	r.visitTaskGraph(nil, &config.Task{Deps: deps}, "", false, func(name string, task *config.Task, _ []config.Step) {
		if task.Tests != "" && r.Config.RecordsRuns(name) {
			names = append(names, name)
		}
	})
	if len(names) == 0 {
		return nil, nil
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return nil, err
	}
	tree, err := r.content()
	if err != nil {
		return nil, err
	}
	line, err := r.lineOn(dir, tree)
	if err != nil {
		return nil, err
	}
	var singles, whole []string
	for _, name := range names {
		open, err := line.subsetFailure(name)
		if err != nil {
			return nil, err
		}
		if open.Record == nil {
			continue
		}
		passed, err := line.passedWhole(open)
		if err != nil {
			return nil, err
		}
		var unread error
		if !passed {
			passed, unread = r.lastPassed(ctx, dir, name, tree)
		}
		if passed {
			continue
		}
		commands, err := line.reruns(ctx, name, open.Failed)
		if err != nil {
			return nil, err
		}
		title := rerunTitle(open.Failed[0])
		if more := len(open.Failed) - 1; more > 0 {
			title += fmt.Sprintf(" and %d more", more)
		}
		why := fmt.Sprintf("%s: %s, not passed since", failedOn(open), title)
		if unread != nil {
			why += fmt.Sprintf(" (passes on this tree not looked up: %s)", strings.Join(strings.Fields(unread.Error()), " "))
		}
		for _, command := range commands {
			singles = append(singles, why+": run "+command)
			why = name
		}
		whole = append(whole, why+": run "+r.verifyCommand(ctx, name, true))
	}
	return slices.Concat(singles, whole), nil
}

// lastPassed says that the last run of the whole task name with its inputs as
// they are in tree passed: what failed is not in this tree, as after a revert,
// and a cached task would not even run.
func (r *Runner) lastPassed(ctx context.Context, dir, name string, tree *gitx.Content) (bool, error) {
	stack := ""
	if r.Config.StackTask(name) {
		var err error
		if stack, err = r.stackID(ctx, name); err != nil {
			return false, err
		}
	}
	key, err := r.cacheKeyOn(ctx, name, nil, tree, stack)
	if err != nil {
		return false, err
	}
	runs, err := taskcache.Runs(dir, name, key.id, 0)
	if err != nil {
		return false, err
	}
	whole := slices.IndexFunc(runs, func(e taskcache.Entry) bool { return len(e.Args) == 0 })
	return whole >= 0 && runs[whole].Result == stats.ResultPass, nil
}

// passedWhole says that the task of failure passed without arguments after it on
// this line of work, not on an older commit. That settles a failed test the tree
// no longer has or now skips. A filter in the task's own step is not looked at:
// the deploy starts the same step.
func (l workLine) passedWhole(failure taskcache.Entry) (passed bool, err error) {
	err = taskcache.VisitRuns(l.dir, failure.Task, l.runner.recordRepo(), func(e taskcache.Entry) bool {
		if !e.Time.After(failure.Time) {
			return false
		}
		passed = len(e.Args) == 0 && e.Result == stats.ResultPass && l.includes(e) &&
			(e.Content == l.whole || failure.Dirty && e.Project == failure.Project || l.isAncestor(failure.Head, e.Head))
		return !passed
	})
	return passed, err
}

// reruns are the --rerun commands of task name that repeat a test of open. It
// goes by the failure --rerun reads, or the command would not find its test.
func (l workLine) reruns(ctx context.Context, name string, open []taskcache.Test) ([]string, error) {
	r := l.runner
	spec := r.Config.Tasks[name].RerunTemplate(name)
	if spec == nil {
		return nil, nil
	}
	failure, err := l.lastFailure(name)
	if err != nil || failure.Record == nil {
		return nil, err
	}
	command := r.verifyInvocation(ctx, name, spec.Task, false)
	var commands []string
	runs, _ := singleRuns(spec, failure.Failed)
	for _, run := range runs {
		if slices.ContainsFunc(run.tests, func(test taskcache.Test) bool { return slices.Contains(open, test) }) {
			commands = append(commands, command+" --rerun "+shellcmd.Quote(run.selector))
		}
	}
	return commands, nil
}

// nextRun is a command that brings a task closer to a pass on this tree. The
// first one of a task says why its passes could not be looked up or do not
// count, "" when neither holds.
type nextRun struct{ task, command, why string }

func (r *Runner) verify(ctx context.Context, full, install bool, out io.Writer) ([]nextRun, error) {
	if r.Config.Verify == nil || len(r.Config.Verify.Full) == 0 {
		return nil, errors.New("no tasks in verify.full in .graft.yaml")
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return nil, err
	}
	tree, err := r.content()
	if err != nil {
		return nil, err
	}
	line, err := r.lineOn(dir, tree)
	if err != nil {
		return nil, err
	}
	var missing, skipped []string
	var stack string
	var stackErr error
	unread := map[string]string{}
	noPass := func(name, why string) {
		fmt.Fprintf(out, "%s: %s\n", name, why)
		missing, unread[name] = append(missing, name), why
	}
	for _, name := range r.verifyTasks() {
		required := r.Config.CheckingTask(name)
		id := ""
		if r.Config.StackTask(name) {
			if stack == "" && stackErr == nil {
				stack, stackErr = r.stackID(ctx, name)
			}
			if stackErr != nil {
				if !required {
					continue
				}
				noPass(name, fmt.Sprintf("no pass (%v). %s", stackErr, r.rebuildHint(ctx)))
				continue
			}
			id = stack
		}
		key, err := r.cacheKeyOn(ctx, name, nil, tree, id)
		if err != nil {
			if !required {
				continue
			}
			// A run records its pass under the same key.
			noPass(name, fmt.Sprintf("no pass (%v); fix that first, or a run is not recorded", err))
			continue
		}
		runs, why, err := r.verifiedRuns(dir, name, key.id, full, install)
		if err != nil {
			return nil, err
		}
		if shown, ok := r.showRuns(out, name, line.whole, runs, full); !ok {
			if !shown {
				other, err := r.sayNoPass(out, dir, name, key, line.whole)
				if err != nil {
					return nil, err
				}
				why = cmp.Or(why, other)
			}
			missing, unread[name] = append(missing, name), why
		} else if required && slices.ContainsFunc(runs, func(e taskcache.Entry) bool { return e.SkippedOn(line.whole) }) {
			skipped = append(skipped, name)
		}
	}
	next, err := line.showNext(ctx, missing, skipped, full, out)
	sayWhy(next, unread)
	return next, err
}

// sayWhy gives the first command of each task why its passes do not count.
func sayWhy(next []nextRun, why map[string]string) {
	for i, n := range next {
		next[i].why = why[n.task]
		delete(why, n.task)
	}
}

// sayNoPass prints that task name has no pass on this content. It returns the
// line when a full pass with other inputs explains it, "" otherwise.
func (r *Runner) sayNoPass(out io.Writer, dir, name string, key taskKey, content string) (string, error) {
	other, err := r.otherInputsPass(dir, name, key, content)
	if err != nil {
		return "", err
	}
	none, why := "no pass on this tree", ""
	if other != "" {
		none += ": " + other
		why = none
	}
	fmt.Fprintf(out, "%s: %s\n", name, none)
	return why, nil
}

// otherInputsPass tells how the last full pass of task name on this content
// differs from a run now, "" when there is none or it does not differ.
func (r *Runner) otherInputsPass(dir, name string, key taskKey, content string) (string, error) {
	var last taskcache.Entry
	err := taskcache.VisitRuns(dir, name, r.recordRepo(), func(e taskcache.Entry) bool {
		if !e.Full || e.Result != stats.ResultPass || len(e.Flaky) != 0 || e.Content != content || len(e.Args) != 0 || e.Key == key.id {
			return true
		}
		last = e
		return false
	})
	if err != nil || last.Record == nil {
		return "", err
	}
	var differs []string
	for _, part := range taskcache.ChangedParts(last.Parts, key.parts) {
		switch part {
		case "inputs":
			names := ""
			// A record of an older graft does not name them.
			if len(last.Inputs) > 0 {
				names = strings.Join(changedInputNames(last.Inputs, inputFingerprints(key.inputs)), ", ")
			}
			differs = append(differs, "another "+cmp.Or(names, "set of inputs"))
		case "definition":
			differs = append(differs, "another task definition")
		case "graft":
			differs = append(differs, "another graft")
		}
	}
	if len(differs) == 0 {
		return "", nil
	}
	return "the full run of " + last.Time.Local().Format("2006-01-02 15:04") + " had " + strings.Join(differs, " and "), nil
}

// verifiedRuns are the runs of task name under key that verify judges: the
// last one, all of them with full. why is as installRuns tells it.
func (r *Runner) verifiedRuns(dir, name, key string, full, install bool) (runs []taskcache.Entry, why string, err error) {
	limit := 1
	if full {
		limit = 0
	}
	runs, err = taskcache.Runs(dir, name, key, limit)
	if err != nil || !install {
		return runs, "", err
	}
	return r.installRuns(name, runs)
}

// installRuns leaves out the passes that prove nothing to an install: a source
// git ignores was in the tree of the run, or is now in the tree that is
// installed itself. why names the file, also when it would only spoil the next
// run. A failure counts all the same.
func (r *Runner) installRuns(name string, runs []taskcache.Entry) (kept []taskcache.Entry, why string, err error) {
	repo, inTree := r.Repo, r.snapshot == nil
	if !inTree {
		repo = r.snapshot.main
	}
	file, err := r.ignoredSource(repo, name)
	if err != nil {
		return nil, "", err
	}
	spoiled := inTree && file != ""
	for _, e := range runs {
		if e.Result == stats.ResultPass && (spoiled || e.IgnoredSource != "") {
			file = cmp.Or(file, e.IgnoredSource)
			continue
		}
		kept = append(kept, e)
	}
	if file != "" {
		why = "a run with " + file + ", a source Git ignores, does not count: commit the file (git add -f), remove it before the run, or name it in cache.files of the task"
	}
	return kept, why, nil
}

// A dependency can fail before the parent starts. Report its own failure
// without adding a new required check or invalidating the parent's pass.
func (r *Runner) verifyTasks() []string {
	names := slices.Clone(r.Config.Verify.Full)
	root := &config.Task{Deps: r.Config.Verify.Full}
	r.visitTaskGraph(nil, root, "", false, func(name string, task *config.Task, _ []config.Step) {
		if task.Tests != "" && task.Cache != nil && !r.Config.CheckingTask(name) {
			names = append(names, name)
		}
	})
	return names
}

// showRuns prints the last of the runs that tell of this tree, if there is one.
// ok is whether the task needs no other run.
func (r *Runner) showRuns(out io.Writer, name, whole string, runs []taskcache.Entry, full bool) (shown, ok bool) {
	var current []taskcache.Entry
	for _, e := range runs {
		if len(e.Args) == 0 && (!full || e.Content == whole) {
			current = append(current, e)
		}
	}
	if !r.Config.CheckingTask(name) && (len(current) == 0 || current[0].Result != stats.ResultFail) {
		return false, true
	}
	if len(current) == 0 {
		return false, false
	}
	e := current[0]
	r.showRun(out, name, e, full)
	ok = e.Full && e.Result == stats.ResultPass && (!full || len(e.Flaky) == 0)
	if full && ok {
		failed, total := 0, 0
		for _, v := range current {
			if v.Full {
				total++
				if v.Result != stats.ResultPass || len(v.Flaky) > 0 {
					failed++
				}
			}
		}
		if failed > 0 {
			fmt.Fprintf(out, "  %s failed on this tree before it passed (%d of %d full runs)\n", name, failed, total)
		}
	}
	return true, ok
}

// showRun prints the run e of task name with the tests that did not pass in it.
func (r *Runner) showRun(out io.Writer, name string, e taskcache.Entry, full bool) {
	status := e.Result
	if full && len(e.Flaky) > 0 {
		status = "fail (flaky)"
	}
	if !e.Full {
		status += " (partial)"
	}
	revision := e.Head
	if revision == "" {
		revision = "unborn"
	}
	if e.Dirty {
		revision += " dirty"
	}
	if e.Stack != "" {
		revision += " stack " + e.Stack
	}
	cache := ""
	if r.Config.Tasks[name].Tests == config.TestsGo {
		cache = fmt.Sprintf(" (%d from go test cache)", e.CachedPackages)
	}
	fmt.Fprintf(out, "%s: %s at %s on %s in %s (%s), %d packages%s, %d tests, %d skipped\n", name, status, e.Time.Local().Format(time.RFC3339), e.Host, e.Project, revision, e.Packages, cache, e.Tests, e.SkipCount)
	for _, group := range []struct {
		kind  string
		tests []taskcache.Test
	}{
		{"failed", e.Failed}, {"flaky", e.Flaky}, {"skipped", e.Skipped},
	} {
		for _, test := range group.tests {
			fmt.Fprintf(out, "  %s: %s\n", group.kind, strings.Join(test[:], " "))
		}
	}
}

func (r *Runner) verifyCommand(ctx context.Context, name string, full bool) string {
	return r.verifyInvocation(ctx, name, name, full)
}

func taskCommand(name string) string {
	if name == "verify" {
		return "graft run verify"
	}
	return "graft " + name
}

// A dedicated rerun uses the source name but the target's heavy policy.
func (r *Runner) verifyInvocation(ctx context.Context, source, name string, full bool) string {
	cmd := taskCommand(source)
	t := r.Config.Tasks[name]
	if !t.Heavy {
		walk := heavyGraphWalker{runner: r, ctx: ctx, seen: map[string]bool{name: true}, noCache: full}
		heavy, err := walk.heavyByMarkOrHistory(name, t)
		if err != nil {
			fmt.Fprintf(r.Stderr, "graft: task history unavailable for %s: %v\n", name, err)
		}
		if !heavy {
			walk.visitTaskRefs(t)
		}
		if heavy || len(walk.misses) > 0 {
			cmd += " --heavy"
		}
	}
	if full {
		cmd += " --no-cache"
	}
	return cmd
}

// showNext puts failed checks ahead of other missing checks, preserving
// declaration order within each group. A skip is worth reporting even if
// the rest of a full run passed.
func (l workLine) showNext(ctx context.Context, missing, skipped []string, full bool, out io.Writer) ([]nextRun, error) {
	r := l.runner
	var singles, tasks, others []nextRun
	for _, name := range slices.Concat(missing, skipped) {
		needed := slices.Contains(missing, name)
		failure, err := l.lastFailure(name)
		if err != nil {
			return nil, err
		}
		if failure.Record == nil || len(failure.Failed) == 0 {
			if needed && r.Config.CheckingTask(name) {
				others = append(others, nextRun{task: name, command: r.verifyCommand(ctx, name, full)})
			}
			continue
		}
		whole := r.verifyCommand(ctx, name, full)
		if needed {
			fmt.Fprintf(out, "%s and has not passed on this tree:\n", failedOn(failure))
			tasks = append(tasks, nextRun{task: name, command: whole})
		}
		commands, err := l.retryCommands(ctx, failure, whole, full, needed, out)
		if err != nil {
			return nil, err
		}
		for _, command := range commands {
			singles = append(singles, nextRun{task: name, command: command})
		}
	}
	if !full {
		subsets, err := l.showSubsets(ctx, out)
		if err != nil {
			return nil, err
		}
		singles = append(singles, subsets...)
	}
	next := slices.Concat(singles, tasks, others)
	for i, n := range next {
		if len(tasks) > 0 {
			fmt.Fprintf(out, "  %d. %s\n", i+1, n.command)
		} else {
			fmt.Fprintln(out, "  "+n.command)
		}
	}
	return next, nil
}

// showSubsets tells of the failed tests of the tasks of verify.subsets that
// verify asks no run of, and returns their reruns.
func (l workLine) showSubsets(ctx context.Context, out io.Writer) ([]nextRun, error) {
	r := l.runner
	var next []nextRun
	for _, name := range r.Config.Verify.Subsets {
		if !r.onlySubset(name) {
			continue
		}
		failure, err := l.subsetFailure(name)
		if err != nil {
			return nil, err
		}
		if failure.Record == nil {
			continue
		}
		fmt.Fprintf(out, "%s; not passed since:\n", failedOn(failure))
		spec := r.Config.Tasks[name].RerunTemplate(name)
		if spec == nil {
			for _, test := range failure.Failed {
				fmt.Fprintf(out, "  failed: %s\n", strings.Join(test[:], " "))
			}
			fmt.Fprintf(out, "%s: rerun is not declared\n", name)
			continue
		}
		runs, more := singleRuns(spec, failure.Failed)
		for _, run := range runs {
			for _, test := range run.tests {
				fmt.Fprintf(out, "  failed: %s\n", strings.Join(test[:], " "))
			}
		}
		if more > 0 {
			fmt.Fprintf(out, "%s: %d more failed tests\n", name, more)
		}
		command := r.verifyInvocation(ctx, name, spec.Task, false)
		for _, run := range runs {
			next = append(next, nextRun{task: name, command: command + " --rerun " + shellcmd.Quote(run.selector)})
		}
	}
	return next, nil
}

func failedOn(failure taskcache.Entry) string {
	rev := shortRevision(failure.Head)
	if rev == "" {
		rev = "unborn"
	}
	if failure.Dirty {
		rev += " dirty"
	}
	return fmt.Sprintf("%s failed on %s (%s ago)", failure.Task, rev, ago(failure.Time))
}

func ago(at time.Time) string {
	d := max(0, time.Since(at))
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}

func (l workLine) retryCommands(ctx context.Context, failure taskcache.Entry, whole string, full, needed bool, out io.Writer) ([]string, error) {
	r, name := l.runner, failure.Task
	spec := r.Config.Tasks[name].RerunTemplate(name)
	target := name
	if spec != nil {
		target = spec.Task
	}
	status, err := l.testResults(failure, target)
	if err != nil {
		return nil, err
	}
	shown := make(map[taskcache.Test]bool)
	for _, test := range failure.Failed {
		if status[test].result == stats.ResultSkip && !shown[test] {
			shown[test] = true
			fmt.Fprintf(out, "%s: %s was failing, now skipped\n", name, test[2])
		}
	}
	if !needed {
		return nil, nil
	}
	if spec == nil {
		fmt.Fprintf(out, "%s: rerun is not declared\n", name)
		return nil, nil
	}
	runs, more := singleRuns(spec, failure.Failed)
	if more > 0 {
		fmt.Fprintf(out, "%s: %d more failed tests\n", name, more)
	}
	var commands []string
	base := whole
	if target != name {
		base = r.verifyInvocation(ctx, name, target, full)
	}
	for _, run := range runs {
		if at, passed := run.passedAlone(name, target, status); passed {
			fmt.Fprintf(out, "%s: %s passed alone %s ago; now the whole task: %s\n", name, run.title, ago(at), whole)
			continue
		}
		commands = append(commands, base+" --rerun "+shellcmd.Quote(run.selector))
	}
	return commands, nil
}

type testResult struct {
	run    *taskcache.Entry
	result string
}

// Look for the latest observation of each failed ID on this exact content.
// A successful process with a filter that selected nothing proves nothing.
func (l workLine) testResults(failure taskcache.Entry, target string) (map[taskcache.Test]testResult, error) {
	status := make(map[taskcache.Test]testResult)
	for _, id := range failure.Failed {
		status[id] = testResult{}
	}
	for _, task := range slices.Compact([]string{failure.Task, target}) {
		err := taskcache.VisitRuns(l.dir, task, l.runner.recordRepo(), func(e taskcache.Entry) bool {
			if !e.Time.After(failure.Time) {
				return false
			}
			if e.Content != l.whole {
				return true
			}
			note := func(ids []taskcache.Test, result string) {
				for _, id := range ids {
					if old, ok := status[id]; ok && (old.run == nil || old.run.Time.Before(e.Time)) {
						status[id] = testResult{&e, result}
					}
				}
			}
			note(e.Skipped, stats.ResultSkip)
			note(e.Failed, stats.ResultFail)
			note(e.Flaky, stats.ResultFlaky)
			note(e.Passed, e.Result)
			for _, id := range e.Passed {
				note(goParents(id), e.Result)
			}
			if e.RerunOf == failure.Task {
				note(e.RerunMissed, stats.ResultFail)
			}
			return true
		})
		if err != nil {
			return nil, err
		}
	}
	return status, nil
}

func (run singleRun) passedAlone(source, target string, status map[taskcache.Test]testResult) (time.Time, bool) {
	var entry *taskcache.Entry
	for _, test := range run.tests {
		latest := status[test]
		if latest.result != stats.ResultPass || entry != nil && latest.run != entry {
			return time.Time{}, false
		}
		entry = latest.run
	}
	if entry == nil || entry.Task != target || entry.RerunOf != source || len(entry.RerunMissed)+len(entry.Failed)+len(entry.Flaky) != 0 || !run.sameTests(entry.Passed) {
		return time.Time{}, false
	}
	return entry.Time, true
}

// sameTests says whether executed is the run's selection, whole and alone.
func (run singleRun) sameTests(executed []taskcache.Test) bool {
	missing, extra := run.compare(executed)
	return missing == 0 && extra == 0
}

// compare counts the tests of the run that executed lacks and the executed
// ones it did not select. Report order may differ, so it compares the IDs,
// including repeated names. Skipped neighbours did not run. go test runs a
// top-level test whole, with -count several times: its other subtests and its
// repeats are part of the selection, and a test that failed before its
// subtests started has run when one of them has.
func (run singleRun) compare(executed []taskcache.Test) (missing, extra int) {
	want := make(map[taskcache.Test]int, len(run.tests))
	for _, test := range run.tests {
		want[test]++
	}
	missing = len(run.tests)
	// The selected ones first: the subtests of a test that failed again
	// itself do not stand for it.
	var others []taskcache.Test
	for _, test := range executed {
		if want[test] > 0 {
			missing--
			want[test]--
		} else {
			others = append(others, test)
		}
	}
	for _, test := range others {
		if !run.runsWhole(test) {
			extra++
			continue
		}
		for _, parent := range goParents(test) {
			if want[parent] > 0 {
				want[parent]--
				missing--
			}
		}
	}
	return missing, extra
}

// goParents returns the Go tests that ran test as their subtest. A report
// lists the subtests alone, unless the parent failed and none of them did, or
// it passed and all of them were skipped.
func goParents(test taskcache.Test) []taskcache.Test {
	if test[0] != config.TestsGo {
		return nil
	}
	var parents []taskcache.Test
	for i, c := range test[2] {
		if c == '/' {
			parents = append(parents, taskcache.Test{test[0], test[1], test[2][:i]})
		}
	}
	return parents
}

// runsWhole says whether test is of the Go top-level test the run names.
func (run singleRun) runsWhole(test taskcache.Test) bool {
	of := run.tests[0]
	return test[0] == config.TestsGo && of[0] == test[0] && of[1] == test[1] && rerunTitle(test) == run.title
}
