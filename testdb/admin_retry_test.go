package testdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestResetWithDeadKeeper(t *testing.T) {
	source(t, 1)
	db, err := newDB(os.Getenv(DSNEnv))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"client close", "backend termination"} {
		t.Run(mode, func(t *testing.T) {
			t.Run("pool a copy", func(t *testing.T) { db.NewDSN(t) })
			c := db.take()
			if c == nil || c.keeper == nil {
				t.Fatal("no pooled copy with a keeper")
			}
			t.Cleanup(func() {
				if err := db.drop(context.Background(), c.name); err != nil {
					t.Error(err)
				}
			})
			if mode == "client close" {
				if err := c.keeper.PgConn().Conn().Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				admin, err := db.admin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				var terminated bool
				if err := admin.QueryRowContext(t.Context(), "SELECT pg_terminate_backend($1, 5000)",
					c.keeper.PgConn().PID()).Scan(&terminated); err != nil || !terminated {
					t.Fatalf("terminating keeper: %v, %v", terminated, err)
				}
			}

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			attempts := 0
			err := resetWithNotice(ctx, c.name, t.Logf, func(ctx context.Context) error {
				attempts++
				return db.reuse(ctx, c)
			})
			if attempts != 1 || err == nil || !strings.Contains(err.Error(), c.name) {
				t.Errorf("reset of %s made %d attempts and returned %v", c.name, attempts, err)
			}
		})
	}
}

type refusedConnector struct {
	driver.Connector
	refusals int
	attempts int
	onRefuse func()
}

func (c *refusedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c.attempts++
	if c.attempts <= c.refusals {
		if c.onRefuse != nil {
			c.onRefuse()
		}
		return nil, syscall.ECONNREFUSED
	}
	return c.Connector.Connect(ctx)
}

func TestOwnerConnectionRefusalKeepsLiveCopy(t *testing.T) {
	source(t, 1)
	db, err := newDB(os.Getenv(DSNEnv))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ensureTemplate(t.Context()); err != nil {
		t.Fatal(err)
	}
	inner := stdlib.GetConnector(*db.config("postgres"))
	connector := &refusedConnector{Connector: inner, refusals: 1}
	db.adminDB = sql.OpenDB(connector)
	t.Cleanup(func() {
		if db.ownerConn != nil {
			_ = db.ownerConn.Close()
		}
		_ = db.adminDB.Close()
	})
	first, err := db.create(t.Context(), "first")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.drop(context.Background(), first.name) })
	second, err := db.create(t.Context(), "second")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.drop(context.Background(), second.name) })
	if !exists(t, db, first.name) {
		t.Errorf("the second create dropped the first copy %s", first.name)
	}
	if db.ownerConn == nil || connector.attempts < 2 {
		t.Errorf("first copy %s was created without an owner key", first.name)
	}
}

func TestOwnerReturnsCanceledConnectionError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	connector := &refusedConnector{refusals: 1, onRefuse: cancel}
	admin := sql.OpenDB(connector)
	defer admin.Close()
	db := &DB{adminDB: admin}
	if err := db.own(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("own returned %v after connection refusal and cancellation", err)
	}
	if db.ownerDone || db.ownerConn != nil {
		t.Fatal("own cached a failed acquisition")
	}
}

func TestOpenSQLAndNewDBHandleDSNForms(t *testing.T) {
	oldPing := pingSQL
	pingSQL = func(context.Context, *sql.DB) error { return nil }
	t.Cleanup(func() { pingSQL = oldPing })
	for _, test := range []struct {
		name string
		dsn  string
	}{
		{"implicit database", "host=/tmp user=projectA"},
		{"bare name", "projectA_test_source"},
		{"socket", "host=/s dbname=a_test_source"},
	} {
		t.Run(test.name, func(t *testing.T) {
			check := func(name string, run func()) {
				t.Helper()
				defer func() {
					if caught := recover(); caught != nil {
						t.Errorf("%s panicked: %v", name, caught)
					}
				}()
				run()
			}
			check("openSQL", func() {
				if conn, _ := openSQL(t.Context(), test.dsn); conn != nil {
					_ = conn.Close()
				}
			})
			check("newDB / admin", func() {
				db, err := newDB(test.dsn)
				if err != nil {
					if test.name == "socket" {
						t.Errorf("newDB rejected a socket DSN: %v", err)
					}
					return
				}
				admin, err := db.admin(t.Context())
				if err != nil {
					t.Error(err)
				} else {
					_ = admin.Close()
				}
			})
		})
	}
}

