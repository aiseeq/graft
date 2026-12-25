package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/userconfig"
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
	return execError(ctx, argv, opts, a.exec(ctx, argv, opts))
}

// execError gives err of the command argv the exit status graft ends with.
func execError(ctx context.Context, argv []string, opts ExecOptions, err error) error {
	var refusal *tasks.HeavyRefusalError
	if errors.As(err, &refusal) {
		return err
	}
	var codeErr *ExitCodeError
	if errors.As(err, &codeErr) {
		return err
	}
	var cmdErr *tasks.CommandError
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &cmdErr), ctx.Err() != nil:
		// Interrupted, graft ended the command itself.
		return &ExitCodeError{Code: ExitGraft, Err: err}
	case errors.As(cmdErr.Err, &exit):
		code := exitStatus(exit)
		if code == tasks.ExitHeavyRefusal && !opts.Heavy {
			return &ExitCodeError{Code: 1, Err: fmt.Errorf("exec: command exited 75; 75 is reserved for a refusal by graft")}
		}
		return &ExitCodeError{Code: code, Err: fmt.Errorf("exec: %s: %w", shorten(strings.Join(argv, " ")), err)}
	case cmdErr.Started:
		return &ExitCodeError{Code: ExitGraft, Err: fmt.Errorf("exec: %s: %w", shorten(strings.Join(argv, " ")), err)}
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
	// TestDB gives the command the configured test database DSN.
	TestDB bool
	// Cores retains the validated --cores argument for usage checks.
	Cores float64
	// MemoryMax overrides the default ceiling for this heavy command.
	MemoryMax string
	// MemoryHigh limits reclaimable page cache for this heavy command.
	MemoryHigh string
	Class      string
	Form       string
	// Again is the runner's ExecAgain.
	Again string
}

func (a *App) exec(ctx context.Context, argv []string, opts ExecOptions) error {
	heavy := opts.Heavy
	leave, err := enterExec(a.Dir, argv)
	if err != nil {
		return err
	}
	defer leave()
	root, cfg, repo, err := a.execProject(opts)
	if err != nil {
		return err
	}
	if opts.TestDB && cfg.TestDB == nil {
		return errors.New("exec --test-db: the config has no test_db section")
	}
	r := a.newRunner(root, cfg)
	defer r.Close()
	if !heavy && opts.Class != "" && opts.Form != "" && !r.HeavyRefusalBypassed() {
		repoKey := ""
		if repo != nil {
			repoKey = repo.CommonDir
		}
		if err := refuseHeavyExec(opts, repoKey, argv, a.Stderr); err != nil {
			return err
		}
	}
	r.ExecAgain = opts.Again
	r.NoTree = repo == nil
	if err := a.configureExecRunner(r, root, cfg, opts); err != nil {
		return err
	}
	return r.Exec(ctx, a.Dir, argv, heavy, opts.TestDB)
}

// ExecChainEnv holds the digests of the graft exec commands this process runs
// under. A command that comes to graft exec again below itself never ends.
const ExecChainEnv = "GRAFT_EXEC_CHAIN"

// enterExec refuses argv in dir when a graft exec above runs the same, and
// adds it to the chain of everything graft starts until leave: go env, which
// graft and the program of remote_heavy ask, meets a wrapper on PATH too.
func enterExec(dir string, argv []string) (leave func(), err error) {
	sum := sha256.Sum256([]byte(dir + "\x00" + strings.Join(argv, "\x00")))
	link := hex.EncodeToString(sum[:8])
	chain, set := os.LookupEnv(ExecChainEnv)
	// On the host graft itself starts the command again, with --test-db.
	if os.Getenv(tasks.HeavyOriginEnv) != "host" && slices.Contains(strings.Fields(chain), link) {
		program := argv[0]
		if path, err := exec.LookPath(program); err == nil {
			program = path
		}
		return nil, fmt.Errorf("exec: %s: already runs under this same graft exec, which would go on without end: "+
			"%s, or what it starts, passes the command back to graft; let it start the real program by its full path", shorten(strings.Join(argv, " ")), program)
	}
	if err := os.Setenv(ExecChainEnv, strings.TrimSpace(chain+" "+link)); err != nil {
		return nil, fmt.Errorf("exec: %s: %w", ExecChainEnv, err)
	}
	return func() {
		if set {
			_ = os.Setenv(ExecChainEnv, chain)
		} else {
			_ = os.Unsetenv(ExecChainEnv)
		}
	}, nil
}

func (a *App) execProject(opts ExecOptions) (string, *config.Config, *gitx.Repo, error) {
	if tree := HostTreeWithoutGit(a.Dir); tree != "" {
		cfg, err := a.execConfig(tree, opts)
		return tree, cfg, nil, err
	}
	repo, err := gitx.Open(a.Dir)
	if errors.Is(err, gitx.ErrNotRepo) {
		return a.Dir, &config.Config{}, nil, nil
	}
	if err != nil {
		return "", nil, nil, err
	}
	cfg, err := a.execConfig(repo.Root, opts)
	return repo.Root, cfg, repo, err
}

