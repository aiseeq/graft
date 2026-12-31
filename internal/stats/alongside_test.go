package stats

import (
	"slices"
	"testing"
	"time"
)

// TestAlongsideWait: parts of a task that ran at the same time make it wait
// only while none of them worked, and each moment counts once.
func TestAlongsideWait(t *testing.T) {
	t.Parallel()
	zero := time.Unix(1000, 0)
	at := func(s int) time.Time { return zero.Add(time.Duration(s) * time.Second) }
	span := func(a, b int, why string) WaitSpan { return NewWaitSpan(at(a), at(b), why) }
	run := func(a, b int, waits ...WaitSpan) ItemRun { return ItemRun{Start: at(a), End: at(b), Waits: waits} }
	for _, tc := range []struct {
		name string
		runs []ItemRun
		want []WaitSpan
	}{
		{"one waits while the other works", []ItemRun{run(0, 27), run(0, 24, span(0, 10, "host"))}, nil},
		{"both wait", []ItemRun{run(0, 37, span(0, 10, "host")), run(0, 24, span(0, 10, "host"))}, []WaitSpan{span(0, 10, "host")}},
		{"one waits on after the other ended", []ItemRun{run(0, 27), run(0, 114, span(0, 100, "host"))}, []WaitSpan{span(27, 100, "host")}},
		{"waits of two causes", []ItemRun{run(0, 30, span(0, 10, "load")), run(0, 30, span(0, 15, "host"))}, []WaitSpan{span(0, 10, "load")}},
		{"a wait inside a wait", []ItemRun{run(0, 30, span(0, 20, "host"), span(5, 8, "lock"))}, []WaitSpan{span(0, 20, "host")}},
		{"work between two waits", []ItemRun{run(0, 30, span(0, 5, "host"), span(20, 25, "host")), run(0, 30, span(0, 25, "host"))}, []WaitSpan{span(0, 5, "host"), span(20, 25, "host")}},
		{"an empty wait", []ItemRun{run(0, 5, span(2, 2, "host"))}, nil},
		{"three", []ItemRun{run(0, 9, span(0, 9, "a")), run(0, 9, span(0, 6, "b")), run(0, 9, span(0, 3, "c"), span(4, 9, "c"))}, []WaitSpan{span(0, 3, "a"), span(4, 6, "a")}},
	} {
		if got := IdleWaits(tc.runs); !slices.Equal(got, tc.want) {
			t.Errorf("%s: idle %v, want %v", tc.name, got, tc.want)
		}
	}
}
