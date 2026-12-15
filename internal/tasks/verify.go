package tasks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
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
	whole, err := r.wholeTree(tree)
	if err != nil {
		return err
	}
	var missing []string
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
		if !r.showRuns(name, whole, runs, full) && required {
			missing = append(missing, name)
		}
	}
	for _, name := range missing {
		fmt.Fprintln(r.Stdout, "  "+r.verifyCommand(ctx, name, full))
	}
	return nil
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
