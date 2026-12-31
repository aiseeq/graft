package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/gomods"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/progress"
	"github.com/aiseeq/graft/v2/internal/services"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/tools"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// Project is the repository of the directory graft works in with its
// config, as one opening found them.
type Project struct {
	repo *gitx.Repo
	cfg  *config.Config
}

// Run runs a task from .graft.yaml. p is the project the command opened
// already, with no other code run since; nil opens it here.
func (a *App) Run(ctx context.Context, p *Project, task string, args []string) error {
	return a.runTask(ctx, p, task, args, nil)
}

// Rerun lets the runner build the target and arguments from a failure.
func (a *App) Rerun(ctx context.Context, p *Project, task, selector string) error {
	return a.runTask(ctx, p, task, nil, &selector)
}

func (a *App) runTask(ctx context.Context, p *Project, task string, args []string, selector *string) (retErr error) {
	if p == nil {
		repo, cfg, err := a.open()
		if err != nil {
			return err
		}
		p = &Project{repo: repo, cfg: cfg}
	}
	r := a.runner(p.repo, p.cfg)
	defer func() { retErr = errors.Join(retErr, r.Close()) }()
	if selector != nil {
		return r.Rerun(ctx, task, *selector)
	}
	return r.Run(ctx, task, args)
}

// GateItem runs one step of a gate for the graft that runs the gate.
func (a *App) GateItem(ctx context.Context, dir string) (retErr error) {
	a.ReadOnlyStats = true // the gate records the command
	repo, cfg, err := a.open()
	if err != nil {
		return err
	}
	r := a.runner(repo, cfg)
	defer func() { retErr = errors.Join(retErr, r.Close()) }()
	return r.GateItem(ctx, dir)
}

// TaskProject opens the project in the current directory and gives it when
// name is one of its tasks, for Run to take: ok is false outside a project
// and for a name that is no task.
func (a *App) TaskProject(name string) (p *Project, ok bool, err error) {
	repo, cfg, found, err := a.openProject()
	if err != nil || !found {
		return nil, false, err
	}
	if _, ok := cfg.Tasks[name]; !ok {
		return nil, false, nil
	}
	return &Project{repo: repo, cfg: cfg}, true, nil
}

// HasTask tells whether name is a task of the project.
func (p *Project) HasTask(name string) bool { return p.cfg.Tasks[name] != nil }

// TakesArgs tells whether the task name takes arguments.
func (p *Project) TakesArgs(name string) bool {
	t := p.cfg.Tasks[name]
	return t != nil && t.TakesArgs()
}

// ServiceAction is start, stop or restart.
type ServiceAction string

// Service actions.
const (
	Start   ServiceAction = "start"
	Stop    ServiceAction = "stop"
	Restart ServiceAction = "restart"
)

// Service starts, stops or restarts one service, or all of them when name is
// empty (stopping in reverse order).
func (a *App) Service(ctx context.Context, action ServiceAction, name string) (retErr error) {
	repo, cfg, err := a.open()
	if err != nil {
		return err
	}
	runner := a.runner(repo, cfg)
	defer func() { retErr = errors.Join(retErr, runner.Close()) }()
	return a.serviceAction(ctx, services.New(repo.Root, cfg, runner, progress.OutputOnly(a.Stdout)), action, name)
}

// serviceAction acts on one service, or on all of them when name is empty
// (stopping in reverse order).
func (a *App) serviceAction(ctx context.Context, m *services.Manager, action ServiceAction, name string) error {
	names, err := m.Names(name)
	if err != nil {
		return err
	}
	if action == Stop {
		slices.Reverse(names)
	}
	// Check all builds before starting or locking any service in the group.
	if action == Start || action == Restart {
		for _, n := range names {
			if build := m.Config.Services[n].Build; build != "" {
				if err := m.Runner.WaitTaskRush(ctx, build); err != nil {
					return fmt.Errorf("%s: build: %w", n, err)
				}
			}
		}
	}
	var stopErrors []error
	for _, n := range names {
		switch action {
		case Start:
			err = m.Start(ctx, n)
		case Stop:
			err = m.Stop(ctx, n)
		case Restart:
			err = m.Restart(ctx, n)
		default:
			return fmt.Errorf("unknown service action %q", action)
		}
		if err != nil {
			if action != Stop {
				return err
			}
			stopErrors = append(stopErrors, fmt.Errorf("stopping service %s: %w", n, err))
		}
	}
	return errors.Join(stopErrors...)
}

