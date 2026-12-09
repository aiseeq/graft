package tasks

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestTaskHistoryUsesCompletedLocalUninterruptedRuns(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := t.TempDir()
	common := filepath.Join(t.TempDir(), "repoA.git")
	runner := &Runner{Root: root, Repo: &gitx.Repo{CommonDir: common}, Stats: stats.NewRecorder(io.Discard)}
	when := time.Now()
	for _, rec := range []stats.Record{
		{Kind: stats.KindTask, Task: "build", Time: when, Run: "local", Repo: common},
		{Kind: stats.KindTask, Task: "build", Time: when.Add(time.Second), Run: "interrupted", Interrupted: true},
		{Kind: stats.KindTask, Task: "build", Time: when.Add(2 * time.Second), Run: "remote", Host: "remote_heavy", Repo: common},
	} {
		runner.write(rec, stats.Usage{Wall: 4 * time.Second, Wait: time.Second, User: 2 * time.Second, Sys: time.Second}, "build")
	}
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := stats.LoadHeavyHistory(path, "task", common+"\x00build", time.Now())
	if err != nil || len(rows) != 2 {
		t.Fatalf("task history = %+v, %v", rows, err)
	}
	if rows[0].OwnS != 3 || rows[0].CPUS != 3 || rows[0].Host {
		t.Errorf("sample = %+v, want own 3s and CPU 3s on this machine", rows[0])
	}
	if rows[1].OwnS != 3 || rows[1].CPUS != 0 || !rows[1].Host {
		t.Errorf("host sample = %+v, want own 3s and CPU 0s marked as a host run", rows[1])
	}
}

// The exec and gate pseudo-tasks keep no history: a project cannot mark them,
// and their files would be the largest ones.
func TestTaskHistorySkipsExecAndGatePseudoTasks(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	common := filepath.Join(t.TempDir(), "repoA.git")
	runner := &Runner{Root: t.TempDir(), Repo: &gitx.Repo{CommonDir: common}, Stats: stats.NewRecorder(io.Discard)}
	for _, task := range []string{ExecTask, stats.GateTask, "build"} {
		runner.write(stats.Record{Kind: stats.KindTask, Task: task, Time: time.Now(), Repo: common}, stats.Usage{Wall: time.Second}, task)
	}
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	for task, want := range map[string]int{ExecTask: 0, stats.GateTask: 0, "build": 1} {
		rows, err := stats.LoadHeavyHistory(path, "task", common+"\x00"+task, time.Now().Add(time.Minute))
		if err != nil || len(rows) != want {
			t.Errorf("%s history = %+v, %v; want %d rows", task, rows, err, want)
		}
	}
}
