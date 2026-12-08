// Package trimbatch contains the shared bounds for filesystem cache trim batches.
package trimbatch

import (
	"fmt"
	"time"
)

const (
	MaxEntries = 1000
	MaxBytes   = int64(256 << 20)
)

// NeedsFlush reports whether adding size would exceed a batch bound.
func NeedsFlush(entries int, bytes, size int64) bool {
	return entries > 0 && (entries >= MaxEntries || bytes+size > MaxBytes)
}

// Batch owns admission, bounds, and completion for one sequence of cache removals.
type Batch struct {
	before  func() (bool, error)
	syncFS  func() error
	onBatch func(int, int, int64, time.Time, time.Duration, time.Duration)
	entries int
	bytes   int64
	number  int
	unlink  time.Duration
	started time.Time
	active  bool
	stopped bool
}

func New(before func() (bool, error), syncFS func() error, onBatch func(int, int, int64, time.Time, time.Duration, time.Duration)) *Batch {
	return &Batch{before: before, syncFS: syncFS, onBatch: onBatch}
}

// Admit closes a full batch and runs the admission callback before the next one.
func (b *Batch) Admit(size int64) (bool, error) {
	if NeedsFlush(b.entries, b.bytes, size) {
		if err := b.Finish(); err != nil {
			return false, err
		}
	}
	if b.stopped {
		return false, nil
	}
	if b.entries == 0 && !b.active {
		if b.before != nil {
			proceed, err := b.before()
			if err != nil {
				return false, err
			}
			if !proceed {
				b.stopped = true
				return false, nil
			}
		}
		b.active = true
	}
	return true, nil
}

// Unlinked adds the time of one removal attempt to the batch, whether or not
// it removed anything: an entry already gone costs its lookups too.
func (b *Batch) Unlinked(d time.Duration) {
	b.unlink += d
}

// Record counts one removed entry of size bytes whose removal started at
// started.
func (b *Batch) Record(size int64, started time.Time) {
	if b.entries == 0 {
		b.started = started
	}
	b.entries++
	b.bytes += size
}

func (b *Batch) Finish() error {
	if b.entries == 0 {
		return nil
	}
	var syncTime time.Duration
	if b.syncFS != nil {
		at := time.Now()
		if err := b.syncFS(); err != nil {
			return fmt.Errorf("sync the cache after trimming: %w", err)
		}
		syncTime = time.Since(at)
	}
	b.number++
	if b.onBatch != nil {
		b.onBatch(b.number, b.entries, b.bytes, b.started, b.unlink, syncTime)
	}
	b.entries, b.bytes, b.unlink = 0, 0, 0
	b.started = time.Time{}
	b.active = false
	return nil
}
