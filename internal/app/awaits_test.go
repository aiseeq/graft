package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// graft stats names a task that awaits another machine, with its whole time
// and its CPU here, and says what its next run does.
func TestStatsShowsAwaitingTasks(t *testing.T) {
	for _, tc := range []struct {
		name string
		runs int
		cpu  float64
		want string
	}{
		{"light here", 2, 2, "awaits host-b: suite in projectA takes 1200.0s by p90 own time, 2.0s CPU on this machine (2 runs); runs without the queue\n"},
		{"heavy here", 1, 11, "awaits host-b: suite in projectA takes 1200.0s by p90 own time, 11.0s CPU on this machine (1 runs); refused without --heavy\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			project := filepath.Join(t.TempDir(), "projectA")
			if err := os.MkdirAll(project, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(project, ".graft.yaml"), []byte("schema: 1\nversion: {mode: none}\ntasks:\n  suite:\n    awaits: host-b\n    run: ['ssh host-b make']\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			repo, path := filepath.Join(project, ".git"), filepath.Join(t.TempDir(), "stats.jsonl")
			for range tc.runs {
				if err := stats.AppendHeavySample(path, "task", repo+"\x00suite", stats.HeavySample{Time: time.Now(), OwnS: 1200, CPUS: tc.cpu}); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			recs := []stats.Record{{Kind: stats.KindTask, Project: project, Repo: repo, Task: "suite"}}
			if err := (&App{Stdout: &out}).heavyMismatchLines(recs, path, stats.Filter{}); err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimPrefix(out.String(), "graft: "); got != tc.want {
				t.Fatalf("stats lines = %q\nwant %q", out.String(), tc.want)
			}
		})
	}
}

// The heavy dep of an awaiting task queues for itself: help does not ask to
// mark the task heavy.
func TestUsageLeavesAwaitingTaskWithHeavyDep(t *testing.T) {
	cfg := &config.Config{Tasks: map[string]*config.Task{
		"unit":  {Heavy: true},
		"suite": {Awaits: "host-b", Deps: []string{"unit"}},
		"check": {Deps: []string{"unit"}},
	}}
	if got := strings.Join(tasksWithUnskippableHeavyDep(cfg), ","); got != "check" {
		t.Fatalf("tasks to mark heavy = %s, want check", got)
	}
}
