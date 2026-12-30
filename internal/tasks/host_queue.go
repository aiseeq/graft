package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/cpucount"
	"github.com/aiseeq/graft/v2/internal/envs"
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
	// askedCostsMax bounds the commands of a task the host is asked the cost
	// of; the others count by the runs here.
	askedCostsMax = 40
	// partStaysHere is why a part of a task the queues left here stays with it.
	partStaysHere = "the task it is part of stays here"
)

// hostQueueTimeout bounds the question to the host, and the wait for the
// grafts that choose at the same moment.
var hostQueueTimeout = 10 * time.Second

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
		Kind  string   `json:"kind"`
		Alive bool     `json:"alive"`
		CoreS *float64 `json:"core_s"`
	} `json:"waits"`
	// Costs answers the keys asked with --cost, in their order.
	Costs []stats.CostForecast `json:"costs"`
}

// coreS is the work queued there, in core seconds.
func (q queuedWork) coreS() float64 {
	total := 0.0
	for _, w := range q.Waits {
		if w.Kind != "ticket" || !w.Alive {
			continue
		}
		total += ticketCost(w.CoreS)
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
// machine, with the numbers: the host has much work queued and this machine
// far less. "" sends it there. The machine is chosen once, before the task queues; grafts choose
// one after another, each seeing what the ones before it chose.
func (r *Runner) shorterQueueHere(ctx context.Context, name string, t *config.Task) (string, error) {
	if len(r.remoteHeavy.Queue) == 0 || !r.choosesQueue(name, t) {
		return "", nil
	}
	return r.compareQueues(ctx, name, r.placedCommands(name, t))
}

// gateQueueHere is why a gate that may be split by step stays on this machine
// whole, as shorterQueueHere is of a task. Its steps choose no machine later,
// so what it sends to the host is all its steps that may go there.
func (r *Runner) gateQueueHere(ctx context.Context, gate []gateStep) (string, error) {
	if len(r.remoteHeavy.Queue) == 0 || !r.choosesQueue(stats.GateTask, &config.Task{Heavy: true}) {
		return "", nil
	}
	commands, err := r.gateCommands(gate)
	if err != nil {
		return "", err
	}
	return r.compareQueues(ctx, stats.GateTask, commands)
}

// compareQueues is why the queues leave name, which runs commands, here.
func (r *Runner) compareQueues(ctx context.Context, name string, commands []placedCommand) (string, error) {
	started := time.Now()
	defer r.recordCheckWait("host-check", started)
	host, err := r.hostQueue(ctx, commands)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err != nil { //nolint:error-masking // Said on stderr: the task goes to the host, as without the setting.
		fmt.Fprintf(r.Stderr, "graft: %s: the queue of %s is unknown, the task goes there: %v\n", name, r.remoteHeavy.Host, err)
		return "", nil
	}
	own, whole := placedCost(commands, host.Costs)
	why, err := r.chooseByQueue(ctx, host, own, whole)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err != nil { //nolint:error-masking // Said on stderr: the task goes to the host, as without the setting.
		fmt.Fprintf(r.Stderr, "graft: %s: the queues are not compared, the task goes to %s: %v\n", name, r.remoteHeavy.Host, err)
		return "", nil
	}
	if n := len(r.frames); why != "" && n > 0 {
		r.frames[n-1].keptWhole, r.frames[n-1].placedCoreS = true, whole
		// The choice counted on this machine's queue, so the part joins it. The
		// admission of the task around it holds nothing the part could wait for.
		r.frames[n-1].queuesInside = r.heavy > 0 || os.Getenv(AdmittedEnv) != ""
		if r.early != nil {
			// The part takes the admission the task around it waits for, and
			// what is left of that task must not hold it in the host's queue.
			r.early.frame.keptWhole = true
		}
	}
	return why, nil
}

// keptWhole tells whether the queues left the running task, or one around it,
// on this machine: it does all of its work here, under one admission. Sent to
// the host, its parts would join the long queue it was spared, and it would
// hold this machine while they wait.
func (r *Runner) keptWhole() bool {
	return slices.ContainsFunc(r.frames, func(f *frame) bool { return f.keptWhole })
}

// queuesInside tells whether the running task waits for an admission of its own
// inside an admitted one.
func (r *Runner) queuesInside() bool {
	return len(r.frames) > 0 && r.frames[len(r.frames)-1].queuesInside
}

// choosesQueue says whether the queues decide where the task runs. A step of a
// deploy or a rush heads the host's queue, and one without a heavy mark would
// start here past the queue.
func (r *Runner) choosesQueue(name string, t *config.Task) bool {
	if name != ExecTask && !t.Heavy {
		return false
	}
	_, priority, err := loadgate.PriorityFromEnv()
	return err == nil && !priority
}

// hostQueue asks the host for its queue and what the commands cost there.
func (r *Runner) hostQueue(ctx context.Context, commands []placedCommand) (queuedWork, error) {
	var work queuedWork
	ctx, cancel := context.WithTimeout(ctx, hostQueueTimeout)
	defer cancel()
	argv := r.remoteHeavy.Queue
	asked := slices.Clone(argv)
	for _, c := range commands[:min(len(commands), askedCostsMax)] {
		// ssh hands its words to a shell: an escaped key has nothing for it.
		asked = append(asked, "--cost", url.QueryEscape(c.key.String()))
	}
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, asked[0], asked[1:]...)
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
		return work, fmt.Errorf("%s names no cores: it is of an older version", strings.Join(argv, " "))
	}
	return work, nil
}

