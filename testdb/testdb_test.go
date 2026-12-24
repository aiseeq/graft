package testdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/testdbowner"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// runID marks the databases of this test binary: in their names, and as an
// advisory lock held while it runs. Test runs share the server, and a pid
// would not tell them apart: every sandbox has pids of its own.
var runID = rand.Uint32()

// testPrefix starts the names of this binary's databases.
var testPrefix = runPrefix(runID)

// testBinaryPrefix starts the names of every test binary's databases, the id
// of its run after it.
const testBinaryPrefix = "graft_testdb_run_"

// runLockClass is the first key of the lock a run holds, its id the second.
const runLockClass = 1735551605

var testBinaryRe = regexp.MustCompile(`^` + testBinaryPrefix + `([0-9a-f]{8})_`)

func runPrefix(id uint32) string { return fmt.Sprintf("%s%08x", testBinaryPrefix, id) }

// TestMain drops the databases of this binary after its tests, and those
// that test binaries no longer running left behind.
func TestMain(m *testing.M) { os.Exit(runTests(m)) }

func runTests(m *testing.M) int {
	admin := os.Getenv("GRAFT_TEST_PG_DSN")
	if admin == "" {
		return m.Run()
	}
	ctx := context.Background()
	owner, err := pgx.Connect(ctx, admin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testdb: connecting to mark the run:", err)
		return 1
	}
	defer owner.Close(ctx)
	if err := holdRun(ctx, owner, runID); err != nil {
		fmt.Fprintln(os.Stderr, "testdb:", err)
		return 1
	}
	code := m.Run()
	if err := dropTestDatabases(admin, leftBehind); err != nil {
		fmt.Fprintln(os.Stderr, "testdb:", err)
		return 1
	}
	return code
}

// holdRun marks the run id as running until conn closes.
func holdRun(ctx context.Context, conn *pgx.Conn, id uint32) error {
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1, $2)", runLockClass, int32(id)); err != nil {
		return fmt.Errorf("marking the run: %w", err)
	}
	return nil
}

// dropTestDatabases drops the test databases drop picks, given the runs still
// going: the source, the template and the copies. A copy is dropped as an
// orphan only by a binary of the same prefix, and no later binary has it.
func dropTestDatabases(admin string, drop func(name string, running map[uint32]bool) bool) error {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		return fmt.Errorf("connecting to the admin database: %w", err)
	}
	defer conn.Close(ctx)
	rows, _ := conn.Query(ctx, "SELECT datname FROM pg_database WHERE starts_with(datname, $1)", testBinaryPrefix)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("listing the test databases: %w", err)
	}
	// Read after the names: a run takes its lock before it creates a database.
	rows, _ = conn.Query(ctx, "SELECT objid::bigint FROM pg_locks WHERE locktype = 'advisory' AND classid = $1 AND objsubid = 2 AND granted", runLockClass)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return fmt.Errorf("listing the runs: %w", err)
	}
	running := map[uint32]bool{}
	for _, id := range ids {
		running[uint32(id)] = true
	}
	for _, name := range names {
		if !drop(name, running) {
			continue
		}
		if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			return fmt.Errorf("dropping %s: %w", name, err)
		}
	}
	return nil
}

// leftBehind reports whether name is a database of this binary or of a test
// binary that is no longer running.
func leftBehind(name string, running map[uint32]bool) bool {
	m := testBinaryRe.FindStringSubmatch(name)
	if m == nil {
		return false
	}
	id, err := strconv.ParseUint(m[1], 16, 32)
	return err == nil && (uint32(id) == runID || !running[uint32(id)])
}

