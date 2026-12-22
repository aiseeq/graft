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
		trees, loads         int
	}{
		"a step here":               {watchInterval, loadInterval, nil, 51, 11},
		"a client of another host":  {clientInterval, 0, nil, 3, 0},
		"no tree, the load goes on": {watchInterval, loadInterval, ErrNoTree, 1, 11},
		"a client without a tree":   {clientInterval, 0, ErrNoTree, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var trees, loads int
				p := sampler{
					tc.treeEvery, tc.loadEvery,
					func(int, bool) (treeNow, error) { trees++; return treeNow{mem: 7}, tc.treeErr },
					func() (float64, error) { loads++; return float64(loads), nil },
				}
				stop, got := make(chan struct{}), make(chan Sample, 1)
				go func() { got <- p.run(1, stop) }()
				time.Sleep(10*time.Second + watchInterval/2)
				synctest.Wait()
				close(stop)
				s := <-got
				if trees != tc.trees || loads != tc.loads {
					t.Errorf("in 10s: %d tree and %d load readings, want %d and %d", trees, loads, tc.trees, tc.loads)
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
