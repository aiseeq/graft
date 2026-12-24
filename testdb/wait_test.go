package testdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/graft/v2/internal/testnotice"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestConnectPingKeepsRetryingPastNoticeInterval(t *testing.T) {
	var output bytes.Buffer
	oldNotice := connectWaitNotice
	connectWaitNotice = 20 * time.Millisecond
	t.Cleanup(func() { connectWaitNotice = oldNotice })
	var attempts atomic.Int32
	started := time.Now()
	err := pingUntilReady(context.Background(), connectWaitNotice, time.Millisecond, "localhost:5432", "", func(format string, args ...any) {
		output.WriteString(fmt.Sprintf(format, args...) + "\n")
	}, func(context.Context) error {
		attempts.Add(1)
		if time.Since(started) < 35*time.Millisecond {
			return fmt.Errorf("dial postgres: %w", syscall.ECONNREFUSED)
		}
		return nil
	})
	if err != nil || attempts.Load() < 2 {
		t.Fatalf("ping ended after %d attempts: %v", attempts.Load(), err)
	}
	if !strings.Contains(output.String(), "no ping response from database at localhost:5432 for ") || !strings.Contains(output.String(), "last error: connection refused") {
		t.Fatalf("missing long wait notice: %q", output.String())
	}
}

func TestPingRetriesTransientErrorsAndReturnsFatalErrors(t *testing.T) {
	t.Run("starting up is retried", func(t *testing.T) {
		var attempts atomic.Int32
		err := pingUntilReady(context.Background(), time.Hour, time.Millisecond, "localhost:5432", "", func(string, ...any) {}, func(context.Context) error {
			if attempts.Add(1) == 1 {
				return &pgconn.PgError{Code: "57P03", Message: "database is starting up"}
			}
			return nil
		})
		if err != nil || attempts.Load() != 2 {
			t.Fatalf("ping attempts=%d, err=%v; want retry then success", attempts.Load(), err)
		}
	})

	for _, code := range []string{"53300", "53000", "53100"} {
		t.Run("SQLSTATE "+code+" is retried", func(t *testing.T) {
			var attempts atomic.Int32
			err := pingUntilReady(context.Background(), time.Hour, time.Millisecond, "localhost:5432", "", func(string, ...any) {}, func(context.Context) error {
				if attempts.Add(1) == 1 {
					return &pgconn.PgError{Code: code, Message: "temporary resource shortage"}
				}
				return nil
			})
			if err != nil || attempts.Load() != 2 {
				t.Fatalf("ping attempts=%d, err=%v; want retry then success", attempts.Load(), err)
			}
		})
	}

	for _, dnsErr := range []*net.DNSError{{Err: "temporary DNS failure", Name: "db.example", IsTemporary: true}, {Err: "DNS timeout", Name: "db.example", IsTimeout: true}} {
		t.Run(dnsErr.Err+" is retried", func(t *testing.T) {
			var attempts atomic.Int32
			err := pingUntilReady(context.Background(), time.Hour, time.Millisecond, "localhost:5432", "", func(string, ...any) {}, func(context.Context) error {
				if attempts.Add(1) == 1 {
					return dnsErr
				}
				return nil
			})
			if err != nil || attempts.Load() != 2 {
				t.Fatalf("ping attempts=%d, err=%v; want retry then success", attempts.Load(), err)
			}
		})
	}

	for _, code := range []string{"28P01", "3D000"} {
		t.Run("SQLSTATE "+code+" fails immediately", func(t *testing.T) {
			want := &pgconn.PgError{Code: code, Message: "permanent ping failure"}
			var attempts atomic.Int32
			err := pingUntilReady(context.Background(), time.Hour, time.Millisecond, "localhost:5432", "", func(string, ...any) {}, func(context.Context) error {
				attempts.Add(1)
				return want
			})
			if err != want || attempts.Load() != 1 {
				t.Fatalf("ping attempts=%d, err=%v; want original error after one attempt", attempts.Load(), err)
			}
		})
	}
}

func TestErrorReasonDoesNotExposeUnknownErrorText(t *testing.T) {
	secret := "PROJ&zq9" + "secret"
	reason := errorReason(errors.New("driver detail: password=" + secret))
	if reason != "database operation failed" || strings.Contains(reason, secret) {
		t.Fatalf("unknown error reason %q exposes driver text", reason)
	}
}

// The bubble's clock passes the notice interval of the real wait at once.
func TestSessionsKeepWaitingPastNoticeInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		var polls atomic.Int32
		started := time.Now()
		err := waitForSessions(t.Context(), "projectA", sessionsWaitNotice, func(format string, args ...any) {
			output.WriteString(fmt.Sprintf(format, args...) + "\n")
		}, func(context.Context) (int, error) {
			polls.Add(1)
			if time.Since(started) < sessionsWaitNotice+100*time.Millisecond {
				return 1, nil
			}
			return 0, nil
		})
		if err != nil || polls.Load() < 100 {
			t.Fatalf("session wait ended after %d polls: %v", polls.Load(), err)
		}
		if !strings.Contains(output.String(), "sessions of projectA remain after ") {
			t.Fatalf("missing long wait notice: %q", output.String())
		}
	})
}

