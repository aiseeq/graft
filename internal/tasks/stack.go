package tasks

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func (r *Runner) stackID(ctx context.Context, name string) (string, error) {
	if !r.Config.StackTask(name) {
		return "", nil
	}
	return r.localStackID(ctx)
}

// DeployStackID reads the shipped image independently of the local stack
// when the target provides a label command.
func (r *Runner) DeployStackID(ctx context.Context, target string, env []string) (string, error) {
	if target != "" {
		cmd := r.Config.Deploy.Targets[target].Stack
		if len(cmd.Argv) > 0 {
			return r.readLabel(ctx, "deploy.targets."+target+".stack", cmd, env)
		}
	}
	return r.localStackID(ctx)
}

func (r *Runner) localStackID(ctx context.Context) (string, error) {
	s := r.Config.Verify.Stack
	if _, err := r.inputCommand(ctx, "verify.stack.check", s.Check, nil); err != nil {
		return "", err
	}
	return r.stackLabel(ctx)
}

func (r *Runner) stackLabel(ctx context.Context) (string, error) {
	return r.readLabel(ctx, "verify.stack.id", r.Config.Verify.Stack.ID, nil)
}

func (r *Runner) readLabel(ctx context.Context, field string, cmd config.Command, env []string) (string, error) {
	data, err := r.inputCommand(ctx, field, cmd, env)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", fmt.Errorf("%s printed an empty label", field)
	}
	return id, nil
}

// A pre-admission cache lookup must not skip past a queued or running
// rebuild. Misses take their regular FIFO turn after admission and deps.
func (r *Runner) stackHit(ctx context.Context, name, label string) (bool, error) {
	h, err := r.stackRequest(name)
	if err != nil {
		return false, err
	}
	if h != nil {
		ahead, err := lock.Queue(ctx, h.path)
		if err != nil || len(ahead) > 0 {
			return false, err
		}
		holders, err := lock.Holders(h.path)
		if err != nil {
			return false, err
		}
		for _, holder := range holders {
			if strings.Contains(holder, " (write),") {
				return false, nil
			}
		}
	}
	id, err := r.stackID(ctx, name)
	return err == nil && label == id, err
}

func (r *Runner) rebuildHint(ctx context.Context) string {
	commands := []string{}
	for _, build := range r.Config.Verify.Stack.Build {
		commands = append(commands, r.verifyCommand(ctx, build, false))
	}
	if len(commands) == 0 {
		return "rebuild the stack from this tree"
	}
	return "rebuild with " + strings.Join(commands, " or ")
}

type stackHold struct {
	path string
	mode lock.Mode
}

// stackRequest runs before cache lookup and dependencies. A nested command
// may reuse a parent's hold, but cannot promote a shared hold to exclusive.
func (r *Runner) stackRequest(name string) (*stackHold, error) {
	build := r.Config.StackBuild(name)
	if !build && !r.Config.StackTask(name) {
		return nil, nil
	}
	repo, err := r.repo()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(repo.CommonDir, "graft-locks", "@stack.lock")
	mode, held, err := lock.AncestorMode(path)
	if err != nil {
		return nil, err
	}
	for _, f := range r.frames {
		if f.stack != nil && f.stack.path == path {
			mode, held = f.stack.mode, true
			break
		}
	}
	if held {
		if build && mode == lock.Shared {
			return nil, fmt.Errorf("refused: graft %s would rebuild the stack while its parent holds the stack lock for testing. Make %s a dependency instead", name, name)
		}
		return nil, nil
	}
	request := &stackHold{path: path, mode: lock.Shared}
	if build {
		request.mode = lock.Exclusive
	}
	return request, nil
}

func (r *Runner) takeStack(ctx context.Context, f *frame, h *stackHold) (func() error, error) {
	if r.gateSplit {
		t := r.Config.Tasks[f.task]
		if err := r.enterSplit(ctx, f.task, taskMemoryMax(t), taskMemoryHigh(t), false); err != nil {
			return nil, err
		}
	}
	// A timeout before the first step is safe only for a fresh top-level
	// command. Once a dependency or parent has run, keep reporting holders.
	if len(r.frames) == 1 && !stats.Nested() && len(r.Config.Tasks[f.task].Deps) == 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 20*time.Minute)
		defer cancel()
	}
	start := time.Now()
	lk, err := lock.AcquireFIFOMode(ctx, h.path, h.mode, time.Minute, "graft "+f.task, r.Stderr)
	if err != nil {
		r.Waited(WhyLock, time.Since(start))
		return nil, fmt.Errorf("waiting for the stack lock (%s): %w", lock.Describe(h.path), err)
	}
	if lk.WaitedBehind != "" {
		f.waitedBehind = lk.WaitedBehind
		r.Waited(WhyLock, time.Since(start))
	}
	f.stack = h
	return lk.Release, nil
}