func TestDSNErrorsOmitPasswords(t *testing.T) {
	tail := "zq9" + "secret"
	for _, test := range []struct {
		name   string
		dsn    string
		badDSN string
	}{
		{"ampersand", "host=/tmp dbname=projectA password=PROJ&" + tail,
			"host=/tmp dbname=projectA port=invalid password=PROJ&" + tail},
		{"escaped quote", "host=/tmp dbname=projectA password='PROJ\\'" + tail + "'",
			"host=/tmp dbname=projectA port=invalid password='PROJ\\'" + tail + "'"},
		{"escaped quote and space", "host=/tmp dbname=projectA password='PROJ\\' " + tail + "'",
			"host=/tmp dbname=projectA port=invalid password='PROJ\\' " + tail + "'"},
		{"quoted space", "host=/tmp dbname=projectA password='PROJ " + tail + "'",
			"host=/tmp dbname=projectA port=invalid password='PROJ " + tail + "'"},
		{"URL userinfo", "postgres://projectA:PROJ" + tail + "@localhost/projectA",
			"postgres://projectA:PROJ" + tail + "@localhost:invalid/projectA"},
		{"URL query", "postgres://projectA@localhost/projectA?password=PROJ" + tail,
			"postgres://projectA@localhost:invalid/projectA?password=PROJ" + tail},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, pgxErr := pgx.ParseConfig(test.badDSN)
			if pgxErr == nil {
				t.Fatal("bad DSN did not exercise pgx's parse errors")
			}
			t.Logf("pgx parser exposes part of the password in Error(): %v", strings.Contains(pgxErr.Error(), tail))
			for _, dsn := range []string{test.dsn, test.badDSN} {
				var raw *pgconn.ParseConfigError
				if _, err := newDB(dsn); err == nil || strings.Contains(err.Error(), tail) ||
					strings.Contains(err.Error(), dsn) || errors.As(err, &raw) {
					t.Errorf("newDB must return a diagnostic without DSN credentials (error present: %v)", err != nil)
				}
			}
			if _, err := openSQL(t.Context(), test.badDSN); err == nil || strings.Contains(err.Error(), tail) || strings.Contains(err.Error(), test.badDSN) {
				t.Errorf("openSQL must return a parse diagnostic without DSN credentials (error present: %v)", err != nil)
			}
		})
	}
}

func TestDSNWaitAndConnectionErrorsOmitPasswords(t *testing.T) {
	oldLog, oldPing, oldNotice, oldRetry := connectLogf, pingSQL, connectWaitNotice, connectRetryEvery
	t.Cleanup(func() {
		connectLogf, pingSQL, connectWaitNotice, connectRetryEvery = oldLog, oldPing, oldNotice, oldRetry
	})
	connectWaitNotice, connectRetryEvery = time.Millisecond, 20*time.Millisecond
	tail := "zq9" + "secret"
	for _, dsn := range []string{
		"host=/tmp dbname=projectA_test_source password=PROJ&" + tail,
		"host=/tmp dbname=projectA_test_source password='PROJ\\'" + tail + "'",
		"host=/tmp dbname=projectA_test_source password='PROJ " + tail + "'",
		"postgres://projectA:PROJ" + tail + "@/projectA_test_source?host=/tmp",
		"postgres://projectA@/projectA_test_source?host=/tmp&password=PROJ" + tail,
	} {
		var output strings.Builder
		connectLogf = func(format string, args ...any) {
			_, _ = fmt.Fprintf(&output, format, args...)
		}
		attempts := 0
		pingSQL = func(context.Context, *sql.DB) error {
			attempts++
			if attempts == 1 {
				return &pgconn.PgError{Code: "53300", Message: dsn}
			}
			return &pgconn.PgError{Code: "28P01", Message: dsn}
		}
		_, err := openSQL(t.Context(), dsn)
		if err == nil || !strings.Contains(err.Error(), "projectA_test_source") ||
			!strings.Contains(err.Error(), "28P01") || strings.Contains(err.Error(), tail) {
			t.Error("expected a connection diagnostic with the database and SQLSTATE, without credentials")
		}
		if msg := output.String(); !strings.Contains(msg, "projectA_test_source") || strings.Contains(msg, tail) {
			t.Error("expected a wait notice with the database, without credentials")
		}
	}
}

func TestCopyDSNUsesParsedSettings(t *testing.T) {
	tail := "zq9" + "secret"
	for _, test := range []struct {
		dsn, host, password, app string
		port                     uint16
	}{
		{"host='/tmp/project A' port=4321 user=projectA dbname=projectA_test_source password='PROJ\\'" + tail + "' application_name='project A+'",
			"/tmp/project A", "PROJ'" + tail, "project A+", 4321},
		{"postgres://projectA@localhost/ignored?dbname=projectA_test_source&host=%2Ftmp%2FprojectA&port=4321&password=PROJ%26" + tail,
			"/tmp/projectA", "PROJ&" + tail, "", 4321},
	} {
		db, err := newDB(test.dsn)
		if err != nil {
			t.Fatal(err)
		}
		if db.source != "projectA_test_source" {
			t.Fatalf("source name %q", db.source)
		}
		for _, name := range []string{"postgres", db.template, "projectA_test_copy"} {
			cfg := db.config(name)
			dsn, err := copyDSN(cfg)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := pgx.ParseConfig(dsn)
			if err != nil {
				t.Fatal("cannot parse the generated DSN")
			}
			if parsed.Database != name || parsed.Host != test.host || parsed.Port != test.port ||
				parsed.User != "projectA" || parsed.Password != test.password || parsed.RuntimeParams["application_name"] != test.app {
				t.Errorf("generated DSN changed the settings for %q", name)
			}
		}
	}
}

