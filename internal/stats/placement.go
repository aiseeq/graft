package stats

import (
	"crypto/rand"
	"time"
)

// Placement identifies an attempt within one logical step. Local and
// remote attempts share the sequence, even when their waits overlap.
type Placement struct {
	StepID  string `json:"step_id,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
}

// Next starts a step on first use. IDs must be independent of the run:
// one process can run the same step more than once, even concurrently.
func (p *Placement) Next() Placement {
	if p.StepID == "" {
		p.StepID = rand.Text()
	}
	p.Attempt++
	return *p
}

// WorkerStatus is the validated status file, including the distinction
// between a payload exiting 125 and a refusal before start.
type WorkerStatus struct {
	Reason      string `json:"reason"`
	Stage       string `json:"stage"`
	QueueWaitMS int64  `json:"queue_wait_ms"`
	QueueAt     string `json:"queue_at,omitempty"`
	QueueEnd    string `json:"queue_end,omitempty"`
	Started     bool   `json:"started"`
	Exit        int    `json:"exit"`
}

// WorkerControl records what the coordinator saw and tried to send.
// Local admission may prompt CANCEL even before READY.
type WorkerControl struct {
	Ready       bool   `json:"ready"`
	Answer      string `json:"answer"`
	WriteFailed bool   `json:"write_failed,omitempty"`
}

// QueueInterval returns only worker-observed endpoints. Duration-only
// statuses cannot locate the queue relative to a concurrent local ticket.
func (s *WorkerStatus) QueueInterval() (WaitSpan, bool) {
	if s == nil || s.QueueAt == "" || s.QueueEnd == "" {
		return WaitSpan{}, false
	}
	from, firstErr := time.Parse(time.RFC3339Nano, s.QueueAt)
	to, lastErr := time.Parse(time.RFC3339Nano, s.QueueEnd)
	valid := firstErr == nil && lastErr == nil && !from.IsZero() && !to.Before(from)
	return NewWaitSpan(from, to, "host"), valid
}
