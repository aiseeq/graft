package tasks

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// gateStepMarker, the first argument of goCheckScript and a newline are the
// line each step starts with.
const gateStepMarker = "\x1egraft-gate-step:"

// goCheckScript runs pairs of a module directory and a go check in turn up
// to the first that fails, whose exit is its own. All output goes to stderr,
// the stream of the markers, so that each line stays with its step.
const goCheckScript = `exec >&2
id=$1; shift
while [ "$#" -gt 0 ]; do
  printf '\036graft-gate-step:%s\n' "$id"
  (CDPATH= cd -- "$1" && exec $2) || exit
  shift 2
done`

// goCheckGroup is the gate's built-in go checks in a row that go to the
// user's host as one command: one wait in its queue for all of them.
type goCheckGroup struct {
	steps         []gateStep
	number, total int // of the first step in the gate
	git           bool
	marker        string      // random, so no check can print it
	dirs          []string    // the script's pairs, sent as they are: a directory may hold ${
	starts        []time.Time // of the steps the host has started
	stdout        io.Writer
	sameOutput    bool
}

// goCheckGroupSize is how many of the gate's next steps can go to the host
// as one command. Under when: busy each step is priced on its own.
func (r *Runner) goCheckGroupSize(steps []gateStep) (int, error) {
	if !r.gateSplit || !r.pcFirst() || r.remoteDown != "" {
		return 0, nil
	}
	for i := range steps {
		gs := &steps[i]
		if !gs.builtin || !builtinGateGoCheck(gs.step) {
			return i, nil
		}
		remote, _, err := r.gateStepPlacement(gs.step, gs.task, stats.GateTask, true)
		if err != nil {
			return 0, gateStepFailure(gs, gs.step.Source, err)
		}
		if !remote {
			return i, nil // the ordinary path of the step says why
		}
	}
	return len(steps), nil
}