func TestCopyDSNPreservesTLSOnTCPFallback(t *testing.T) {
	cfg, err := pgx.ParseConfig("host=/tmp,projectA.example user=projectA dbname=projectA_test_copy sslmode=prefer")
	if err != nil {
		t.Fatal("test connection configuration did not parse")
	}
	dsn, err := copyDSN(cfg)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("cannot parse the generated DSN")
	}
	if len(parsed.Fallbacks) != 2 || parsed.Fallbacks[0].TLSConfig == nil || parsed.Fallbacks[1].TLSConfig != nil {
		t.Error("the TCP fallback should try TLS before plaintext")
	}
}

func TestEnsureTemplateDoesNotCacheCanceledOpen(t *testing.T) {
	oldPing := pingSQL
	t.Cleanup(func() { pingSQL = oldPing })
	attempts := 0
	pingSQL = func(context.Context, *sql.DB) error {
		attempts++
		return context.Canceled
	}
	db, err := newDB("host=/tmp user=projectA dbname=projectA_test_source")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.ensureTemplate(t.Context()); !errors.Is(err, context.Canceled) {
			t.Errorf("ensureTemplate returned %v, want a cancellation error", err)
		}
	}
	if db.templateDone || attempts != 2 {
		t.Errorf("template initialization cached cancellation after %d attempts", attempts)
	}
}

type lockConnector struct {
	driver.Connector
	session *lockConn
}

func (c lockConnector) Connect(context.Context) (driver.Conn, error) { return c.session, nil }

type lockConn struct {
	driver.Conn
	closed  bool
	execute func() error
}

func (c *lockConn) Close() error {
	c.closed = true
	return nil
}

func (c *lockConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	if c.execute != nil {
		return nil, c.execute()
	}
	return driver.RowsAffected(1), nil
}

func (c *lockConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return emptyRows{}, nil
}

type emptyRows struct{}

func (emptyRows) Columns() []string         { return []string{"value"} }
func (emptyRows) Next([]driver.Value) error { return io.EOF }
func (emptyRows) Close() error              { return nil }

func TestOwnerKeyRetriesConnectionRefusal(t *testing.T) {
	session := &lockConn{}
	connector := &refusedConnector{Connector: lockConnector{session: session}, refusals: 1}
	admin := sql.OpenDB(connector)
	defer admin.Close()
	db := &DB{adminDB: admin}
	if err := db.own(t.Context()); err != nil {
		t.Fatal(err)
	}
	if db.ownerConn == nil || connector.attempts < 2 {
		t.Fatalf("owner key after %d connection attempts: held=%v", connector.attempts, db.ownerConn != nil)
	}
	defer db.ownerConn.Close()
}

func TestTemplateLockRetriesConnectionRefusal(t *testing.T) {
	session := &lockConn{}
	connector := &refusedConnector{Connector: lockConnector{session: session}, refusals: 1}
	admin := sql.OpenDB(connector)
	defer admin.Close()
	var ran bool
	err := (&DB{}).withLock(t.Context(), admin, shared, func() error {
		ran = true
		return nil
	})
	if err != nil || !ran || connector.attempts != 2 {
		t.Fatalf("template lock after %d attempts: action ran=%v, error=%v", connector.attempts, ran, err)
	}
}

func TestAdvisoryLockRetriesTransientQuery(t *testing.T) {
	for _, mode := range []string{"owner", "template"} {
		t.Run(mode, func(t *testing.T) {
			attempts := 0
			session := &lockConn{execute: func() error {
				attempts++
				if attempts == 1 {
					return &pgconn.PgError{Code: "53300"}
				}
				return nil
			}}
			admin := sql.OpenDB(lockConnector{session: session})
			defer admin.Close()
			db := &DB{adminDB: admin}
			if mode == "owner" {
				if err := db.own(t.Context()); err != nil {
					t.Fatal(err)
				}
				defer db.ownerConn.Close()
			} else {
				if err := db.withLock(t.Context(), admin, shared, func() error { return nil }); err != nil {
					t.Fatal(err)
				}
				attempts-- // The template lock has an explicit unlock.
			}
			if attempts != 2 {
				t.Errorf("lock execution made %d attempts", attempts)
			}
		})
	}
}

