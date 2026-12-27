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
	"sync"
	"syscall"
	"time"

	"github.com/aiseeq/akit/v2/pause"
	"github.com/aiseeq/graft/v2/internal/testnotice"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	connectWaitNotice  = 10 * time.Second
	connectRetryEvery  = 100 * time.Millisecond
	resetWaitNotice    = time.Minute
	sessionsWaitNotice = 10 * time.Second
	dropWaitNotice     = 30 * time.Second
)

// Driver diagnostics can include connection input or server-controlled text.
type databaseError struct {
	action    string
	name      string
	reason    string
	temporary bool
	context   error
}

func (e databaseError) Error() string {
	return fmt.Sprintf("%s (database %q): %s", e.action, e.name, e.reason)
}

func (e databaseError) Unwrap() error { return e.context }

func newDatabaseError(action, name string, cause error) error {
	var contextErr error
	switch {
	case errors.Is(cause, context.Canceled):
		contextErr = context.Canceled
	case errors.Is(cause, context.DeadlineExceeded):
		contextErr = context.DeadlineExceeded
	}
	return databaseError{action: action, name: name, reason: errorReason(cause), temporary: temporaryError(cause), context: contextErr}
}

func errorReason(err error) string {
	if err == nil {
		return "none"
	}
	var dbErr databaseError
	if errors.As(err, &dbErr) {
		return dbErr.reason
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && len(pgErr.Code) == 5 && strings.IndexFunc(pgErr.Code, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'A' || r > 'Z')
	}) == -1 {
		return "SQLSTATE " + pgErr.Code
	}
	for _, reason := range []error{context.Canceled, context.DeadlineExceeded, pgconn.ErrConnClosed, sql.ErrConnDone,
		driver.ErrBadConn, syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EPIPE,
		syscall.ENETUNREACH, syscall.EHOSTUNREACH, io.ErrUnexpectedEOF, io.EOF, net.ErrClosed} {
		if errors.Is(err, reason) {
			return reason.Error()
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "DNS lookup failed"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "network timeout"
	}
	return "database operation failed"
}

func retryAdmin(ctx context.Context, name, action string, retryable func(error) bool, operation func(context.Context) error) error {
	err := waitWithNotice(ctx, connectWaitNotice, connectLogf, func(elapsed time.Duration, lastErr error) string {
		return fmt.Sprintf("testdb: waiting to %s in the %s database after %s (last error: %s)", action, name, elapsed, errorReason(lastErr))
	}, func(ctx context.Context, updateLastErr func(error)) error {
		return retryOperation(ctx, connectRetryEvery, retryable, operation, updateLastErr)
	})
	if err != nil {
		return newDatabaseError(action, name, err)
	}
	return nil
}

func adminExec(ctx context.Context, db *sql.DB, name, query string, args ...any) error {
	return retryAdmin(ctx, name, "run an admin query", retryablePooledError, func(ctx context.Context) error {
		_, err := adminExecCall(ctx, db, query, args...)
		return err
	})
}

var adminExecCall = func(ctx context.Context, db *sql.DB, query string, args ...any) (sql.Result, error) {
	return db.ExecContext(ctx, query, args...)
}
var adminScanCall = func(ctx context.Context, db *sql.DB, query string, args []any, dest ...any) error {
	return db.QueryRowContext(ctx, query, args...).Scan(dest...)
}

func adminScan(ctx context.Context, db *sql.DB, name, query string, args []any, dest ...any) error {
	return retryAdmin(ctx, name, "read an admin query", retryablePooledError, func(ctx context.Context) error {
		return adminScanCall(ctx, db, query, args, dest...)
	})
}