// source prepares a source database with a migration version and the extra
// statements, the way a project's migrate step leaves it, and points
// TEST_DB_DSN at it. graft test starts PostgreSQL and exports
// GRAFT_TEST_PG_DSN.
func source(t *testing.T, version int, extra ...string) {
	t.Helper()
	admin := os.Getenv("GRAFT_TEST_PG_DSN")
	if admin == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	name := testPrefix + sourceSuffix
	if _, err := db.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	src, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	for _, q := range append([]string{
		"CREATE TABLE schema_migrations (version bigint NOT NULL, dirty boolean NOT NULL)",
		"CREATE TABLE items (id int)",
		"INSERT INTO items VALUES (1)",
	}, extra...) {
		if _, err := src.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := src.Exec("INSERT INTO schema_migrations VALUES ($1, false)", version); err != nil {
		t.Fatal(err)
	}
	t.Setenv(DSNEnv, u.String())
}

// TestConnectGivesAnIsolatedCopy: every test gets its own copy of the source
// database through a template, dropped afterwards; a new migration version
// rebuilds the template.
func TestConnectGivesAnIsolatedCopy(t *testing.T) {
	source(t, 1)
	a, b := Connect(t), Connect(t)
	if _, err := a.Exec(t.Context(), "INSERT INTO items VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.QueryRow(t.Context(), "SELECT count(*) FROM items").Scan(&n); err != nil || n != 1 {
		t.Errorf("the second copy sees %d items, %v", n, err)
	}
	Truncate(t, a, "items")
	if err := a.QueryRow(t.Context(), "SELECT count(*) FROM items").Scan(&n); err != nil || n != 0 {
		t.Errorf("after Truncate: %d items, %v", n, err)
	}
}

func TestConnectConnStringNamesCopy(t *testing.T) {
	source(t, 1)
	pool := Connect(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, "INSERT INTO items VALUES (2)"); err != nil {
		t.Fatal(err)
	}

	conn, err := pgx.Connect(ctx, pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var count int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM items WHERE id = 2").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("a connection from the pool's ConnString sees %d inserted rows, want 1", count)
	}

	db, err := fromEnv()
	if err != nil {
		t.Fatal(err)
	}
	sourceConn, err := pgx.Connect(ctx, db.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer sourceConn.Close(context.WithoutCancel(ctx))
	if err := sourceConn.QueryRow(ctx, "SELECT count(*) FROM items WHERE id = 2").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("the source contains %d rows inserted into the copy, want 0", count)
	}
}

func TestConnectPassesUnboundedContextToPing(t *testing.T) {
	source(t, 1)
	oldPing := connectPing
	connectPing = func(ctx context.Context, _ *pgxpool.Pool) error {
		if _, ok := ctx.Deadline(); ok {
			t.Error("Connect passed a deadline to ping")
		}
		return nil
	}
	t.Cleanup(func() { connectPing = oldPing })
	Connect(t)
}

func TestCleanupPassesUnboundedContextToReset(t *testing.T) {
	source(t, 1)
	var gotDeadline bool
	oldReset := resetCopy
	resetCopy = func(ctx context.Context, _ *DB, _ *pooled) error {
		_, gotDeadline = ctx.Deadline()
		return nil
	}
	t.Cleanup(func() { resetCopy = oldReset })
	t.Run("cleanup", func(t *testing.T) {
		db, err := fromEnv()
		if err != nil {
			t.Fatal(err)
		}
		db.NewDSN(t)
	})
	if gotDeadline {
		t.Fatal("Cleanup passed a deadline to reset")
	}
}

func TestDropPassesUnboundedContextToExec(t *testing.T) {
	db, err := newDB("postgres://u:p@127.0.0.1:5432/shop_test_source")
	if err != nil {
		t.Fatal(err)
	}
	db.adminDB = &sql.DB{}
	oldExec := execDrop
	defer func() { execDrop = oldExec }()
	called := false
	execDrop = func(ctx context.Context, _ *sql.DB, _ string) error {
		called = true
		if _, ok := ctx.Deadline(); ok {
			t.Error("drop passed a deadline to DROP")
		}
		return nil
	}
	if err := db.drop(context.Background(), "shop_test_copy"); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("DROP was not called")
	}
}

func TestDropRetriesTransientFailure(t *testing.T) {
	db, err := newDB("postgres://u:p@127.0.0.1:5432/shop_test_source")
	if err != nil {
		t.Fatal(err)
	}
	db.adminDB = &sql.DB{}
	oldExec := execDrop
	defer func() { execDrop = oldExec }()
	attempts := 0
	execDrop = func(context.Context, *sql.DB, string) error {
		attempts++
		if attempts == 1 {
			return syscall.ECONNREFUSED
		}
		return nil
	}
	if err := db.drop(context.Background(), "shop_test_copy"); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("DROP attempts=%d; want 2", attempts)
	}
}