// placedCommand is one command of a task that gets its machine.
type placedCommand struct {
	key stats.CostKey
	// own tells a command that goes to the host by this choice from one of a
	// task it starts, which gets its machine by itself, and from a step of a
	// split gate that runs here all the same.
	own bool
	// heavy is false for a command of an unmarked task: it counts only when
	// its cost is known.
	heavy bool
	here  stats.CostForecast
}

// placedCommands are the commands of the task and of all it starts, its own
// first, with what they cost by the runs on this machine.
func (r *Runner) placedCommands(name string, t *config.Task) []placedCommand {
	if len(r.frames) == 0 {
		return nil
	}
	var commands []placedCommand
	add := func(f *frame, t *config.Task, own bool) {
		for _, s := range t.Run {
			if s.Task != "" || len(s.Argv) == 0 && s.Shell == "" || f.task != ExecTask && admitsItself(s) {
				continue
			}
			commands = append(commands, priced(placedCommand{key: r.stepCostKey(f, t, s), own: own, heavy: f.task == ExecTask || t.Heavy}))
		}
	}
	add(r.frames[len(r.frames)-1], t, true)
	seen := map[string]bool{name: true}
	var parts func(t *config.Task)
	parts = func(t *config.Task) {
		for _, name := range slices.Concat(t.Deps, r.tasksOf(t.Run)) {
			part := r.Config.Tasks[name]
			if part == nil || seen[name] {
				continue
			}
			seen[name] = true
			add(&frame{task: name}, part, false)
			parts(part)
		}
	}
	parts(t)
	return commands
}

// priced is c with what it costs by the runs on this machine.
func priced(c placedCommand) placedCommand {
	c.here = stats.CostForecast{By: stats.ForecastUnknown}
	if path, err := stats.Path(); err == nil {
		if forecast, err := stats.ForecastCost(path, c.key); err == nil {
			c.here = forecast
		}
	}
	return c
}

// gateCommands are the commands of the gate's steps and of all tasks they run,
// own when the split sends them to the host.
func (r *Runner) gateCommands(gate []gateStep) ([]placedCommand, error) {
	var commands []placedCommand
	add := func(name string, t *config.Task, s config.Step, builtin, heavy bool) error {
		bare := len(s.Argv) == 0 && s.Shell == ""
		if bare && !isBuiltinStaticcheck(s) || !bare && admitsItself(s) {
			return nil
		}
		remote, _, err := r.gateStepPlacement(s, t, name, builtin)
		if err != nil {
			return err
		}
		key := stats.NewCostKey(r.profile(&frame{task: "staticcheck"}), nil)
		if !bare {
			key = r.stepCostKey(&frame{task: name}, t, s)
		}
		commands = append(commands, priced(placedCommand{key: key, own: remote, heavy: heavy}))
		return nil
	}
	seen := map[string]bool{}
	var visit func(name string) error
	visit = func(name string) error {
		t := r.Config.Tasks[name]
		if t == nil || seen[name] {
			return nil
		}
		seen[name] = true
		for _, part := range t.Refs() {
			if err := visit(part); err != nil {
				return err
			}
		}
		for _, s := range t.Run {
			if s.Task != "" {
				continue
			}
			if err := add(name, t, s, false, t.Heavy); err != nil {
				return err
			}
		}
		return nil
	}
	for i := range gate {
		gs := &gate[i]
		var err error
		if gs.step.Task != "" {
			err = visit(gs.step.Task)
		} else {
			err = add(stats.GateTask, gs.task, gs.step, gs.builtin || isBuiltinStaticcheck(gs.step), true)
		}
		if err != nil {
			return nil, err
		}
	}
	return ownFirst(commands), nil
}

