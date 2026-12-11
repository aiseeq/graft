package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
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

func heavyStatsGit(t *testing.T, root string) string {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "README")
	run("commit", "-q", "-m", "initial")
	return filepath.Join(root, ".git")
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

func TestHeavyMismatchUsesAdmissionWindowWhenStatsWindowIsEmpty(t *testing.T) {
	project := t.TempDir()
	repo := heavyStatsGit(t, project)
	writeHeavyStatsConfig(t, project)
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now()
	journalRow, err := json.Marshal(stats.Record{Time: now.Add(-8 * 24 * time.Hour), Kind: stats.KindTask, Project: project, Repo: repo, Task: "build", Top: "build"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statsPath, append(journalRow, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if err := stats.AppendHeavySample(statsPath, "task", repo+"\x00build", stats.HeavySample{Time: now.Add(-8 * 24 * time.Hour), OwnS: 12}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := (&App{Stdout: &out}).renderStatsTaskRows(nil, statsPath, stats.Filter{Project: project}, StatsOptions{}, "TASK", nil, stats.Saved{}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "unmarked over 10s: build") || !strings.Contains(got, "refused without --heavy") {
		t.Fatalf("empty selected stats window hid the admission mismatch: %q", got)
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

func TestHeavyMismatchSkipsPseudoTasksSilently(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "projectA")
	if err := os.MkdirAll(missing, 0o700); err != nil {
		t.Fatal(err)
	}
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	for _, task := range []string{"exec", "gate"} {
		appendTaskHistory(t, statsPath, missing, task, []float64{20, 20, 20, 20, 20})
	}
	var out bytes.Buffer
	a := &App{Stdout: &out}
	recs := []stats.Record{
		{Kind: stats.KindTask, Project: missing, Task: "exec"},
		{Kind: stats.KindTask, Project: missing, Task: "gate"},
	}
	if err := a.heavyMismatchLines(recs, statsPath, stats.Filter{}); err != nil {
		t.Fatalf("pseudo-tasks changed stats result: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("pseudo-tasks got lines: %q", out.String())
	}
}

// The oldest row of a repository's task may come from a worktree since
// removed; the task's line comes from a worktree that still has its config.
func TestHeavyMismatchFindsConfigInAnyWorktreeOfTheRepository(t *testing.T) {
	live := filepath.Join(t.TempDir(), "projectA")
	writeHeavyStatsConfig(t, live)
	gone := filepath.Join(t.TempDir(), "gone")
	repo := filepath.Join(t.TempDir(), "repoA.git")
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	appendTaskHistory(t, statsPath, repo, "build", []float64{20, 20, 20, 20, 20})
	for _, recs := range [][]stats.Record{
		{{Kind: stats.KindTask, Project: gone, Repo: repo, Task: "build"}, {Kind: stats.KindTask, Project: live, Repo: repo, Task: "build"}},
		{{Kind: stats.KindTask, Project: live, Repo: repo, Task: "build"}, {Kind: stats.KindTask, Project: gone, Repo: repo, Task: "build"}},
	} {
		var out bytes.Buffer
		if err := (&App{Stdout: &out}).heavyMismatchLines(recs, statsPath, stats.Filter{}); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); strings.Count(got, "unmarked over 10s: build") != 1 || strings.Contains(got, "skipped") {
			t.Fatalf("records from %s then %s: output %q", filepath.Base(recs[0].Project), filepath.Base(recs[1].Project), got)
		}
	}
}

// The newest worktree's config decides: a task marked there is not reported
// as unmarked because an older worktree did not mark it yet.
func TestHeavyMismatchTakesTheNewestReadableConfig(t *testing.T) {
	older, newer := filepath.Join(t.TempDir(), "older"), filepath.Join(t.TempDir(), "newer")
	writeHeavyStatsConfig(t, older)
	if err := os.MkdirAll(newer, 0o700); err != nil {
		t.Fatal(err)
	}
	marked := "schema: 1\nversion: {mode: none}\ntasks:\n  build:\n    heavy: true\n    run: [{sh: 'true'}]\n"
	if err := os.WriteFile(filepath.Join(newer, ".graft.yaml"), []byte(marked), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(t.TempDir(), "repoA.git")
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	appendTaskHistory(t, statsPath, repo, "build", []float64{20, 20, 20, 20, 20})
	recs := []stats.Record{{Kind: stats.KindTask, Project: older, Repo: repo, Task: "build"}, {Kind: stats.KindTask, Project: newer, Repo: repo, Task: "build"}}
	var out bytes.Buffer
	if err := (&App{Stdout: &out}).heavyMismatchLines(recs, statsPath, stats.Filter{}); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("the older worktree's config decided: %q", out.String())
	}
}

// Projects without a readable config are counted on one line, and only those
// whose task has the five runs a line would need.
func TestHeavyMismatchCountsSkippedTasksOnOneLine(t *testing.T) {
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	var recs []stats.Record
	for i := range 6 {
		project := filepath.Join(t.TempDir(), "projectA")
		runs := []float64{20, 20, 20, 20, 20}
		if i >= 3 {
			runs = runs[:4]
		}
		appendTaskHistory(t, statsPath, project, "build", runs)
		recs = append(recs, stats.Record{Kind: stats.KindTask, Project: project, Task: "build"})
	}
	for range 5 {
		recs = append(recs, stats.Record{Kind: stats.KindTask, Project: filepath.Join(t.TempDir(), "projectA"), Task: "test"})
	}
	var out bytes.Buffer
	if err := (&App{Stdout: &out}).heavyMismatchLines(recs, statsPath, stats.Filter{}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "graft: 3 task(s) skipped: no readable .graft.yaml\n" {
		t.Fatalf("skip output = %q", got)
	}
}

// An unreadable history file skips its task and is counted on the same line;
// graft stats goes on.
func TestHeavyMismatchCountsUnreadableHistory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without permissions")
	}
	project := t.TempDir()
	writeHeavyStatsConfig(t, project)
	repo := filepath.Join(project, ".git")
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	appendTaskHistory(t, statsPath, repo, "build", []float64{20, 20, 20, 20, 20})
	appendTaskHistory(t, statsPath, repo, "test", []float64{2, 2, 2, 2, 2})
	if err := os.Chmod(stats.HeavyHistoryPath(statsPath, "task", repo+"\x00build"), 0); err != nil {
		t.Fatal(err)
	}
	recs := []stats.Record{{Kind: stats.KindTask, Project: project, Repo: repo, Task: "build"}, {Kind: stats.KindTask, Project: project, Repo: repo, Task: "test"}}
	var out bytes.Buffer
	if err := (&App{Stdout: &out}).heavyMismatchLines(recs, statsPath, stats.Filter{}); err != nil {
		t.Fatalf("unreadable history failed stats: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "marked under 8s: test") || !strings.Contains(got, "graft: 1 task(s) skipped: no readable heavy history (") || !strings.Contains(got, "permission denied") || strings.Count(got, "skipped") != 1 || strings.Contains(got, "build") {
		t.Fatalf("output = %q", got)
	}
}

// The lines follow the rule a run is admitted by: toward heavy every run
// counts, host runs by their time, so three latest slow host runs report an
// unmarked task and keep a marked one off the light line, while slow runs
// here among many quick host runs report nothing.
func TestHeavyMismatchLinesFollowTheAdmissionRule(t *testing.T) {
	type series struct {
		own, cpu float64
		n        int
		host     bool
	}
	for _, tc := range []struct {
		name, task string
		runs       []series
		want, not  string
	}{
		{"slow host runs refuse an unmarked task", "build", []series{{1, 1, 5, false}, {12, 0, 3, true}},
			"unmarked over 10s: build in PROJECT takes 12.0s by p90 own time (1.0s CPU, 8 runs); refused without --heavy", ""},
		{"quick host runs outweigh slow runs here", "build", []series{{20, 10, 5, false}, {2, 0, 50, true}},
			"", "unmarked over"},
		{"slow host runs keep a marked task queued", "test", []series{{1, 1, 5, false}, {12, 0, 3, true}},
			"", "marked under"},
		{"quick runs here make a marked task light", "test", []series{{1, 1, 5, false}},
			"marked under 8s: test in PROJECT takes 1.0s by p90 own time (1.0s CPU, 5 runs); runs without the queue", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := t.TempDir()
			writeHeavyStatsConfig(t, project)
			repo := filepath.Join(project, ".git")
			statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
			at := time.Now().Add(-time.Hour)
			for _, s := range tc.runs {
				for range s.n {
					at = at.Add(time.Second)
					if err := stats.AppendHeavySample(statsPath, "task", repo+"\x00"+tc.task, stats.HeavySample{Time: at, OwnS: s.own, CPUS: s.cpu, Host: s.host}); err != nil {
						t.Fatal(err)
					}
				}
			}
			var out bytes.Buffer
			if err := (&App{Stdout: &out}).heavyMismatchLines([]stats.Record{{Kind: stats.KindTask, Project: project, Repo: repo, Task: tc.task}}, statsPath, stats.Filter{}); err != nil {
				t.Fatal(err)
			}
			got := out.String()
			if want := strings.ReplaceAll(tc.want, "PROJECT", filepath.Base(project)); want != "" && !strings.Contains(got, want) {
				t.Fatalf("output = %q, want %q", got, want)
			}
			if tc.not != "" && strings.Contains(got, tc.not) {
				t.Fatalf("output = %q, want no %q line", got, tc.not)
			}
		})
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

func TestReview4SharedHistoryOtherWorktree(t *testing.T) {
	for _, tc := range []struct {
		name, task, want string
		seconds          float64
	}{
		{name: "unmarked", task: "build", want: "refused without --heavy", seconds: 12},
		{name: "marked under", task: "test", want: "marked under 8s: test", seconds: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			repoRoot := filepath.Join(root, "repo")
			repo := heavyStatsGit(t, repoRoot)
			projectA, projectB := filepath.Join(root, "projectA"), filepath.Join(root, "projectB")
			for _, project := range []string{projectA, projectB} {
				cmd := exec.Command("git", "-C", repoRoot, "worktree", "add", "-q", "--detach", project, "HEAD")
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git worktree add: %v\n%s", err, output)
				}
			}
			writeHeavyStatsConfig(t, projectA)
			writeHeavyStatsConfig(t, projectB)
			path := filepath.Join(root, "stats.jsonl")
			now := time.Now()
			row, err := json.Marshal(stats.Record{Time: now, Kind: stats.KindTask, Project: projectA, Repo: repo, Task: tc.task, Top: tc.task})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(row, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				if err := stats.AppendHeavySample(path, "task", repo+"\x00"+tc.task, stats.HeavySample{Time: now, OwnS: tc.seconds}); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			if err := (&App{Stdout: &out}).heavyMismatchLines(nil, path, stats.Filter{Project: projectB}); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); !strings.Contains(got, tc.want) {
				t.Fatalf("shared history from projectA missing for projectB: want %q in %q", tc.want, got)
			}
		})
	}
}

func TestHeavyHistoryUsesRecordedCommonDirAfterWorktreeRemoval(t *testing.T) {
	root := t.TempDir()
	repoRoot := filepath.Join(root, "repo")
	repo := heavyStatsGit(t, repoRoot)
	projectA, projectB := filepath.Join(root, "projectA"), filepath.Join(root, "projectB")
	cmd := exec.Command("git", "-C", repoRoot, "worktree", "add", "-q", "--detach", projectA, "HEAD")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add projectA: %v\n%s", err, output)
	}
	cmd = exec.Command("git", "-C", repoRoot, "worktree", "add", "-q", "--detach", projectB, "HEAD")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add projectB: %v\n%s", err, output)
	}
	writeHeavyStatsConfig(t, projectB)
	if err := os.RemoveAll(projectA); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "stats.jsonl")
	now := time.Now()
	for _, tc := range []struct {
		task, want string
		seconds    float64
	}{{"build", "refused without --heavy", 12}, {"test", "marked under 8s: test", 1}} {
		row, err := json.Marshal(stats.Record{Time: now, Kind: stats.KindTask, Project: projectA, Repo: repo, Task: tc.task, Top: tc.task})
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(append(row, '\n')); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if err := stats.AppendHeavySample(path, "task", repo+"\x00"+tc.task, stats.HeavySample{Time: now, OwnS: tc.seconds}); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		if err := (&App{Stdout: &out}).heavyMismatchLines(nil, path, stats.Filter{Project: projectB}); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); !strings.Contains(got, tc.want) {
			t.Fatalf("stats verdict differs from admission for %s history: want %q in %q", tc.task, tc.want, got)
		}
	}
}

func TestHeavyHistoryRejectsReusedProjectPathFromDifferentRepo(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "projectA")
	repo := heavyStatsGit(t, filepath.Join(root, "current-repo"))
	cmd := exec.Command("git", "-C", filepath.Dir(repo), "worktree", "add", "-q", "--detach", project, "HEAD")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add project: %v\n%s", err, output)
	}
	writeHeavyStatsConfig(t, project)
	foreignRepo := heavyStatsGit(t, filepath.Join(root, "foreign-repo"))
	path := filepath.Join(root, "stats.jsonl")
	now := time.Now()
	row, err := json.Marshal(stats.Record{Time: now, Kind: stats.KindTask, Project: project, Repo: foreignRepo, Task: "build", Top: "build"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(row, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if err := stats.AppendHeavySample(path, "task", foreignRepo+"\x00build", stats.HeavySample{Time: now, OwnS: 12}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := (&App{Stdout: &out}).heavyMismatchLines(nil, path, stats.Filter{Project: project}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "refused without --heavy") {
		t.Fatalf("foreign repository history leaked through reused path: %q", got)
	}
}

func TestHeavyHistoryWithoutRepoRecordUsesAdmissionKey(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	repo := heavyStatsGit(t, project)
	writeHeavyStatsConfig(t, project)
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now()
	row, err := json.Marshal(stats.Record{Time: now, Kind: stats.KindTask, Project: project, Task: "build", Top: "build"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(row, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if err := stats.AppendHeavySample(path, "task", repo+"\x00build", stats.HeavySample{Time: now, OwnS: 12}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := (&App{Stdout: &out}).heavyMismatchLines(nil, path, stats.Filter{Project: project}); err != nil {
		t.Fatal(err)
	}
	_, refused, _, err := tasks.TaskHistoryByKey(path, repo+"\x00build", 10*time.Second, time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Contains(out.String(), "refused without --heavy"); got != refused {
		t.Fatalf("stats verdict %v differs from admission %v: %q", got, refused, out.String())
	}
}

func TestStatsTaskVerdictMatchesAdmissionKey(t *testing.T) {
	for _, tc := range []struct {
		name       string
		record     func(root, current, repo string) stats.Record
		sampleRepo func(root, current, repo string) string
	}{
		{name: "other worktree", record: func(_, other, repo string) stats.Record {
			return stats.Record{Time: time.Now(), Kind: stats.KindTask, Project: other, Repo: repo, Task: "build", Top: "build"}
		}, sampleRepo: func(_, _, repo string) string { return repo }},
		{name: "deleted worktree", record: func(root, _, repo string) stats.Record {
			return stats.Record{Time: time.Now(), Kind: stats.KindTask, Project: filepath.Join(root, "removed"), Repo: repo, Task: "build", Top: "build"}
		}, sampleRepo: func(_, _, repo string) string { return repo }},
		{name: "reused path", record: func(root, current, _ string) stats.Record {
			foreign := heavyStatsGit(t, filepath.Join(root, "foreign"))
			return stats.Record{Time: time.Now(), Kind: stats.KindTask, Project: current, Repo: foreign, Task: "build", Top: "build"}
		}, sampleRepo: func(root, _, _ string) string { return filepath.Join(root, "foreign", ".git") }},
		{name: "missing Repo", record: func(_, current, _ string) stats.Record {
			return stats.Record{Time: time.Now(), Kind: stats.KindTask, Project: current, Task: "build", Top: "build"}
		}, sampleRepo: func(_, _, repo string) string { return repo }},
		{name: "Repo cycle", record: func(root, current, _ string) stats.Record {
			loop := filepath.Join(root, "loop")
			if err := os.Symlink("loop", loop); err != nil {
				t.Fatal(err)
			}
			return stats.Record{Time: time.Now(), Kind: stats.KindTask, Project: current, Repo: loop, Task: "build", Top: "build"}
		}, sampleRepo: func(_, _, repo string) string { return repo }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			repoRoot := filepath.Join(root, "repo")
			repo := heavyStatsGit(t, repoRoot)
			current, other := filepath.Join(root, "current"), filepath.Join(root, "other")
			for _, project := range []string{current, other} {
				cmd := exec.Command("git", "-C", repoRoot, "worktree", "add", "-q", "--detach", project, "HEAD")
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git worktree add: %v\n%s", err, output)
				}
			}
			writeHeavyStatsConfig(t, current)
			path := filepath.Join(root, "stats.jsonl")
			rec := tc.record(root, current, repo)
			row, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(row, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			keyRepo := tc.sampleRepo(root, current, repo)
			for range 5 {
				if err := stats.AppendHeavySample(path, "task", keyRepo+"\x00build", stats.HeavySample{Time: time.Now(), OwnS: 12}); err != nil {
					t.Fatal(err)
				}
			}
			_, admissionRefused, _, err := tasks.TaskHistoryByKey(path, repo+"\x00build", 10*time.Second, time.Now(), false)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := (&App{Stdout: &out}).heavyMismatchLines(nil, path, stats.Filter{Project: current}); err != nil {
				t.Fatal(err)
			}
			reportedRefusal := strings.Contains(out.String(), "refused without --heavy")
			if reportedRefusal != admissionRefused {
				t.Fatalf("stats refusal %v differs from admission %v: %q", reportedRefusal, admissionRefused, out.String())
			}

			configPath := filepath.Join(current, ".graft.yaml")
			configData, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			markedConfig := strings.Replace(string(configData), "  build:\n    run:", "  build:\n    heavy: true\n    run:", 1)
			if markedConfig == string(configData) {
				t.Fatal("could not mark build task heavy")
			}
			if err := os.WriteFile(configPath, []byte(markedConfig), 0o600); err != nil {
				t.Fatal(err)
			}
			markedPath := filepath.Join(root, "marked-stats.jsonl")
			for range 5 {
				if err := stats.AppendHeavySample(markedPath, "task", repo+"\x00build", stats.HeavySample{Time: time.Now(), OwnS: 1}); err != nil {
					t.Fatal(err)
				}
			}
			_, admissionRefused, admissionLight, err := tasks.TaskHistoryByKey(markedPath, repo+"\x00build", 10*time.Second, time.Now(), true)
			if err != nil {
				t.Fatal(err)
			}
			out.Reset()
			if err := (&App{Stdout: &out}).heavyMismatchLines(nil, markedPath, stats.Filter{Project: current}); err != nil {
				t.Fatal(err)
			}
			reportedLight := strings.Contains(out.String(), "marked under 8s: build")
			if reportedLight != admissionLight || admissionRefused {
				t.Fatalf("stats light verdict %v differs from admission (%v, refused %v): %q", reportedLight, admissionLight, admissionRefused, out.String())
			}
		})
	}
}

// The lines name the repository, so that tasks of the same name in different
// repositories differ under graft stats --all.
func TestHeavyMismatchLinesNameTheRepository(t *testing.T) {
	statsPath := filepath.Join(t.TempDir(), "stats.jsonl")
	var recs []stats.Record
	for _, name := range []string{"projectA", "projectB"} {
		project := filepath.Join(t.TempDir(), name)
		writeHeavyStatsConfig(t, project)
		repo := filepath.Join(project, ".git")
		appendTaskHistory(t, statsPath, repo, "build", []float64{20, 20, 20, 20, 20})
		recs = append(recs, stats.Record{Kind: stats.KindTask, Project: project, Repo: repo, Task: "build"})
	}
	bare := filepath.Join(t.TempDir(), "repoC.git")
	project := filepath.Join(t.TempDir(), "worktreeC")
	writeHeavyStatsConfig(t, project)
	appendTaskHistory(t, statsPath, bare, "test", []float64{2, 2, 2, 2, 2})
	recs = append(recs, stats.Record{Kind: stats.KindTask, Project: project, Repo: bare, Task: "test"})
	var out bytes.Buffer
	if err := (&App{Stdout: &out}).heavyMismatchLines(recs, statsPath, stats.Filter{}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"unmarked over 10s: build in projectA takes", "unmarked over 10s: build in projectB takes", "marked under 8s: test in repoC takes"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}
