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

// migrated is a source of this test alone, migrated once: it has the table a.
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

func succeeding(context.Context, *os.File) error { return nil }

// TestDoubtfulSource: a source a later migration broke stays while a repeat
// gets through or somebody uses it. Otherwise it is created anew without its
// template, and the copies stay.
func TestDoubtfulSource(t *testing.T) {
	for name, hash := range map[string]string{"configured": "", "set": "aaaaaaaa"} {
		t.Run(name, func(t *testing.T) {
			m := newMigrated(t, hash)
			source := m.db.Source
			stem := strings.TrimSuffix(source, config.SourceSuffix)
			template, copied, owned := stem+"_template", stem+"_some_copy", stem+"_x_000000000abd"+"p00000000001"
			for _, name := range []string{template, copied} {
				if _, err := query(t.Context(), m.admin, "CREATE DATABASE "+name+" TEMPLATE "+source); err != nil {
					t.Fatal(err)
				}
			}
			was := m.oid(t, source)
			for _, migrate := range []Migrate{failing, succeeding, failing} {
				if err := m.up(t, migrate); err != nil && !errors.Is(err, errMigrate) {
					t.Fatal(err)
				}
			}
			if m.oid(t, source) != was {
				t.Fatalf("a source a repeat migrated was dropped:\n%s", m.log.String())
			}

			stays := func(user string) {
				t.Helper()
				if err := m.up(t, failing); !errors.Is(err, errMigrate) || !strings.Contains(err.Error(), "it is in use") {
					t.Errorf("up with %s: %v", user, err)
				}
				if m.oid(t, source) != was {
					t.Errorf("a source with %s was dropped", user)
				}
			}
			for _, sql := range []string{"SELECT pg_advisory_lock(x'abd'::bigint)", "CREATE DATABASE " + owned + " TEMPLATE " + source} {
				if _, err := query(t.Context(), m.admin, sql); err != nil {
					t.Fatal(err)
				}
			}
			stays("the owner of a copy alive")
			if _, err := query(t.Context(), m.admin, "SELECT pg_advisory_unlock(x'abd'::bigint)"); err != nil {
				t.Fatal(err)
			}
			for _, database := range []string{source, copied} {
				user, err := pgx.Connect(t.Context(), m.db.Cfg.DSN(database))
				if err != nil {
					t.Fatal(err)
				}
				stays("a connection to " + database)
				if err := user.Ping(t.Context()); err != nil {
					t.Errorf("the connection to %s: %v", database, err)
				}
				if err := user.Close(t.Context()); err != nil {
					t.Fatal(err)
				}
			}

			// Fails while the table of the first migration is there. The
			// server may take a moment to end the sessions closed above.
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
				err := m.up(t, m.exec("CREATE TABLE a ()"))
				if err == nil {
					break
				}
				if !strings.Contains(err.Error(), "it is in use") || time.Now().After(deadline) {
					t.Fatalf("up on a broken source: %v\n%s", err, m.log.String())
				}
			}
			if m.oid(t, source) == was || m.oid(t, template) != "" || m.oid(t, copied) == "" {
				t.Errorf("source %s, was %s; template %q, want none; copy %q, want one", m.oid(t, source), was, m.oid(t, template), m.oid(t, copied))
			}
			m.wantState(t, ready)
		})
	}
}

func (m *migrated) wantState(t *testing.T, want sourceState) {
	t.Helper()
	comments, err := databaseComments(t.Context(), m.admin)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := m.db.state(t.Context(), m.admin, m.db.Source, comments); err != nil || got != want {
		t.Errorf("the source is %q (%v), want %q", got, err, want)
	}
}

// TestPlainDatabaseIsNotDropped: a configured database without _source may
// be more than graft's: one a later migration broke stays, and the error says
// what to do.
func TestPlainDatabaseIsNotDropped(t *testing.T) {
	m := newMigrated(t, "")
	m.db.Cfg.Database = strings.TrimSuffix(m.db.Cfg.Database, config.SourceSuffix)
	m.db.Source = m.db.Cfg.Database
	if err := m.up(t, m.exec("CREATE TABLE a ()")); err != nil {
		t.Fatal(err)
	}
	was := m.oid(t, m.db.Source)
	var err error
	for range 2 {
		err = m.up(t, failing)
	}
	if !errors.Is(err, errMigrate) || !strings.Contains(err.Error(), "graft testdb recreate starts over") {
		t.Errorf("up on a broken plain database: %v", err)
	}
	if m.oid(t, m.db.Source) != was {
		t.Errorf("the plain database was dropped:\n%s", m.log.String())
	}
}

// TestOlderGraftOnTheServer: a graft that does not know the mark writes the
// comment and migrates. A source it left without a mark is ready; one it
// used after an unfinished migration may be migrated and in use by now, and is
// dropped only once a migration fails on it.
func TestOlderGraftOnTheServer(t *testing.T) {
	m := newMigrated(t, "bbbbbbbb")
	source := m.db.Source
	was := m.oid(t, source)
	for _, comment := range []string{"NULL", "'graft used 2026-01-02T03:04:05Z'"} {
		if _, err := query(t.Context(), m.admin, "COMMENT ON DATABASE "+source+" IS "+comment); err != nil {
			t.Fatal(err)
		}
		m.wantState(t, ready)
		if err := m.up(t, succeeding); err != nil {
			t.Fatal(err)
		}
	}
	if m.oid(t, source) != was {
		t.Errorf("a source without a mark was dropped:\n%s", m.log.String())
	}

	if _, err := query(t.Context(), m.admin, "DROP DATABASE "+source); err != nil {
		t.Fatal(err)
	}
	if err := m.up(t, failing); !errors.Is(err, errMigrate) {
		t.Fatal(err)
	}
	m.wantState(t, halfMigrated)
	if _, err := query(t.Context(), m.admin, "COMMENT ON DATABASE "+source+" IS 'graft used 2026-01-02T03:04:05Z'"); err != nil {
		t.Fatal(err)
	}
	was = m.oid(t, source)
	if err := m.up(t, succeeding); err != nil || m.oid(t, source) != was {
		t.Errorf("up on a source an older graft used: %v\n%s", err, m.log.String())
	}
	m.wantState(t, ready)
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
			got := <-w.done
			if got.err == nil {
				got.err = got.conn.Close(context.Background())
			}
			released <- got.err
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
	conn, err := m.db.Hold(t.Context(), time.Minute)
	if err != nil {
		t.Fatal(err)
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
