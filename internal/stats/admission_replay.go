package stats

import (
	"slices"
	"time"
)

// Calibrate each head against the preceding decision. A queue-only
// refusal leaves no service to delay the next ticket.
type queueHead struct {
	entry, end time.Time
	refused    bool
}

func (a *admission) head() queueHead {
	entry := a.QueueAt
	if entry.IsZero() {
		entry = a.Time.Add(-time.Duration(a.WaitedS * 1e9))
	}
	return queueHead{entry, a.Time, a.Verdict == "refused"}
}

// replayQueue returns the total delay of admitted tickets if the queue
// was initially occupied until busyUntil. With no change the recorded
// starts must be reproduced exactly, including gaps and overlapping waits.
func replayQueue(heads []queueHead, busyUntil time.Time) time.Duration {
	var previous time.Time
	var displacement time.Duration
	for _, h := range heads {
		start := h.entry
		if previous.After(start) {
			start = previous
		}
		if h.refused {
			if h.end.After(busyUntil) {
				busyUntil = h.end
			}
		} else {
			service := h.end.Sub(start)
			if busyUntil.Before(start) {
				busyUntil = start
			}
			busyUntil = busyUntil.Add(service)
			displacement += busyUntil.Sub(h.end)
		}
		previous = h.end
	}
	return displacement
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
