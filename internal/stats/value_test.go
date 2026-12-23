package stats

import (
	"testing"
	"time"
)

func TestValueWallStats(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Task: "build", Top: "commit", Profile: "projectA:build", WallS: 10, WaitS: 2, Exit: 0},
		{Kind: KindTask, Task: "build", Top: "build", Profile: "projectA:build", WallS: 20, Exit: 0},
		{Kind: KindTask, Task: "build", Top: "build", Profile: "projectA:build", WallS: 30, Exit: 0},
		{Kind: KindTask, Task: "build", Top: "build", Profile: "projectA:build", WallS: 100, Exit: 1},
	}
	for _, test := range []struct {
		stat ValueStat
		want float64
	}{
		{ValueWallP50, 20},
		{ValueWallP95, 30},
	} {
		got, runs, err := Value(recs, ValueFilter{Stat: test.stat, Task: "build"})
		if err != nil || runs != 3 || got != test.want {
			t.Errorf("%s = %v (%d runs, %v), want %v (3 runs)", test.stat, got, runs, err, test.want)
		}
	}
	got, runs, err := Value(recs[:3], ValueFilter{Stat: ValueWallP50, Task: "build"})
	if err != nil || runs != 3 || got != 20 {
		t.Errorf("odd median = %v (%d runs, %v), want 20 (3 runs)", got, runs, err)
	}
	got, runs, err = Value(recs[:2], ValueFilter{Stat: ValueWallP50, Task: "build"})
	if err != nil || runs != 2 || got != 14 {
		t.Errorf("even median = %v (%d runs, %v), want 14 (2 runs)", got, runs, err)
	}
}

func TestValueFiltersTaskByIn(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Task: "glint", In: "smoke", WallS: 12, Exit: 0},
		{Kind: KindTask, Task: "glint", In: "deploy", WallS: 22, Exit: 0},
		{Kind: KindTask, Task: "glint", WallS: 32, Exit: 0},
	}
	got, runs, err := Value(recs, ValueFilter{Stat: ValueWallP50, Task: "glint", In: "smoke"})
	if err != nil || runs != 1 || got != 12 {
		t.Errorf("wall-p50 in smoke = %v (%d runs, %v), want 12 (1 run)", got, runs, err)
	}
}

func TestValueWaitP95UsesOuterTasksAndProjectWorktrees(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Task: "outer", Project: "/repo", Profile: "projectA:outer", WaitS: 1},
		{Kind: KindTask, Task: "dep", Project: "/worktree", Profile: "projectA:dep", In: "outer", WaitS: 100},
		{Kind: KindTask, Task: "other", Project: "/other", Profile: "projectB:other", WaitS: 50},
		{Kind: KindTask, Task: "outer", Project: "/repo", Profile: "projectA:outer", WaitS: 3},
	}
	f := ValueFilter{Stat: ValueWaitP95, ProjectRoots: map[string]bool{"/repo": true, "/worktree": true}, Profile: "projectA"}
	got, runs, err := Value(recs, f)
	if err != nil || runs != 2 || got != 3 {
		t.Errorf("outer waits = %v (%d runs, %v), want 3 (2 runs)", got, runs, err)
	}
	f.Task = "dep"
	got, runs, err = Value(recs, f)
	if err != nil || runs != 1 || got != 100 {
		t.Errorf("dep waits = %v (%d runs, %v), want 100 (1 run)", got, runs, err)
	}
	f.Task = ""
	f.ProjectRoots = nil
	got, runs, err = Value([]Record{
		{Kind: KindTask, Task: "one", WaitS: 1},
		{Kind: KindTask, Task: "two", WaitS: 2},
		{Kind: KindTask, Task: "three", WaitS: 3},
	}, f)
	if err != nil || runs != 3 || got != 3 {
		t.Errorf("all outer waits p95 = %v (%d runs, %v), want 3 (3 runs)", got, runs, err)
	}
}

func TestProjectRecordUsesPathWhenProfileIsUnavailable(t *testing.T) {
	roots := map[string]bool{"/repo": true, "/worktree": true}
	if !projectRecord(&Record{Project: "/worktree"}, roots, "") {
		t.Error("profileless worktree record was excluded without a profile")
	}
	if !projectRecord(&Record{Project: "/worktree"}, roots, "projectA") {
		t.Error("profileless worktree record was excluded when the repository has a profile name")
	}
	if projectRecord(&Record{Project: "/worktree", Profile: "projectB:gate"}, roots, "projectA") {
		t.Error("a record of another repository's profile was included")
	}
	if !projectRecord(&Record{Project: "/elsewhere", Profile: "projectA:gate"}, roots, "projectA") {
		t.Error("a record with the repository's profile was excluded")
	}
}