// ServiceLogs prints the last lines of a service's journal.
func (a *App) ServiceLogs(ctx context.Context, name string, lines int, follow bool) error {
	repo, cfg, err := a.open()
	if err != nil {
		return err
	}
	m := services.New(repo.Root, cfg, a.runner(repo, cfg), progress.OutputOnly(a.Stdout))
	if _, err := m.Names(name); err != nil {
		return err
	}
	return m.Logs(ctx, name, lines, follow, a.Stdout)
}

// Status shows the services, the test database and who holds graft's locks.
func (a *App) Status(ctx context.Context) error {
	repo, cfg, err := a.open()
	if err != nil {
		return err
	}
	if len(cfg.Services) > 0 {
		m := services.New(repo.Root, cfg, a.runner(repo, cfg), progress.OutputOnly(a.Stdout))
		for _, name := range slices.Sorted(maps.Keys(cfg.Services)) {
			st, err := m.State(ctx, name)
			if err != nil {
				return err
			}
			a.printf("%s", describeService(st))
		}
	}
	if cfg.TestDB != nil {
		if err := a.TestDB(ctx, "status"); err != nil {
			return err
		}
	}
	return a.Locks(ctx)
}

func describeService(st services.State) string {
	var b strings.Builder
	if st.PID == 0 {
		fmt.Fprintf(&b, "%s: stopped", st.Name)
	} else {
		fmt.Fprintf(&b, "%s: running (pid %d)", st.Name, st.PID)
	}
	if st.Addr != "" {
		state := "free"
		if st.Listening {
			state = "listening"
		}
		fmt.Fprintf(&b, ", %s %s", st.Addr, state)
	}
	fmt.Fprintf(&b, ", log %s", st.Log)
	return b.String()
}

// Locks shows the held locks: the repository lock and the named ones.
func (a *App) Locks(ctx context.Context) error {
	repo, err := gitx.Open(a.Dir)
	if err != nil {
		return err
	}
	paths := []string{repoLock(repo)}
	loadLockPath, err := tasks.LoadLock()
	if err != nil {
		return err
	}
	paths = append(paths, loadLockPath)
	// A worktree's own commit lock (lock: {scope: worktree}); in the main
	// worktree it is the repository lock itself.
	if own := filepath.Join(repo.GitDir, lockFile); own != paths[0] {
		paths = append(paths, own)
	}
	named, err := filepath.Glob(filepath.Join(lockDir(repo), "*.lock"))
	if err != nil {
		return fmt.Errorf("listing named locks: %w", err)
	}
	paths = append(paths, named...)
	dir, err := config.TestDBDir()
	if err != nil {
		return fmt.Errorf("the test database locks: %w", err)
	}
	dbs, err := filepath.Glob(filepath.Join(dir, "*.lock"))
	if err != nil {
		return fmt.Errorf("listing the test database locks: %w", err)
	}
	paths = append(paths, dbs...)
	held := 0
	for _, p := range paths {
		holders, err := lock.Holders(p)
		if err != nil {
			return err
		}
		for _, h := range holders {
			a.printf("lock %s held by %s", strings.TrimSuffix(filepath.Base(p), ".lock"), h)
			if p == loadLockPath {
				a.printf("%s", loadQueueLine(ctx, loadLockPath))
			}
			held++
		}
		if p == loadLockPath && len(holders) == 0 {
			// The head that waits for the machine gives the lock up between
			// its readings and keeps its ticket.
			queued, err := lock.QueueDetails(ctx, loadLockPath)
			if err != nil {
				return err
			}
			if len(queued) > 0 {
				a.printf("lock load free, queue head %s (%d queued)", queued[0].Holder, len(queued))
				a.printf("%s", loadQueueItemLine(queued[0]))
				held++
			}
		}
	}
	reruns, err := loadgate.RunningReruns(loadLockPath, time.Now())
	if err != nil {
		a.printf("cannot read running reruns: %v", err)
	}
	for _, line := range reruns {
		a.printf("%s", line)
	}
	if held == 0 && len(reruns) == 0 {
		a.printf("no locks held")
	}
	return nil
}

// loadQueueLine reports the state stored on the load queue's head ticket.
func loadQueueLine(ctx context.Context, loadLockPath string) string {
	items, err := lock.QueueDetails(ctx, loadLockPath)
	if err != nil {
		return fmt.Sprintf("the load queue: cannot read its head ticket: %v", err)
	}
	if len(items) == 0 {
		return "the load queue head profile is unknown (no queue ticket metadata)"
	}
	return loadQueueItemLine(items[0])
}

