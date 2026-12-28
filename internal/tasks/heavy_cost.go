package tasks

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

// runFolderDigits are the parts of a run folder's name that differ from run to
// run: a date, a process number.
var runFolderDigits = regexp.MustCompile(`[0-9]+`)

// withoutRunFolder is text with root, the folder of one run, replaced by the same
// word for every run: a run keeps its folder in its arguments.
func withoutRunFolder(text, root string) string {
	if root == string(filepath.Separator) {
		return text
	}
	folder := regexp.MustCompile(regexp.QuoteMeta(root) + `([^\w.-]|$)`)
	return folder.ReplaceAllString(text, "<run>$1")
}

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
	profile := r.profile(f)
	form := r.ExecForm
	if r.outsideRepo {
		argv = slices.Clone(argv)
		for i := range argv {
			argv[i] = withoutRunFolder(argv[i], r.Root)
		}
		form = withoutRunFolder(form, r.Root)
	}
	key := stats.NewCostKey(profile, argv)
	if f.task == ExecTask && form != "" {
		key = key.OfExec(r.repoName, r.ExecClass, form)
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
	if f.placedCoreS > 0 && (forecast.By == stats.ForecastUnknown || f.placedCoreS > forecast.CoreS) {
		forecast = stats.CostForecast{CoreS: f.placedCoreS, By: stats.ForecastPlaced}
	}
	f.forecast = &forecast
	return forecast
}

// spent is what the task has taken here so far: its own time and its CPU time.
func (f *frame) spent() (own, cpu time.Duration) {
	use := f.use
	use.UnionWaits()
	use.Wall = time.Since(f.start)
	return use.Own(), use.User + use.Sys + use.ContainerCPU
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
	if rec.Interrupted || use.ContainerUnknown {
		return nil
	}
	// The time of its steps on another machine loads that one.
	own, cpu := use.Own()-f.ownBefore, use.User+use.Sys+use.ContainerCPU-f.cpuBefore
	rec.CoreS = stats.CoreS(max(0, own).Seconds(), max(0, cpu).Seconds())
	path, err := stats.Path()
	if err != nil {
		return err
	}
	return stats.AddCost(path, r.costKey(f), rec.CoreS)
}