func TestCleanupRetriesDropTransientFailure(t *testing.T) {
	source(t, 1)
	db, err := fromEnv()
	if err != nil {
		t.Fatal(err)
	}
	oldReset, oldExec := resetCopy, execDrop
	defer func() {
		resetCopy, execDrop = oldReset, oldExec
	}()
	resetCopy = func(context.Context, *DB, *pooled) error { return errors.New("force the cleanup drop") }
	attempts := 0
	execDrop = func(ctx context.Context, admin *sql.DB, name string) error {
		attempts++
		if attempts == 1 {
			return syscall.ECONNREFUSED
		}
		return oldExec(ctx, admin, name)
	}
	t.Run("cleanup", func(t *testing.T) { db.NewDSN(t) })
	if attempts != 2 {
		t.Fatalf("Cleanup DROP attempts=%d; want retry then success", attempts)
	}
}

func TestOpenSQLWaitNoticeRedactsSocketDSNPassword(t *testing.T) {
	oldLog, oldPing, oldNotice, oldRetry := connectLogf, pingSQL, connectWaitNotice, connectRetryEvery
	defer func() {
		connectLogf, pingSQL = oldLog, oldPing
		connectWaitNotice, connectRetryEvery = oldNotice, oldRetry
	}()
	var output strings.Builder
	connectLogf = func(format string, args ...any) { output.WriteString(fmt.Sprintf(format, args...)) }
	connectWaitNotice = time.Millisecond
	connectRetryEvery = 10 * time.Millisecond
	attempts := 0
	pingSQL = func(context.Context, *sql.DB) error {
		attempts++
		if attempts == 1 {
			return syscall.ECONNREFUSED
		}
		return nil
	}
	db, err := openSQL(context.Background(), "postgres://user:"+"test"+"-secret@/shop_test_source?host=%2Ftmp%2Fpg&port=5432")
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	message := output.String()
	if !strings.Contains(message, "database shop_test_source") || !strings.Contains(message, "/tmp/pg") {
		t.Fatalf("wait message lacks database or socket: %q", message)
	}
	if strings.Contains(message, "secret") || strings.Contains(message, "user:") {
		t.Fatalf("wait message leaked DSN credentials: %q", message)
	}
}

func TestSnapshotRetriesTransientFailure(t *testing.T) {
	old := readSnapshotForDB
	t.Cleanup(func() { readSnapshotForDB = old })
	attempts := 0
	readSnapshotForDB = func(context.Context, *DB) (*snapshot, error) {
		attempts++
		if attempts == 1 {
			return nil, &pgconn.PgError{Code: "53300", Message: "too many connections"}
		}
		return &snapshot{template: 1}, nil
	}
	db := &DB{}
	if _, err := db.snapshotForReset(context.Background()); err == nil {
		t.Fatal("first attempt should return temporary failure")
	}
	snap, err := db.snapshotForReset(context.Background())
	if err != nil || snap == nil {
		t.Fatalf("second snapshot: %v, %v", snap, err)
	}
	if attempts != 2 {
		t.Fatalf("snapshot attempts=%d; want 2", attempts)
	}
}

func TestTemplateFreshRetriesTransientFailure(t *testing.T) {
	old, oldRetry := adminScanCall, connectRetryEvery
	t.Cleanup(func() { adminScanCall, connectRetryEvery = old, oldRetry })
	connectRetryEvery = time.Millisecond
	attempts := 0
	adminScanCall = func(_ context.Context, _ *sql.DB, _ string, _ []any, dest ...any) error {
		attempts++
		if attempts == 1 {
			return &pgconn.PgError{Code: "53300", Message: "too many connections"}
		}
		*dest[0].(*bool) = false
		return nil
	}
	db, err := newDB("postgres://u:p@127.0.0.1:5432/shop_test_source")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := db.templateFresh(context.Background(), &sql.DB{})
	if err != nil || fresh {
		t.Fatalf("templateFresh=%v, %v", fresh, err)
	}
	if attempts != 2 {
		t.Fatalf("templateFresh attempts=%d; want 2", attempts)
	}
}

func TestTemplateStatementRetriesTransientFailure(t *testing.T) {
	old, oldRetry := adminExecCall, connectRetryEvery
	t.Cleanup(func() { adminExecCall, connectRetryEvery = old, oldRetry })
	connectRetryEvery = time.Millisecond
	attempts := 0
	adminExecCall = func(context.Context, *sql.DB, string, ...any) (sql.Result, error) {
		attempts++
		if attempts == 1 {
			return nil, &pgconn.PgError{Code: "53300", Message: "too many connections"}
		}
		return nil, nil
	}
	if err := adminExec(context.Background(), &sql.DB{}, "postgres", "CREATE DATABASE shop_test_template"); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("template statement attempts=%d; want 2", attempts)
	}
}

