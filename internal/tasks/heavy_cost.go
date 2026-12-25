package tasks

import (
	"fmt"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

// costKey names the running task for its cost: a step sent here by the key
// it came with, an exec by its command and the kinds of it, a task by its
// profile and arguments: one test and all of them differ a hundredfold.
func (r *Runner) costKey(f *frame) stats.CostKey {
	if f.worker != nil {
		if key, ok := stats.ParseCostKey(f.worker.cost); ok {
			key.Sent = true
			return key
		}
	}
	return r.commandCostKey(f, f.argv)
}

// commandCostKey names argv, a command of f, here and to the host it is sent
// to: only the command of an exec has the kinds its history goes by.
func (r *Runner) commandCostKey(f *frame, argv []string) stats.CostKey {
	key := stats.NewCostKey(r.profile(f), argv)
	if f.task == ExecTask && r.ExecForm != "" {
		key = key.OfExec(r.repoName, r.ExecClass, r.ExecForm)
	}
	return key
}

// forecastCost expects the cost of the task about to queue. Without a history
// it can read the task queues as one of unknown cost.
func (r *Runner) forecastCost(f *frame) stats.CostForecast {
	forecast := stats.CostForecast{CoreS: stats.UnknownCoreS, By: stats.ForecastUnknown}
	path, err := stats.Path()
	if err == nil {
		forecast, err = stats.ForecastCost(path, r.costKey(f))
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: its cost is not known to the queue: %v\n", f.task, err)
	}
	f.forecast = &forecast
	return forecast
}

// spent is what the task has taken here so far: its own time and its CPU time.
func (f *frame) spent() (own, cpu time.Duration) {
	use := f.use
	use.UnionWaits()
	use.Wall = time.Since(f.start)
	return use.Own(), use.User + use.Sys
}

// recordCost keeps what the ended task took since its first admission beside its
// forecast, a failure too: a command that fails at once will likely do so
// again. What it took before, its gate for one, had an admission of its own.
// A run cut short or never admitted here tells nothing of the cost here. One
// another machine began and this one repeated does: without its cost a task
// that always comes back would stay unknown to the queue.
func (r *Runner) recordCost(f *frame, rec *stats.Record, use stats.Usage) error {
	if f.forecast == nil || !f.admitted {
		return nil
	}
	rec.ForecastCoreS, rec.ForecastBy = f.forecast.CoreS, f.forecast.By
	if rec.Interrupted {
		return nil
	}
	// The time of its steps on another machine loads that one.
	own, cpu := use.Own()-f.ownBefore, use.User+use.Sys-f.cpuBefore
	rec.CoreS = stats.CoreS(max(0, own).Seconds(), max(0, cpu).Seconds())
	path, err := stats.Path()
	if err != nil {
		return err
	}
	return stats.AddCost(path, r.costKey(f), rec.CoreS)
}
