package taskcache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestRecordConcurrentWritersAndExpiry(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	store := func(i int, repo, result string, at time.Time) {
		e := Entry{Task: "unit", Project: fmt.Sprintf("projectA-%d", i), Time: at, Record: &Record{Result: result, Full: true, Repo: repo}}
		if err := Store(dir, "key", e); err != nil {
			t.Error(err)
		}
	}
	expired := now.Add(-31 * 24 * time.Hour)
	store(-1, "projectA", "pass", expired)
	if runs, err := Runs(dir, "unit", "key", 0); err != nil || len(runs) != 0 {
		t.Fatalf("expired record before pruning: %v, %v", runs, err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "run-*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one record before pruning: %v, %v", files, err)
	}
	old := files[0]
	if err := os.Chtimes(old, expired, expired); err != nil {
		t.Fatal(err)
	}
	store(-2, "projectA", "pass", expired)
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("a second removal of old entries within a day: %v", err)
	}
	dayAgo := now.Add(-25 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, pruneMark), dayAgo, dayAgo); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() { store(i, "projectA", "pass", now) })
	}
	wg.Wait()
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired record file still present or inaccessible: %v", err)
	}
	store(12, "another", "pass", now.Add(time.Nanosecond))
	store(13, "projectA", "fail", now.Add(2*time.Nanosecond))
	all, err := Runs(dir, "unit", "key", 0)
	if err != nil || len(all) != 14 || all[0].Result != "fail" {
		t.Fatalf("runs=%v err=%v", all, err)
	}
	full, err := FullPasses(dir, "unit", "projectA", 9)
	if err != nil || len(full) != 9 {
		t.Fatalf("full passes=%v err=%v", full, err)
	}
	for _, e := range full {
		if e.Result != "pass" || e.Repo != "projectA" {
			t.Fatalf("unrelated baseline: %+v", e.Record)
		}
	}
}
