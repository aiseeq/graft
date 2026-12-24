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
	return r.waitGateRush(ctx, r.waitRush)
}

func (r *Runner) waitGateRush(ctx context.Context, wait func(context.Context, string, string, func() (bool, error)) ([]stats.WaitSpan, error)) (bool, error) {
	steps, err := r.gateSteps(ctx)
	if err != nil || len(steps) == 0 {
		return false, err
	}
	key, err := lightGateKey(r.Config)
	if err != nil {
		return false, fmt.Errorf("encoding gate config key: %w", err)
	}
	// The gate plans and checks again after module changes. A light gate
	// that becomes heavy still needs to pass the rush entry check.
	if r.lightGate(ctx, key, true) {
		return false, nil
	}
	spans, err := wait(ctx, r.project(), stats.GateTask, nil)
	r.recordRushWait(ctx, spans)
	return len(spans) > 0, err
}

// gatePlanAfterRush reads the gate again when it waited, since the work
// tree may have changed during the hold.
func (r *Runner) gatePlanAfterRush(ctx context.Context, steps []gateStep, advisory func(string) bool) ([]gateStep, bool, []stats.WaitSpan, error) {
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
	r.recordRushWait(ctx, spans)
	return err
}

// waitRunRush is that check before the task's frame opens: only a wait that
// failed is recorded here, the frame records the others.
func (r *Runner) waitRunRush(ctx context.Context, name string, t *config.Task) ([]stats.WaitSpan, error) {
	if !r.heavyGraph(name, t) || r.LightByHistory[name] {
		return nil, nil
	}
	spans, err := r.waitRush(ctx, r.project(), name, nil)
	if err != nil {
		r.recordRushWait(ctx, spans)
		return nil, err
	}
	return spans, nil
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
	r.visitTaskGraph(t.Run, t, name, true, func(_ string, task *config.Task, _ []config.Step) {
		heavy = heavy || task.Heavy
	})
	return heavy
}

func (r *Runner) visitServiceBuilds(step config.Step, visit func(string)) {
	if step.ServiceAction != "start" && step.ServiceAction != "restart" {
		return
	}
	if step.ServiceName != "" {
		if service := r.Config.Services[step.ServiceName]; service != nil {
			visit(service.Build)
		}
		return
	}
	for _, service := range r.Config.Services {
		visit(service.Build)
	}
}

func (r *Runner) recordRushWait(ctx context.Context, spans []stats.WaitSpan) {
	for _, span := range spans {
		r.waitedBetweenContext(ctx, span)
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
		r.recordRushWait(f.ctx, spans)
	}
}
