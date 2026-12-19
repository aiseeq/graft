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
		{"no runs with awaits", 0, 0, "awaits host-b: suite in projectA takes 1200.0s by p90 own time; no runs with awaits yet; runs without the queue\n"},
		{"light here", 2, 2, "awaits host-b: suite in projectA takes 1200.0s by p90 own time; its last run took 2.0s CPU on this machine (2 runs with awaits); runs without the queue\n"},
		{"heavy here", 1, 11, "awaits host-b: suite in projectA takes 1200.0s by p90 own time; its last run took 11.0s CPU on this machine (1 runs with awaits); refused without --heavy\n"},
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
			if err := stats.AppendHeavySample(path, "task", repo+"\x00suite", stats.HeavySample{Time: time.Now(), OwnS: 1200, CPUS: 2}); err != nil {
				t.Fatal(err)
			}
			for range tc.runs {
				if err := stats.AppendHeavySample(path, "task", repo+"\x00suite", stats.HeavySample{Time: time.Now(), OwnS: 1200, CPUS: tc.cpu, Awaits: true}); err != nil {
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

// A heavy dep that cannot be skipped needs heavy: true in place of awaits: the
// two together are a config error. Other tasks keep their advice.
func TestHeavyDepAdviceOfAwaitingTask(t *testing.T) {
	for field, want := range map[string]string{
		"awaits: host-b\n    tests: go": "tasks suite use tests: go without heavy: true; add heavy: true in place of awaits to wait for the machine and get the Go test environment\n",
		"awaits: host-b":                "tasks suite always run a heavy dependency that cannot be skipped; add heavy: true to the task in place of awaits\n",
		"desc: waits":                   "tasks suite always run a heavy dependency that cannot be skipped; add heavy: true to the task\n",
	} {
		cfg, err := config.Parse([]byte("schema: 1\nversion: {mode: none}\ntasks:\n  build:\n    heavy: true\n    run: [[true]]\n  suite:\n    " + field + "\n    deps: [build]\n    run: ['ssh host-b make']\n"))
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := (&App{Stdout: &out}).ProjectHelp(cfg); err != nil || !strings.Contains(out.String(), want) {
			t.Fatalf("%s: help = %q, %v\nwant %q", field, out.String(), err, want)
		}
	}
}
