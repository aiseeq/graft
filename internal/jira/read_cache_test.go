package jira

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestPrefetchDeployReadsUsesBoundedConcurrency(t *testing.T) {
	var active atomic.Int32
	var peak atomic.Int32
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := active.Add(1)
		defer active.Add(-1)
		requests.Add(1)
		for observed := peak.Load(); current > observed; observed = peak.Load() {
			if peak.CompareAndSwap(observed, current) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()

	client := New(Credentials{BaseURL: srv.URL})
	keys := []string{"KEY-1", "KEY-2", "KEY-3", "KEY-4", "KEY-5", "KEY-6"}
	if err := errors.Join(client.PrefetchDeployIssues(context.Background(), keys), client.PrefetchDeployHistories(context.Background(), keys)); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 12 {
		t.Fatalf("GET requests = %d, want 12", got)
	}
	if got := peak.Load(); got < 2 || got > 8 {
		t.Fatalf("peak concurrent GET requests = %d, want 2 through 8", got)
	}
}

func TestKeepReadsReusesGetsUntilWriteOrForget(t *testing.T) {
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			gets.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("read"))
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer srv.Close()
	client := New(Credentials{BaseURL: srv.URL})
	ctx := context.Background()
	read := func() {
		t.Helper()
		if _, err := client.do(ctx, http.MethodGet, "/rest/api/3/issue/KEY?fields=summary", nil, http.StatusOK); err != nil {
			t.Fatal(err)
		}
	}
	read()
	read()
	if gets.Load() != 2 {
		t.Fatalf("GET requests before KeepReads = %d, want 2", gets.Load())
	}
	gets.Store(0)
	client.KeepReads()
	for range 2 {
		data, err := client.do(ctx, http.MethodGet, "/rest/api/3/issue/KEY?fields=summary", nil, http.StatusOK)
		if err != nil || string(data) != "read" {
			t.Fatalf("GET = %q, %v", data, err)
		}
	}
	if gets.Load() != 1 {
		t.Fatalf("GET requests = %d, want 1", gets.Load())
	}
	if _, err := client.do(ctx, http.MethodPost, "/write", map[string]string{}, http.StatusCreated); err != nil {
		t.Fatal(err)
	}
	read()
	read()
	if gets.Load() != 2 {
		t.Fatalf("GET requests after write = %d, want 2", gets.Load())
	}
	client.ForgetReads()
	read()
	read()
	if gets.Load() != 4 {
		t.Fatalf("GET requests after ForgetReads = %d, want 4", gets.Load())
	}
}

func TestPrefetchLeavesAFailureToTheCheck(t *testing.T) {
	keys := make([]string, 40)
	for i := range keys {
		keys[i] = "KEY-" + strconv.Itoa(i)
	}
	// Each part has a server of its own: a read the prefetch gave up may reach
	// the server after the prefetch returned.
	serve := func(t *testing.T, first int) (client *Client, status, gets *atomic.Int32) {
		status, gets = new(atomic.Int32), new(atomic.Int32)
		status.Store(int32(first))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			gets.Add(1)
			w.WriteHeader(int(status.Load()))
		}))
		t.Cleanup(srv.Close)
		client = New(Credentials{BaseURL: srv.URL})
		client.KeepReads()
		return client, status, gets
	}
	t.Run("refused", func(t *testing.T) {
		client, _, gets := serve(t, http.StatusUnauthorized)
		if err := client.PrefetchDeployIssues(context.Background(), keys); err == nil {
			t.Fatal("no error from a Jira that refuses every read")
		}
		if got := gets.Load(); got > 16 {
			t.Fatalf("%d of 40 items were read from a Jira that refuses every read; want the first few", got)
		}
	})
	t.Run("missing", func(t *testing.T) {
		client, status, gets := serve(t, http.StatusNotFound)
		if err := client.PrefetchDeployIssues(context.Background(), keys); err != nil {
			t.Fatalf("an item Jira does not have ended the reads: %v", err)
		}
		if got := gets.Load(); got != 40 {
			t.Fatalf("%d of 40 items were read", got)
		}
		// The failure is not kept: the check reads the item again.
		status.Store(http.StatusOK)
		if _, err := client.do(context.Background(), http.MethodGet, issuePath("KEY-1", false), nil, http.StatusOK); err != nil {
			t.Fatalf("the check got the failure of the prefetch: %v", err)
		}
	})
}
