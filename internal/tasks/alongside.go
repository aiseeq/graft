package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/progress"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// GateItemCommand is the command a gate starts for a step that runs alongside
// the one before it: this process runs one step at a time.
const GateItemCommand = "gate-item"

// cancelledReason is the reason of a step its run cancelled.
const cancelledReason = "cancelled"

// gateItem is what the gate tells the graft that runs one of its steps.
type gateItem struct {
	Task   string `json:"task"`
	Number int    `json:"number"`
	Total  int    `json:"total"`
	// Run and Parent are the gate's: the records of the step are of its run.
	Run      string            `json:"run"`
	Parent   string            `json:"parent,omitempty"`
	Top      string            `json:"top"`
	GateBase string            `json:"gate_base,omitempty"`
	Extra    map[string]string `json:"extra,omitempty"`
	PastLoad string            `json:"past_load,omitempty"`
	NewTree  bool              `json:"new_tree,omitempty"`
	NoCache  bool              `json:"no_cache,omitempty"`
	// NoCacheInSteps is that of the runner.
	NoCacheInSteps bool `json:"no_cache_in_steps,omitempty"`
	// Admitted says that the gate runs under an admission of this machine: a
	// step that comes back here runs under it too.
	Admitted bool `json:"admitted,omitempty"`
	// Done are the tasks the gate has run already.
	Done map[string]bool `json:"done,omitempty"`
}

// gateItemResult is what that graft tells the gate back: what the step adds to
// the gate's own record, and how it ended.
type gateItemResult struct {
	Use            stats.Usage     `json:"use"`
	Steps          int             `json:"steps"`
	PCSteps        int             `json:"pc_steps"`
	StepsHost      string          `json:"steps_host"`
	StepsHostSet   bool            `json:"steps_host_set"`
	MixedStepHosts bool            `json:"mixed_step_hosts"`
	Exit           int             `json:"exit"`
	Reason         string          `json:"reason,omitempty"`
	Done           map[string]bool `json:"done,omitempty"`
	Findings       string          `json:"findings,omitempty"`
	// Error is "" for a step that passed; Stopped tells that it ended because
	// its run was cancelled, Refused that its heavy work was refused.
	Error   string `json:"error,omitempty"`
	Stopped bool   `json:"stopped,omitempty"`
	Refused bool   `json:"refused,omitempty"`
}

const (
	gateItemFile   = "item.json"
	gateItemAnswer = "result.json"
	gateItemOutput = "output.log"
)

// alongsideEnd is the end of the group of steps that begins at start: the
// steps after it marked alongside: true.
func alongsideEnd(steps []gateStep, start int) int {
	end := start + 1
	for end < len(steps) && steps[end].step.Alongside {
		end++
	}
	return end
}

// alongsideInTurn is why the steps of group do not run at the same time, ""
// when they do: only the user's host has room for them, so all of their
// steps go there.
func (r *Runner) alongsideInTurn(group []gateStep, advisory func(string) bool) (string, error) {
	switch {
	case !r.gateSplit:
		return "the gate does not send its steps to another machine one by one", nil
	case r.Executable == "":
		return "the program for a second process is not known", nil
	case r.remoteDown != "":
		return r.remoteHeavy.Host + " path broken: " + r.remoteDown, nil
	case advisory != nil && anyAdvisory(group, advisory):
		return "a failure of one of them is advisory now", nil
	}
	here, err := r.splitLocalStepNames(group)
	if err != nil {
		return "", err
	}
	if len(here) > 0 {
		return fmt.Sprintf("%q runs on this machine", here[0]), nil
	}
	return "", nil
}

func anyAdvisory(group []gateStep, advisory func(string) bool) bool {
	for i := range group {
		if advisory(group[i].step.Task) {
			return true
		}
	}
	return false
}

// alongsideItem is a step of the group in a graft of its own.
type alongsideItem struct {
	env        []string // of its process
	source     string
	number     int
	total      int
	dir        string
	start, end time.Time
	result     gateItemResult
	// warnings are what stopping it did not manage.
	warnings []error
}

