package gocache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTrimApplyReportsBatchAfterStubbedRemoval(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte(readme), 0o644); err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(dir, "00")
	if err := os.Mkdir(shard, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(shard, strings.Repeat("a", 64)+"-a")
	if err := os.WriteFile(entry, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(entry, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var got struct {
		number, entries int
		bytes           int64
		unlink, sync    time.Duration
	}
	r, err := TrimWithOptions(dir, 25*time.Hour, time.Now(), Options{BatchSync: "fs", Apply: true,
		RemoveEntry: func(string, bool) error { return nil },
		OnBatch: func(n, entries int, bytes int64, _ time.Time, unlink, sync time.Duration) {
			got = struct {
				number, entries int
				bytes           int64
				unlink, sync    time.Duration
			}{n, entries, bytes, unlink, sync}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Removed != 1 || got.number != 1 || got.entries != 1 || got.bytes != 3 || got.unlink < 0 || got.sync < 0 {
		t.Fatalf("result %+v, batch %+v", r, got)
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("stub removal touched entry: %v", err)
	}
}

// cacheDir makes a Go build cache with entries of the given ages and the
// cache's own files, all as old as the oldest entry.
func cacheDir(t *testing.T, now time.Time, ages map[string]time.Duration) string {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, data string, age time.Duration) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	for rel, age := range ages {
		write(rel, "entry", age)
	}
	week := 7 * 24 * time.Hour
	write("README", readme+"\nRun \"go clean -cache\" if the directory is getting too large.\n", week)
	write("trim.txt", "1700000000", week)
	write("testexpire.txt", "1700000000", week)
	write("fuzz/example.com/m/FuzzX/0123", "go test fuzz v1\n", week)
	write("0a/notes", "not an entry", week)
	return dir
}

func TestTrimRemovesTheEntriesUnusedForLongerThanTheAge(t *testing.T) {
	now := time.Date(2026, 10, 28, 17, 0, 0, 0, time.UTC)
	ages := map[string]time.Duration{
		"00/" + strings.Repeat("0", 64) + "-a": 30 * time.Hour,
		"00/" + strings.Repeat("1", 64) + "-d": 30 * time.Hour,
		"ff/" + strings.Repeat("f", 64) + "-d": 26 * time.Hour,
		"0a/" + strings.Repeat("a", 64) + "-a": 2 * time.Hour,
		"0a/" + strings.Repeat("b", 64) + "-d": 24 * time.Hour,
	}
	old := []string{"00/" + strings.Repeat("0", 64) + "-a", "00/" + strings.Repeat("1", 64) + "-d", "ff/" + strings.Repeat("f", 64) + "-d"}
	kept := []string{"0a/" + strings.Repeat("a", 64) + "-a", "0a/" + strings.Repeat("b", 64) + "-d",
		"README", "trim.txt", "testexpire.txt", "fuzz/example.com/m/FuzzX/0123", "0a/notes"}
	want := Result{Removed: 4, Kept: 3, RemovedBytes: 3*5 + 7, KeptBytes: 2*5 + 7}
	want.CacheValidated = true

	dir := cacheDir(t, now, ages)
	// Executables go run built: a directory <hash>-d, marked used on itself.
	for rel, age := range map[string]time.Duration{
		"5c/" + strings.Repeat("5", 64) + "-d": 30 * time.Hour,
		"5c/" + strings.Repeat("6", 64) + "-d": 2 * time.Hour,
		"5c/" + strings.Repeat("7", 64) + "-a": 30 * time.Hour,
	} {
		exe := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(exe, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(exe, "prog"), []byte("program"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(exe, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	old = append(old, "5c/"+strings.Repeat("5", 64)+"-d")
	kept = append(kept, "5c/"+strings.Repeat("6", 64)+"-d/prog", "5c/"+strings.Repeat("7", 64)+"-a/prog")
	r, err := TrimWithOptions(dir, 25*time.Hour, now, Options{BatchSync: "fs"})
	if err != nil {
		t.Fatal(err)
	}
	if r != want {
		t.Errorf("report: %+v, want %+v", r, want)
	}
	for _, rel := range append(old, kept...) {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("without apply %s is gone: %v", rel, err)
		}
	}

	r, err = TrimWithOptions(dir, 25*time.Hour, now, Options{BatchSync: "fs", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if r != want {
		t.Errorf("apply: %+v, want %+v", r, want)
	}
	for _, rel := range old {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Errorf("%s not removed: %v", rel, err)
		}
	}
	for _, rel := range kept {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%s removed: %v", rel, err)
		}
	}
	if r, err := TrimWithOptions(dir, 25*time.Hour, now, Options{BatchSync: "fs", Apply: true}); err != nil || r != (Result{Kept: 3, KeptBytes: 17, CacheValidated: true}) {
		t.Errorf("second trim: %+v, %v", r, err)
	}
}

func TestTrimRefusesADirectoryThatIsNotAGoCache(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	entry := filepath.Join(dir, "00", strings.Repeat("0", 64)+"-a")
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(entry, now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{"", "some other README\n"} {
		if data != "" {
			if err := os.WriteFile(filepath.Join(dir, "README"), []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := TrimWithOptions(dir, 25*time.Hour, now, Options{BatchSync: "fs", Apply: true}); err == nil || !strings.Contains(err.Error(), "not a Go build cache") {
			t.Errorf("README %q: %v", data, err)
		}
		if _, err := os.Stat(entry); err != nil {
			t.Errorf("README %q: the entry removed: %v", data, err)
		}
	}
}

func TestTrimBatchesAndLeavesTheRemainderWhenAdmissionStops(t *testing.T) {
	now := time.Now()
	dir := cacheDir(t, now, nil)
	for i := range BatchEntries + 5 {
		path := filepath.Join(dir, "00", strings.Repeat("a", 60)+fmt.Sprintf("%04x", i)+"-a")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	var batches int
	r, err := TrimWithOptions(dir, 25*time.Hour, now, Options{BatchSync: "fs", Apply: true, BeforeBatch: func() (bool, error) {
		batches++
		return batches == 1, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if batches != 2 || r.Removed != BatchEntries || r.Remaining != 5 {
		t.Errorf("batches %d, result %+v", batches, r)
	}
}

// TestTrimPutsAnEntryOverTheByteBoundInABatchOfItsOwn: an entry bigger than
// batchBytes is one removal; it closes the batch before it and goes alone,
// as the README says.
func TestTrimPutsAnEntryOverTheByteBoundInABatchOfItsOwn(t *testing.T) {
	now := time.Now()
	dir := cacheDir(t, now, nil)
	for i, size := range []int64{3, batchBytes + 1, 3} {
		path := filepath.Join(dir, "00", strings.Repeat("a", 60)+fmt.Sprintf("%04x", i)+"-a")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		// Sparse: the size counts, the disk stays empty.
		if err := errors.Join(f.Truncate(size), f.Close()); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	var batches int
	r, err := TrimWithOptions(dir, 25*time.Hour, now, Options{BatchSync: "fs", Apply: true, BeforeBatch: func() (bool, error) {
		batches++
		return true, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if batches != 3 || r.Removed != 3 || r.RemovedBytes != batchBytes+7 {
		t.Errorf("batches %d, result %+v; want 3 batches, the big entry alone", batches, r)
	}
}

func TestTrimBatchSyncSelection(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want int
	}{{"fs", 1}, {"none", 0}} {
		t.Run(tc.mode, func(t *testing.T) {
			now := time.Now()
			dir := cacheDir(t, now, map[string]time.Duration{"00/entry-a": 48 * time.Hour})
			calls := 0
			result, err := TrimWithOptions(dir, 25*time.Hour, now, Options{
				Apply: true, BatchSync: tc.mode,
				SyncFS: func(path string) error {
					if path != dir {
						t.Errorf("sync path %q, want %q", path, dir)
					}
					calls++
					return nil
				},
			})
			if err != nil || result.Removed != 1 || calls != tc.want {
				t.Fatalf("removed %d, sync calls %d, want %d, error %v", result.Removed, calls, tc.want, err)
			}
		})
	}
}

func TestTrimRejectsInvalidBatchSync(t *testing.T) {
	now := time.Now()
	dir := cacheDir(t, now, map[string]time.Duration{"00/entry-a": 48 * time.Hour})
	for _, mode := range []string{"", "bad"} {
		for _, apply := range []bool{false, true} {
			_, err := TrimWithOptions(dir, 25*time.Hour, now, Options{BatchSync: mode, Apply: apply})
			if err == nil || !strings.Contains(err.Error(), "want fs or none") {
				t.Errorf("mode %q apply %v: %v", mode, apply, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "00", "entry-a")); err != nil {
		t.Fatal(err)
	}
}

// TestGoCacheTrimBatchCountsUnlinkOfVanishedEntries: the unlink time of a
// batch counts every removal it tried, one whose entry was already gone too.
func TestGoCacheTrimBatchCountsUnlinkOfVanishedEntries(t *testing.T) {
	now := time.Now()
	dir := cacheDir(t, now, map[string]time.Duration{"00/a-a": 48 * time.Hour, "00/b-a": 48 * time.Hour})
	const slow = 30 * time.Millisecond
	var unlinkTotal time.Duration
	r, err := TrimWithOptions(dir, 25*time.Hour, now, Options{Apply: true, BatchSync: "none",
		RemoveEntry: func(path string, _ bool) error {
			if filepath.Base(path) == "a-a" {
				time.Sleep(slow)
				return os.ErrNotExist
			}
			return nil
		},
		OnBatch: func(_, _ int, _ int64, _ time.Time, unlink, _ time.Duration) { unlinkTotal += unlink },
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Removed != 1 || unlinkTotal < slow {
		t.Fatalf("removed %d, batch unlink %s; want 1 and at least %s", r.Removed, unlinkTotal, slow)
	}
}

func TestGoCacheTrimSyncErrorNamesTheCache(t *testing.T) {
	now := time.Now()
	dir := cacheDir(t, now, map[string]time.Duration{"00/entry-a": 48 * time.Hour})
	syncErr := errors.New("syncfs failed")
	_, err := TrimWithOptions(dir, 25*time.Hour, now, Options{Apply: true, BatchSync: "fs",
		SyncFS: func(string) error { return syncErr },
	})
	if !errors.Is(err, syncErr) || !strings.HasPrefix(err.Error(), "sync the cache after trimming: ") {
		t.Fatalf("error %v, want the sync error after %q", err, "sync the cache after trimming: ")
	}
}

// TestTrimGoesOnWhereTheLastRunStopped: a run out of time names the first
// subdirectory with a remainder, though it counts the entries of all the
// others, and the next one starts there and goes round the whole cache.
func TestTrimGoesOnWhereTheLastRunStopped(t *testing.T) {
	now := time.Now()
	ages := map[string]time.Duration{}
	for i := range Subdirs {
		ages[fmt.Sprintf("%02x/%s-a", i, strings.Repeat("a", 64))] = 48 * time.Hour
	}
	dir := cacheDir(t, now, ages)
	var removed []string
	opts := Options{BatchSync: "none", Apply: true,
		BeforeBatch: func() (bool, error) { return len(removed) == 0, nil },
		RemoveEntry: func(path string, _ bool) error {
			sub := filepath.Base(filepath.Dir(path))
			// An entry over the byte bound closes its batch: the next one is refused.
			if sub == "3f" {
				if err := os.Truncate(filepath.Join(dir, "40", filepath.Base(path)), batchBytes+1); err != nil {
					return err
				}
				if err := os.Chtimes(filepath.Join(dir, "40", filepath.Base(path)), now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
					return err
				}
			}
			removed = append(removed, sub)
			return os.Remove(path)
		}}
	r, err := TrimWithOptions(dir, 25*time.Hour, now, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Stopped || r.Next != 0x40 || r.Removed != 0x40 || r.Remaining != Subdirs-0x40 {
		t.Fatalf("result %+v; want a stop at 40 with the rest counted", r)
	}
	// New old entries in what the first run went through come last.
	if err := os.WriteFile(filepath.Join(dir, "00", strings.Repeat("b", 64)+"-a"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "00", strings.Repeat("b", 64)+"-a"), now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	removed = nil
	opts.BeforeBatch, opts.Start = nil, r.Next
	r, err = TrimWithOptions(dir, 25*time.Hour, now, opts)
	if err != nil {
		t.Fatal(err)
	}
	if r.Stopped || r.Remaining != 0 || len(removed) != Subdirs-0x40+1 || removed[0] != "40" || removed[len(removed)-1] != "00" {
		t.Errorf("result %+v, removed from %v; want 40 to ff, then 00", r, removed)
	}
}

// TestTrimGoesOnPastAnEntryItCannotRemove: the next run starts after it, or no
// run would reach the subdirectories behind it.
func TestTrimGoesOnPastAnEntryItCannotRemove(t *testing.T) {
	now := time.Now()
	for sub, next := range map[string]int{"40": 0x41, "ff": 0} {
		dir := cacheDir(t, now, map[string]time.Duration{sub + "/" + strings.Repeat("a", 64) + "-a": 48 * time.Hour})
		broken := errors.New("broken")
		r, err := TrimWithOptions(dir, 25*time.Hour, now, Options{BatchSync: "none", Apply: true,
			RemoveEntry: func(string, bool) error { return broken }})
		if !errors.Is(err, broken) || !r.Stopped || r.Next != next {
			t.Errorf("%s: result %+v, %v; want the next run to start at %02x", sub, r, err, next)
		}
	}
}
