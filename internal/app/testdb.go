package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/testdb"
)

// testDBLock serializes the changes of a container between worktrees and
// sessions. It lives by the container's socket directory, not in the
// repository: a sandbox that lets graft write its cache and the worktree
// (Codex) may not let it write the main worktree's .git.
func testDBLock(cfg *config.TestDB) (string, error) {
	dir, err := config.TestDBDir()
	if err != nil {
		return "", fmt.Errorf("the test database lock: %w", err)
	}
	return filepath.Join(dir, cfg.Container+".lock"), nil
}

// ErrUnknownTestDBAction marks a graft testdb action that testDBActions does not name.
var ErrUnknownTestDBAction = errors.New("unknown testdb action")

// testDBAction is one graft testdb subcommand; locked ones run under testDBLock.
type testDBAction struct {
	name   string
	locked bool
	run    func(a *App, ctx context.Context, repo *gitx.Repo, cfg *config.Config, db *testdb.DB) error
}

// testDBActions is the one list of graft testdb actions, in the order the usage line shows them.
var testDBActions = []testDBAction{
	{name: "up", locked: true, run: func(a *App, ctx context.Context, repo *gitx.Repo, cfg *config.Config, db *testdb.DB) error {
		return a.testDBUp(ctx, repo, cfg, db)
	}},
	{name: "down", locked: true, run: func(_ *App, ctx context.Context, _ *gitx.Repo, _ *config.Config, db *testdb.DB) error {
		return db.Down(ctx)
	}},
	{name: "status", run: func(a *App, ctx context.Context, _ *gitx.Repo, _ *config.Config, db *testdb.DB) error {
		return a.testDBStatus(ctx, db)
	}},
	{name: "recreate", locked: true, run: func(a *App, ctx context.Context, repo *gitx.Repo, cfg *config.Config, db *testdb.DB) error {
		if err := db.Down(ctx); err != nil {
			return err
		}
		return a.testDBUp(ctx, repo, cfg, db)
	}},
}

// TestDBUsage is the usage line of graft testdb, built from testDBActions.
func TestDBUsage() string {
	names := make([]string, len(testDBActions))
	for i, action := range testDBActions {
		names[i] = action.name
	}
	return "graft testdb " + strings.Join(names, "|")
}

// TestDB runs one of testDBActions.
func (a *App) TestDB(ctx context.Context, name string) error {
	i := slices.IndexFunc(testDBActions, func(action testDBAction) bool { return action.name == name })
	if i < 0 {
		return fmt.Errorf("%w %q", ErrUnknownTestDBAction, name)
	}
	action := testDBActions[i]
	repo, cfg, err := a.open()
	if err != nil {
		return err
	}
	if cfg.TestDB == nil {
		return errors.New("no test_db section in .graft.yaml")
	}
	source, err := testdb.SourceFor(cfg.TestDB, repo.Root)
	if err != nil {
		return err
	}
	db := &testdb.DB{Cfg: cfg.TestDB, Log: a.Stdout, Source: source}
	if !action.locked {
		return action.run(a, ctx, repo, cfg, db)
	}
	return a.withTestDBLock(ctx, cfg, func() error { return action.run(a, ctx, repo, cfg, db) })
}

func (a *App) withTestDBLock(ctx context.Context, cfg *config.Config, fn func() error) error {
	path, err := testDBLock(cfg.TestDB)
	if err != nil {
		return err
	}
	lk, err := lock.AcquireMode(ctx, path, lock.Exclusive, cfg.Lock.Timeout, "graft testdb", a.Stderr)
	if err != nil {
		return err
	}
	a.rushRun().Start()
	err = fn()
	if releaseErr := lk.Release(); releaseErr != nil {
		err = errors.Join(err, fmt.Errorf("releasing the %s lock: %w", path, releaseErr))
	}
	return err
}

