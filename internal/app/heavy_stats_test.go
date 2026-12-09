package app

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

func writeHeavyStatsConfig(t *testing.T, project string) {
	t.Helper()
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	data := "schema: 1\nversion: {mode: none}\ntasks:\n  build:\n    run: [{sh: 'true'}]\n  test:\n    heavy: true\n    run: [{sh: 'true'}]\n"
	if err := os.WriteFile(filepath.Join(project, ".graft.yaml"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendTaskHistory(t *testing.T, path, repo, task string, values []float64) {
	t.Helper()
	now := time.Now()
	for i, seconds := range values {
		if err := stats.AppendHeavySample(path, "task", repo+"\x00"+task, stats.HeavySample{Time: now.Add(-time.Duration(len(values)-i) * time.Minute), OwnS: seconds, CPUS: seconds / 2}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHeavyMismatchReportUsesRunCountP90RecentAndMarkedThreshold(t *testing.T) {
	project := t.TempDir()
	writeHeavyStatsConfig(t, project)
	repo := filepath.Join(project, ".git")
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	appendTaskHistory(t, statsPath, repo, "build", []float64{20, 21, 19, 22, 25})
	appendTaskHistory(t, statsPath, repo, "test", []float64{2, 3, 2, 3, 2})
	var out bytes.Buffer
	a := &App{Stdout: &out}
	recs := []stats.Record{{Kind: stats.KindTask, Project: project, Repo: repo, Task: "build"}, {Kind: stats.KindTask, Project: project, Repo: repo, Task: "test"}}
	if err := a.heavyMismatchLines(recs, statsPath, stats.Filter{}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "unmarked over 10s: build") || !strings.Contains(got, "marked under 8s: test") {
		t.Fatalf("mismatch output = %q", got)
	}
	if strings.Contains(got, "e+") {
		t.Fatalf("numeric output uses exponent: %q", got)
	}
}

func TestHeavyMismatchNeedsFiveRunsAndCountsThreeOfLastFive(t *testing.T) {
	project := t.TempDir()
	writeHeavyStatsConfig(t, project)
	repo := filepath.Join(project, ".git")
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	appendTaskHistory(t, statsPath, repo, "build", []float64{20, 20, 20, 20})
	var out bytes.Buffer
	a := &App{Stdout: &out}
	rec := stats.Record{Kind: stats.KindTask, Project: project, Repo: repo, Task: "build"}
	if err := a.heavyMismatchLines([]stats.Record{rec}, statsPath, stats.Filter{}); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("four runs emitted a mismatch: %q", out.String())
	}
	statsPath = filepath.Join(t.TempDir(), "stats.jsonl")
	values := make([]float64, 30)
	for i := range values {
		values[i] = 2
	}
	values[25], values[27], values[29] = 12, 13, 14
	appendTaskHistory(t, statsPath, repo, "build", values)
	out.Reset()
	if err := a.heavyMismatchLines([]stats.Record{rec}, statsPath, stats.Filter{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "unmarked over 10s: build") {
		t.Fatalf("3 of the latest 5 over the limit were not reported: %q", out.String())
	}
}

func TestHeavyMismatchSkipsBrokenConfigAndPseudoTasks(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "projectA")
	if err := os.MkdirAll(missing, 0o700); err != nil {
		t.Fatal(err)
	}
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	var out bytes.Buffer
	a := &App{Stdout: &out}
	recs := []stats.Record{
		{Kind: stats.KindTask, Project: missing, Task: "exec"},
		{Kind: stats.KindTask, Project: missing, Task: "gate"},
	}
	if err := a.heavyMismatchLines(recs, statsPath, stats.Filter{}); err != nil {
		t.Fatalf("broken project config changed stats result: %v", err)
	}
	if got := strings.Count(out.String(), "heavy mismatch lines skipped"); got != 1 {
		t.Fatalf("config explanation count = %d, output %q", got, out.String())
	}
	if strings.Contains(out.String(), "heavy: true") {
		t.Fatalf("pseudo-task got a heavy recommendation: %q", out.String())
	}
}

func TestTaskHistoryKeyUsesRepositoryAcrossWorktrees(t *testing.T) {
	projectA, projectB := filepath.Join(t.TempDir(), "worktreeA"), filepath.Join(t.TempDir(), "worktreeB")
	writeHeavyStatsConfig(t, projectA)
	writeHeavyStatsConfig(t, projectB)
	repo := filepath.Join(t.TempDir(), "repoA.git")
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	appendTaskHistory(t, path, repo, "build", []float64{20, 20, 20, 20, 20})
	var out bytes.Buffer
	recs := []stats.Record{{Kind: stats.KindTask, Project: projectB, Repo: repo, Task: "build"}, {Kind: stats.KindTask, Project: projectA, Repo: repo, Task: "build"}}
	if err := (&App{Stdout: &out}).heavyMismatchLines(recs, path, stats.Filter{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(out.String(), "unmarked over 10s: build"); got != 1 {
		t.Fatalf("repo history was not shared/deduplicated: %q", out.String())
	}
	if strings.Contains(out.String(), fmt.Sprintf("%s/build", projectA)) {
		t.Fatalf("unexpected worktree key leaked into output: %q", out.String())
	}
}
