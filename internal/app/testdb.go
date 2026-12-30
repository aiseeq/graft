package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/progress"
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
		return a.testDBUp(ctx, repo.Root, cfg, db, true)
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
		return a.testDBUp(ctx, repo.Root, cfg, db, true)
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
	db := testdb.New(cfg.TestDB, progress.OutputOnly(a.Stdout), source, repo.Root)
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

// testDBUp brings the database up and migrates it from the work tree at root;
// with syncEnv it keeps the DSN in .env in step, so tests started outside
// graft (an IDE) reach the same database.
func (a *App) testDBUp(ctx context.Context, root string, cfg *config.Config, db *testdb.DB, syncEnv bool) error {
	dsn := db.DSN()
	migrate, err := a.migration(ctx, root, cfg, dsn)
	if err != nil {
		return err
	}
	if err := db.Up(ctx, migrate); err != nil {
		return err
	}
	if !syncEnv {
		return nil
	}
	return a.syncDotEnvDSN(root, cfg, dsn)
}

// migration runs test_db.migrate under a reaper, as a task's step runs. The
// reaper keeps held, the migration lock: after a graft killed outright the
// next one waits for the end of the migration left alive. A variable that is
// not set and a missing program fail here, before the database is touched.
func (a *App) migration(ctx context.Context, root string, cfg *config.Config, dsn string) (testdb.Migrate, error) {
	m := cfg.TestDB.Migrate
	if len(m.Argv) == 0 {
		return func(context.Context, *os.File) error { return nil }, nil
	}
	// ${dsn_var} is the database just brought up, not what .env (or the
	// environment) held before: that one is stale, or absent in a fresh clone.
	lookup := dotenv.NewLookup(filepath.Join(root, cfg.DotEnv)).With(map[string]string{cfg.TestDB.DSNVar: dsn})
	argv, err := dotenv.ExpandAll(m.Argv, lookup)
	if err != nil {
		return nil, fmt.Errorf("test_db.migrate: %w", err)
	}
	env, err := tasks.BaseEnv()
	if err != nil {
		return nil, err
	}
	command := func(ctx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = root
		cmd.Env = append(slices.Clip(env), cfg.TestDB.DSNVar+"="+dsn)
		cmd.Stdout, cmd.Stderr = a.Stdout, a.Stderr
		proc.Reap(cmd)
		return cmd
	}
	if err := command(ctx).Err; err != nil {
		return nil, fmt.Errorf("test_db.migrate %q: %w", m.Source, err)
	}
	return func(ctx context.Context, held *os.File) error {
		a.printf("migrating: %s", m.Source)
		cmd := command(ctx)
		proc.HoldInReaper(cmd, held)
		proc.StopOnCancel(cmd, proc.StopGrace, func(err error) { fmt.Fprintf(a.Stderr, "graft: stopping test_db.migrate: %v\n", err) })
		refused, err := a.runMigration(cmd)
		if err != nil && refused {
			err = fmt.Errorf("%w: %w", testdb.ErrNoConnection, err)
		}
		if err != nil {
			return fmt.Errorf("test_db.migrate %q: %w", m.Source, err)
		}
		return nil
	}, nil
}

// migrationShown is how often graft shows what a migration has written.
const migrationShown = 100 * time.Millisecond

// runMigration runs cmd and says whether the server refused it a connection,
// by its stderr. That goes through a file, not a pipe: a migration outlives a
// graft killed outright, and must not die of a write nobody reads.
func (a *App) runMigration(cmd *exec.Cmd) (refused bool, err error) {
	written, err := os.CreateTemp("", "graft-migrate-*")
	if err != nil {
		return false, fmt.Errorf("a file for its stderr: %w", err)
	}
	defer func() { err = errors.Join(err, written.Close()) }()
	if err := os.Remove(written.Name()); err != nil {
		return false, fmt.Errorf("a file for its stderr: %w", err)
	}
	cmd.Stderr = written
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("starting it: %w", err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	shown := int64(0)
	show := func() error {
		n, err := io.Copy(a.Stderr, io.NewSectionReader(written, shown, math.MaxInt64-shown))
		shown += n
		return err
	}
	ticker := time.NewTicker(migrationShown)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := show(); err != nil {
				return false, errors.Join(err, <-ended)
			}
		case err := <-ended:
			return testdb.RefusedConnection(bufio.NewReader(io.NewSectionReader(written, 0, math.MaxInt64))), errors.Join(err, show())
		}
	}
}

