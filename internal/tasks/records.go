package tasks

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path"
	"slices"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

const stackHere = "the shared stack is on this machine"

// checkRun belongs to the task frame. Only its own parsed reports count.
type checkRun struct {
	taskcache.Record
	start         taskKey
	packages      map[[2]string]bool // all reported packages, true if ever served from Go's cache
	missingReplay map[string]bool
	filtered      bool
	rerun         bool
}

func (c *checkRun) report(runner string, runs []stats.PackageRun) {
	for i := range runs {
		pkg := &runs[i]
		key := [2]string{runner, pkg.Package}
		cached, seen := c.packages[key]
		if pkg.Cached && !cached {
			c.CachedPackages++
		}
		c.packages[key] = cached || pkg.Cached
		if pkg.Cached && len(pkg.Tests) == 0 {
			if !seen {
				if c.missingReplay == nil {
					c.missingReplay = make(map[string]bool)
				}
				c.missingReplay[pkg.Package] = true
			}
		} else {
			delete(c.missingReplay, pkg.Package)
		}
		if pkg.Result == stats.ResultBuildFail || pkg.Result == stats.ResultFail {
			c.Result = stats.ResultFail
		}
		for _, test := range pkg.Tests {
			if test.SubtestsSkipped && !c.rerun {
				// It answers a rerun of that test. As coverage, a suite with
				// every case skipped proves nothing.
				continue
			}
			id := taskcache.Test{runner, pkg.Package, test.Name}
			switch test.Result {
			case stats.ResultSkip:
				c.Skipped = append(c.Skipped, id)
				continue
			case stats.ResultFail:
				c.Failed = append(c.Failed, id)
				c.Result = stats.ResultFail
			case stats.ResultFlaky:
				c.Flaky = append(c.Flaky, id)
			case stats.ResultPass:
				c.Passed = append(c.Passed, id)
			}
			c.Tests++
		}
	}
	c.Packages = len(c.packages)
	c.SkipCount = len(c.Skipped)
}

// Go normally replays test events on a cache hit. If only the package
// summary survived, use that package's most recent full pass. A selected
// run may have cached a different set of tests and cannot borrow it.
func (c *checkRun) recoverCached(history []taskcache.Entry) {
	for _, e := range history {
		if len(c.missingReplay) == 0 || c.filtered {
			return
		}
		found := map[string]bool{}
		for _, test := range e.Passed {
			if test[0] == config.TestsGo && c.missingReplay[test[1]] {
				c.Passed = append(c.Passed, test)
				c.Tests++
				found[test[1]] = true
			}
		}
		for _, test := range e.Skipped {
			if test[0] == config.TestsGo && c.missingReplay[test[1]] {
				c.Skipped = append(c.Skipped, test)
				c.SkipCount++
				found[test[1]] = true
			}
		}
		for pkg := range found {
			delete(c.missingReplay, pkg)
		}
	}
}

func (r *Runner) startCheck(ctx context.Context, name string, args []string, prior taskKey) (*checkRun, *notRecorded) {
	stack, err := r.stackID(ctx, name)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: %v. Running for debugging, this run will not count. %s\n", name, err, r.rebuildHint(ctx))
		return nil, r.notRecordedHere(notRecorded{reason: err.Error(), stack: true})
	}
	check, err := r.checkInputs(ctx, name, args, stack)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: cannot record this run: %v\n", name, err)
		return nil, r.notRecordedHere(notRecorded{reason: err.Error()})
	}
	if stack == "" && prior.id != "" && prior.id != check.Key {
		why := r.changedInputs(name, prior, check.start) + " changed before its steps began"
		fmt.Fprintf(r.Stderr, "graft: %s: %s, not recorded\n", name, why)
		return nil, &notRecorded{reason: why, head: check.Head}
	}
	return check, nil
}

func (r *Runner) checkInputs(ctx context.Context, name string, args []string, stack string) (*checkRun, error) {
	tree, err := r.content()
	if err != nil {
		return nil, err
	}
	key, err := r.cacheKeyOn(ctx, name, args, tree, stack)
	if err != nil {
		return nil, err
	}
	whole, err := r.wholeTree(tree)
	if err != nil {
		return nil, err
	}
	rec := taskcache.Record{
		Key: key.id, Content: whole, Stack: stack, Head: tree.Head, Dirty: tree.Dirty,
		Args: slices.Clone(args), Run: os.Getenv(stats.EnvRun), Repo: r.recordRepo(), Result: stats.ResultPass,
	}
	if err := r.noteIgnoredSource(&rec, name); err != nil {
		return nil, err
	}
	return &checkRun{Record: rec, start: key, packages: map[[2]string]bool{}}, nil
}

// noteIgnoredSource marks a run while the tree has a source git ignores.
func (r *Runner) noteIgnoredSource(rec *taskcache.Record, name string) error {
	file, err := r.spoilingSource(name)
	rec.IgnoredSource = cmp.Or(rec.IgnoredSource, file)
	return err
}