func TestOwnerDoesNotCacheTransientLockError(t *testing.T) {
	session := &lockConn{execute: func() error { return &pgconn.PgError{Severity: "FATAL", Code: "53300"} }}
	connector := &refusedConnector{Connector: lockConnector{session: session}}
	admin := sql.OpenDB(connector)
	defer admin.Close()
	db := &DB{adminDB: admin}
	for range 2 {
		if err := db.own(t.Context()); err == nil {
			t.Error("own returned success after the owner session failed")
		}
	}
	if db.ownerDone || db.ownerConn != nil || !session.closed || connector.attempts != 2 {
		t.Errorf("owner initialization state after %d connection attempts: done=%v, session closed=%v",
			connector.attempts, db.ownerDone, session.closed)
	}
}

func TestCanceledTemplateLockDiscardsLateSession(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, finish := make(chan struct{}), make(chan struct{})
	session := &lockConn{execute: func() error {
		close(started)
		<-finish
		return nil
	}}
	admin := sql.OpenDB(lockConnector{session: session})
	defer admin.Close()
	done := make(chan error, 1)
	go func() {
		done <- (&DB{}).withLock(ctx, admin, shared, func() error {
			return errors.New("ran with a canceled context")
		})
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		close(finish)
		t.Fatalf("withLock returned before the lock operation finished: %v", err)
	case <-time.After(10 * time.Millisecond):
		close(finish)
	}
	if err := <-done; !errors.Is(err, context.Canceled) || !session.closed {
		t.Fatalf("withLock returned %v, session closed=%v", err, session.closed)
	}
}

func TestConnectWaitNoticeNamesCopy(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("host=/tmp user=projectA dbname=projectA_test_copy")
	if err != nil {
		t.Fatal("test connection configuration did not parse")
	}
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, syscall.ECONNREFUSED
	}
	oldPing, oldNotice, oldRetry := connectPing, connectWaitNotice, connectRetryEvery
	t.Cleanup(func() { connectPing, connectWaitNotice, connectRetryEvery = oldPing, oldNotice, oldRetry })
	connectWaitNotice, connectRetryEvery = time.Millisecond, 20*time.Millisecond
	attempts := 0
	connectPing = func(context.Context, *pgxpool.Pool) error {
		attempts++
		if attempts == 1 {
			return syscall.ECONNREFUSED
		}
		return nil
	}
	var output strings.Builder
	pool, err := connectCopy(t.Context(), cfg, func(format string, args ...any) {
		_, _ = fmt.Fprintf(&output, format, args...)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if !strings.Contains(output.String(), "database projectA_test_copy") {
		t.Errorf("connect notice lacks the copy name: %s", output.String())
	}
}

func TestAdminWaitNamesSourceAndTemplate(t *testing.T) {
	db, err := newDB("host=/tmp user=projectA dbname=projectA_test_source")
	if err != nil {
		t.Fatal(err)
	}
	oldLog, oldPing, oldExec, oldScan := connectLogf, pingSQL, adminExecCall, adminScanCall
	oldNotice, oldRetry := connectWaitNotice, connectRetryEvery
	t.Cleanup(func() {
		connectLogf, pingSQL, adminExecCall, adminScanCall = oldLog, oldPing, oldExec, oldScan
		connectWaitNotice, connectRetryEvery = oldNotice, oldRetry
	})
	connectWaitNotice, connectRetryEvery = time.Millisecond, 20*time.Millisecond
	pingSQL = func(context.Context, *sql.DB) error { return nil }
	attempts := 0
	try := func() error {
		attempts++
		if attempts == 1 {
			return &pgconn.PgError{Code: "53300"}
		}
		return nil
	}
	adminExecCall = func(context.Context, *sql.DB, string, ...any) (sql.Result, error) {
		return nil, try()
	}
	adminScanCall = func(context.Context, *sql.DB, string, []any, ...any) error { return try() }
	var output strings.Builder
	connectLogf = func(format string, args ...any) { _, _ = fmt.Fprintf(&output, format, args...) }
	if err := db.analyzeSource(t.Context()); err != nil {
		t.Fatal(err)
	}
	if notice := output.String(); !strings.Contains(notice, "in the "+db.source+" database") {
		t.Errorf("ANALYZE notice lacks the source name: %s", notice)
	}
	attempts = 0
	output.Reset()
	if _, err := db.migrationVersion(t.Context(), db.template); err != nil {
		t.Fatal(err)
	}
	if notice := output.String(); !strings.Contains(notice, "in the "+db.template+" database") {
		t.Errorf("version notice lacks the template name: %s", notice)
	}
}
