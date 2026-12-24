package stats

import (
	"crypto/rand"
	"encoding/json"
	"math"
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

// ValidStepID reports whether id can be a StepID received from another
// graft. It becomes a file name, so it holds no separators and no dots.
func ValidStepID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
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
	// Error is the worker's own words about its refusal, if it has any.
	Error string `json:"error,omitempty"`
	// StagesMS are the worker's own stages before the command, by name in
	// milliseconds. graft keeps them as they came: they may overlap, and a
	// value it cannot read says nothing about how the command ended.
	StagesMS json.RawMessage `json:"stages_ms,omitempty"`
}

// WorkerControl records what the coordinator saw and tried to send.
// Local admission may prompt CANCEL even before READY.
type WorkerControl struct {
	Ready       bool   `json:"ready"`
	Answer      string `json:"answer"`
	WriteFailed bool   `json:"write_failed,omitempty"`
}

// QueueInterval places the worker's duration on the coordinator clock.
// Never mix a PC timestamp with a local one, even on synchronized hosts.
func (s *WorkerStatus) QueueInterval(received time.Time) (WaitSpan, bool) {
	if s == nil || received.IsZero() {
		return WaitSpan{}, false
	}
	if s.QueueAt == "" && s.QueueEnd == "" {
		// A duration-only status is usable with a recorded local receipt.
		if s.QueueWaitMS <= 0 || s.QueueWaitMS > math.MaxInt64/int64(time.Millisecond) {
			return WaitSpan{}, false
		}
		return hostInterval(received, time.Duration(s.QueueWaitMS)*time.Millisecond), true
	}
	from, firstErr := time.Parse(time.RFC3339Nano, s.QueueAt)
	to, lastErr := time.Parse(time.RFC3339Nano, s.QueueEnd)
	valid := firstErr == nil && lastErr == nil && !from.IsZero() && !to.Before(from)
	return hostInterval(received, to.Sub(from)), valid
}

func hostInterval(received time.Time, duration time.Duration) WaitSpan {
	return NewWaitSpan(received.Add(-duration), received, "host")
}
