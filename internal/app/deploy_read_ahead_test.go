package app

import (
	"context"
	"sync/atomic"
	"testing"
)

func TestDeployReadAheadValueCanBeReadMoreThanOnce(t *testing.T) {
	var reads atomic.Int32
	read := startDeployRead(func() (string, error) {
		reads.Add(1)
		return "ready", nil
	})

	for range 2 {
		value, err := read.getOr(nil)
		if err != nil || value != "ready" {
			t.Fatalf("read.getOr() = %q, %v; want ready, nil", value, err)
		}
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("read ran %d times; want once", got)
	}
}

func TestCloseDeployReadAheadCancelsPendingRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	read := startDeployRead(func() (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	run := &deployRun{readAhead: deployReadAhead{cancel: cancel, deployedVersion: read}}
	run.closeReadAhead()
	if _, err := read.getOr(nil); err == nil {
		t.Fatal("read.getOr() error = nil; want canceled read")
	}
}
