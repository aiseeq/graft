//go:build linux

package testdb

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/config"
)

var errMigrate = errors.New("the migration failed")

// migrated is a source of this test alone, migrated once by a run that ended:
// it has the table a.
type migrated struct {
	db    *DB
	log   bytes.Buffer
	admin *pgx.Conn
}

// newMigrated migrates the configured source, or with hash that of a set.
func newMigrated(t *testing.T, hash string) *migrated {
	t.Helper()
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cfg := serverConfig(t, dsn)
	cfg.Database = "unfinished_" + runID() + "_test" + config.SourceSuffix
	source := cfg.Database
	if hash != "" {
		source = cfg.SourceName(hash)
	}
	m := &migrated{}
	m.db = &DB{Cfg: cfg, Log: &m.log, Source: source, Outside: true}
	admin, err := m.db.connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	m.admin = admin
	t.Cleanup(func() {
		stem := strings.TrimSuffix(cfg.Database, config.SourceSuffix)
		rows, err := query(context.Background(), admin, "SELECT datname FROM pg_database WHERE starts_with(datname, '"+stem+"')")
		if err != nil {
			t.Error(err)
		}
		for _, row := range rows {
			if _, err := query(context.Background(), admin, "DROP DATABASE "+row[0]+" WITH (FORCE)"); err != nil {
				t.Error(err)
			}
		}
		_ = admin.Close(context.Background())
	})
	if err := m.up(t, m.exec("CREATE TABLE a ()")); err != nil {
		t.Fatalf("%v\n%s", err, m.log.String())
	}
	return m
}

func (m *migrated) up(t *testing.T, migrate Migrate) error {
	t.Helper()
	m.log.Reset()
	return m.db.Up(t.Context(), migrate)
}

// exec is a migration that runs sql in the source.
func (m *migrated) exec(sql string) Migrate {
	return func(ctx context.Context, _ *os.File) error {
		conn, err := pgx.Connect(ctx, m.db.DSN())
		if err != nil {
			return err
		}
		_, err = conn.Exec(ctx, sql)
		return errors.Join(err, conn.Close(ctx))
	}
}

func failing(context.Context, *os.File) error { return errMigrate }

func succeeding(context.Context, *os.File) error { return nil }

// plain gives the configured database a name without _source.
func (m *migrated) plain() {
	m.db.Cfg.Database = strings.TrimSuffix(m.db.Cfg.Database, config.SourceSuffix)
	m.db.Source = m.db.Cfg.Database
}

func (m *migrated) query(t *testing.T, sql string) {
	t.Helper()
	if _, err := query(t.Context(), m.admin, sql); err != nil {
		t.Fatal(err)
	}
}

func (m *migrated) connect(t *testing.T, database string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), m.db.Cfg.DSN(database))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// upWhenIdle runs up until the server has ended the sessions closed before.
func (m *migrated) upWhenIdle(t *testing.T, migrate Migrate) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		err := m.up(t, migrate)
		if err == nil {
			return
		}
		if !strings.Contains(err.Error(), "it is in use") || time.Now().After(deadline) {
			t.Fatalf("up on an unfinished source: %v\n%s", err, m.log.String())
		}
	}
}

func (m *migrated) oid(t *testing.T, database string) string {
	t.Helper()
	rows, err := query(t.Context(), m.admin, "SELECT oid FROM pg_database WHERE datname = '"+database+"'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		return ""
	}
	return rows[0][0]
}