func TestResetKeepsWaitingPastNoticeInterval(t *testing.T) {
	oldNotice := resetWaitNotice
	resetWaitNotice = 10 * time.Millisecond
	t.Cleanup(func() { resetWaitNotice = oldNotice })
	assertOperationWaitsPastNotice(t, "reset", resetWaitNotice)
}

func TestDropKeepsWaitingPastNoticeInterval(t *testing.T) {
	oldNotice := dropWaitNotice
	dropWaitNotice = 10 * time.Millisecond
	t.Cleanup(func() { dropWaitNotice = oldNotice })
	assertOperationWaitsPastNotice(t, "DROP DATABASE", dropWaitNotice)
}

func TestDropWaitRetriesTransientFailure(t *testing.T) {
	var attempts int
	err := dropWithNotice(context.Background(), "projectA", func(string, ...any) {}, func(context.Context) error {
		attempts++
		if attempts == 1 {
			return syscall.ECONNREFUSED
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("DROP attempts=%d, err=%v; want retry then success", attempts, err)
	}
}

func TestResetRetriesTransientFailure(t *testing.T) {
	var attempts int
	err := resetWithNotice(context.Background(), "projectA", func(string, ...any) {}, func(context.Context) error {
		attempts++
		if attempts == 1 {
			return &pgconn.PgError{Code: "53300", Message: "too many connections"}
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("reset attempts=%d, err=%v; want retry then success", attempts, err)
	}
}

func TestResetStopsAfterUnusableSession(t *testing.T) {
	for _, failure := range []error{pgconn.ErrConnClosed, syscall.EPIPE, &pgconn.PgError{Severity: "FATAL", Code: "53300"}} {
		var attempts int
		err := resetWithNotice(t.Context(), "projectA_test_copy", t.Logf, func(context.Context) error {
			attempts++
			if attempts == 1 {
				return failure
			}
			return nil
		})
		if attempts != 1 || !errors.Is(err, failure) || !strings.Contains(err.Error(), "projectA_test_copy") {
			t.Errorf("reset with %v returned %v after %d attempts", failure, err, attempts)
		}
	}
}

func TestWaitCanBeCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- waitWithNotice(ctx, time.Hour, func(string, ...any) {}, func(time.Duration, error) string { return "waiting" }, func(ctx context.Context, _ func(error)) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wait returned %v after cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("wait did not stop after cancellation")
	}
}

func TestWaitNoticeIncludesSharedMarker(t *testing.T) {
	var output string
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		done <- waitWithNotice(ctx, time.Millisecond, func(format string, args ...any) {
			output = fmt.Sprintf(format, args...)
			cancel()
		}, func(time.Duration, error) string { return "waiting" }, func(ctx context.Context, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wait returned %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		cancel()
		t.Fatal("wait notice did not arrive")
	}
	if !strings.Contains(output, testnotice.Marker) {
		t.Fatalf("wait notice %q lacks marker %q", output, testnotice.Marker)
	}
}

func TestPingCanBeCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- pingUntilReady(ctx, time.Hour, time.Millisecond, "localhost:5432", "", func(string, ...any) {}, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ping returned %v after cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ping did not stop after cancellation")
	}
}

func assertOperationWaitsPastNotice(t *testing.T, operation string, notice time.Duration) {
	t.Helper()
	var output bytes.Buffer
	done := false
	var err error
	logf := func(format string, args ...any) {
		output.WriteString(fmt.Sprintf(format, args...) + "\n")
	}
	work := func(context.Context, func(error)) error {
		time.Sleep(3 * notice)
		done = true
		return nil
	}
	if operation == "reset" {
		err = resetWithNotice(context.Background(), "projectA", logf, func(ctx context.Context) error { return work(ctx, func(error) {}) })
	} else {
		err = dropWithNotice(context.Background(), "projectA", logf, func(ctx context.Context) error { return work(ctx, func(error) {}) })
	}
	if err != nil || !done {
		t.Fatalf("%s did not finish: done=%v, err=%v", operation, done, err)
	}
	wantOperation := "reset of projectA"
	if operation == "DROP DATABASE" {
		wantOperation = "DROP DATABASE of projectA"
	}
	if !strings.Contains(output.String(), wantOperation) || !strings.Contains(output.String(), "is waiting") {
		t.Fatalf("missing notice for %s: %q", operation, output.String())
	}
	if operation == "reset" && !strings.Contains(output.String(), "sessions or locks") {
		t.Fatalf("reset notice does not say what it waits for: %q", output.String())
	}
	fields := strings.Fields(strings.SplitN(output.String(), "after ", 2)[1])
	if len(fields) == 0 {
		t.Fatalf("notice does not include elapsed time for %s: %q", operation, output.String())
	}
	elapsed, err := time.ParseDuration(strings.TrimSuffix(fields[0], ";"))
	if err != nil || elapsed <= 0 {
		t.Fatalf("notice does not include elapsed time for %s: %q", operation, output.String())
	}
}