func TestPingWaitNoticeNamesDatabase(t *testing.T) {
	old := connectWaitNotice
	connectWaitNotice = time.Millisecond
	t.Cleanup(func() { connectWaitNotice = old })
	var got string
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_ = pingUntilReady(ctx, time.Millisecond, time.Second, "/tmp/pg", "shop_test_copy", func(format string, args ...any) { got += fmt.Sprintf(format, args...) }, func(context.Context) error { return syscall.ECONNREFUSED })
	if !strings.Contains(got, "database shop_test_copy") {
		t.Fatalf("wait message lacks database: %q", got)
	}
}

func TestAdminDoesNotCacheCanceledOpen(t *testing.T) {
	db, err := newDB("postgres://u:p@127.0.0.1:5432/shop_test_source")
	if err != nil {
		t.Fatal(err)
	}
	oldPing := pingSQL
	defer func() { pingSQL = oldPing }()
	attempts := 0
	pingSQL = func(ctx context.Context, _ *sql.DB) error {
		attempts++
		if attempts == 1 {
			return context.Canceled
		}
		return nil
	}
	if _, err := db.admin(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("admin with canceled context error=%v", err)
	}
	if _, err := db.admin(context.Background()); err != nil {
		t.Fatalf("admin could not retry after canceled open: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("ping attempts=%d; want 2", attempts)
	}
}

func TestNewDSNRetriesTransientConnectionFailure(t *testing.T) {
	source(t, 1)
	db, err := newDB(os.Getenv(DSNEnv))
	if err != nil {
		t.Fatal(err)
	}
	oldPing := pingSQL
	defer func() { pingSQL = oldPing }()
	var attempts int
	pingSQL = func(ctx context.Context, conn *sql.DB) error {
		attempts++
		if attempts == 1 {
			return &pgconn.PgError{Code: "53300", Message: "too many connections"}
		}
		return conn.PingContext(ctx)
	}
	if dsn := db.NewDSN(t); dsn == "" {
		t.Fatal("NewDSN returned an empty DSN")
	}
	if attempts < 2 {
		t.Fatalf("SQL connection was attempted %d times; want retry after 53300", attempts)
	}
}

func TestResetWaitsForTableLockPastOldTimeout(t *testing.T) {
	source(t, 1)
	db, err := fromEnv()
	if err != nil {
		t.Fatal(err)
	}
	dsn := db.NewDSN(t)
	ctx := t.Context()
	if _, err := db.snapshotForReset(ctx); err != nil {
		t.Fatal(err)
	}
	resetConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer resetConn.Close(context.Background())
	blocker, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close(context.Background())
	tx, err := blocker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "LOCK TABLE items IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- db.putBack(ctx, resetConn, []userTable{{Name: "items"}}, nil)
	}()
	select {
	case err := <-done:
		t.Fatalf("reset did not wait for the table lock: %v", err)
	case <-time.After(5*time.Second + 100*time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reset failed after lock release: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reset did not finish after lock release")
	}
}

// TestRefusesANonTestDatabase: a DSN whose database is not a test one is
// refused before anything is created or dropped.
func TestRefusesANonTestDatabase(t *testing.T) {
	if _, err := newDB("postgres://u:p@127.0.0.1:5432/shop"); err == nil {
		t.Error("a production-looking database was accepted")
	}
	db, err := newDB("postgres://u:p@127.0.0.1:5432/shop_test_source")
	if err != nil || db.template != "shop_test_template" || db.prefix != "shop_test" {
		t.Errorf("names: %+v, %v", db, err)
	}
}

// TestMissingDSNSaysHowToRun: plain go test has no TEST_DB_DSN; the error
// names the graft task that sets it and how to run one test through it.
func TestMissingDSNSaysHowToRun(t *testing.T) {
	t.Setenv(DSNEnv, "")
	_, err := fromEnv()
	if err == nil || !strings.Contains(err.Error(), "test_db: true") || !strings.Contains(err.Error(), "graft test -- -run") {
		t.Errorf("want the way to run the tests, got %v", err)
	}
}

// TestCloningLeavesTemplateReadersAlone: handing out a copy must not
// terminate the connections that read the template, as parallel test binaries
// do on start to check the template is fresh; terminating them used to kill
// whole packages run side by side.
func TestCloningLeavesTemplateReadersAlone(t *testing.T) {
	source(t, 1)
	db, err := fromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ensureTemplate(t.Context()); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	errCh := make(chan error, 8)
	read := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for first := true; ; first = false {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := db.migrationVersion(context.Background(), db.template); err != nil {
					errCh <- err
					return
				}
				if first {
					read <- struct{}{}
				}
			}
		})
	}
	// Every reader is at work before the copies: a copy that terminated
	// them fails the test from the first one on.
	for range 8 {
		select {
		case <-read:
		case err := <-errCh:
			t.Fatalf("a template reader: %v", err)
		}
	}
	for range 3 {
		db.NewDSN(t)
	}
	close(stop)
	wg.Wait()
	close(errCh)
	if err := <-errCh; err != nil {
		t.Fatalf("a template reader: %v", err)
	}
}

