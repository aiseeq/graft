package trimbatch

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type batchRecord struct {
	number, entries int
	bytes           int64
}

type recorder struct {
	before, syncs int
	batches       []batchRecord
	proceed       func(call int) bool
	syncErr       error
}

func (r *recorder) batch() *Batch {
	return New(func() (bool, error) {
		r.before++
		if r.proceed != nil {
			return r.proceed(r.before), nil
		}
		return true, nil
	}, func() error {
		r.syncs++
		return r.syncErr
	}, func(number, entries int, bytes int64, _ time.Time, _, _ time.Duration) {
		r.batches = append(r.batches, batchRecord{number, entries, bytes})
	})
}

// admitAll admits and records every size, returning how many were admitted.
func admitAll(t *testing.T, b *Batch, sizes ...int64) int {
	t.Helper()
	admitted := 0
	for _, size := range sizes {
		ok, err := b.Admit(size)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			continue
		}
		admitted++
		b.Unlinked(time.Millisecond)
		b.Record(size, time.Now())
	}
	return admitted
}

func TestTrimbatchEntryBoundClosesBatch(t *testing.T) {
	var r recorder
	b := r.batch()
	sizes := make([]int64, MaxEntries+1)
	for i := range sizes {
		sizes[i] = 1
	}
	if got := admitAll(t, b, sizes...); got != MaxEntries+1 {
		t.Fatalf("admitted %d", got)
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	want := []batchRecord{{1, MaxEntries, MaxEntries}, {2, 1, 1}}
	if len(r.batches) != len(want) || r.batches[0] != want[0] || r.batches[1] != want[1] {
		t.Fatalf("batches = %v, want %v", r.batches, want)
	}
	if r.before != 2 || r.syncs != 2 {
		t.Fatalf("before = %d, syncs = %d, want one of each per batch", r.before, r.syncs)
	}
}

func TestTrimbatchByteBoundClosesBatchAndBigEntryStandsAlone(t *testing.T) {
	var r recorder
	b := r.batch()
	half := MaxBytes / 2
	admitAll(t, b, half, half, 1, MaxBytes+1, 1)
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	want := []batchRecord{{1, 2, MaxBytes}, {2, 1, 1}, {3, 1, MaxBytes + 1}, {4, 1, 1}}
	if len(r.batches) != len(want) {
		t.Fatalf("batches = %v, want %v", r.batches, want)
	}
	for i := range want {
		if r.batches[i] != want[i] {
			t.Fatalf("batches = %v, want %v", r.batches, want)
		}
	}
}

func TestTrimbatchBeforeRefusalStopsEveryLaterAdmission(t *testing.T) {
	r := recorder{proceed: func(call int) bool { return call == 1 }}
	b := r.batch()
	sizes := make([]int64, MaxEntries+5)
	for i := range sizes {
		sizes[i] = 1
	}
	if got := admitAll(t, b, sizes...); got != MaxEntries {
		t.Fatalf("admitted %d, want the first batch only", got)
	}
	if r.before != 2 {
		t.Fatalf("before called %d times, want 2: once per batch, not after a refusal", r.before)
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	if len(r.batches) != 1 {
		t.Fatalf("batches = %v", r.batches)
	}
}

func TestTrimbatchBeforeErrorIsReturned(t *testing.T) {
	want := errors.New("load check failed")
	b := New(func() (bool, error) { return false, want }, nil, nil)
	if _, err := b.Admit(1); !errors.Is(err, want) {
		t.Fatalf("admit error = %v, want %v", err, want)
	}
}

func TestTrimbatchSyncErrorIsReturnedAndFinishOfEmptyBatchDoesNothing(t *testing.T) {
	r := recorder{syncErr: errors.New("syncfs failed")}
	b := r.batch()
	if err := b.Finish(); err != nil || r.syncs != 0 || len(r.batches) != 0 {
		t.Fatalf("empty finish: err=%v syncs=%d batches=%v", err, r.syncs, r.batches)
	}
	admitAll(t, b, 1)
	err := b.Finish()
	if !errors.Is(err, r.syncErr) || !strings.HasPrefix(err.Error(), "sync the cache after trimming: ") {
		t.Fatalf("finish error = %v, want the sync error", err)
	}
	if len(r.batches) != 0 {
		t.Fatalf("a batch whose sync failed was reported: %v", r.batches)
	}
}

func TestTrimbatchWithoutCallbacksAdmitsEverything(t *testing.T) {
	b := New(nil, nil, nil)
	if got := admitAll(t, b, 1, MaxBytes, 1); got != 3 {
		t.Fatalf("admitted %d", got)
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
}

func TestTrimbatchNeedsFlush(t *testing.T) {
	for _, tc := range []struct {
		entries int
		bytes   int64
		size    int64
		want    bool
	}{
		{0, 0, MaxBytes + 1, false},
		{1, 0, MaxBytes, false},
		{1, 1, MaxBytes, true},
		{MaxEntries - 1, 0, 1, false},
		{MaxEntries, 0, 1, true},
	} {
		if got := NeedsFlush(tc.entries, tc.bytes, tc.size); got != tc.want {
			t.Errorf("NeedsFlush(%d, %d, %d) = %v, want %v", tc.entries, tc.bytes, tc.size, got, tc.want)
		}
	}
}

// TestTrimbatchUnlinkCountsAttemptsThatRemovedNothing: a removal attempt whose
// entry was already gone adds its time to the batch without counting an entry.
func TestTrimbatchUnlinkCountsAttemptsThatRemovedNothing(t *testing.T) {
	var unlink time.Duration
	entries := 0
	b := New(nil, nil, func(_, n int, _ int64, _ time.Time, u, _ time.Duration) {
		entries, unlink = n, u
	})
	for _, removed := range []bool{false, true, false} {
		if ok, err := b.Admit(1); err != nil || !ok {
			t.Fatalf("admit: %v, %v", ok, err)
		}
		b.Unlinked(10 * time.Millisecond)
		if removed {
			b.Record(1, time.Now())
		}
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	if entries != 1 || unlink != 30*time.Millisecond {
		t.Fatalf("batch of %d entries, unlink %s; want 1 entry and 30ms", entries, unlink)
	}
}