// runGoCheckGroup runs group, whose first step is the gate's number, on the
// host. When the host does not run it, each step runs here as it would
// alone. When a step wrote files there, or used Git without run_git, which
// one did is not known: each goes again on its own, as a step outside a
// group, and only the one that does it again stays here from then on.
func (r *Runner) runGoCheckGroup(ctx context.Context, group []gateStep, number, total int) error {
	frame := r.frames[len(r.frames)-1]
	fmt.Fprintln(r.Stdout, gateHeader(group[0].step.Source, number, total))
	at := 0 // the step that runs, the one to name when the group fails
	here := func(why string, busy bool) error {
		for at = range group {
			gs := &group[at]
			if at > 0 {
				frame.placement = stepPlacement{}
				fmt.Fprintln(r.Stdout, gateHeader(gs.step.Source, number+at, total))
			}
			if err := r.rerunGateStepHere(ctx, frame, why, gs.step, gs.task, nil, true, busy); err != nil {
				return err
			}
		}
		return nil
	}
	oneByOne := false
	rerun := func(why string, busy bool) error {
		if oneByOne = rememberedHostReason(why); oneByOne {
			return nil
		}
		return here(why, busy)
	}
	prior := r.snapshotFrameResults()
	wasRemote, remote, started, err := r.admitGateStep(ctx, frame, group[0].step, group[0].task, true)
	if err != nil {
		return gateStepFailure(&group[0], group[0].step.Source, err)
	}
	if remote {
		at, err = r.goChecksOnHost(ctx, group, number, total)
	} else {
		err = here(frame.stepHere, false)
	}
	if err = r.finishGateStep(ctx, frame, wasRemote, remote, started, err, rerun); err != nil {
		return gateStepFailure(&group[at], group[at].step.Source, err)
	}
	if !oneByOne {
		return nil
	}
	restoreFrameResults(prior)
	for i := range group {
		frame.placement = stepPlacement{}
		if err := r.runGateStep(ctx, &group[i], number+i, total, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// goChecksOnHost sends group as one step and returns the index of the last
// step that started.
func (r *Runner) goChecksOnHost(ctx context.Context, group []gateStep, number, total int) (int, error) {
	id := rand.Text()
	g := &goCheckGroup{
		steps: group, number: number, total: total, marker: gateStepMarker + id + "\n",
		stdout: r.Stdout, sameOutput: sameOutputWriter(r.Stdout, r.Stderr),
	}
	// The group starts in the root; gateSteps gives all of them one env.
	task := &config.Task{Env: group[0].task.Env}
	var sources []string
	for i := range group {
		gs := &group[i]
		dir, err := filepath.Rel(r.taskDir(task), r.taskDir(gs.task))
		if err != nil {
			return 0, fmt.Errorf("module directory of %s: %w", gs.step.Source, err)
		}
		// "./": cd reads a bare - as the previous directory.
		g.dirs = append(g.dirs, "./"+filepath.ToSlash(dir), strings.Join(gs.step.Argv, " "))
		sources = append(sources, gs.step.Source)
		g.git = g.git || r.shouldRunGit(gs.step.Argv, gs.task)
	}
	step := config.Step{Argv: []string{"sh", "-c", goCheckScript, "graft-go-checks", id}, Source: strings.Join(sources, ", ")}
	_, threads, err := r.threads(step, task)
	if err != nil {
		return 0, err
	}
	frame := r.frames[len(r.frames)-1]
	previousKey := frame.hostWroteKey
	frame.hostWroteKey = r.hostWroteKey(group[0].step, group[0].task)
	r.goChecks = g
	defer func() { r.goChecks, frame.hostWroteKey = nil, previousKey }()
	err = r.placedStep(ctx, step, task, nil, threads, false)
	return g.last(), err
}

// started takes a marker of the group's next step: its gate line shows when
// it starts, and a failure's reason is of its own output.
func (g *goCheckGroup) started(w *hostWrites) error {
	if len(g.starts) == len(g.steps) {
		return nil
	}
	g.starts = append(g.starts, time.Now())
	if i := g.last(); i > 0 {
		dst := g.stdout
		if g.sameOutput {
			dst = w.dst // behind the lock of the command's output
		}
		if _, err := fmt.Fprintln(dst, gateHeader(g.steps[i].step.Source, g.number+i, g.total)); err != nil {
			return fmt.Errorf("writing the gate's step line: %w", err)
		}
	}
	if w.tail != nil {
		w.tail.reset()
	}
	return nil
}

func (g *goCheckGroup) last() int { return max(len(g.starts)-1, 0) }

// measureGoChecks runs the group's command and records each step the host
// started: the first with the wait for the host, the last with the exit. A
// run whose steps go again is one record of them all.
func (r *Runner) measureGoChecks(ctx context.Context, cmd *exec.Cmd, source string, remoteStderr *bytes.Buffer) error {
	g := r.goChecks
	g.starts = nil // of an earlier attempt
	release := r.holdRecords()
	began := time.Now()
	_, err := r.measureWithCapture(ctx, cmd, source, true, remoteStderr)
	held := release()
	if len(held) == 0 {
		return err // it did not start
	}
	rec := held[0]
	if w := r.hostLists[cmd]; w != nil && len(w.files)+len(w.git) > 0 {
		r.recordStep(source, rec.use, rec.code, rec.reason)
		return err
	}
	if err == nil && len(g.starts) < len(g.steps) {
		err = fmt.Errorf("%s exited 0, but of %d go checks sent as one command it told of the start of %d: %q is not checked (the run command must pass on stderr)",
			r.remoteHeavy.Host, len(g.steps), len(g.starts), g.steps[len(g.starts)].step.Source)
		rec.code, rec.reason = 1, err.Error()
	}
	frame := r.frames[len(r.frames)-1]
	placement, key := frame.placement, frame.hostWroteKey
	defer func() { frame.placement, frame.hostWroteKey = placement, key }()
	from, last := time.Duration(0), g.last()
	for i := range g.steps[:last+1] {
		gs := &g.steps[i]
		use := rec.use
		if i > 0 {
			// The wait, the queue ticket and the cost of the sender are the
			// first step's; the host's load is of them all.
			use = stats.Usage{LoadStart: use.LoadStart, LoadMax: use.LoadMax, LoadKnown: use.LoadKnown}
			frame.placement = stepPlacement{}
		}
		to, code, reason := rec.use.Wall, rec.code, rec.reason
		if i < last {
			to, code, reason = min(g.starts[i+1].Sub(began), to), 0, ""
		}
		use.Wall, from = to-from, to
		frame.hostWroteKey = r.hostWroteKey(gs.step, gs.task)
		r.recordStep(gs.step.Source, use, code, reason)
	}
	return err
}