func (a *App) testDBStatus(ctx context.Context, db *testdb.DB) error {
	s, err := db.Inspect(ctx)
	if err != nil {
		return err
	}
	switch {
	case s.Refused != nil && s.Running:
		a.printf("%s answers, %s; %v", db.Cfg.Container, db.DSN(), s.Refused)
	case s.Refused != nil:
		a.printf("%v", db.Unreachable(s))
	case !s.Exists:
		a.printf("%s does not exist (graft testdb up creates it)", db.Cfg.Container)
	case s.Running:
		a.printf("%s is running, %s", db.Cfg.Container, db.DSN())
	default:
		a.printf("%s is stopped (graft testdb up starts it)", db.Cfg.Container)
	}
	if drift := db.Drift(s); drift != "" {
		a.printf("warning: created with other %s; graft testdb recreate applies the config", drift)
	}
	return nil
}

// testDBUp brings the database up, migrates it and keeps the DSN in .env in
// step, so tests started outside graft (an IDE) reach the same database.
func (a *App) testDBUp(ctx context.Context, repo *gitx.Repo, cfg *config.Config, db *testdb.DB) error {
	dsn := db.DSN()
	if err := db.Up(ctx, func(ctx context.Context) error { return a.migrate(ctx, repo, cfg, dsn) }); err != nil {
		return err
	}
	return a.syncDotEnvDSN(repo, cfg, dsn)
}

func (a *App) migrate(ctx context.Context, repo *gitx.Repo, cfg *config.Config, dsn string) error {
	m := cfg.TestDB.Migrate
	if len(m.Argv) == 0 {
		return nil
	}
	a.printf("migrating: %s", m.Source)
	// ${dsn_var} is the database just brought up, not what .env (or the
	// environment) held before: that one is stale, or absent in a fresh clone.
	lookup := dotenv.NewLookup(filepath.Join(repo.Root, cfg.DotEnv)).With(map[string]string{cfg.TestDB.DSNVar: dsn})
	argv, err := dotenv.ExpandAll(m.Argv, lookup)
	if err != nil {
		return fmt.Errorf("test_db.migrate: %w", err)
	}
	env, err := tasks.BaseEnv()
	if err != nil {
		return err
	}
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, argv[0], argv[1:]...)
	if err != nil {
		return err
	}
	cmd.Dir = repo.Root
	cmd.Env = append(env, cfg.TestDB.DSNVar+"="+dsn)
	cmd.Stdout, cmd.Stderr = a.Stdout, a.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("test_db.migrate %q: %w", m.Source, err)
	}
	return nil
}

func (a *App) syncDotEnvDSN(repo *gitx.Repo, cfg *config.Config, dsn string) error {
	path := filepath.Join(repo.Root, cfg.DotEnv)
	f, err := dotenv.Load(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if v, ok := f.Get(cfg.TestDB.DSNVar); ok && v == dsn {
		return nil
	}
	if err := dotenv.Set(path, cfg.TestDB.DSNVar, dsn); err != nil {
		return err
	}
	a.printf("wrote %s to %s", cfg.TestDB.DSNVar, cfg.DotEnv)
	return nil
}

// testDB is the database a test_db task gets. A DSN already in the
// environment (a CI service container) is used as is once it is shown to
// name the test database; otherwise the local container is brought up and
// migrated, and its cgroup found for the stats.
func (a *App) testDB(ctx context.Context, repo *gitx.Repo, cfg *config.Config) (tasks.TestDB, error) {
	source, err := testdb.SourceFor(cfg.TestDB, repo.Root)
	if err != nil {
		return tasks.TestDB{}, err
	}
	if dsn, ok := os.LookupEnv(cfg.TestDB.DSNVar); ok {
		if err := testdb.CheckDSN(dsn, cfg.TestDB, source); err != nil {
			return tasks.TestDB{}, err
		}
		return tasks.TestDB{DSN: dsn}, nil
	}
	db := &testdb.DB{Cfg: cfg.TestDB, Log: a.Stderr, Source: source}
	if err := a.withTestDBLock(ctx, cfg, func() error { return a.testDBUp(ctx, repo, cfg, db) }); err != nil {
		return tasks.TestDB{}, err
	}
	got := tasks.TestDB{DSN: db.DSN()}
	got.Cgroup, got.CgroupErr = db.Cgroup(ctx)
	if errors.Is(got.CgroupErr, testdb.ErrNoCgroup) {
		got.CgroupErr = nil
	}
	return got, nil
}

// lockDir holds the named locks, shared by all worktrees.
func lockDir(repo *gitx.Repo) string {
	return filepath.Join(repo.CommonDir, "graft-locks")
}
