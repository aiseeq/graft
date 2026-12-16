package stats

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// The PC journal is an offline copy. Match across machines by key only,
// including earlier decisions for steps selected by the local window.
func (r *AdmissionReport) loadPC(path string, ts traces) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("reading PC admissions: %w", err)
	}
	return scanJournal(path, time.Time{}, func(line []byte) {
		if !bytes.Contains(line, []byte(`"step_id"`)) {
			return
		}
		var a admission
		if json.Unmarshal(line, &a) != nil || a.Time.IsZero() {
			r.Malformed++
			return
		}
		t := ts[a.StepID]
		if t == nil || (a.Verdict != "admitted" && a.Verdict != "refused" && a.Verdict != "withdrawn") {
			return
		}
		s := t.steps[a.Attempt]
		if s == nil || s.Host == "" {
			return
		}
		// A duplicated terminal decision cannot establish unique bounds.
		if s.pcWait != nil || a.QueueAt.IsZero() || a.Time.Before(a.QueueAt) {
			s.pcWait = &WaitSpan{}
			return
		}
		s.pcWait = &WaitSpan{Start: a.QueueAt, End: a.Time, Why: "host"}
	})
}

// Earlier host_waits could start at transport launch. They are never
// evidence of queue entry. A partial union would understate caller wait.
func (t *placementTrace) callerWait(local []WaitSpan) (time.Duration, bool) {
	if t.missingBounds {
		return 0, false
	}
	use := Usage{WaitSpans: local}
	for _, s := range t.steps {
		if s.Host == "" {
			continue
		}
		if s.HostWaitEnd.IsZero() {
			return 0, false
		}
		span, known := s.WorkerStatus.QueueInterval(s.HostWaitEnd)
		if s.pcWait != nil {
			// Prefer the actual PC admission duration to the transport's
			// queue_wait_ms, which may include the READY handshake.
			if s.pcWait.Start.IsZero() {
				return 0, false
			}
			span = hostInterval(s.HostWaitEnd, s.pcWait.End.Sub(s.pcWait.Start))
		} else if !known {
			return 0, false
		}
		use.WaitSpans = append(use.WaitSpans, span)
	}
	use.UnionWaits()
	return use.Wait, true
}
