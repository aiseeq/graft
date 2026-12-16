package stats

import (
	"slices"
	"time"
)

// Service is observed separately from the terminal timestamp. A load
// queue has one head, irrespective of how many jobs can run afterwards.
type queueHead struct {
	entry, end time.Time
	service    time.Duration
	refused    bool
	quiet      []WaitSpan
}

func (a *admission) head() queueHead {
	v := a.totals()
	h := queueHead{entry: a.QueueAt, end: a.Time, service: v.Wait - v.Queue - v.Quiet, refused: a.Verdict == "refused"}
	for _, span := range a.Spans {
		if span.Why == "quiet" {
			h.quiet = append(h.quiet, span)
		}
	}
	return h
}

// Quiet closes the queue during fixed wall-clock intervals. Only pause
// service for the part still ahead when this head gets its turn. A later
// start can absorb a pause, unlike an increase in service duration.
func (h queueHead) finish(start time.Time) time.Time {
	remaining := h.service
	for _, pause := range h.quiet {
		if !pause.End.After(start) {
			continue
		}
		work := max(0, pause.Start.Sub(start))
		if work > remaining {
			break
		}
		remaining -= work
		start = pause.End
	}
	return start.Add(remaining)
}

// QueueReplay compares simulated and observed admissions. Missing entries
// in older logs are counted separately from contradictory timestamps.
type QueueReplay struct {
	Displacement              time.Duration
	Admitted, Errors, Missing int
}

// Input is in decision order. Check that order before sorting by arrival.
// A refusal has an absolute deadline and cannot hold a delayed head past it.
func replayQueue(heads []queueHead, busyUntil time.Time) QueueReplay {
	var r QueueReplay
	var previous time.Time
	fifo := make([]queueHead, 0, len(heads))
	for _, h := range heads {
		switch {
		case h.entry.IsZero():
			r.Missing++
			continue
		case h.end.Before(h.entry) || h.service < 0:
			r.Errors++
			continue
		case h.refused && h.service < 10*time.Millisecond:
			// Queue-only refusals never owned the head.
			continue
		case h.entry.Before(previous):
			r.Errors++
		}
		previous = h.entry
		fifo = append(fifo, h)
	}
	slices.SortStableFunc(fifo, func(a, b queueHead) int { return a.entry.Compare(b.entry) })
	for _, h := range fifo {
		start := h.entry
		if busyUntil.After(start) {
			start = busyUntil
		}
		finish := h.finish(start)
		if h.refused {
			if finish.After(h.end) {
				finish = h.end
			}
			if finish.After(busyUntil) {
				busyUntil = finish
			}
			continue
		}
		busyUntil = finish
		r.Admitted++
		r.Displacement += finish.Sub(h.end).Abs()
	}
	return r
}

// Sweep actual intervals. A queue second contributes to Behind only
// while an admitted ticket is at the head. Never assign quiet time or
// guess the order of the reasons in an old record.
type queueEvent struct {
	at     time.Time
	change int
	group  string
}

func addQueueEvents(events []queueEvent, spans []WaitSpan, previous time.Time, group string) []queueEvent {
	for _, s := range spans {
		start, owner := s.Start, group
		switch s.Why {
		case "quiet":
			continue
		case "queue":
			owner = ""
		default:
			if start.Before(previous) {
				start = previous
			}
		}
		if s.End.After(start) {
			events = append(events, queueEvent{start, 1, owner}, queueEvent{s.End, -1, owner})
		}
	}
	return events
}

func (r *AdmissionReport) attributeFollowers(events []queueEvent) {
	slices.SortFunc(events, func(a, b queueEvent) int { return a.at.Compare(b.at) })
	var at time.Time
	var followers int
	heads := make(map[string]int)
	for _, e := range events {
		if followers > 0 && len(heads) == 1 && e.at.After(at) {
			for group := range heads {
				total := r.Groups[group]
				total.Behind += e.at.Sub(at) * time.Duration(followers)
				r.Groups[group] = total
			}
		}
		at = e.at
		if e.group == "" {
			followers += e.change
		} else {
			heads[e.group] += e.change
			if heads[e.group] == 0 {
				delete(heads, e.group)
			}
		}
	}
}