func TestValueExcludesNestedRunsFromAnotherProject(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Run: "outer", Project: "/src/projectB", Task: "gate"},
		{Kind: KindTask, Run: "nested", Parent: "outer", Project: "/src/projectA/worktree", Profile: "projectA:lint", Task: "lint", WallS: 100, Exit: 0},
		{Kind: KindTask, Run: "standalone", Project: "/src/projectA/worktree", Profile: "projectA:lint", Task: "lint", WallS: 10, Exit: 0},
		{Kind: KindTask, Run: "local-outer", Project: "/src/projectA/worktree", Task: "gate"},
		{Kind: KindTask, Run: "local-nested", Parent: "local-outer", Project: "/src/projectA/worktree", Profile: "projectA:lint", Task: "lint", WallS: 20, Exit: 0},
	}
	got, runs, err := Value(recs, ValueFilter{
		Stat: ValueWallP50, Task: "lint", Profile: "projectA",
		ProjectRoots: map[string]bool{"/src/projectA": true},
	})
	if err != nil || runs != 2 || got != 15 {
		t.Errorf("wall-p50 = %v (%d runs, %v), want 15 (2 runs)", got, runs, err)
	}
}

func TestValueNestedRunInAnotherWorktreeOfTheSameRepository(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Run: "outer", Project: "/src/projectA", Profile: "projectA:accept", Task: "accept"},
		{Kind: KindTask, Run: "nested", Parent: "outer", Project: "/cache/worktrees/projectA/w1", Profile: "projectA:lint", Task: "lint", WallS: 10, Exit: 0},
		{Kind: KindTask, Run: "pilot-outer", Project: "/src/projectB", Profile: "projectB:pilot-gate", Task: "pilot-gate"},
		{Kind: KindTask, Run: "pilot", Parent: "pilot-outer", Project: "/tmp/copy/projectA", Profile: "projectA:lint", Task: "lint", WallS: 100, Exit: 0},
	}
	got, runs, err := Value(recs, ValueFilter{
		Stat: ValueWallP50, Task: "lint", Profile: "projectA",
		ProjectRoots: map[string]bool{"/src/projectA": true},
	})
	if err != nil || runs != 1 || got != 10 {
		t.Errorf("wall-p50 = %v (%d runs, %v), want 10 (1 run): a run under another worktree of its repository counts, one under another repository does not", got, runs, err)
	}
}

func TestValueNestedRunParentCycle(t *testing.T) {
	recs := []Record{{
		Kind: KindTask, Run: "cycle", Parent: "cycle", Project: "/src/projectA",
		Profile: "projectA:lint", Task: "lint", WallS: 10, Exit: 0,
	}}
	got, runs, err := Value(recs, ValueFilter{
		Stat: ValueWallP50, Task: "lint", Profile: "projectA",
		ProjectRoots: map[string]bool{"/src/projectA": true},
	})
	if err != nil || runs != 1 || got != 10 {
		t.Errorf("wall-p50 with cyclic parent = %v (%d runs, %v), want 10 (1 run)", got, runs, err)
	}
}

func TestPercentileNearestRank(t *testing.T) {
	if got := Percentile([]float64{9, 1, 5, 3}, .5); got != 3 {
		t.Errorf("p50 = %v, want 3", got)
	}
	if got := Percentile([]float64{9, 1, 5, 3}, .95); got != 9 {
		t.Errorf("p95 = %v, want 9", got)
	}
}

// A run the host took and this machine repeated has a row for each step and
// one for the task: it is one run, as long as its caller waited.
func TestValueCountsARunOnceWhateverItsSteps(t *testing.T) {
	now := time.Now()
	recs := []Record{
		{Time: now, Kind: KindStep, Task: "lint", Run: "a", WallS: 72, Host: "host-a"},
		{Time: now, Kind: KindStep, Task: "lint", Run: "a", WallS: 80},
		{Time: now, Kind: KindTask, Task: "lint", Run: "a", WallS: 152},
	}
	got, n, err := Value(recs, ValueFilter{Stat: ValueWallP50, Task: "lint"})
	if err != nil || got != 152 || n != 1 {
		t.Errorf("%v over %d runs, %v; want 152 over 1", got, n, err)
	}
}