// runAlongside runs the steps of group at the same time: the first in this
// process, its output live, each other one in a graft of its own, whose output
// is printed as a whole after that of the first. The first failure stops the
// others, and the group ends when all of them have.
func (r *Runner) runAlongside(ctx context.Context, group []gateStep, number, total int) (err error) {
	dir, err := os.MkdirTemp("", "graft-gate-*")
	if err != nil {
		return fmt.Errorf("gate: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	items := make([]*alongsideItem, 0, len(group)-1)
	for i := 1; i < len(group); i++ {
		it := &alongsideItem{source: group[i].step.Source, number: number + i, total: total, dir: filepath.Join(dir, strconv.Itoa(number+i))}
		if err := r.writeGateItem(it, group[i].step.Task); err != nil {
			return fmt.Errorf("gate: %w", err)
		}
		items = append(items, it)
	}
	groupCtx, stop := context.WithCancel(ctx)
	defer stop()
	saved, firstCtx := r.saveGroup(groupCtx)
	var ended sync.WaitGroup
	for _, it := range items {
		progress.Printf(r.Stderr, "graft: gate %d/%d: %s runs alongside %s, its output comes after; until then it is in %s\n",
			it.number, total, it.source, group[0].step.Source, filepath.Join(it.dir, gateItemOutput))
		ended.Go(func() { //nolint:unbounded-goroutine-fanout // The steps the project config names, each admitted by the host's queue.
			if it.run(groupCtx, r.Executable, r.Root); it.result.Error != "" {
				stop()
			}
		})
	}
	first := r.runGateStep(firstCtx, &group[0], number, total, nil, nil)
	firstEnd := time.Now()
	firstStopped := stoppedStep(groupCtx, first, r.frames[len(r.frames)-1].reason)
	if first != nil {
		stop()
	}
	ended.Wait()
	r.endGroup(ctx, saved, firstEnd, firstStopped, items)

	var failed, stopped []error
	note := func(err error, wasStopped bool) {
		switch {
		case err == nil:
		case wasStopped:
			stopped = append(stopped, err)
		default:
			failed = append(failed, err)
		}
	}
	note(first, firstStopped)
	for _, it := range items {
		note(r.printGateItem(it), it.result.Stopped)
	}
	if len(failed) == 0 {
		return errors.Join(stopped...) // the gate itself was cancelled
	}
	for _, err := range stopped {
		fmt.Fprintf(r.Stderr, "graft: gate: stopped, a step alongside failed: %v\n", err)
	}
	return errors.Join(failed...)
}

// stoppedStep tells whether a step of the group ended with err because the
// group was cancelled, and did not fail by itself just before; reason is that
// of its first failed process.
func stoppedStep(ctx context.Context, err error, reason string) bool {
	return err != nil && ctx.Err() != nil && (reason == cancelledReason || errors.Is(err, context.Canceled))
}

// savedGroup is what the running tasks had counted before a group of steps.
type savedGroup struct {
	start  time.Time
	frames []savedFrame
	// waits are those of the first step, which runs in this process.
	waits []stats.WaitSpan
}

type savedFrame struct {
	wait     time.Duration
	waitWhy  map[string]time.Duration
	spans    int
	exit     int
	reason   string
	observer func(stats.WaitSpan)
}

// saveGroup begins a group of steps: until endGroup the waits of the step in
// this process, run under the context returned, are kept from the observers of
// the running tasks, as only endGroup knows when no step of the group worked.
func (r *Runner) saveGroup(ctx context.Context) (*savedGroup, context.Context) {
	g := &savedGroup{start: time.Now()}
	observe := func(span stats.WaitSpan) { g.waits = append(g.waits, span) }
	for _, f := range r.frames {
		g.frames = append(g.frames, savedFrame{
			wait: f.use.Wait, waitWhy: maps.Clone(f.use.WaitWhy), spans: len(f.use.WaitSpans),
			exit: f.exit, reason: f.reason, observer: f.waitObserver,
		})
		f.waitObserver = observe
	}
	return g, context.WithValue(ctx, waitObserverKey{}, observe)
}

// endGroup counts the group in the running tasks: the work of every step, and
// as waits the time no step worked, in place of the waits of the first one.
func (r *Runner) endGroup(ctx context.Context, g *savedGroup, firstEnd time.Time, firstStopped bool, items []*alongsideItem) {
	runs := []stats.ItemRun{{Start: g.start, End: firstEnd, Waits: g.waits}}
	for _, it := range items {
		if !it.start.IsZero() {
			runs = append(runs, stats.ItemRun{Start: it.start, End: it.end, Waits: it.result.Use.WaitSpans})
		}
	}
	for i, f := range r.frames {
		was := g.frames[i]
		f.use.Wait, f.use.WaitWhy, f.use.WaitSpans = was.wait, was.waitWhy, slices.Clip(f.use.WaitSpans[:was.spans])
		f.waitObserver = was.observer
		if firstStopped {
			f.exit, f.reason = was.exit, was.reason // those of the step that failed
		}
		for _, it := range items {
			f.addItem(&it.result)
		}
	}
	for _, span := range stats.IdleWaits(runs) {
		r.recordWaitSpan(span, waitObserverFrom(ctx))
	}
}

// addItem counts in f a step another graft ran, its waits aside.
func (f *frame) addItem(res *gateItemResult) {
	if res.StepsHostSet {
		f.mixedStepHosts = f.mixedStepHosts || res.MixedStepHosts || f.stepsHostSet && f.stepsHost != res.StepsHost
		if !f.stepsHostSet {
			f.stepsHost, f.stepsHostSet = res.StepsHost, true
		}
	}
	f.steps += res.Steps
	f.pcSteps += res.PCSteps
	if res.Steps > 0 {
		use := res.Use
		use.Wait, use.WaitWhy, use.WaitSpans = 0, nil, nil
		f.use.Add(use)
	}
	if res.Stopped {
		return
	}
	if f.exit == 0 {
		f.exit = res.Exit
	}
	if f.reason == "" {
		f.reason = res.Reason
	}
}

// writeGateItem writes what the graft of it reads.
func (r *Runner) writeGateItem(it *alongsideItem, task string) error {
	if err := os.Mkdir(it.dir, 0o700); err != nil {
		return fmt.Errorf("a directory for %s: %w", it.source, err)
	}
	// The gate reports to the step that started it, for all of its steps.
	it.env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, childWaitEnv+"=") })
	if r.heavyPlace.Scope != "" {
		// Without it the step, back here, could not raise the ceiling of a
		// scope this process was alone in.
		it.env = append(it.env, HeldScopeEnv+"="+r.heavyPlace.Scope)
	}
	run, parent := stats.Run()
	return writeJSON(filepath.Join(it.dir, gateItemFile), gateItem{
		Run: run, Parent: parent, Admitted: r.heavy > 0 && !r.lightRemainder,
		Task: task, Number: it.number, Total: it.total, Top: r.top(r.frames[0].task), GateBase: r.GateBase, Extra: r.Extra,
		PastLoad: r.PastLoad, NewTree: r.NewTree, NoCache: r.NoCache, NoCacheInSteps: r.NoCacheInSteps, Done: r.done,
	})
}

func writeJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encoding %s: %w", filepath.Base(path), err)
	}
	return os.WriteFile(path, data, 0o600)
}

func readJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading the exchange with its process: %w", err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	return nil
}

// run runs the step in a graft of its own in root and reads its answer; one
// that gave none failed.
func (it *alongsideItem) run(ctx context.Context, graft, root string) {
	it.start = time.Now()
	err := it.runGraft(ctx, graft, root)
	it.end = time.Now()
	var result gateItemResult
	if readErr := readJSON(filepath.Join(it.dir, gateItemAnswer), &result); err == nil {
		err = readErr
	}
	if err != nil {
		result.Error = fmt.Sprintf("%s: no result: %v", it.source, err)
		result.Stopped = ctx.Err() != nil
		result.Exit = 1
	}
	it.result = result
}

func (it *alongsideItem) runGraft(ctx context.Context, graft, root string) error {
	out, err := os.OpenFile(filepath.Join(it.dir, gateItemOutput), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("a file for its output: %w", err)
	}
	cmd := exec.CommandContext(ctx, graft, GateItemCommand, it.dir)
	cmd.Args[0], cmd.Dir, cmd.Stdout, cmd.Stderr = "graft", root, out, out
	cmd.Env = it.env
	// The gate holds the other end: it closes also when the gate is killed.
	alive, err := cmd.StdinPipe()
	if err != nil {
		return errors.Join(fmt.Errorf("a pipe to its process: %w", err), out.Close())
	}
	defer alive.Close()
	proc.Reap(cmd)
	proc.StopOnCancel(cmd, localStopGrace, func(err error) { it.warnings = append(it.warnings, err) })
	return errors.Join(cmd.Run(), out.Close())
}

