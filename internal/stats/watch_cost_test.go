package stats

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// A long step is mostly watched, not run: what the watching reads is its cost
// on this machine.
func TestWatchReadsNoMoreThanItNeeds(t *testing.T) {
	for name, tc := range map[string]struct {
		treeEvery, loadEvery time.Duration
		treeErr              error
		cost                 time.Duration
		trees, loads         int
	}{
		"a step here":               {watchInterval, loadInterval, nil, 0, 71, 32},
		"a tree that costs 40 ms":   {watchInterval, loadInterval, nil, 40 * time.Millisecond, 15, 16},
		"a tree that costs 1 s":     {watchInterval, loadInterval, nil, time.Second, 6, 7},
		"a client of another host":  {clientInterval, 0, nil, 0, 7, 0},
		"no tree, the load goes on": {watchInterval, loadInterval, ErrNoTree, 0, 1, 32},
		"a client without a tree":   {clientInterval, 0, ErrNoTree, 0, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var trees, loads int
				p := sampler{
					tc.treeEvery, tc.loadEvery,
					func(int, bool) (treeNow, error) { trees++; time.Sleep(tc.cost); return treeNow{mem: 7}, tc.treeErr },
					func() (float64, error) { loads++; return float64(loads), nil },
				}
				stop, got := make(chan struct{}), make(chan Sample, 1)
				go func() { got <- p.run(1, stop) }()
				time.Sleep(30*time.Second + watchInterval/2)
				synctest.Wait()
				close(stop)
				s := <-got
				if trees != tc.trees || loads != tc.loads {
					t.Errorf("in 30s: %d tree and %d load readings, want %d and %d", trees, loads, tc.trees, tc.loads)
				}
				if s.TreeMem != 7 || !errors.Is(s.TreeErr, tc.treeErr) {
					t.Errorf("tree memory %d, %v", s.TreeMem, s.TreeErr)
				}
				if s.LoadKnown != (tc.loads > 0) || s.LoadErr != nil || s.LoadMax != float64(tc.loads) {
					t.Errorf("load %+v", s)
				}
			})
		})
	}
}

// TestWatchReadsTheLoadAtTheEnd: a load that rose after the last turn is in
// the peak of the step, however short the step is.
func TestWatchReadsTheLoadAtTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		load := 3.5
		p := sampler{
			watchInterval, loadInterval,
			func(int, bool) (treeNow, error) { return treeNow{}, nil },
			func() (float64, error) { return load, nil },
		}
		stop, got := make(chan struct{}), make(chan Sample, 1)
		go func() { got <- p.run(1, stop) }()
		time.Sleep(loadInterval / 2)
		synctest.Wait()
		load = 30.25
		close(stop)
		if s := <-got; s.LoadStart != 3.5 || s.LoadMax != 30.25 || !s.LoadKnown || s.LoadErr != nil {
			t.Errorf("load %+v, want from 3.5 to 30.25", s)
		}
	})
}
