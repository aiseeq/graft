package tasks

import (
	"context"
	"fmt"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// WaitGateRush is the gate's entry check before the CLI raises modules.
// The runner plans the gate again when it runs, after any module changes.
func (r *Runner) WaitGateRush(ctx context.Context) (bool, error) {
	r.rushLightGate = false
	spans, err := r.waitRush(ctx, r.project(), stats.GateTask, func() (bool, error) {
		steps, err := r.gateSteps(ctx)
		if err != nil || len(steps) == 0 {
			return len(steps) == 0, err
		}
		key, err := lightGateKey(r.Config)
		if err != nil {
			return false, fmt.Errorf("encoding gate config key: %w", err)
		}
		r.rushLightGate = r.lightGate(ctx, key, true)
		return r.rushLightGate, nil
	})
	return len(spans) > 0, err
}

// gatePlanAfterRush reads the gate again when it waited, since the work
// tree may have changed during the hold.
func (r *Runner) gatePlanAfterRush(ctx context.Context, steps []gateStep, advisory func(string) bool) ([]gateStep, bool, []stats.WaitSpan, error) {
	if r.rushLightGate {
		r.rushLightGate = false
		return steps, r.lightGate(ctx, r.gateKey, true), nil, nil
	}
	light := false
	spans, err := r.waitRush(ctx, r.project(), stats.GateTask, func() (bool, error) {
		light = r.lightGate(ctx, r.gateKey, true)
		return light, nil
	})
	if err != nil || len(spans) == 0 {
		return steps, light, spans, err
	}
	steps, err = r.gateSteps(ctx)
	if err != nil || len(steps) == 0 {
		return steps, light, spans, err
	}
	return steps, light, spans, r.preflightGate(steps, advisory)
}

// WaitTaskRush checks a task graph before a caller takes an outer lock.
// Runner.run performs the same check after the task's cache lookup.
func (r *Runner) WaitTaskRush(ctx context.Context, name string) error {
	t := r.task(name)
	if t == nil || !r.heavyGraph(name, t) {
		return nil
	}
	spans, err := r.waitRush(ctx, r.project(), name, nil)
	r.recordRushWait(spans)
	return err
}

func (r *Runner) waitRush(ctx context.Context, dir, name string, light func() (bool, error)) ([]stats.WaitSpan, error) {
	// A light gate lets the tasks in its graph run under its local slot.
	if r.heavy > 0 {
		return nil, nil
	}
	return r.rushRun().Wait(ctx, dir, name, r.Stderr, light)
}

func (r *Runner) heavyGraph(name string, t *config.Task) bool {
	heavy := false
	r.visitTaskGraph(t.Run, t, name, func(_ string, task *config.Task, _ []config.Step) {
		heavy = heavy || task.Heavy
	})
	return heavy
}

func (r *Runner) recordRushWait(spans []stats.WaitSpan) {
	for _, span := range spans {
		r.waitedBetween(span.Why, span.Start, span.End)
	}
}

func (r *Runner) rushRun() *loadgate.RushRun {
	if r.Rush == nil {
		r.Rush = &loadgate.RushRun{}
	}
	return r.Rush
}

func (r *Runner) startRushRun() { r.rushRun().Start() }

func (r *Runner) recordRushEntry(f *frame, spans []stats.WaitSpan) {
	if len(spans) > 0 {
		f.start = spans[0].Start
		r.recordRushWait(spans)
	}
}
