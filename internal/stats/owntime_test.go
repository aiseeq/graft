package stats

import (
	"testing"
	"time"
)

// Time in the queue of the host is in both lists and counts once; so do two
// steps there side by side.
func TestOwnTime(t *testing.T) {
	at := time.Now()
	span := func(from, to int) WaitSpan {
		return NewWaitSpan(at.Add(time.Duration(from)*time.Second), at.Add(time.Duration(to)*time.Second), "host")
	}
	for name, c := range map[string]struct {
		waits, host []WaitSpan
		want        time.Duration
	}{
		"all here":               {nil, nil, 100 * time.Second},
		"a wait":                 {[]WaitSpan{span(0, 30)}, nil, 70 * time.Second},
		"a step there":           {nil, []WaitSpan{span(10, 60)}, 50 * time.Second},
		"queued there first":     {[]WaitSpan{span(10, 40)}, []WaitSpan{span(10, 60)}, 50 * time.Second},
		"two there side by side": {nil, []WaitSpan{span(10, 60), span(20, 80)}, 30 * time.Second},
		"longer than the run":    {nil, []WaitSpan{span(0, 200)}, 0},
	} {
		use := Usage{Wall: 100 * time.Second, WaitSpans: c.waits, HostSpans: c.host}
		use.UnionWaits()
		if got := use.Own(); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
