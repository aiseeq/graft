package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
)

// Verify reads run records using the same inputs as a direct task.
func (a *App) Verify(ctx context.Context, full bool) (err error) {
	repo, cfg, err := a.open()
	if err != nil {
		return err
	}
	r := a.runner(repo, cfg)
	defer func() { err = errors.Join(err, r.Close()) }()
	return r.Verify(ctx, full)
}

// VerifyTasks fails unless each of the named tasks has passed.
func (a *App) VerifyTasks(ctx context.Context, names []string) (err error) {
	repo, cfg, err := a.open()
	if err != nil {
		return err
	}
	r := a.runner(repo, cfg)
	defer func() { err = errors.Join(err, r.Close()) }()
	return r.VerifyTasks(ctx, names)
}

// checkDeployVerify refuses a target with verify: full without the full runs,
// and any target while a test of its deps that failed has not passed since: the
// deploy would only tell after all its deps whether the fix helped.
func (a *App) checkDeployVerify(ctx context.Context, r *deployRun) error {
	if r.target.Verify == config.VerifyFull {
		missing, err := r.tasks.FullMissing(ctx)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return fmt.Errorf("full verification is missing on this tree:\n  %s", strings.Join(missing, "\n  "))
		}
	}
	frozen := r.freezeForBranch()
	deps := slices.DeleteFunc(slices.Clone(r.target.Deps), func(task string) bool { return freezeAdvisory(frozen, task) })
	failed, err := r.tasks.FailedUnpassed(ctx, deps)
	if err != nil {
		return err
	}
	if len(failed) > 0 {
		return fmt.Errorf("failed tests of its deps have not passed yet:\n  %s", strings.Join(failed, "\n  "))
	}
	return nil
}

func (a *App) checkVerify(cfg *config.Config) {
	v := cfg.Verify
	if v == nil {
		v = &config.Verify{}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Tasks)) {
		t := cfg.Tasks[name]
		if t.Tests != "" && !cfg.CheckingTask(name) && !slices.Contains(v.Subsets, name) {
			fmt.Fprintf(a.Stderr, "graft check: %s has tests: %s but is not in verify.full or verify.subsets; prod does not require it\n", name, t.Tests)
		}
	}
	for _, name := range v.Stack.Tasks {
		for _, step := range cfg.Tasks[name].Run {
			if build := stackBuildStep(cfg, step); build != "" {
				fmt.Fprintf(a.Stderr, "graft check: %s runs graft %s while holding the stack lock. Make %s a dependency instead\n", name, build, build)
			}
		}
	}
}

func stackBuildStep(cfg *config.Config, step config.Step) string {
	if cfg.StackBuild(step.Task) {
		return step.Task
	}
	words := step.Argv
	if step.Shell != "" {
		words = strings.Fields(step.Shell)
	}
	for i, word := range words {
		if filepath.Base(word) != "graft" {
			continue
		}
		next := words[i+1:]
		if len(next) > 0 && next[0] == "run" {
			next = next[1:]
		}
		if len(next) > 0 && cfg.StackBuild(next[0]) {
			return next[0]
		}
	}
	return ""
}
