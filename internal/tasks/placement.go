package tasks

import (
	"os/exec"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

// A local ticket can outlive several worker attempts. Snapshot its number
// before the wait starts, independently of the most recent worker.
type stepPlacement struct {
	last, local stats.Placement
	control     *stats.WorkerControl
	status      *stats.WorkerStatus
	waitEnd     time.Time
}

func (r *Runner) localPlacement() stats.Placement {
	if len(r.frames) == 0 {
		var p stats.Placement
		return p.Next()
	}
	p := &r.frames[len(r.frames)-1].placement
	if p.local.StepID != "" && p.last.StepID == "" {
		// The outer PC admission belongs to the coordinator's attempt.
		p.last = p.local
	} else {
		p.local = p.last.Next()
	}
	return p.local
}

// The gate can acquire its first ticket inside a nested task. Mark it
// only when consumed. An earlier withdrawal left the gate unadmitted.
func (r *Runner) markLocalWinner(f *frame) {
	for _, owner := range r.frames {
		if (owner == f || owner.task == stats.GateTask) && owner.firstLocal.StepID == "" {
			owner.firstLocal = f.placement.local
		}
	}
}

// The whole-gate admission belongs to the gate frame, while its first
// configured task writes steps from its own frame. Pass the unused local
// ticket into that task so its first local step can be linked to the gate.
func (r *Runner) inheritGatePlacement(f *frame) {
	if r.gateSplit || len(r.frames) == 0 {
		return
	}
	gate := r.frames[len(r.frames)-1]
	if gate.task != stats.GateTask || gate.firstLocal.StepID == "" || gate.placement.local != gate.firstLocal {
		return
	}
	f.firstLocal = gate.firstLocal
	f.placement.local = gate.firstLocal
}

func (r *Runner) workerPlacement(cmd *exec.Cmd, control *workerControl) {
	p := &r.frames[len(r.frames)-1].placement
	result := r.remoteStatuses[cmd]
	p.waitEnd = result.waitEnd
	if result.valid {
		p.status = &result.status
	}
	if control != nil {
		answer := "CANCEL"
		if control.goSent.Load() {
			answer = "GO"
		}
		p.control = &stats.WorkerControl{Ready: control.readyAt.Load() != nil, Answer: answer, WriteFailed: control.writeErr != nil}
	}
}

func (p *stepPlacement) fill(rec *stats.Record) {
	if rec.Host == "" {
		rec.Placement = p.local
		if p.local.StepID == "" && p.last.StepID != "" {
			// A fallback under an existing gate admission has no new ticket.
			rec.Placement = p.last.Next()
		}
		p.local = stats.Placement{}
		return
	}
	rec.Placement, rec.Control, rec.WorkerStatus = p.last, p.control, p.status
	rec.HostWaitEnd = p.waitEnd
	if span, ok := p.status.QueueInterval(p.waitEnd); ok {
		rec.HostWaits = []stats.WaitSpan{span}
	}
}
