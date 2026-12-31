package stats

import (
	"cmp"
	"slices"
	"time"
)

// ItemRun is one of several parts of a task that ran at the same time.
type ItemRun struct {
	Start, End time.Time
	Waits      []WaitSpan
}

// IdleWaits are the waits of runs while none of them worked, each moment in
// one span: the task as a whole waited only then.
func IdleWaits(runs []ItemRun) []WaitSpan {
	var taken []WaitSpan
	for _, run := range runs {
		taken = append(taken, cutSpan(WaitSpan{Start: run.Start, End: run.End}, run.Waits)...)
	}
	var idle []WaitSpan
	for _, run := range runs {
		for _, wait := range run.Waits {
			free := cutSpan(wait, taken)
			idle = append(idle, free...)
			taken = append(taken, free...)
		}
	}
	slices.SortFunc(idle, func(a, b WaitSpan) int { return a.Start.Compare(b.Start) })
	return idle
}

// cutSpan is what holes leave of span.
func cutSpan(span WaitSpan, holes []WaitSpan) []WaitSpan {
	parts := []WaitSpan{span}
	for _, hole := range holes {
		var left []WaitSpan
		for _, p := range parts {
			before, after := p, p
			if hole.Start.Before(p.End) {
				before.End = hole.Start
			}
			if hole.End.After(p.Start) {
				after.Start = hole.End
			}
			switch {
			case !hole.End.After(hole.Start) || before == p || after == p:
				left = append(left, p) // the hole is empty, after p or before it
			default:
				left = appendSpan(appendSpan(left, before), after)
			}
		}
		parts = left
	}
	return slices.DeleteFunc(parts, func(p WaitSpan) bool { return !p.End.After(p.Start) })
}

func appendSpan(spans []WaitSpan, span WaitSpan) []WaitSpan {
	if span.End.After(span.Start) {
		return append(spans, span)
	}
	return spans
}

// WaitSpan is an interval spent waiting, with its cause.
type WaitSpan struct {
	Start time.Time
	End   time.Time
	Why   string
}

// NewWaitSpan constructs one measured interval.
func NewWaitSpan(start, end time.Time, why string) WaitSpan {
	return WaitSpan{Start: start, End: end, Why: why}
}

// UnionWaits counts overlapping intervals once, assigning each part to the
// first interval covering it. Keep the original spans for an enclosing task.
func (s *Usage) UnionWaits() {
	if len(s.WaitSpans) == 0 {
		return
	}
	spans := slices.Clone(s.WaitSpans)
	slices.SortFunc(spans, func(a, b WaitSpan) int {
		if c := a.Start.Compare(b.Start); c != 0 {
			return c
		}
		if c := a.End.Compare(b.End); c != 0 {
			return c
		}
		return cmp.Compare(a.Why, b.Why)
	})
	s.Wait = 0
	s.WaitWhy = make(map[string]time.Duration)
	var end time.Time
	for _, span := range spans {
		start := span.Start
		if start.Before(end) {
			start = end
		}
		if !span.End.After(start) {
			continue
		}
		d := span.End.Sub(start)
		s.Wait += d
		s.WaitWhy[span.Why] += d
		end = span.End
	}
}

// Own is the part of Wall the run neither waited nor had a step on another
// machine.
func (s Usage) Own() time.Duration {
	waits, away := Usage{WaitSpans: s.WaitSpans}, Usage{WaitSpans: slices.Concat(s.WaitSpans, s.HostSpans)}
	waits.UnionWaits()
	away.UnionWaits()
	return max(0, s.Wall-s.Wait-(away.Wait-waits.Wait))
}