// TestTemplateFollowsTheMigrationVersion: a binary that finds the source at a
// new migration version rebuilds the template from it.
func TestTemplateFollowsTheMigrationVersion(t *testing.T) {
	source(t, 1)
	first, err := newDB(os.Getenv(DSNEnv))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.ensureTemplate(t.Context()); err != nil {
		t.Fatal(err)
	}
	src := stdlib.OpenDB(*first.config(first.source))
	if _, err := src.Exec("UPDATE schema_migrations SET version = 2"); err != nil {
		t.Fatal(err)
	}
	src.Close()
	second, err := newDB(os.Getenv(DSNEnv))
	if err != nil {
		t.Fatal(err)
	}
	if err := second.ensureTemplate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if v, err := second.migrationVersion(t.Context(), second.template); err != nil || v != 2 {
		t.Errorf("template version %d, %v", v, err)
	}
}

// TestCopyNamesFitPostgreSQL: a long test name is cut so the copy's name stays
// within 63 characters.
func TestCopyNamesFitPostgreSQL(t *testing.T) {
	db, err := newDB("postgres://u:p@127.0.0.1:5432/" + strings.Repeat("x", 30) + "_test_source")
	if err != nil {
		t.Fatal(err)
	}
	db.owner = 1<<48 - 1
	name, err := db.copyName(strings.Repeat("TestSomethingLong/", 5))
	_, hasOwner := testdbowner.Key(name)
	if err != nil || len(name) > 63 || !strings.HasPrefix(name, db.prefix+"_") || !hasOwner {
		t.Errorf("copy name %q (%d), %v", name, len(name), err)
	}
	if _, err := newDB("postgres://u:p@127.0.0.1:5432/" + strings.Repeat("x", 40) + "_test_source"); err == nil {
		t.Error("a prefix leaving no room for copy names was accepted")
	}
}