// spoilingSource is the ignored source for which a pass of the task on the tree
// as it is now proves nothing to an install, "" for none. Without an install
// task nobody asks, and the project does not pay for the search.
func (r *Runner) spoilingSource(name string) (string, error) {
	if !r.Config.Installs() {
		return "", nil
	}
	repo, err := r.repo()
	if err != nil {
		return "", err
	}
	return r.ignoredSource(repo, name)
}

func (r *Runner) spoiled(name, file string) {
	fmt.Fprintf(r.Stderr, "graft: %s: passed with %s, a source Git ignores, in the tree: neither the cache nor an install counts this run\n", name, file)
}

// ignoredSource is a source git ignores in the tree of repo, "" for none. What
// cache.files of the task names, or for a task of verify.full that of one it
// runs, is read there on purpose and is part of the key of its runs.
func (r *Runner) ignoredSource(repo *gitx.Repo, name string) (string, error) {
	files, err := repo.IgnoredSources(r.Config.Checks.IgnoredSources.Extensions)
	if err != nil || len(files) == 0 {
		return "", err
	}
	declared := map[string]bool{}
	own, whole := r.Config.Tasks[name], r.Config.CheckingTask(name)
	taskInGraph(r.Config, name, func(t *config.Task) bool {
		if t.Cache != nil && (whole || t == own) {
			for _, f := range t.Cache.Files {
				declared[path.Clean(f)] = true
			}
		}
		return false
	})
	for _, f := range files {
		if !declared[f] {
			return f, nil
		}
	}
	return "", nil
}

// finishCheck records the run of f and reports whether it is kept as a pass of
// the whole task.
func (r *Runner) finishCheck(ctx context.Context, f *frame, args []string, use stats.Usage, runErr error) bool {
	c := f.check
	if runErr != nil { //nolint:silent-error-handling // Persist the failed result so task history reflects the command failure.
		c.Result = stats.ResultFail
	}
	c.Host = r.hostOf(f)
	if f.mixedStepHosts && r.remoteHeavy != nil {
		c.Host = "local + " + r.remoteHeavy.Host
	} else if f.stepsHostSet {
		c.Host = f.stepsHost
	}
	if c.Host == "" {
		c.Host = "local"
	}
	if err := r.keepCheck(ctx, f.task, args, c, use); err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: %v\n", f.task, err)
		f.unrecorded = whyNotRecorded(err, c.Head)
		return false
	}
	if f.rerunPriority && c.RerunOf != "" && len(c.RerunMissed) == 0 {
		f.rerun.releaseClaim(r)
	}
	return r.Config.RecordsRuns(f.task) && c.Result == stats.ResultPass && c.Full && c.IgnoredSource == ""
}

func (r *Runner) keepCheck(ctx context.Context, name string, args []string, c *checkRun, use stats.Usage) error {
	stack, err := r.stackID(ctx, name)
	if err != nil || stack != c.Stack {
		return errStackChanged
	}
	if !r.Config.RecordsRuns(name) {
		return nil
	}
	tree, err := r.content()
	if err != nil {
		return err
	}
	key, err := r.cacheKeyOn(ctx, name, args, tree, stack)
	if err != nil {
		return err
	}
	whole, err := r.wholeTree(tree)
	if err != nil {
		return err
	}
	if c.Key != key.id || c.Content != whole {
		return fmt.Errorf("%s changed while it ran; not recorded", r.changedInputs(name, c.start, key))
	}
	if err := r.noteIgnoredSource(&c.Record, name); err != nil {
		return err
	}
	if c.IgnoredSource != "" && c.Result == stats.ResultPass {
		r.spoiled(name, c.IgnoredSource)
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		if err := r.judgeFull(dir, name, c, tree); err != nil {
			return err
		}
	}
	e := r.cacheEntry(name)
	e.Record, e.Parts = &c.Record, key.parts
	e.Inputs = inputFingerprints(key.inputs)
	e.WallS, e.UserS, e.SysS = use.Wall.Seconds(), use.User.Seconds(), use.Sys.Seconds()
	return taskcache.Store(dir, key.id, e)
}

// judgeFull tells by the full passes of task name in dir whether the check c
// of tree ran everything, and takes from them the names a cached package hid.
func (r *Runner) judgeFull(dir, name string, c *checkRun, tree *gitx.Content) error {
	const window = 9
	history, err := taskcache.FullPasses(dir, name, c.Repo, window)
	if err != nil {
		return err
	}
	c.recoverCached(history)
	if len(c.missingReplay) > 0 && !c.filtered && len(history) == window {
		older, err := taskcache.FullPasses(dir, name, c.Repo, 0)
		if err != nil {
			return err
		}
		c.recoverCached(older)
	}
	c.Full = len(c.missingReplay) == 0 && r.fullRun(name, c, tree, history)
	// Full Go passes also supply names for a later package cache hit.
	if c.Full && r.Config.Tasks[name].Tests != config.TestsGo {
		c.Passed = nil
	}
	return nil
}