// waitWithNotice reports while an operation runs. The caller keeps ownership
// of the operation and its results until it returns, including on cancellation.
func waitWithNotice(ctx context.Context, every time.Duration, logf func(string, ...any), message func(time.Duration, error) string, operation func(context.Context, func(error)) error) error {
	started := time.Now()
	var lastErr error
	var lastErrMu sync.RWMutex
	updateLastErr := func(err error) {
		lastErrMu.Lock()
		lastErr = err
		lastErrMu.Unlock()
	}

	stop := make(chan struct{})
	loggerDone := make(chan struct{})
	go func() {
		defer close(loggerDone)
		defer func() {
			if panicValue := recover(); panicValue != nil {
				fmt.Fprintln(os.Stderr, "testdb: wait notice logger panicked")
			}
		}()
		timer := time.NewTimer(every)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-timer.C:
				lastErrMu.RLock()
				err := lastErr
				lastErrMu.RUnlock()
				logf("%s %s; still waiting", testnotice.Marker, message(time.Since(started).Round(time.Millisecond), err))
				timer.Reset(every)
			}
		}
	}()
	defer func() {
		close(stop)
		<-loggerDone
	}()
	err := operation(ctx, updateLastErr)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func pingUntilReady(ctx context.Context, reportEvery, retryEvery time.Duration, address, databaseName string, logf func(string, ...any), ping func(context.Context) error) error {
	database := "database"
	if databaseName != "" {
		database = fmt.Sprintf("database %s", databaseName)
	}
	return waitWithNotice(ctx, reportEvery, logf, func(elapsed time.Duration, lastErr error) string {
		return fmt.Sprintf("testdb: no ping response from %s at %s for %s (last error: %s)", database, address, elapsed, errorReason(lastErr))
	}, func(ctx context.Context, updateLastErr func(error)) error {
		return retryOperation(ctx, retryEvery, retryablePingError, ping, updateLastErr)
	})
}

func retryableSQLState(code string) bool {
	return code == "57P03" || strings.HasPrefix(code, "53")
}

// A session can continue after an ordinary server error. A fatal response
// or I/O error means the next attempt would need a different connection.
func retryableSessionError(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || !retryableSQLState(pgErr.Code) {
		return false
	}
	severity := pgErr.SeverityUnlocalized
	if severity == "" {
		severity = pgErr.Severity
	}
	return !strings.EqualFold(severity, "FATAL") && !strings.EqualFold(severity, "PANIC")
}

// database/sql can replace a failed connection. Its pgx driver maps query
// failures safe to replay to ErrBadConn. A connection establishment failure
// can also be retried since the statement did not reach the server.
func retryablePooledError(err error) bool {
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return retryablePingError(err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return retryableSQLState(pgErr.Code)
	}
	return errors.Is(err, driver.ErrBadConn) || errors.Is(err, syscall.ECONNREFUSED)
}

func temporaryError(err error) bool {
	var dbErr databaseError
	if errors.As(err, &dbErr) {
		return dbErr.temporary
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, sql.ErrConnDone) || retryablePingError(err)
}

func retryablePingError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return retryableSQLState(pgErr.Code)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && (dnsErr.IsTemporary || dnsErr.IsTimeout) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, pgconn.ErrConnClosed) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
		return true
	}
	return pgconn.SafeToRetry(err)
}

func retryOperation(ctx context.Context, retryEvery time.Duration, retryable func(error) bool, operation func(context.Context) error, updateLastErr func(error)) error {
	for ctx.Err() == nil {
		err := operation(ctx)
		if err == nil || !retryable(err) {
			return err
		}
		updateLastErr(err)
		if pause.For(ctx, retryEvery) != nil {
			return ctx.Err()
		}
	}
	return ctx.Err()
}

func resetWithNotice(ctx context.Context, name string, logf func(string, ...any), reset func(context.Context) error) error {
	err := waitWithNotice(ctx, resetWaitNotice, logf, func(elapsed time.Duration, lastErr error) string {
		return fmt.Sprintf("testdb: reset of %s is waiting for sessions or locks after %s (last error: %s)", name, elapsed, errorReason(lastErr))
	}, func(ctx context.Context, updateLastErr func(error)) error {
		return retryOperation(ctx, connectRetryEvery, retryableSessionError, reset, updateLastErr)
	})
	if err != nil {
		return fmt.Errorf("reset of %s: %w", name, err)
	}
	return nil
}

func dropWithNotice(ctx context.Context, name string, logf func(string, ...any), drop func(context.Context) error) error {
	err := waitWithNotice(ctx, dropWaitNotice, logf, func(elapsed time.Duration, lastErr error) string {
		return fmt.Sprintf("testdb: DROP DATABASE of %s is waiting after %s (last error: %s)", name, elapsed, errorReason(lastErr))
	}, func(ctx context.Context, updateLastErr func(error)) error {
		return retryOperation(ctx, connectRetryEvery, retryablePooledError, drop, updateLastErr)
	})
	if err != nil {
		return newDatabaseError("DROP DATABASE", name, err)
	}
	return nil
}