// TestUnfinishedSourceIsTriedFirst: whatever the name, a source whose first
// migration failed is migrated again as it is. Work done in it by hand
// survives, and so does an open connection, also when that migration fails.
func TestUnfinishedSourceIsTriedFirst(t *testing.T) {
	for name, set := range map[string]func(*migrated){
		"plain":      (*migrated).plain,
		"configured": func(*migrated) {},
		"set":        func(m *migrated) { m.db.Source = m.db.Cfg.SourceName("aaaaaaaa") },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMigrated(t, "")
			set(m)
			m.query(t, "DROP DATABASE IF EXISTS "+m.db.Source)
			if err := m.up(t, failing); !errors.Is(err, errMigrate) {
				t.Fatal(err)
			}
			was := m.oid(t, m.db.Source)
			person := m.connect(t, m.db.Source)
			if _, err := person.Exec(t.Context(), "CREATE TABLE mine ()"); err != nil {
				t.Fatal(err)
			}
			if err := m.up(t, failing); !errors.Is(err, errMigrate) || !strings.Contains(err.Error(), "it is in use") {
				t.Errorf("up on a source in use: %v", err)
			}
			if err := person.Ping(t.Context()); err != nil {
				t.Errorf("the open connection: %v", err)
			}
			if err := m.up(t, succeeding); err != nil || m.oid(t, m.db.Source) != was {
				t.Errorf("up on a source finished by hand: %v\n%s", err, m.log.String())
			}
		})
	}
}

// TestUnfinishedSourceIsCreatedAnew: when a migration fails on a source an
// earlier one did not finish, the source goes with its template, which may be
// a copy of half the schema, and the copies stay; while a copy has an owner or
// a connection, nothing goes.
func TestUnfinishedSourceIsCreatedAnew(t *testing.T) {
	for name, hash := range map[string]string{"configured": "", "set": "aaaaaaaa"} {
		t.Run(name, func(t *testing.T) {
			m := newMigrated(t, hash)
			source := m.db.Source
			m.query(t, "DROP DATABASE "+source)
			cutShort := func(ctx context.Context, held *os.File) error {
				return errors.Join(m.exec("CREATE TABLE a ()")(ctx, held), errMigrate)
			}
			if err := m.up(t, cutShort); !errors.Is(err, errMigrate) {
				t.Fatal(err)
			}
			stem := strings.TrimSuffix(source, config.SourceSuffix)
			template, copied, owned := stem+"_template", stem+"_some_copy", stem+"_x_000000000abd"+"p00000000001"
			m.query(t, "SELECT pg_advisory_lock(x'abd'::bigint)")
			for _, name := range []string{template, copied, owned} {
				m.query(t, "CREATE DATABASE "+name+" TEMPLATE "+source)
			}
			was := m.oid(t, source)
			stays := func(user string) {
				t.Helper()
				if err := m.up(t, failing); !errors.Is(err, errMigrate) || !strings.Contains(err.Error(), "it is in use") {
					t.Errorf("up with %s: %v", user, err)
				}
				if m.oid(t, source) != was {
					t.Errorf("a source with %s was dropped", user)
				}
			}
			stays("the owner of a copy alive")
			m.query(t, "SELECT pg_advisory_unlock(x'abd'::bigint)")
			user := m.connect(t, copied)
			stays("a connection to a copy")
			if err := user.Close(t.Context()); err != nil {
				t.Fatal(err)
			}

			// Fails while the table of the first migration is there.
			m.upWhenIdle(t, m.exec("CREATE TABLE a ()"))
			if m.oid(t, source) == was || m.oid(t, template) != "" || m.oid(t, copied) == "" {
				t.Errorf("source %s, was %s; template %q, want none; copy %q, want one", m.oid(t, source), was, m.oid(t, template), m.oid(t, copied))
			}
			if log := m.log.String(); strings.Index(log, "dropping "+template) > strings.Index(log, "dropping "+source) {
				t.Errorf("the source went before its template:\n%s", log)
			}
			if strings.Count(m.log.String(), "dropping "+template) != 1 {
				t.Errorf("the log does not say that the template went:\n%s", m.log.String())
			}

			// Without a template the log names none.
			m.query(t, "DROP DATABASE "+source)
			if err := m.up(t, cutShort); !errors.Is(err, errMigrate) {
				t.Fatal(err)
			}
			m.upWhenIdle(t, m.exec("CREATE TABLE a ()"))
			if !strings.Contains(m.log.String(), "dropping "+source) || strings.Contains(m.log.String(), "dropping "+template) {
				t.Errorf("log of a source without a template:\n%s", m.log.String())
			}
		})
	}
}

