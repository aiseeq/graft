//go:build linux

package testdb

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/lock"
)

// TestServerBroughtUpOutside: a server remote_heavy.test_db brought up
// outside the sandbox is asked on the DSN, docker never: Up creates the
// source and migrates as a refused docker's does, the cgroup is out of
// reach. Hold lets one graft at a time migrate: while another holds the lock
// it says so every interval and waits on, until the lock is free or ctx
// ends. A server that does not answer is said to be where
// remote_heavy.test_db brought it up.
func TestServerBroughtUpOutside(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	cfg := serverConfig(t, dsn)
	saved := dockerCheck
	t.Cleanup(func() { dockerCheck = saved })
	dockerCheck = func() (string, error) {
		t.Error("docker asked about a server brought up outside")
		return "", errors.New("docker asked")
	}
	var log bytes.Buffer
	// Up modifies the shared server as graft testdb does: hold its lock, as
	// TestServerWithoutDocker does.
	lockDir, err := config.TestDBDir()
	if err != nil {
		t.Fatal(err)
	}
	lk, err := lock.Acquire(t.Context(), filepath.Join(lockDir, cfg.Container+".lock"), 15*time.Minute, t.Name(), &log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lk.Release(); err != nil {
			t.Error(err)
		}
	})
	source := sandboxTestSource(t, cfg)
	db := &DB{Cfg: cfg, Log: &log, Source: source, Outside: true}
	ctx := t.Context()
	dropSourceAfter(t, db)
	held, err := db.Hold(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	// With an hour to the next line only the wait itself can notice cancel.
	waiter := holdBehind(canceled, t, db, time.Hour)
	holdLockAwaited(t, db)
	cancel()
	select {
	case got := <-waiter.done:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("a Hold whose context ended while it waited: %v", got.err)
		}
	case <-time.After(time.Minute):
		t.Fatal("a Hold went on waiting after its context ended")
	}
	waiter = holdBehind(ctx, t, db, 50*time.Millisecond)
	// The second line shows that the wait went on after the first.
	waiter.waits(t)
	waiter.waits(t)
	if err := held.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var got heldResult
	select {
	case got = <-waiter.done:
	case <-time.After(time.Minute):
		t.Fatal("Hold did not finish after release")
	}
	if got.err != nil {
		t.Fatalf("Hold after release: %v", got.err)
	}
	if err := got.conn.Close(ctx); err != nil {
		t.Fatal(err)
	}
	migrated := false
	if err := db.Up(ctx, func(context.Context, *os.File) error { migrated = true; return nil }); err != nil {
		t.Fatalf("up: %v\n%s", err, log.String())
	}
	if !migrated || !strings.Contains(log.String(), "answers on") || !strings.Contains(log.String(), "creating "+source) {
		t.Errorf("up, migrated %v:\n%s", migrated, log.String())
	}
	if _, err := db.Cgroup(ctx); !errors.Is(err, ErrNoCgroup) {
		t.Errorf("cgroup: %v", err)
	}
	gone := *cfg
	gone.Socket, gone.SocketDir = true, t.TempDir()
	_, err = (&DB{Cfg: &gone, Log: &log, Source: gone.Database, Outside: true}).Hold(ctx, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "does not answer on "+gone.Where()) {
		t.Errorf("Hold with no server: %v", err)
	}
}

// TestUpSerializesOutsideAndLocalMigrations: a step in the sandbox and a task
// on the same machine migrate one server one at a time.
func TestUpSerializesOutsideAndLocalMigrations(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	if _, err := os.Stat("/var/run/docker.sock"); err != nil {
		t.Skipf("no docker here, as in the sandbox of a host: %v", err)
	}
	cfg := serverConfig(t, dsn)
	cfg.Database = "up_lock_" + runID() + config.SourceSuffix
	source := sandboxTestSource(t, cfg)
	var outsideLog, localLog bytes.Buffer
	outside := &DB{Cfg: cfg, Log: &outsideLog, Source: source, Outside: true, HoldInterval: 20 * time.Millisecond}
	local := &DB{Cfg: cfg, Log: &localLog, Source: source, HoldInterval: 20 * time.Millisecond}
	if err := local.UpServer(t.Context()); err != nil {
		t.Fatalf("local UpServer: %v", err)
	}
	dropSourceAfter(t, outside)
	entered, resume := make(chan struct{}), make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- outside.Up(t.Context(), func(context.Context, *os.File) error {
			close(entered)
			<-resume
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Minute):
		t.Fatal("the outside migration did not start")
	}
	secondEntered := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- local.Up(t.Context(), func(context.Context, *os.File) error { close(secondEntered); return nil })
	}()
	select {
	case <-secondEntered:
		close(resume)
		<-firstDone
		<-secondDone
		t.Fatal("the local migration entered while the outside migration held the lock")
	case <-time.After(time.Second):
	}
	close(resume)
	if err := <-firstDone; err != nil {
		t.Fatalf("outside Up: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("local Up: %v", err)
	}
}

