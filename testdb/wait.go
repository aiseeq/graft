package testdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

var (
	connectWaitNotice  = 10 * time.Second
	connectRetryEvery  = 100 * time.Millisecond
	resetWaitNotice    = time.Minute
	sessionsWaitNotice = 10 * time.Second
	dropWaitNotice     = 30 * time.Second
)

var (
	dsnPassword     = regexp.MustCompile(`(?i)(password\s*=\s*)(?:"[^"]*"|'[^']*'|[^\s&]*)`)
	urlUserPassword = regexp.MustCompile(`(?i)(://[^/?#]*:)[^@/?#]*(@)`)
	keywordDatabase = regexp.MustCompile(`(?i)(?:^|\s)dbname\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s]+))`)
)

// redactDSN removes passwords from URL and libpq keyword DSNs, and from
// errors/messages that may contain either form.
func redactDSN(s string) string {
	s = urlUserPassword.ReplaceAllString(s, `${1}[REDACTED]${2}`)
	if u, err := url.Parse(s); err == nil && u.User != nil {
		if _, ok := u.User.Password(); ok {
			u.User = url.UserPassword(u.User.Username(), "[REDACTED]")
			s = u.String()
		}
	}
	return dsnPassword.ReplaceAllString(s, `${1}[REDACTED]`)
}

func dsnDatabaseName(u *url.URL, dsn string) string {
	if u.Scheme != "" {
		return strings.TrimPrefix(u.Path, "/")
	}
	match := keywordDatabase.FindStringSubmatch(dsn)
	for _, value := range match[1:] {
		if value != "" {
			return value
		}
	}
	return ""
}

type redactedError struct {
	cause   error
	message string
}

func (e redactedError) Error() string { return e.message }
func (e redactedError) Unwrap() error { return e.cause }

func safeError(err error) error {
	if err == nil {
		return nil
	}
	return redactedError{cause: err, message: redactDSN(err.Error())}
}

func parseDSN(dsn string) (*url.URL, error) {
	u, err := url.Parse(dsn)
	if err == nil {
		return u, nil
	}
	// url.Error includes the complete raw input in Error(). Keep only its
	// generic parse reason and a redacted copy of the input.
	var ue *url.Error
	if errors.As(err, &ue) {
		return nil, fmt.Errorf("parse database DSN %q: %w", redactDSN(dsn), ue.Err)
	}
	return nil, fmt.Errorf("parse database DSN %q: invalid URL", redactDSN(dsn))
}

func retryAdmin(ctx context.Context, action string, operation func(context.Context) error) error {
	return waitWithNotice(ctx, connectWaitNotice, connectLogf, func(elapsed time.Duration, lastErr error) string {
		return fmt.Sprintf("testdb: waiting to %s in the postgres database after %s (last error: %v)", action, elapsed, safeError(lastErr))
	}, func(ctx context.Context, updateLastErr func(error)) error {
		return safeError(retryOperation(ctx, connectRetryEvery, func(ctx context.Context) error {
			return safeError(operation(ctx))
		}, updateLastErr))
	})
}

func adminExec(ctx context.Context, db *sql.DB, query string, args ...any) error {
	return retryAdmin(ctx, "run an admin query", func(ctx context.Context) error {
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

func adminScan(ctx context.Context, db *sql.DB, query string, args []any, dest ...any) error {
	return retryAdmin(ctx, "read an admin query", func(ctx context.Context) error {
		return adminScanCall(ctx, db, query, args, dest...)
	})
}

// waitWithNotice lets an operation run until it answers or its context ends.
// The old duration is only the cadence for reporting that it is still waiting.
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
	done := make(chan error, 1)
	go func() { done <- operation(ctx, updateLastErr) }()
	go func() {
		defer close(loggerDone)
		defer func() {
			if panicValue := recover(); panicValue != nil {
				fmt.Fprintf(os.Stderr, "testdb: wait notice logger panic: %v\n", panicValue)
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
				logf("%s; still waiting", message(time.Since(started).Round(time.Millisecond), err))
				timer.Reset(every)
			}
		}
	}()
	select {
	case err := <-done:
		close(stop)
		<-loggerDone
		return err
	case <-ctx.Done():
		close(stop)
		<-loggerDone
		return ctx.Err()
	}
}

func pingUntilReady(ctx context.Context, reportEvery, retryEvery time.Duration, address, databaseName string, logf func(string, ...any), ping func(context.Context) error) error {
	database := "database"
	if databaseName != "" {
		database = fmt.Sprintf("database %s", databaseName)
	}
	return waitWithNotice(ctx, reportEvery, logf, func(elapsed time.Duration, lastErr error) string {
		return fmt.Sprintf("testdb: no ping response from %s at %s for %s (last error: %v)", database, address, elapsed, safeError(lastErr))
	}, func(ctx context.Context, updateLastErr func(error)) error {
		for {
			err := ping(ctx)
			if err == nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !retryablePingError(err) {
				return err
			}
			updateLastErr(err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryEvery):
			}
		}
	})
}

func retryablePingError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "57P03" || strings.HasPrefix(pgErr.Code, "53")
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && (dnsErr.IsTemporary || dnsErr.IsTimeout) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, pgconn.ErrConnClosed) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
		return true
	}
	return pgconn.SafeToRetry(err)
}

func retryOperation(ctx context.Context, retryEvery time.Duration, operation func(context.Context) error, updateLastErr func(error)) error {
	for {
		err := operation(ctx)
		if err == nil || ctx.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if !retryablePingError(err) {
			return err
		}
		updateLastErr(err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryEvery):
		}
	}
}

func resetWithNotice(ctx context.Context, name string, logf func(string, ...any), reset func(context.Context) error) error {
	return waitWithNotice(ctx, resetWaitNotice, logf, func(elapsed time.Duration, lastErr error) string {
		return fmt.Sprintf("testdb: reset of %s is waiting for sessions or locks after %s (last error: %v)", name, elapsed, safeError(lastErr))
	}, func(ctx context.Context, updateLastErr func(error)) error {
		return retryOperation(ctx, connectRetryEvery, reset, updateLastErr)
	})
}

func dropWithNotice(ctx context.Context, name string, logf func(string, ...any), drop func(context.Context) error) error {
	return waitWithNotice(ctx, dropWaitNotice, logf, func(elapsed time.Duration, lastErr error) string {
		return fmt.Sprintf("testdb: DROP DATABASE of %s is waiting after %s (last error: %v)", name, elapsed, safeError(lastErr))
	}, func(ctx context.Context, updateLastErr func(error)) error {
		return retryOperation(ctx, connectRetryEvery, drop, updateLastErr)
	})
}