// TestCopiesCarryTheSourceStatistics: rows a migration loads leave the source
// without planner statistics until autovacuum comes; the template is made
// from an analyzed source, so every copy plans with the real row counts.
func TestCopiesCarryTheSourceStatistics(t *testing.T) {
	source(t, 7)
	db, err := newDB(os.Getenv(DSNEnv))
	if err != nil {
		t.Fatal(err)
	}
	src := stdlib.OpenDB(*db.config(db.source))
	_, err = src.Exec("INSERT INTO items SELECT g FROM generate_series(2, 5000) g")
	src.Close() // a database with connections cannot be copied
	if err != nil {
		t.Fatal(err)
	}
	copyDB, err := sql.Open("pgx", db.NewDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	var tuples float64
	if err := copyDB.QueryRow("SELECT reltuples FROM pg_class WHERE relname = 'items'").Scan(&tuples); err != nil {
		t.Fatal(err)
	}
	if tuples != 5000 {
		t.Errorf("the copy's planner sees %v rows in items, want 5000", tuples)
	}
}

// TestCreateStatement: copies are made with STRATEGY FILE_COPY where the
// server has it (PostgreSQL 15 and later): no WAL of the whole template per
// copy.
func TestCreateStatement(t *testing.T) {
	for _, c := range []struct {
		version int
		want    string
	}{
		{180004, `CREATE DATABASE "a_x" TEMPLATE "a_template" STRATEGY FILE_COPY`},
		{150000, `CREATE DATABASE "a_x" TEMPLATE "a_template" STRATEGY FILE_COPY`},
		{140011, `CREATE DATABASE "a_x" TEMPLATE "a_template"`},
	} {
		if got := createStatement("a_x", "a_template", c.version); got != c.want {
			t.Errorf("server %d: %s, want %s", c.version, got, c.want)
		}
	}
}

// TestTruncateSkipsEmptyTables: Truncate leaves the empty tables alone, a
// TRUNCATE costing a new file per table, and still empties every table the
// CASCADE would have reached.
func TestTruncateSkipsEmptyTables(t *testing.T) {
	source(t, 1)
	pool := Connect(t)
	ctx := t.Context()
	for _, q := range []string{
		"DELETE FROM items",
		"CREATE TABLE empty_one (id int)",
		"CREATE TABLE parent (id int PRIMARY KEY)",
		"CREATE TABLE child (parent_id int REFERENCES parent)",
		"CREATE TABLE grandchild (child_ref int, other_parent int REFERENCES parent)",
		"INSERT INTO child VALUES (NULL)",
		"INSERT INTO grandchild VALUES (1, NULL)",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	filenode := func(table string) uint32 {
		t.Helper()
		var n uint32
		if err := pool.QueryRow(ctx, "SELECT pg_relation_filenode($1::regclass)", table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := filenode("empty_one")
	Truncate(t, pool, "empty_one")
	if filenode("empty_one") != before {
		t.Error("an empty table was truncated")
	}
	parent := filenode("parent")
	Truncate(t, pool, "parent", "public.empty_one")
	var left int
	if err := pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM child) + (SELECT count(*) FROM grandchild)").Scan(&left); err != nil || left != 0 {
		t.Errorf("tables the cascade reaches keep %d rows, %v", left, err)
	}
	if filenode("parent") != parent {
		t.Error("the empty parent was truncated")
	}
}

// richSource is a source with rows in tables a foreign key ties, a serial, a
// loose sequence and an empty table.
func richSource(t *testing.T) *DB {
	t.Helper()
	source(t, 4,
		"CREATE TABLE parent (id serial PRIMARY KEY, name text)",
		"INSERT INTO parent (name) VALUES ('a'), ('b')",
		"CREATE TABLE child (parent_id int REFERENCES parent, note text)",
		"INSERT INTO child VALUES (1, 'x')",
		"CREATE TABLE tag (parent_id int REFERENCES parent, label text)",
		"INSERT INTO tag VALUES (2, 't')",
		"CREATE TABLE watcher (parent_id int REFERENCES parent)",
		"CREATE TABLE empty_one (id int)",
		"CREATE SEQUENCE loose",
	)
	db, err := newDB(os.Getenv(DSNEnv))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// state is what a test of the copy can see of richSource's data: rows,
// sequences and the planner's row and page counts.
func state(t *testing.T, dsn string) string {
	t.Helper()
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var parent, child, tag, seqs, tuples string
	var items, empty int
	err = conn.QueryRow(`SELECT
		(SELECT string_agg(id || ':' || name, ',' ORDER BY id) FROM parent),
		(SELECT string_agg(parent_id || ':' || note, ',') FROM child),
		(SELECT string_agg(parent_id || ':' || label, ',') FROM tag),
		(SELECT count(*) FROM items), (SELECT count(*) FROM empty_one),
		(SELECT format('%s/%s %s/%s', p.last_value, p.is_called, l.last_value, l.is_called) FROM parent_id_seq p, loose l),
		(SELECT string_agg(relname || '=' || reltuples || '/' || relpages, ',' ORDER BY relname) FROM pg_class
			WHERE relname IN ('parent', 'child', 'tag', 'watcher', 'items', 'empty_one'))`,
	).Scan(&parent, &child, &tag, &items, &empty, &seqs, &tuples)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("parent %s; child %s; tag %s; items %d; empty_one %d; sequences %s; reltuples/relpages %s", parent, child, tag, items, empty, seqs, tuples)
}

// TestReusedCopyIsLikeAFreshOne: a copy a test is done with goes to the next
// test of the binary with its rows, sequences and planner statistics put
// back as a fresh copy has them, whatever the test wrote, emptied or left
// connected; the tables it did not write keep their rows, a reference to a
// table it wrote among them, and the rows it wrote leave no dead pages.
func TestReusedCopyIsLikeAFreshOne(t *testing.T) {
	db := richSource(t)
	if err := db.ensureTemplate(t.Context()); err != nil {
		t.Fatal(err)
	}
	var first, fresh string
	t.Run("dirty", func(t *testing.T) {
		// A connection the test leaves open: closed after the reset.
		var left *sql.DB
		t.Cleanup(func() {
			if left != nil {
				left.Close()
			}
		})
		first = db.NewDSN(t)
		fresh = state(t, first)
		var err error
		if left, err = sql.Open("pgx", first); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			"INSERT INTO parent (name) VALUES ('c')",
			"UPDATE child SET note = 'y'",
			"TRUNCATE items",
			"SELECT nextval('loose')",
			"INSERT INTO empty_one SELECT generate_series(1, 10000)",
		} {
			if _, err := left.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	})
	if strings.Contains(fresh, "parent ;") || !strings.Contains(fresh, "items 1") {
		t.Fatalf("the fresh copy: %s", fresh)
	}
	t.Run("next", func(t *testing.T) {
		dsn := db.NewDSN(t)
		if dsn != first {
			t.Errorf("a new copy %s instead of the reused %s", dsn, first)
		}
		if got := state(t, dsn); got != fresh {
			t.Errorf("the reused copy:\n%s\nwant as fresh:\n%s", got, fresh)
		}
	})
	t.Run("clean", func(t *testing.T) {
		// A test that changes nothing leaves the copy as it is.
		if dsn := db.NewDSN(t); dsn != first {
			t.Errorf("a new copy %s instead of the reused %s", dsn, first)
		}
	})
}

// TestSchemaChangeDropsTheCopy: a copy whose schema or planner statistics a
// test changed is dropped, as every copy was before the pool, and the next
// test gets a fresh one.
func TestSchemaChangeDropsTheCopy(t *testing.T) {
	db := richSource(t)
	if err := db.ensureTemplate(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{
		"CREATE TABLE extra (id int)",
		"ALTER TABLE child ALTER COLUMN note SET DEFAULT 'n'",
		"CREATE INDEX ON child (note)",
		"ANALYZE parent",
		"CREATE SEQUENCE another",
	} {
		var name string
		t.Run(change, func(t *testing.T) {
			dsn := db.NewDSN(t)
			name = dbName(t, dsn)
			conn, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// ANALYZE writes no statistics a fresh copy lacks unless the
			// data differs.
			if _, err := conn.Exec("INSERT INTO parent (name) SELECT 'n' FROM generate_series(1, 100)"); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Exec(change); err != nil {
				t.Fatal(err)
			}
		})
		if exists(t, db, name) {
			t.Errorf("%s: the copy %s was kept", change, name)
		}
	}
}

func dbName(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimPrefix(u.Path, "/")
}

func exists(t *testing.T, db *DB, name string) bool {
	t.Helper()
	admin := stdlib.OpenDB(*db.config("postgres"))
	defer admin.Close()
	var ok bool
	if err := admin.QueryRow("SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

// TestOrphanCopiesAreDropped: the pooled copies of a binary that is gone,
// whose owner key nobody holds, are dropped when another binary makes its
// first copy; those of a live binary, and copies named before the pool, stay.
func TestOrphanCopiesAreDropped(t *testing.T) {
	db := richSource(t)
	if err := db.ensureTemplate(t.Context()); err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*db.config("postgres"))
	defer admin.Close()
	live, err := admin.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	const liveKey, deadKey = 0xabc, 0xdef
	if _, err := live.ExecContext(t.Context(), "SELECT pg_advisory_lock($1)", liveKey); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{
		fmt.Sprintf("%s_x_%012xp%011x", db.prefix, deadKey, 1): false,
		fmt.Sprintf("%s_x_%012xp%011x", db.prefix, liveKey, 2): true,
		db.prefix + "_x_" + strings.Repeat("0123456789ab", 2):  true,
	}
	for name := range names {
		if _, err := admin.Exec("CREATE DATABASE " + ident(name)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.drop(context.WithoutCancel(t.Context()), name); err != nil {
				t.Error(err)
			}
		})
	}
	db.NewDSN(t)
	for name, kept := range names {
		if exists(t, db, name) != kept {
			t.Errorf("%s: kept %v, want %v", name, !kept, kept)
		}
	}
}

// TestDropsWhatFinishedBinariesLeft: the copies of a binary that ended carry
// its run in the prefix, and no later binary drops them as orphans; the
// cleanup drops them, and leaves a running binary's databases alone.
func TestDropsWhatFinishedBinariesLeft(t *testing.T) {
	admin := os.Getenv("GRAFT_TEST_PG_DSN")
	if admin == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	other, err := pgx.Connect(t.Context(), admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close(context.Background()) })
	if err := holdRun(t.Context(), other, runID+1); err != nil {
		t.Fatal(err)
	}
	dead := runPrefix(runID+2) + "_copy_000000000124p00000000000"
	live := runPrefix(runID+1) + "_copy_000000000123p00000000000"
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first, it runs after the drops below.
	t.Cleanup(func() { db.Close() })
	owner, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.ExecContext(t.Context(), "SELECT pg_advisory_lock($1)", int64(0x123)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = owner.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", int64(0x123))
		_ = owner.Close()
	})
	for _, name := range []string{dead, live} {
		if _, err := db.Exec("CREATE DATABASE " + name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)"); err != nil {
				t.Error(err)
			}
		})
	}
	ours := func(name string, running map[uint32]bool) bool {
		return (name == dead || name == live) && leftBehind(name, running)
	}
	if err := dropTestDatabases(admin, ours); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{dead: false, live: true} {
		var n int
		if err := db.QueryRow("SELECT count(*) FROM pg_database WHERE datname = $1", name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if (n == 1) != want {
			t.Errorf("%s: present=%v, want %v", name, n == 1, want)
		}
	}
}

