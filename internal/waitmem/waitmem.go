// Package waitmem keeps a process small while it only waits. The live heap of
// a waiting graft is under 1 MB, but the collector lets garbage grow to 4 MB
// before its first run, and the pages of a read journal stay for minutes.
package waitmem

import (
	"os"
	"runtime/debug"
	"sync"
	"time"
)

const delay = 2 * time.Second
const waitingGCPercent = 25

var process = manager{setGC: debug.SetGCPercent, free: debug.FreeOSMemory}

type manager struct {
	mu     sync.Mutex
	waits  int
	active bool
	oldGC  int
	setGC  func(int) int
	free   func()
}

// Start marks a wait. Its end function is safe to call more than once.
// Explicitly disabled garbage collection is left alone, including forced GC.
func Start() func() {
	if os.Getenv("GOGC") == "off" {
		return func() {}
	}
	return process.start()
}

func (m *manager) start() func() {
	m.mu.Lock()
	m.waits++
	ended := false
	timer := time.AfterFunc(delay, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if ended || m.active {
			return
		}
		old := m.setGC(waitingGCPercent)
		if old < 0 {
			m.setGC(old) // Preserve an explicitly disabled collector.
			return
		}
		m.oldGC = old
		if old < waitingGCPercent {
			m.setGC(old) // Never make an existing setting less frequent.
		}
		m.active = true
		m.free()
	})
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if ended {
			return
		}
		ended = true
		timer.Stop()
		m.waits--
		if m.waits == 0 && m.active {
			m.setGC(m.oldGC)
			m.active = false
		}
	}
}
