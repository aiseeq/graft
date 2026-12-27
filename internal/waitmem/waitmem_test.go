package waitmem

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func testManager() (*manager, *int, *int) {
	percent, frees := 100, 0
	return &manager{setGC: func(n int) int { old := percent; percent = n; return old }, free: func() { frees++ }}, &percent, &frees
}

func TestShortAndLongWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, percent, frees := testManager()
		end := m.start()
		time.Sleep(delay - time.Nanosecond)
		end()
		time.Sleep(delay)
		synctest.Wait()
		if *percent != 100 || *frees != 0 {
			t.Fatalf("short wait: GC=%d, releases=%d", *percent, *frees)
		}
		end = m.start()
		time.Sleep(delay)
		synctest.Wait()
		if *percent != waitingGCPercent || *frees != 1 {
			t.Fatalf("long wait: GC=%d, releases=%d", *percent, *frees)
		}
		end()
		end()
		if *percent != 100 || *frees != 1 {
			t.Fatalf("finished wait: GC=%d, releases=%d", *percent, *frees)
		}
	})
}

func TestNestedAndConcurrentWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, percent, frees := testManager()
		outer := m.start()
		time.Sleep(delay)
		synctest.Wait()
		inner := m.start()
		const n = 10
		ends := make([]func(), n)
		var group sync.WaitGroup
		for i := range ends {
			group.Go(func() { ends[i] = m.start() })
		}
		group.Wait()
		time.Sleep(delay)
		synctest.Wait()
		if *percent != waitingGCPercent || *frees != 1 {
			t.Fatalf("overlapping long waits: GC=%d, releases=%d", *percent, *frees)
		}
		outer()
		inner()
		if *percent != waitingGCPercent {
			t.Fatalf("restored before concurrent waits ended: %d", *percent)
		}
		for _, end := range ends[:n-1] {
			group.Go(end)
		}
		group.Wait()
		if *percent != waitingGCPercent || *frees != 1 {
			t.Fatalf("remaining waiter: GC=%d, releases=%d", *percent, *frees)
		}
		ends[n-1]()
		ends[n-1]()
		if *percent != 100 || *frees != 1 {
			t.Fatalf("last waiter: GC=%d, releases=%d", *percent, *frees)
		}
	})
}

func TestPreserveLowerAndDisabledGC(t *testing.T) {
	for _, initial := range []int{10, -1} {
		synctest.Test(t, func(t *testing.T) {
			m, percent, frees := testManager()
			*percent = initial
			end := m.start()
			time.Sleep(delay)
			synctest.Wait()
			if *percent != initial || (*frees != 1 && initial >= 0) || (*frees != 0 && initial < 0) {
				t.Fatalf("initial %d: GC=%d, releases=%d", initial, *percent, *frees)
			}
			end()
			if *percent != initial {
				t.Fatalf("initial %d: restored GC=%d", initial, *percent)
			}
		})
	}
}

func TestEnvironmentDisablesWaitGC(t *testing.T) {
	t.Setenv("GOGC", "off")
	synctest.Test(t, func(t *testing.T) {
		end := Start()
		time.Sleep(delay)
		synctest.Wait()
		end()
		if process.waits != 0 || process.active {
			t.Fatal("GOGC=off started wait collection")
		}
	})
}