// execConfig is what an exec takes from the config of the project at root.
func (a *App) execConfig(root string, opts ExecOptions) (*config.Config, error) {
	if opts.Heavy || opts.TestDB {
		cfg, err := projectConfig(root)
		if err != nil {
			return nil, err
		}
		a.noteReasons(cfg)
		return cfg, a.requireGraft(cfg)
	}
	// A light command keeps no project setting but its limits, so its
	// over-limit line and graft stats judge the run alike.
	cfg := &config.Config{}
	project, err := config.Load(root)
	if err == nil {
		cfg.Limits = project.Limits
	} else if !errors.Is(err, config.ErrNotFound) {
		fmt.Fprintf(a.Stderr, "graft: exec: %v; the run's limits are the user's\n", err)
	}
	return cfg, nil
}

// hostTreeRoot is the work tree root a graft on remote_heavy's host was
// given for its test_db step, "" outside such a step or when dir is not
// under it.
func hostTreeRoot(dir string) string {
	root := os.Getenv(tasks.TreeRootEnv)
	if root == "" || os.Getenv(tasks.HeavyOriginEnv) != "host" {
		return ""
	}
	root = filepath.Clean(root)
	if dir = filepath.Clean(dir); dir != root && !strings.HasPrefix(dir, root+"/") {
		return ""
	}
	return root
}

// HostTreeWithoutGit is the root of the tree sent to remote_heavy's host for
// a test_db step without its Git metadata, "" elsewhere. Graft does not ask
// Git about such a tree: the host counts a refused call as the step using
// Git and repeats the step with the metadata.
func HostTreeWithoutGit(dir string) string {
	tree := hostTreeRoot(dir)
	if tree == "" {
		return ""
	}
	if _, err := os.Lstat(filepath.Join(tree, ".git")); !errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	return tree
}

func (a *App) configureExecRunner(r *tasks.Runner, root string, cfg *config.Config, opts ExecOptions) error {
	if opts.TestDB {
		// The command's stdout is its own (go test -json): bringing the
		// database up, migrations too, reports to stderr.
		quiet := *a
		quiet.Stdout = a.Stderr
		r.TestDB = func(ctx context.Context) (tasks.TestDB, error) { return quiet.testDB(ctx, root, cfg) }
	}

	if opts.PastLoad != "" && !opts.Heavy {
		fmt.Fprintln(a.Stderr, "graft: exec: --past-load has no effect without --heavy: a light command does not wait for the CPU load")
	}
	r.PastLoad = opts.PastLoad
	r.ExecMemoryMax = opts.MemoryMax
	r.ExecMemoryHigh = opts.MemoryHigh
	r.ExecClass, r.ExecForm = opts.Class, opts.Form
	return nil
}

func refuseHeavyExec(opts ExecOptions, repo string, argv []string, stderr io.Writer) error {
	path, err := stats.Path()
	if err != nil {
		fmt.Fprintf(stderr, "graft: exec history unavailable: %v\n", err)
		return nil
	}
	limit := userconfig.DefaultLimits.Light
	if user, _, loadErr := userconfig.Load(); loadErr == nil {
		limit = user.Limits.Light
	}
	classRows, err := stats.LoadHeavyHistory(path, "exec", opts.Class, time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "graft: exec class history unavailable for %s: %v\n", opts.Class, err)
		return nil
	}
	formRows, err := stats.LoadHeavyHistory(path, "exec", repo+"\x00"+opts.Class+"\x00"+opts.Form, time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "graft: exec form history unavailable for %s: %v\n", opts.Form, err)
		return nil
	}
	formRows = stats.LocalHeavySamples(formRows)
	classOwn, classCPU, classN := stats.HeavyHistoryP90(classRows)
	formOwn, formCPU, formN := stats.HeavyHistoryP90(formRows)
	known := map[string]bool{"go test": true, "go build": true, "go vet": true, "playwright test": true, "jest": true}[opts.Class]
	heavy := known || classN >= 5 && (classOwn > limit.Seconds() || classCPU > limit.Seconds())
	if repo != "" && formN >= 5 && formOwn < .8*limit.Seconds() && formCPU < .8*limit.Seconds() {
		heavy = false
	}
	if !heavy {
		return nil
	}
	command := envs.QuoteArgs(argv)
	return &tasks.HeavyRefusalError{Err: fmt.Errorf("refused: exec %q is a %s run, heavy until this form has a light history here; run it as graft exec --heavy -- %s, or with --heavy --local to keep it here, for what only this machine has", opts.Form, opts.Class, command)}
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