// TestLateConnectionKeepsSource: a connection that arrives between the check
// for connections and the drop outlives it, and the source with it.
func TestLateConnectionKeepsSource(t *testing.T) {
	m := newMigrated(t, "")
	m.query(t, "DROP DATABASE "+m.db.Source)
	if err := m.up(t, failing); !errors.Is(err, errMigrate) {
		t.Fatal(err)
	}
	was := m.oid(t, m.db.Source)
	// This lock lets databases be read, and holds a drop up.
	if _, err := m.admin.Exec(t.Context(), "BEGIN; LOCK TABLE pg_database IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	upDone := make(chan error, 1)
	go func() { upDone <- m.db.Up(t.Context(), failing) }()
	for {
		rows, err := query(t.Context(), m.admin, "SELECT FROM pg_locks WHERE relation = 'pg_database'::regclass AND NOT granted")
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) > 0 {
			break
		}
		select {
		case err := <-upDone:
			t.Fatalf("up ended before its drop: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	late := m.connect(t, m.db.Source)
	m.query(t, "COMMIT")
	if err := <-upDone; !errors.Is(err, errMigrate) || !strings.Contains(err.Error(), "it is in use") {
		t.Errorf("up on a source just connected to: %v", err)
	}
	if err := late.Ping(t.Context()); err != nil || m.oid(t, m.db.Source) != was {
		t.Errorf("the late connection: %v; source %s, was %s", err, m.oid(t, m.db.Source), was)
	}
}

// TestMigratedSourceOutlivesFailures: after a run got the source, failures
// of other runs' migrate, for whatever reason, leave it alone.
func TestMigratedSourceOutlivesFailures(t *testing.T) {
	for name, set := range map[string]func(*migrated){
		"plain":      (*migrated).plain,
		"configured": func(*migrated) {},
		"set":        func(m *migrated) { m.db.Source = m.db.Cfg.SourceName("aaaaaaaa") },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMigrated(t, "")
			set(m)
			if err := m.up(t, succeeding); err != nil {
				t.Fatal(err)
			}
			was := m.oid(t, m.db.Source)
			for range 3 {
				if err := m.up(t, failing); !errors.Is(err, errMigrate) || !strings.Contains(err.Error(), ", then "+m.db.Source+", in ") {
					t.Errorf("a failure on a migrated source: %v", err)
				}
			}
			if m.oid(t, m.db.Source) != was {
				t.Errorf("the source was dropped:\n%s", m.log.String())
			}
		})
	}
}

// TestRoleWithoutSuperuser: an owner who may create databases but not set a
// parameter of graft's own on them works without the mark.
func TestRoleWithoutSuperuser(t *testing.T) {
	m := newMigrated(t, "")
	m.query(t, "DROP DATABASE "+m.db.Source)
	role, admin := "owner_"+runID(), m.db.Cfg
	m.query(t, "CREATE ROLE "+role+" LOGIN CREATEDB PASSWORD 'app'")
	cfg := *admin
	cfg.User, cfg.Password = role, "app"
	m.db.Cfg = &cfg
	t.Cleanup(func() {
		for _, sql := range []string{"DROP DATABASE IF EXISTS " + m.db.Source + " WITH (FORCE)", "DROP ROLE " + role} {
			if _, err := query(context.Background(), m.admin, sql); err != nil {
				t.Error(err)
			}
		}
	})
	for range 2 {
		if err := m.up(t, succeeding); err != nil {
			t.Fatal(err)
		}
	}
	was := m.oid(t, m.db.Source)
	for range 2 {
		if err := m.up(t, failing); !errors.Is(err, errMigrate) || m.oid(t, m.db.Source) != was {
			t.Errorf("up with a failing migration: %v\n%s", err, m.log.String())
		}
	}
}

// TestCleanupLockIsFreeDuringMigration: other runs clean up and prepare their
// own sources while one migrates, on a new source and on one created anew.
func TestCleanupLockIsFreeDuringMigration(t *testing.T) {
	m := newMigrated(t, "")
	m.query(t, "DROP DATABASE "+m.db.Source)
	migrations := 0
	check := func(ctx context.Context, held *os.File) error {
		migrations++
		rows, err := query(ctx, m.admin, "SELECT pg_try_advisory_lock(1735551604, 1)")
		if err != nil {
			return err
		}
		if rows[0][0] != "t" {
			t.Errorf("migration %d runs under the cleanup lock", migrations)
			return errMigrate
		}
		m.query(t, cleanupUnlock)
		return errMigrate
	}
	for range 2 {
		if err := m.up(t, check); !errors.Is(err, errMigrate) {
			t.Fatal(err)
		}
	}
	if migrations != 3 {
		t.Errorf("%d migrations, want one, then one on the old source and one on the new", migrations)
	}
}

// TestWaitingHoldsLeaveConnections: of many grafts that wait for the
// migration lock one keeps a connection; the others come back for it, and
// each gets the lock in the end.
func TestWaitingHoldsLeaveConnections(t *testing.T) {
	m := newMigrated(t, "")
	held, err := m.db.Hold(t.Context(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	const waiting = 10
	waiters := make([]*lockWaiter, waiting)
	for i := range waiters {
		waiters[i] = holdBehind(t.Context(), t, m.db, 50*time.Millisecond)
	}
	// With or without a connection, each says what it waits for.
	for _, w := range waiters {
		w.waits(t)
	}
	// The median of the waiters connected: each try is a moment.
	var few int
	const looks = 21
	for range looks {
		time.Sleep(50 * time.Millisecond)
		rows, err := query(t.Context(), m.admin, "SELECT count(*) <= 3 FROM pg_stat_activity WHERE query LIKE '%advisory_lock(1735551604, %' AND pid <> pg_backend_pid()")
		if err != nil {
			t.Fatal(err)
		}
		if rows[0][0] == "t" {
			few++
		}
	}
	if few <= looks/2 {
		t.Errorf("more than 3 connections of grafts in %d of %d looks, want the holder's and one waiter's", looks-few, looks)
	}
	if err := held.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	// In whatever order the lock comes to them.
	released := make(chan error, waiting)
	for _, w := range waiters {
		go func() {
			select {
			case got := <-w.done:
				if got.err == nil {
					got.err = got.conn.Close(context.Background())
				}
				released <- got.err
			case <-t.Context().Done(): // the test gave up below
			}
		}()
	}
	for range waiters {
		select {
		case err := <-released:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(time.Minute):
			t.Fatal("a waiting Hold did not get the lock")
		}
	}
}

// TestLockFileKeepsTheSession: the file a migration gets keeps the lock after
// this process's own connection is gone without a goodbye, and leaves that
// connection non-blocking for as long as both are open.
func TestLockFileKeepsTheSession(t *testing.T) {
	m := newMigrated(t, "")
	role := pgx.Identifier{m.db.Cfg.User}.Sanitize()
	m.query(t, "ALTER ROLE "+role+" IN DATABASE postgres SET idle_session_timeout = '1h'")
	t.Cleanup(func() {
		if _, err := query(context.Background(), m.admin, "ALTER ROLE "+role+" IN DATABASE postgres RESET idle_session_timeout"); err != nil {
			t.Error(err)
		}
	})
	conn, err := m.db.Hold(t.Context(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := query(t.Context(), conn, "SHOW idle_session_timeout"); err != nil || rows[0][0] != "0" {
		t.Errorf("idle_session_timeout %v (%v) would end the session during a migration", rows, err)
	}
	for _, name := range []string{"lock_timeout", "statement_timeout"} {
		if rows, err := query(t.Context(), conn, "SELECT setting = reset_val FROM pg_settings WHERE name = '"+name+"'"); err != nil || rows[0][0] != "t" {
			t.Errorf("%s stays as the wait for the lock set it: %v %v", name, rows, err)
		}
	}
	lock, err := connFile(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if flags, err := unix.FcntlInt(lock.Fd(), unix.F_GETFL, 0); err != nil || flags&unix.O_NONBLOCK == 0 {
		t.Errorf("flags of the socket %#x, %v: want it non-blocking", flags, err)
	}
	if err := conn.PgConn().Conn().Close(); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := m.db.Hold(short, time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Hold while the file is open: %v, want a wait", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := m.db.Hold(t.Context(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := after.Close(t.Context()); err != nil {
		t.Error(err)
	}
}
