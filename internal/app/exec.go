package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// Exec runs argv in the directory graft started in, a command that is not a
// task of the project (a one-off go test, build or e2e run): heavy, it waits
// for the machine in the queue of heavy tasks and gets {threads} and
// GRAFT_THREADS from the user config's load.threads. The stats record it as
// the task exec of the work tree around the directory, or of the directory
// outside one. A heavy one in a project with remote_heavy runs on its host
// first, as a heavy task's steps do. The command's exit status is graft's;
// its own failures exit as env's do (ExitGraft, ExitCannotRun,
// ExitNotFound), so a caller tells them from the command's.
func (a *App) Exec(ctx context.Context, argv []string, opts ExecOptions) error {
	err := a.exec(ctx, argv, opts)
	var cmdErr *tasks.CommandError
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &cmdErr), ctx.Err() != nil:
		// Interrupted, graft ended the command itself.
		return &ExitCodeError{Code: ExitGraft, Err: err}
	case errors.As(cmdErr.Err, &exit):
		return &ExitCodeError{Code: exitStatus(exit), Err: fmt.Errorf("exec: %s: %w", strings.Join(argv, " "), err)}
	case cmdErr.Started:
		return &ExitCodeError{Code: ExitGraft, Err: fmt.Errorf("exec: %s: %w", strings.Join(argv, " "), err)}
	case errors.Is(cmdErr.Err, exec.ErrNotFound), errors.Is(cmdErr.Err, fs.ErrNotExist):
		return &ExitCodeError{Code: ExitNotFound, Err: fmt.Errorf("exec: %w", err)}
	default:
		return &ExitCodeError{Code: ExitCannotRun, Err: fmt.Errorf("exec: %w", err)}
	}
}

// The exit statuses of graft exec's own failures, those of env and timeout.
const (
	// ExitGraft is graft failing: its config, the queue, a usage error.
	ExitGraft = 125
	// ExitCannotRun is a command found but not started (not executable).
	ExitCannotRun = proc.ExitCannotRun
	// ExitNotFound is a command not found.
	ExitNotFound = proc.ExitNotFound
)

// exitStatus is the command's exit status, 128 and the signal for one a
// signal ended, as a shell says.
func exitStatus(exit *exec.ExitError) int {
	if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return exit.ExitCode()
}

// ExecOptions are graft exec's flags.
type ExecOptions struct {
	PastLoad string
	// Heavy queues the command as a heavy task.
	Heavy bool
	// Local pins this exec to the current machine despite remote_heavy.
	Local bool
	// TestDB gives the command the configured test database DSN.
	TestDB bool
	// Settle holds the exec settling lock for this duration after admission.
	Settle time.Duration
	// Cores is the requested live reservation for this heavy exec.
	Cores float64
	// MemoryMax overrides the default ceiling for this heavy command.
	MemoryMax string
	// MemoryHigh limits reclaimable page cache for this heavy command.
	MemoryHigh string
}

func (a *App) exec(ctx context.Context, argv []string, opts ExecOptions) error {
	heavy := opts.Heavy
	root := a.Dir
	cfg := &config.Config{}
	repo, err := gitx.Open(a.Dir)
	switch {
	case err == nil:
		root = repo.Root
		// A heavy command goes where the project sends heavy work.
		if heavy || opts.TestDB {
			if cfg, err = projectConfig(root); err != nil {
				return err
			}
			if err := a.requireGraft(cfg); err != nil {
				return err
			}
		} else {
			// A light command keeps no project setting but its limits, so its
			// over-limit line and graft stats judge the run alike.
			project, err := config.Load(root)
			switch {
			case err == nil:
				cfg.Limits = project.Limits
			case !errors.Is(err, config.ErrNotFound):
				fmt.Fprintf(a.Stderr, "graft: exec: %v; the run's limits are the user's\n", err)
			}
		}
	case !errors.Is(err, gitx.ErrNotRepo):
		return err
	}
	if opts.TestDB && cfg.TestDB == nil {
		return errors.New("exec --test-db: the config has no test_db section")
	}
	localWarning, err := tasks.LocalExecWarning(cfg, opts.Local, argv)
	if err != nil {
		return fmt.Errorf("checking remote_heavy for exec --local: %w", err)
	}
	if localWarning != "" {
		fmt.Fprintf(a.Stderr, "graft: exec --local keeps %s on this machine; remote_heavy is set — drop --local unless it needs something only this machine has\n", localWarning)
	}
	r := a.newRunner(root, cfg)
	defer r.Close()
	r.ExecLocalWarning = localWarning != ""
	r.NoTree = repo == nil
	if opts.TestDB {
		repo, err := gitx.Open(root)
		if err != nil {
			return err
		}
		// The command's stdout is its own (go test -json): bringing the
		// database up, migrations too, reports to stderr.
		quiet := *a
		quiet.Stdout = a.Stderr
		r.TestDB = func(ctx context.Context) (tasks.TestDB, error) { return quiet.testDB(ctx, repo, cfg) }
	}
	r.ExecCores = opts.Cores
	if opts.PastLoad != "" && !opts.Heavy {
		return errors.New("--past-load requires --heavy")
	}
	r.PastLoad = opts.PastLoad
	r.ExecMemoryMax = opts.MemoryMax
	r.ExecMemoryHigh = opts.MemoryHigh
	if opts.Settle > 0 {
		lockPath, err := tasks.LoadSettleLock()
		if err != nil {
			return err
		}
		r.ExecSettleLock, r.ExecSettle = lockPath, opts.Settle
	}
	return r.Exec(ctx, a.Dir, argv, heavy, opts.TestDB)
}

// projectConfig is the work tree's config, an empty one when it has none:
// graft exec runs in any directory.
func projectConfig(root string) (*config.Config, error) {
	cfg, err := config.Load(root)
	if errors.Is(err, config.ErrNotFound) {
		return &config.Config{}, nil
	}
	return cfg, err
}
