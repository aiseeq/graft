package jira

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func shortRetries(t *testing.T, budget time.Duration) {
	t.Helper()
	oldBudget, oldPause, oldMax := readRetryBudget, readRetryPause, readRetryPauseMax
	readRetryBudget, readRetryPause, readRetryPauseMax = budget, time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { readRetryBudget, readRetryPause, readRetryPauseMax = oldBudget, oldPause, oldMax })
}

func TestReadRetriesPassingFailures(t *testing.T) {
	shortRetries(t, 5*time.Second)
	for _, code := range []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Every second read fails, as in the EU outage of 10.12.
			if calls.Add(1)%2 == 1 {
				w.WriteHeader(code)
				return
			}
			_, _ = w.Write([]byte(`{"accountId":"acc-1"}`))
		}))
		c := New(Credentials{BaseURL: srv.URL})
		for range 30 {
			if id, err := c.Myself(context.Background()); err != nil || id != "acc-1" {
				t.Fatalf("http %d on every second read: %q, %v", code, id, err)
			}
		}
		if got := calls.Load(); got != 60 {
			t.Errorf("http %d: %d requests, want 60", code, got)
		}
		srv.Close()
	}
}

func TestReadGivesUpWithTheSameError(t *testing.T) {
	shortRetries(t, 50*time.Millisecond)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("down"))
	}))
	defer srv.Close()
	_, err := New(Credentials{BaseURL: srv.URL}).Myself(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable || !strings.Contains(err.Error(), "GET /rest/api/3/myself: http 503: down") {
		t.Fatalf("error after the budget = %v", err)
	}
	if calls.Load() < 2 {
		t.Errorf("%d requests, want retries", calls.Load())
	}
}

func TestReadDoesNotRetryOtherFailures(t *testing.T) {
	shortRetries(t, 5*time.Second)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	if _, err := New(Credentials{BaseURL: srv.URL}).Myself(context.Background()); err == nil {
		t.Fatal("404 passed")
	}
	if calls.Load() != 1 {
		t.Errorf("404 sent %d times, want 1", calls.Load())
	}
}

func TestWriteIsSentOnceOn503(t *testing.T) {
	shortRetries(t, 5*time.Second)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	if err := New(Credentials{BaseURL: srv.URL}).Comment(context.Background(), "PROJ-123", "text"); err == nil {
		t.Fatal("comment passed on 503")
	}
	if calls.Load() != 1 {
		t.Errorf("POST sent %d times on 503, want 1", calls.Load())
	}
}

func TestReadHonoursRetryAfter(t *testing.T) {
	shortRetries(t, 5*time.Second)
	var calls atomic.Int32
	var first time.Time
	var gap time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			first = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		gap = time.Since(first)
		_, _ = w.Write([]byte(`{"accountId":"acc-1"}`))
	}))
	defer srv.Close()
	if _, err := New(Credentials{BaseURL: srv.URL}).Myself(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gap < 900*time.Millisecond {
		t.Errorf("retried after %s, Retry-After asked 1s", gap)
	}
}

func TestReadStopsWhenTheContextEnds(t *testing.T) {
	shortRetries(t, time.Minute)
	readRetryPause, readRetryPauseMax = 10*time.Second, 10*time.Second
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if _, err := New(Credentials{BaseURL: srv.URL}).Myself(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("the retry pause outlived the context")
	}
}

func TestReadRetriesABrokenConnection(t *testing.T) {
	shortRetries(t, 5*time.Second)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		_, _ = w.Write([]byte(`{"accountId":"acc-1"}`))
	}))
	defer srv.Close()
	if id, err := New(Credentials{BaseURL: srv.URL}).Myself(context.Background()); err != nil || id != "acc-1" {
		t.Fatalf("read after a dropped connection: %q, %v", id, err)
	}
	if calls.Load() != 2 {
		t.Errorf("%d requests, want 2", calls.Load())
	}
}

func TestReadReturnsJiraAnswerBeforeTheCallerDeadline(t *testing.T) {
	shortRetries(t, time.Minute)
	readRetryPause, readRetryPauseMax = 400*time.Millisecond, 400*time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := New(Credentials{BaseURL: srv.URL}).Myself(ctx)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("err = %v, ctx = %v; want Jira's 503 before the caller deadline", err, ctx.Err())
	}
}

func TestReadEndsWithinTheBudgetAndKeepsJiraAnswer(t *testing.T) {
	shortRetries(t, 300*time.Millisecond)
	var calls atomic.Int32
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		// The retry hangs past the budget.
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	start := time.Now()
	_, err := New(Credentials{BaseURL: srv.URL}).Myself(context.Background())
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("read took %s, budget 300ms", elapsed)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("err = %v; want Jira's 503 kept", err)
	}
}

func TestReadKeepsJiraAnswerAcrossABrokenConnection(t *testing.T) {
	shortRetries(t, 400*time.Millisecond)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			// A fresh connection next: net/http itself repeats a GET that
			// breaks on a reused one, and the loop would not see the break.
			w.Header().Set("Connection", "close")
			http.Error(w, "busy", http.StatusServiceUnavailable)
		case 2:
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		default:
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	_, err := New(Credentials{BaseURL: srv.URL}).Myself(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("err = %v; want Jira's 503 kept past the broken connection", err)
	}
}