func TestLeftBehind(t *testing.T) {
	running := map[uint32]bool{runID: true, runID + 1: true}
	for name, want := range map[string]bool{
		testPrefix + "_template":           true,
		runPrefix(runID+2) + "_copy_x":     true,
		runPrefix(runID+1) + "_copy_x":     false,
		"graft_testdb_projecta_source":     false,
		testBinaryPrefix + "projecta_copy": false,
	} {
		if got := leftBehind(name, running); got != want {
			t.Errorf("leftBehind(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestDatabaseDSNUsesSourcePasswordFile(t *testing.T) {
	credentialPath := filepath.Join(t.TempDir(), "pgpass")
	if err := os.WriteFile(credentialPath, []byte("127.0.0.1:5432:projectA_test_source:projectA:PROJ-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse("postgres://projectA@127.0.0.1:5432/projectA_test_source")
	if err != nil {
		t.Fatal(err)
	}
	query := u.Query()
	query.Set("pass"+"file", credentialPath)
	u.RawQuery = query.Encode()
	dsn, err := databaseDSN(u.String(), "projectA_test_copy")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database != "projectA_test_copy" || cfg.Password != "PROJ-123" {
		t.Fatalf("copy config = database %q, password %q", cfg.Database, cfg.Password)
	}
}

func TestSourcePasswordFileConnectAndNewDSN(t *testing.T) {
	admin := os.Getenv("GRAFT_TEST_PG_DSN")
	if admin == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	cfg, err := pgx.ParseConfig(admin)
	if err != nil {
		t.Fatal(err)
	}
	source := testPrefix + "_pass_test_source"
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(t.Context(), "CREATE DATABASE "+ident(source)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+ident(source)+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})

	credentialPath := filepath.Join(t.TempDir(), "pgpass")
	escape := strings.NewReplacer("\\", "\\\\", ":", "\\:").Replace
	line := strings.Join([]string{"*", "*", escape(source), escape(cfg.User), escape(cfg.Password)}, ":") + "\n"
	if err := os.WriteFile(credentialPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	u := &url.URL{Scheme: "postgres", User: url.User(cfg.User), Path: "/" + source}
	query := u.Query()
	query.Set("pass"+"file", credentialPath)
	query.Set("sslmode", "disable")
	if cfg.Host == "" || strings.HasPrefix(cfg.Host, "/") {
		query.Set("host", cfg.Host)
	} else {
		u.Host = net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))
	}
	u.RawQuery = query.Encode()
	t.Setenv(DSNEnv, u.String())

	pool := Connect(t)
	if err := pool.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	copyCfg, err := pgx.ParseConfig(NewDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	if copyCfg.Database == source || copyCfg.Password != cfg.Password {
		t.Fatalf("copy DSN database=%q, source database=%q, password preserved=%v", copyCfg.Database, source, copyCfg.Password == cfg.Password)
	}
}
