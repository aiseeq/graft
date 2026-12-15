package taskcache

import (
	"fmt"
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
	store(-1, "projectA", "pass", now.Add(-31*24*time.Hour))
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() { store(i, "projectA", "pass", now) })
	}
	wg.Wait()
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