func (a *App) syncDotEnvDSN(root string, cfg *config.Config, dsn string) error {
	path := filepath.Join(root, cfg.DotEnv)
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
// name the test database, unless a graft above gave it (TestDBDSNEnv): the
// tree may have other migrations by now. Otherwise the local container is
// brought up and migrated, and its cgroup found for the stats. On remote_heavy's host the
// .env there is not kept in step: it is a copy whose changes stay there.
func (a *App) testDB(ctx context.Context, root string, cfg *config.Config) (tasks.TestDB, error) {
	source, err := testdb.SourceFor(cfg.TestDB, root)
	if err != nil {
		return tasks.TestDB{}, err
	}
	if dsn, ok := os.LookupEnv(cfg.TestDB.DSNVar); ok && (dsn == "" || os.Getenv(tasks.TestDBDSNEnv) != tasks.GivenDSN(cfg.TestDB, dsn)) {
		if err := testdb.CheckDSN(dsn, cfg.TestDB, source); err != nil {
			return tasks.TestDB{}, err
		}
		return tasks.TestDB{DSN: dsn, Given: true}, nil
	}
	db, err := a.stepTestDB(cfg, source, root)
	if err != nil {
		return tasks.TestDB{}, err
	}
	syncEnv := os.Getenv(tasks.HeavyOriginEnv) != "host"
	up := func() error { return a.testDBUp(ctx, root, cfg, db, syncEnv) }
	if !db.Outside {
		err = a.withTestDBLock(ctx, cfg, up)
	} else {
		err = up()
	}
	if err != nil {
		return tasks.TestDB{}, err
	}
	got := tasks.TestDB{DSN: db.DSN()}
	got.Cgroup, got.CgroupErr = db.Cgroup(ctx)
	if errors.Is(got.CgroupErr, testdb.ErrNoCgroup) {
		got.CgroupErr = nil
	}
	return got, nil
}

// stepTestDB is the test database of a step: on remote_heavy's host the server
// brought up for it, with the sources of the work trees it was sent from.
func (a *App) stepTestDB(cfg *config.Config, source, root string) (*testdb.DB, error) {
	db := testdb.New(cfg.TestDB, a.Stderr, source, root)
	db.HoldInterval = cfg.Lock.Timeout
	outside, err := hostServer(cfg.TestDB)
	if err != nil || outside == nil {
		return db, err
	}
	db.Cfg, db.Outside = outside, true
	db.LiveSources = strings.FieldsFunc(os.Getenv(tasks.TestDBSourcesEnv), func(r rune) bool { return r == ',' })
	return db, nil
}

// hostServer is the test_db section of a step on remote_heavy's host whose
// server remote_heavy.test_db brought up outside run's sandbox, listening on
// the socket in TestDBSocketEnv or the port in TestDBPortEnv; nil elsewhere.
func hostServer(t *config.TestDB) (*config.TestDB, error) {
	if socketDir := os.Getenv(tasks.TestDBSocketEnv); socketDir != "" && os.Getenv(tasks.HeavyOriginEnv) == "host" {
		if !filepath.IsAbs(socketDir) || strings.ContainsAny(socketDir, "\r\n") {
			return nil, fmt.Errorf("%s: %q is not an absolute socket directory", tasks.TestDBSocketEnv, socketDir)
		}
		outside := *t
		outside.Container, outside.Socket, outside.SocketDir, outside.Port, outside.FreePort = t.Container, true, socketDir, 0, false
		return &outside, nil
	}
	v := os.Getenv(tasks.TestDBPortEnv)
	if v == "" || os.Getenv(tasks.HeavyOriginEnv) != "host" {
		return nil, nil
	}
	port, err := strconv.Atoi(v)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("%s: %q is not a port", tasks.TestDBPortEnv, v)
	}
	outside := *t
	outside.Container = testdb.OutsideContainer(t)
	outside.Port, outside.Socket, outside.SocketDir = port, false, ""
	return &outside, nil
}

// TestDBServer brings up the server of the test database a testdb.Server on
// in names, without a work tree, and prints the directory of its socket or the
// port its container publishes:
// remote_heavy.test_db runs it on the host, outside run's sandbox, where
// docker and the user's own lock of the container are. The step migrates it
// in the sandbox.
func (a *App) TestDBServer(ctx context.Context, in io.Reader) error {
	tdb, err := testdb.ReadServer(in)
	if err != nil {
		return err
	}
	cfg := &config.Config{TestDB: tdb, Lock: config.Lock{Timeout: config.DefaultLockTimeout}}
	db := testdb.New(tdb, a.Stderr, tdb.Database, "")
	db.Served = true
	if tdb.Socket && db.Serves(ctx) {
		// Not behind the lock: its owner may be migrating for minutes.
		_, err = fmt.Fprintln(a.Stdout, tdb.SocketDir)
		return err
	}
	var port int
	if err := a.withTestDBLock(ctx, cfg, func() error {
		if err := db.UpServer(ctx); err != nil {
			return err
		}
		if tdb.Socket {
			return db.CheckSocket(ctx)
		}
		port, err = db.PublishedPort(ctx)
		return err
	}); err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.Stdout, testDBServerAddress(tdb, port))
	return err
}

func testDBServerAddress(tdb *config.TestDB, port int) string {
	if tdb.Socket {
		return tdb.SocketDir
	}
	return strconv.Itoa(port)
}

// lockDir holds the named locks, shared by all worktrees.
func lockDir(repo *gitx.Repo) string {
	return filepath.Join(repo.CommonDir, "graft-locks")
}
