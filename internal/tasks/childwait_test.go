package tasks

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestDeployWaitIsOneBoundedSpanForParent(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "child-waits.jsonl")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(childWaitEnv, path)
	release, err := deploystate.Register("/src/projectA", "prod")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})

	const hold = 650 * time.Millisecond
	released := make(chan error, 1)
	time.AfterFunc(hold, func() { released <- release() })
	var child stats.Usage
	var intervalCount int
	replacing, err := deploystate.WaitForOthers(context.Background(), 2*time.Second, io.Discard, "/bin/tool", func(start, end time.Time) {
		intervalCount++
		child.WaitSpans = append(child.WaitSpans, stats.NewWaitSpan(start, end, "deploy"))
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := replacing(); err != nil {
		t.Fatal(err)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if intervalCount != 1 || len(child.WaitSpans) != 1 {
		t.Fatalf("child reported %d intervals: %+v", intervalCount, child.WaitSpans)
	}
	child.Wait = child.WaitSpans[0].End.Sub(child.WaitSpans[0].Start)
	reportChildWait(child, io.Discard)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) >= 8<<20 || len(data) > 1024 || strings.Count(string(data), "\n") != 1 {
		t.Fatalf("nested wait record is not one bounded line (%d bytes): %q", len(data), data)
	}
	var parent stats.Usage
	(&childWaits{path: path}).addTo(&parent, io.Discard)
	if len(parent.WaitSpans) != 1 || parent.WaitWhy["deploy"] < hold-50*time.Millisecond {
		t.Errorf("parent did not receive the complete deploy wait: %+v", parent)
	}
}