// ownFirst puts the commands that go to the host first: it knows best what
// they cost, and is asked of the first ones only.
func ownFirst(commands []placedCommand) []placedCommand {
	sorted := make([]placedCommand, 0, len(commands))
	for _, own := range []bool{true, false} {
		for _, c := range commands {
			if c.own == own {
				sorted = append(sorted, c)
			}
		}
	}
	return sorted
}

// stepCostKey is the key the host keeps the cost of step s of f, a frame of t,
// by, or that of the task alone when its command is not known yet.
func (r *Runner) stepCostKey(f *frame, t *config.Task, s config.Step) stats.CostKey {
	if f.task == ExecTask {
		return r.commandCostKey(f, s.Argv) // the caller's words, nothing to fill in
	}
	if filled, _, err := r.threadsForLocation(s, t, true); err == nil {
		s = filled
	}
	var argv []string
	var err error
	if s.Shell != "" {
		var line string
		line, err = envs.ShellArgs(s.Shell, f.argv, nil)
		argv = []string{"sh", "-c", line}
	} else {
		argv, err = envs.ExpandArgv(s.Argv, f.argv, r.lookup)
	}
	if err != nil { //nolint:silent-error-handling // The key of the task alone finds the cost by its profile.
		argv = nil
	}
	return r.commandCostKey(f, argv)
}

// placedCost is what the commands are expected to cost, in core seconds: the
// task's own, and all of them. The machine that has run a command knows its
// cost, and of two that have the dearer counts.
func placedCost(commands []placedCommand, onHost []stats.CostForecast) (own, whole float64) {
	for i, c := range commands {
		cost, known := 0.0, false
		if c.here.By != stats.ForecastUnknown {
			cost, known = c.here.CoreS, true
		}
		if i < len(onHost) && onHost[i].By != stats.ForecastUnknown {
			cost, known = max(cost, onHost[i].CoreS), true
		}
		if !known && c.heavy {
			cost = stats.UnknownCoreS
		}
		whole += cost
		if c.own {
			own += cost
		}
	}
	return own, whole
}

// chooseByQueue compares the work queued on the host with that queued here,
// both with the tasks placed a moment ago, and records the choice for a task
// whose own commands cost own there, and all of whose work costs whole here.
func (r *Runner) chooseByQueue(ctx context.Context, host queuedWork, own, whole float64) (why string, retErr error) {
	ctx, cancel := context.WithTimeout(ctx, hostQueueTimeout)
	defer cancel()
	loadLock, err := LoadLock()
	if err != nil {
		return "", err
	}
	path := filepath.Join(filepath.Dir(loadLock), "placed.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("creating the directory of placed tasks: %w", err)
	}
	guard, err := lock.Acquire(ctx, path+".lock", hostQueueTimeout, "another run that chooses its machine", io.Discard)
	if err != nil {
		return "", err
	}
	defer func() { retErr = errors.Join(retErr, guard.Release()) }()
	tickets, err := lock.QueueTickets(ctx, loadLock)
	if err != nil {
		return "", err
	}
	now := time.Now()
	hostCoreS, hereCoreS, oldest := host.coreS(), 0.0, time.Duration(0)
	for _, ticket := range tickets {
		if ticket.Alive {
			hereCoreS += ticketCost(ticket.CoreS)
			if !ticket.Queued.IsZero() {
				oldest = max(oldest, now.Sub(ticket.Queued))
			}
		}
	}
	next := placedTask{At: now, Host: r.remoteHeavy.Host, CoreS: own}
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
	// Work of other programs can hold back even a queue with little work in it.
	// The age of a ticket already has their part in it, so it counts once.
	if onHost >= hostQueueEnough && max(queueHereWeight*here, oldest) < onHost {
		next.Host, next.CoreS = "", whole
		why = fmt.Sprintf("%s has %s of work queued, this machine %s", r.remoteHeavy.Host, onHost.Round(time.Second), max(here, oldest).Round(time.Second))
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
	if err != nil { //nolint:silent-error-handling // No file: nothing was placed a moment ago; the next write reports a broken directory.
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
