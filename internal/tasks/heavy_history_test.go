package tasks

import (
	"io"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestTaskHistoryUsesCompletedLocalUninterruptedRuns(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := t.TempDir()
	runner := &Runner{Root: root, Stats: stats.NewRecorder(io.Discard)}
	when := time.Now()
	for _, rec := range []stats.Record{
		{Kind: stats.KindTask, Task: "build", Time: when, Run: "local"},
		{Kind: stats.KindTask, Task: "build", Time: when.Add(time.Second), Run: "interrupted", Interrupted: true},
		{Kind: stats.KindTask, Task: "build", Time: when.Add(2 * time.Second), Run: "remote", Host: "remote_heavy"},
	} {
		runner.write(rec, stats.Usage{Wall: 4 * time.Second, Wait: time.Second, User: 2 * time.Second, Sys: time.Second}, "build")
	}
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := stats.LoadHeavyHistory(path, "task", root+"\x00build", time.Now())
	if err != nil || len(rows) != 1 {
		t.Fatalf("task history = %+v, %v", rows, err)
	}
	if rows[0].OwnS != 3 || rows[0].CPUS != 3 {
		t.Errorf("sample = %+v, want own 3s and CPU 3s", rows[0])
	}
}
