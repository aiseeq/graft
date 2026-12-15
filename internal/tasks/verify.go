package tasks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

// Verify reports on the cache without running tasks or recording hits.
func (r *Runner) Verify(ctx context.Context, full bool) error {
	if r.Config.Verify == nil || len(r.Config.Verify.Full) == 0 {
		return errors.New("no tasks in verify.full in .graft.yaml")
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return err
	}
	tree, err := r.content()
	if err != nil {
		return err
	}
	line, err := r.lineOn(dir, tree)
	if err != nil {
		return err
	}
	var missing, skipped []string
	var stack string
	var stackErr error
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
				fmt.Fprintf(r.Stdout, "%s: no pass (%v). %s\n", name, stackErr, r.rebuildHint(ctx))
				missing = append(missing, name)
				continue
			}
			id = stack
		}
		key, _, err := r.cacheKeyOn(ctx, name, nil, tree, id)
		if err != nil {
			if !required {
				continue
			}
			fmt.Fprintf(r.Stdout, "%s: no pass (%v)\n", name, err)
			missing = append(missing, name)
			continue
		}
		limit := 1
		if full {
			limit = 0
		}
		runs, err := taskcache.Runs(dir, name, key, limit)
		if err != nil {
			return err
		}
		if !r.showRuns(name, line.whole, runs, full) {
			missing = append(missing, name)
		} else if required && slices.ContainsFunc(runs, func(e taskcache.Entry) bool {
			return e.Content == line.whole && len(e.Skipped) > 0
		}) {
			skipped = append(skipped, name)
		}
	}
	return line.showNext(ctx, missing, skipped, full)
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

func (r *Runner) showRuns(name, whole string, runs []taskcache.Entry, full bool) bool {
	var current []taskcache.Entry
	for _, e := range runs {
		if len(e.Args) == 0 && (!full || e.Content == whole) {
			current = append(current, e)
		}
	}
	if !r.Config.CheckingTask(name) && (len(current) == 0 || current[0].Result != stats.ResultFail) {
		return true
	}
	if len(current) == 0 {
		fmt.Fprintf(r.Stdout, "%s: no pass on this tree\n", name)
		return false
	}
	e := current[0]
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
	fmt.Fprintf(r.Stdout, "%s: %s at %s on %s in %s (%s), %d packages%s, %d tests, %d skipped\n", name, status, e.Time.Local().Format(time.RFC3339), e.Host, e.Project, revision, e.Packages, cache, e.Tests, e.SkipCount)
	for _, group := range []struct {
		kind  string
		tests []taskcache.Test
	}{
		{"failed", e.Failed}, {"flaky", e.Flaky}, {"skipped", e.Skipped},
	} {
		for _, test := range group.tests {
			fmt.Fprintf(r.Stdout, "  %s: %s\n", group.kind, strings.Join(test[:], " "))
		}
	}
	ok := e.Full && e.Result == stats.ResultPass && (!full || len(e.Flaky) == 0)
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
			fmt.Fprintf(r.Stdout, "  %s failed on this tree before it passed (%d of %d full runs)\n", name, failed, total)
		}
	}
	return ok
}

func (r *Runner) verifyCommand(ctx context.Context, name string, full bool) string {
	cmd := "graft " + name
	if name == "verify" {
		cmd = "graft run verify"
	}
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
func (l workLine) showNext(ctx context.Context, missing, skipped []string, full bool) error {
	r := l.runner
	var singles, tasks, others []string
	for _, name := range slices.Concat(missing, skipped) {
		needed := slices.Contains(missing, name)
		failure, err := l.lastFailure(name)
		if err != nil {
			return err
		}
		if failure.Record == nil || len(failure.Failed) == 0 {
			if needed && r.Config.CheckingTask(name) {
				others = append(others, r.verifyCommand(ctx, name, full))
			}
			continue
		}
		whole := r.verifyCommand(ctx, name, full)
		if needed {
			rev := shortRevision(failure.Head)
			if rev == "" {
				rev = "unborn"
			}
			if failure.Dirty {
				rev += " dirty"
			}
			fmt.Fprintf(r.Stdout, "%s failed on %s (%s ago) and has not passed on this tree:\n", name, rev, ago(failure.Time))
			tasks = append(tasks, whole)
		}
		commands, err := l.retryCommands(ctx, failure, whole, full, needed)
		if err != nil {
			return err
		}
		singles = append(singles, commands...)
	}
	for i, cmd := range slices.Concat(singles, tasks, others) {
		if len(tasks) > 0 {
			fmt.Fprintf(r.Stdout, "  %d. %s\n", i+1, cmd)
		} else {
			fmt.Fprintln(r.Stdout, "  "+cmd)
		}
	}
	return nil
}

func ago(at time.Time) string {
	d := max(0, time.Since(at))
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}

func (l workLine) retryCommands(ctx context.Context, failure taskcache.Entry, whole string, full, needed bool) ([]string, error) {
	r, name := l.runner, failure.Task
	spec := rerunTemplate(name, r.Config.Tasks[name])
	target := name
	if spec != nil {
		target = spec.Task
	}
	status, err := l.testResults(failure, target)
	if err != nil {
		return nil, err
	}
	for _, test := range failure.Failed {
		if status[test].result == stats.ResultSkip {
			fmt.Fprintf(r.Stdout, "%s: %s was failing, now skipped\n", name, test[2])
		}
	}
	if !needed {
		return nil, nil
	}
	if spec == nil {
		fmt.Fprintf(r.Stdout, "%s: rerun is not declared\n", name)
		return nil, nil
	}
	runs, more := singleRuns(spec, failure.Failed)
	if more > 0 {
		fmt.Fprintf(r.Stdout, "%s: %d more failed tests\n", name, more)
	}
	var commands []string
	base := whole
	if target != name {
		base = r.verifyCommand(ctx, target, full)
	}
	for _, run := range runs {
		if at, passed := run.passedAlone(target, status); passed {
			fmt.Fprintf(r.Stdout, "%s: %s passed alone %s ago; now the whole task: %s\n", name, run.title, ago(at), whole)
			continue
		}
		commands = append(commands, base+" -- "+envs.QuoteArgs(run.args))
	}
	return commands, nil
}

type testResult struct {
	at           time.Time
	result, task string
	args         []string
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
					if old, ok := status[id]; ok && old.at.Before(e.Time) {
						status[id] = testResult{e.Time, result, e.Task, e.Args}
					}
				}
			}
			note(e.Skipped, stats.ResultSkip)
			note(e.Failed, stats.ResultFail)
			note(e.Flaky, stats.ResultFlaky)
			note(e.Passed, e.Result)
			return true
		})
		if err != nil {
			return nil, err
		}
	}
	return status, nil
}

func (run singleRun) passedAlone(target string, status map[taskcache.Test]testResult) (time.Time, bool) {
	var at time.Time
	for _, test := range run.tests {
		e := status[test]
		if e.task != target || e.result != stats.ResultPass || !slices.Equal(e.args, run.args) ||
			!at.IsZero() && !at.Equal(e.at) {
			return time.Time{}, false
		}
		at = e.at
	}
	return at, true
}