// printGateItem prints the output of the step and gives its failure.
func (r *Runner) printGateItem(it *alongsideItem) error {
	for _, warning := range it.warnings {
		fmt.Fprintf(r.Stderr, "graft: gate: stopping %s: %v\n", it.source, warning)
	}
	out, err := os.Open(filepath.Join(it.dir, gateItemOutput))
	if err == nil {
		_, err = io.Copy(r.Stdout, out)
		err = errors.Join(err, out.Close())
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(r.Stderr, "graft: gate: printing the output of %s: %v\n", it.source, err)
	}
	res := &it.result
	if res.Findings != "" && !strings.Contains(r.gateFindings, res.Findings) {
		r.gateFindings += res.Findings
	}
	if res.Error == "" {
		maps.Copy(r.done, res.Done)
		return nil
	}
	failure := errors.New(res.Error)
	if res.Refused {
		return &HeavyRefusalError{Err: failure}
	}
	return failure
}

// GateItem runs the step of a gate described in dir, the way the gate runs its
// own, until r.Stdin ends, and leaves its result there: a step that failed is an answer, not an
// error.
func (r *Runner) GateItem(ctx context.Context, dir string) error {
	var item gateItem
	if err := readJSON(filepath.Join(dir, gateItemFile), &item); err != nil {
		return fmt.Errorf("gate step: %w", err)
	}
	if r.Config.Tasks[item.Task] == nil {
		return fmt.Errorf("gate step: unknown task %q", item.Task)
	}
	host, err := userconfig.RemoteHeavySettings()
	if err != nil {
		return fmt.Errorf("reading user remote_heavy: %w", err)
	}
	if host == nil {
		return errors.New("gate step: the user's remote_heavy is gone")
	}
	if err := stats.JoinRun(item.Run, item.Parent); err != nil {
		return fmt.Errorf("gate step: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func(gate io.Reader) {
		if _, err := io.Copy(io.Discard, gate); err != nil {
			fmt.Fprintf(r.Stderr, "graft: gate step: stopping, the pipe to the gate broke: %v\n", err)
		}
		cancel()
	}(r.Stdin)
	if item.Admitted {
		r.heavy++
		defer func() { r.heavy-- }()
	}
	hostCopy := *host
	r.remoteHeavy, r.userRemote, r.remoteAsked, r.gateSplit = &hostCopy, true, true, true
	r.Stdin, r.Top, r.GateBase, r.Extra, r.PastLoad, r.NewTree = nil, item.Top, item.GateBase, item.Extra, item.PastLoad, item.NewTree
	r.NoCache, r.NoCacheInSteps = item.NoCache, item.NoCacheInSteps
	r.gateReasonsPrinted = map[string]bool{}
	maps.Copy(r.done, item.Done)
	ctx = context.WithValue(ctx, inGateContextKey{}, true)

	// The gate records itself; its frame here only collects.
	f := &frame{task: stats.GateTask, ctx: ctx, start: time.Now()}
	r.frames = append(r.frames, f)
	gs := gateStep{step: config.Step{Task: item.Task, Source: "task " + item.Task}, task: &config.Task{}}
	stepErr := r.runGateStep(ctx, &gs, item.Number, item.Total, nil, nil)
	stepErr = errors.Join(stepErr, r.leaveSplit())
	r.frames = r.frames[:len(r.frames)-1]

	res := gateItemResult{
		Use: f.use, Steps: f.steps, PCSteps: f.pcSteps, StepsHost: f.stepsHost, StepsHostSet: f.stepsHostSet,
		MixedStepHosts: f.mixedStepHosts, Exit: f.exit, Reason: f.reason, Done: r.done, Findings: r.gateFindings,
	}
	if stepErr != nil {
		var refused *HeavyRefusalError
		res.Error, res.Refused = stepErr.Error(), errors.As(stepErr, &refused)
		res.Stopped = stoppedStep(ctx, stepErr, f.reason)
	}
	return writeJSON(filepath.Join(dir, gateItemAnswer), res)
}
