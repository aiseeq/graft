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
		rec := stats.NewRecord(stats.KindStep)
		rec.Time, rec.Task, rec.Step, rec.Top = now, r.task, name, r.a.Command
		rec.Project, rec.Repo, rec.WallS, rec.Exit = r.project, r.repo, elapsed.Seconds(), exit
		r.a.stats.Write(rec)
	}
	rec := stats.NewRecord(stats.KindTask)
	rec.Time, rec.Task, rec.Top = now, r.task, r.a.Command
	rec.Project, rec.Repo, rec.Steps, rec.WallS, rec.Exit = r.project, r.repo, len(r.steps), wall.Seconds(), exit
	r.a.stats.Write(rec)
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
