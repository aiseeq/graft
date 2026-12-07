package app

import (
	"maps"
	"slices"
	"time"

	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
)

type lightTaskStats struct {
	a             *App
	task          string
	started, last time.Time
	project, repo string
	steps         map[string]time.Duration
}

func (a *App) startLightStats(task string, repo *gitx.Repo) *lightTaskStats {
	return a.startLightStatsAt(task, repo, time.Now())
}

func (a *App) startLightStatsAt(task string, repo *gitx.Repo, started time.Time) *lightTaskStats {
	if a.stats == nil {
		a.stats = stats.NewRecorder(a.Stderr)
	}
	run := &lightTaskStats{a: a, task: task, started: started, last: started, project: repo.Root, repo: repo.CommonDir, steps: map[string]time.Duration{}}
	a.lightStats = run
	return run
}

func (r *lightTaskStats) mark(step string) {
	now := time.Now()
	r.steps[step] += now.Sub(r.last)
	r.last = now
}

func (a *App) recordLightStep(step string, elapsed time.Duration) {
	if a.lightStats == nil {
		return
	}
	a.lightStats.steps[step] += elapsed
	a.lightStats.last = time.Now()
}

func (r *lightTaskStats) finish(err error) {
	if r == nil {
		return
	}
	now := time.Now()
	wall := now.Sub(r.started)
	exit := lightStatsExit(err)
	for _, name := range slices.Sorted(maps.Keys(r.steps)) {
		elapsed := r.steps[name]
		r.a.stats.Write(stats.Record{Time: now, Kind: stats.KindStep, Task: r.task, Step: name, Top: r.a.Command, Project: r.project, Repo: r.repo, WallS: elapsed.Seconds(), Exit: exit})
	}
	r.a.stats.Write(stats.Record{Time: now, Kind: stats.KindTask, Task: r.task, Top: r.a.Command, Project: r.project, Repo: r.repo, Steps: len(r.steps), WallS: wall.Seconds(), Exit: exit})
	if r.a.lightStats == r {
		r.a.lightStats = nil
	}
}

func lightStatsExit(err error) int {
	switch {
	case err == nil:
		return 0
	default:
		return 1
	}
}