// TestEachStepOutsideWithDroppedDatabase: two steps of a migration set in a
// row on a fresh server whose configured database ends in _source: the first
// drops that database, unused, and the second still finds the server.
func TestEachStepOutsideWithDroppedDatabase(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	cfg := serverConfig(t, dsn)
	admin, err := pgx.Connect(t.Context(), cfg.DSN("postgres"))
	if err != nil {
		t.Fatal(err)
	}
	stem := "steps_" + runID() + "_test"
	cfg.Database = stem + config.SourceSuffix
	source := stem + "_aaaaaaaa" + config.SourceSuffix
	t.Cleanup(func() {
		for _, name := range []string{cfg.Database, source} {
			if _, err := admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
				t.Error(err)
			}
		}
		_ = admin.Close(context.Background())
	})
	// As the image's entrypoint creates POSTGRES_DB: without graft's mark.
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+cfg.Database); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	for step := 1; step <= 2; step++ {
		db := &DB{Cfg: cfg, Log: &log, Source: source, Outside: true}
		if err := db.Up(t.Context(), nil); err != nil {
			t.Fatalf("step %d: %v\n%s", step, err, log.String())
		}
	}
	if !strings.Contains(log.String(), "dropping "+cfg.Database+":") {
		t.Errorf("the configured database was not dropped, the second step proves nothing:\n%s", log.String())
	}
}

// TestHoldLockTimeoutBounds: an interval under a millisecond does not turn
// the server's timeout off, and one past its largest is cut to it.
func TestHoldLockTimeoutBounds(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	db := &DB{Cfg: serverConfig(t, dsn), Log: &bytes.Buffer{}, Outside: true}
	for interval, want := range map[time.Duration]string{
		0: "1ms", 500 * time.Microsecond: "1ms", 1500 * time.Millisecond: "1500ms", 600 * time.Hour: "2147483647ms",
	} {
		conn, err := pgx.Connect(t.Context(), db.Cfg.DSN("postgres"))
		if err != nil {
			t.Fatal(err)
		}
		// As settings: {statement_timeout: 1s} of the config would do.
		if _, err := query(t.Context(), conn, "SET statement_timeout = 1000"); err != nil {
			t.Fatal(err)
		}
		if err := db.waitHoldLock(t.Context(), conn, time.Now(), interval); err != nil {
			t.Errorf("interval %s: %v", interval, err)
		} else if rows, err := query(t.Context(), conn, "SHOW lock_timeout"); err != nil || rows[0][0] != want {
			t.Errorf("interval %s: lock_timeout %v (%v), want %s", interval, rows, err, want)
		} else if rows, err := query(t.Context(), conn, "SHOW statement_timeout"); err != nil || rows[0][0] != "0" {
			t.Errorf("interval %s: statement_timeout %v (%v) would end the wait", interval, rows, err)
		}
		if err := conn.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}
}

// heldResult is what a Hold returned.
type heldResult struct {
	conn *pgx.Conn
	err  error
}

// lockWaiter is a Hold behind another holder: the lines it logs and, once it
// returns, its result.
type lockWaiter struct {
	lines chan string
	done  chan heldResult
}

func (w *lockWaiter) Write(p []byte) (int, error) {
	w.lines <- string(p)
	return len(p), nil
}

// holdBehind starts a Hold on db's server that says every interval it waits.
func holdBehind(ctx context.Context, t *testing.T, db *DB, interval time.Duration) *lockWaiter {
	t.Helper()
	w := &lockWaiter{lines: make(chan string, 1024), done: make(chan heldResult, 1)}
	waiting := *db
	waiting.Log = w
	go func() {
		conn, err := waiting.Hold(ctx, interval)
		w.done <- heldResult{conn, err}
	}()
	return w
}

// waits returns once the Hold has said it waits, with the lock and who holds
// it; the minute only bounds a Hold that never does.
func (w *lockWaiter) waits(t *testing.T) {
	t.Helper()
	select {
	case line := <-w.lines:
		if !strings.HasPrefix(line, "graft: still waiting for the migration lock of graft-test-pg (held by server process ") || !strings.Contains(line, "), waited ") {
			t.Errorf("waiting line %q, want the lock, its holder and how long", line)
		}
	case got := <-w.done:
		t.Fatalf("Hold returned (%v) while another held the lock", got.err)
	case <-time.After(time.Minute):
		t.Fatal("Hold said nothing while another held the lock")
	}
}

// holdLockAwaited returns once the server has a process waiting for holdLock.
func holdLockAwaited(t *testing.T, db *DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	conn, err := db.connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	for {
		rows, err := query(ctx, conn, "SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND classid = 1735551604 AND objid = 2 AND NOT granted")
		if err != nil {
			t.Fatalf("no Hold waits for the lock: %v", err)
		}
		if len(rows) > 0 {
			return
		}
	}
}
