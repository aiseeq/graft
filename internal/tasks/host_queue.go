package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/cpucount"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
)

const (
	// hostQueueEnough is the queued work that keeps the host busy: below it
	// every task goes there.
	hostQueueEnough = 3 * time.Minute
	// queueHereWeight is how many times longer the work queued here counts:
	// other work takes a part of this machine, which its queue does not show.
	queueHereWeight = 2
	// placedUnseen is how long a placed task counts beside the queue: one sent
	// to the host stands in no queue while its tree is on the way.
	placedUnseen = 15 * time.Second
	// hostQueueTimeout bounds the question to the host.
	hostQueueTimeout = 10 * time.Second
)

// placedTask is a task that has just got its machine.
type placedTask struct {
	At time.Time `json:"at"`
	// Host is the machine it was sent to, "" for this one.
	Host  string  `json:"host,omitempty"`
	CoreS float64 `json:"core_s"`
}

// queuedWork is the answer of graft queue --json, of which only the work is read.
type queuedWork struct {
	Cores int `json:"cores"`
	Waits []struct {
		Kind      string   `json:"kind"`
		Alive     bool     `json:"alive"`
		CostCoreS *float64 `json:"cost_core_s"`
	} `json:"waits"`
}

// coreS is the work queued there, in core seconds.
func (q queuedWork) coreS() float64 {
	total := 0.0
	for _, w := range q.Waits {
		if w.Kind != "ticket" || !w.Alive {
			continue
		}
		total += ticketCost(w.CostCoreS)
	}
	return total
}

func ticketCost(cost *float64) float64 {
	if cost == nil {
		return stats.UnknownCoreS
	}
	return *cost
}

// workTime is how long all cores of a machine work on it.
func workTime(coreS float64, cores int) time.Duration {
	return time.Duration(coreS / float64(max(1, cores)) * float64(time.Second))
}

// shorterQueueHere is why a heavy task that may go to the host stays on this
// machine: the host has much work queued and this machine far less. "" sends
// it there. The machine is chosen once, before the task queues; grafts choose
// one after another, each seeing what the ones before it chose.
func (r *Runner) shorterQueueHere(ctx context.Context, name string, t *config.Task) (string, error) {
	if len(r.remoteHeavy.Queue) == 0 || !r.choosesQueue(name, t) {
		return "", nil
	}
	started := time.Now()
	defer r.recordCheckWait("host-check", started)
	host, err := r.hostQueue(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: the queue of %s is unknown, the task goes there: %v\n", name, r.remoteHeavy.Host, err)
		return "", nil
	}
	why, err := r.chooseByQueue(ctx, host, r.placedCost(name, t))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: the queues are not compared, the task goes to %s: %v\n", name, r.remoteHeavy.Host, err)
		return "", nil
	}
	return why, nil
}

// choosesQueue says whether the queues decide where the task runs. A step of a
// deploy or a rush heads the host's queue, a task inside an admitted one would
// start here past the queue, and one without a heavy mark may do so too.
func (r *Runner) choosesQueue(name string, t *config.Task) bool {
	if r.heavy > 0 || os.Getenv(AdmittedEnv) != "" || (name != ExecTask && !t.Heavy) {
		return false
	}
	_, priority, err := loadgate.PriorityFromEnv()
	return err == nil && !priority
}

// hostQueue asks the host for its queue.
func (r *Runner) hostQueue(ctx context.Context) (queuedWork, error) {
	var work queuedWork
	ctx, cancel := context.WithTimeout(ctx, hostQueueTimeout)
	defer cancel()
	argv := r.remoteHeavy.Queue
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, argv[0], argv[1:]...)
	if err != nil {
		return work, fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	cmd.Dir = r.Root
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); line != "" {
			return work, fmt.Errorf("%w: %s", err, line)
		}
		return work, fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	if err := json.Unmarshal(stdout.Bytes(), &work); err != nil {
		return work, fmt.Errorf("%s does not print graft queue --json: %w", strings.Join(argv, " "), err)
	}
	if work.Cores <= 0 {
		return work, fmt.Errorf("%s names no cores: the graft there is older", strings.Join(argv, " "))
	}
	return work, nil
}

// placedCost is what the task is expected to cost, in core seconds.
func (r *Runner) placedCost(name string, t *config.Task) float64 {
	path, err := stats.Path()
	if err != nil || len(r.frames) == 0 {
		return stats.UnknownCoreS
	}
	f := r.frames[len(r.frames)-1]
	argv := f.argv
	if name == ExecTask && len(t.Run) == 1 {
		argv = t.Run[0].Argv
	}
	forecast, err := stats.ForecastCost(path, r.commandCostKey(f, argv))
	if err != nil {
		return stats.UnknownCoreS
	}
	return forecast.CoreS
}

// chooseByQueue compares the work queued on the host with that queued here,
// both with the tasks placed a moment ago, and records the choice for a task
// of the cost coreS.
func (r *Runner) chooseByQueue(ctx context.Context, host queuedWork, coreS float64) (why string, retErr error) {
	loadLock, err := LoadLock()
	if err != nil {
		return "", err
	}
	path := filepath.Join(filepath.Dir(loadLock), "placed.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("creating the directory of placed tasks: %w", err)
	}
	guard, err := lock.Acquire(ctx, path+".lock", time.Minute, "graft (choosing the machine of a heavy task)", io.Discard)
	if err != nil {
		return "", err
	}
	defer func() { retErr = errors.Join(retErr, guard.Release()) }()
	tickets, err := lock.QueueTickets(ctx, loadLock)
	if err != nil {
		return "", err
	}
	hostCoreS, hereCoreS := host.coreS(), 0.0
	for _, ticket := range tickets {
		if ticket.Alive {
			hereCoreS += ticketCost(ticket.CostCoreS)
		}
	}
	next := placedTask{At: time.Now(), Host: r.remoteHeavy.Host, CoreS: coreS}
	placed := recentlyPlaced(path, next.At)
	for _, p := range placed {
		switch p.Host {
		case "":
			hereCoreS += p.CoreS
		case r.remoteHeavy.Host:
			hostCoreS += p.CoreS
		}
	}
	onHost, here := workTime(hostCoreS, host.Cores), workTime(hereCoreS, cpucount.Physical())
	if onHost >= hostQueueEnough && queueHereWeight*here < onHost {
		next.Host = ""
		why = fmt.Sprintf("%s has %s of work queued, this machine %s", r.remoteHeavy.Host, onHost.Round(time.Second), here.Round(time.Second))
	}
	data, err := json.Marshal(append(placed, next))
	if err != nil {
		return "", fmt.Errorf("recording a placed task: %w", err)
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return "", fmt.Errorf("recording a placed task: %w", err)
	}
	return why, nil
}

// recentlyPlaced reads the tasks placed a moment ago. They only sharpen the
// comparison, so a file that cannot be read counts as none and is written anew.
func recentlyPlaced(path string, now time.Time) []placedTask {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var all, recent []placedTask
	if json.Unmarshal(data, &all) != nil {
		return nil
	}
	for _, p := range all {
		if age := now.Sub(p.At); age >= 0 && age < placedUnseen {
			recent = append(recent, p)
		}
	}
	return recent
}