func loadQueueItemLine(item lock.QueueItem) string {
	if item.StateUnreadable != "" {
		return fmt.Sprintf("the load queue head %s: state unreadable: %s", item.Holder, item.StateUnreadable)
	}
	return fmt.Sprintf("the load queue head %s: %s", item.Holder, loadQueueStateLine(item.State))
}

func loadQueueStateLine(state *lock.QueueState) string {
	if state == nil || state.Profile == "" {
		return "the load queue head profile is unknown"
	}
	line := fmt.Sprintf("the load queue head profile %s", state.Profile)
	if state.Runnable != nil {
		line += fmt.Sprintf(", runnable %.2f", *state.Runnable)
	}
	if state.LA1 != nil {
		line += fmt.Sprintf(", LA1 %.2f", *state.LA1)
	}
	if state.SinceLastS != nil {
		line += fmt.Sprintf(", %.2fs since last admission", *state.SinceLastS)
	}
	if state.WaitedS > 0 {
		line += fmt.Sprintf(", waited %.2fs", state.WaitedS)
	}
	if state.Reason == "" {
		return line + ": the head is starting or settling"
	}
	line += ", waits for " + state.Reason
	if state.ReasonText != "" {
		line += ": " + state.ReasonText
	}
	return line
}

// Tools checks the pinned tools; with install it installs those that fail.
func (a *App) Tools(ctx context.Context, install bool) error {
	_, cfg, err := a.open()
	if err != nil {
		return err
	}
	if len(cfg.Tools) == 0 {
		a.printf("no tools in .graft.yaml")
		return nil
	}
	return a.checkTools(ctx, cfg, install)
}

func (a *App) checkTools(ctx context.Context, cfg *config.Config, install bool) error {
	binDir, err := tools.UserBinDir()
	if err != nil {
		return err
	}
	moduleSettings, err := userconfig.ModulesSettings()
	if err != nil {
		return err
	}
	warnPinnedTools(cfg.Tools, moduleSettings, a.warn)
	results := make(map[string]tools.Result, len(cfg.Tools))
	var modules []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Tools)) {
		t := cfg.Tools[name]
		r, err := tools.Check(ctx, name, t)
		if err != nil {
			return err
		}
		results[name] = r
		if r.LatestModule != "" && !slices.Contains(modules, r.LatestModule) {
			modules = append(modules, r.LatestModule)
		}
	}
	latest := map[string]gomods.LatestModule{}
	if len(modules) > 0 {
		latest, err = gomods.LatestVersions(ctx, a.Dir, modules)
		if err != nil {
			return fmt.Errorf("looking up latest tool versions: %w", err)
		}
	}
	var failed []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Tools)) {
		t := cfg.Tools[name]
		r := results[name]
		if module := r.LatestModule; module != "" {
			m := latest[module]
			if m.Version == "" {
				reason, _, _ := strings.Cut(strings.TrimSpace(m.Err), "\n")
				if reason == "" {
					reason = "go list -m gave no version"
				}
				a.warn("%s: the latest version of %s is unknown (%s); the build on PATH is kept", name, module, reason)
			} else {
				tools.CheckLatest(&r, m.Version)
			}
		}
		if r.OK {
			a.printf("%s: ok (%s)", name, r.Path)
			continue
		}
		if t.Manual != "" {
			a.printf("%s: %s (install it yourself: %s)", name, r.Problem, t.Manual)
			failed = append(failed, name)
			continue
		}
		if !install {
			a.printf("%s: %s (graft tools install installs %s)", name, r.Problem, t.GoInstall)
			failed = append(failed, name)
			continue
		}
		a.printf("%s: %s, installing", name, r.Problem)
		installArg := t.InstallArg()
		pkg, _ := t.Pin()
		if moduleSettings.IsLatest(pkg) {
			installArg = pkg + "@latest"
		}
		if err := tools.Install(ctx, name, t, binDir, a.Stderr, installArg); err != nil {
			fmt.Fprintln(a.Stderr, "graft:", err)
			failed = append(failed, name)
			continue
		}
		a.printf("%s: installed", name)
	}
	if len(failed) > 0 {
		return fmt.Errorf("tools not ready: %s", strings.Join(failed, ", "))
	}
	return nil
}
