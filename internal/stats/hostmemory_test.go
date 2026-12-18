package stats

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestHostMemoryBootstrapRotationAndIncrementalWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now()
	row := func(key string, at time.Time) Record {
		return Record{Kind: KindStep, Time: at, HostWroteKey: key, Project: "repo", HostGitRule: 3}
	}
	if err := Append(path, row("rotated", now.Add(-time.Hour)), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := Append(path, row("expired", now.Add(-Retention-time.Hour)), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := Append(path, row("current", now), 1<<20); err != nil {
		t.Fatal(err)
	}
	records, err := LoadHostMemory(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(records []Record, want ...string) {
		t.Helper()
		got := map[string]bool{}
		for _, r := range records {
			got[r.HostWroteKey] = true
		}
		if len(got) != len(want) {
			t.Fatalf("keys=%v want=%v", got, want)
		}
		for _, k := range want {
			if !got[k] {
				t.Fatalf("keys=%v missing %s", got, k)
			}
		}
	}
	check(records, "rotated", "current")
	// No deep journal read after initialization: removing history cannot remove
	// remembered entries, and concurrent writers must not overwrite each other.
	if err := os.Remove(path + ".1"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, key := range []string{"writer1", "writer2"} {
		wg.Go(func() { errs <- Append(path, row(key, now), 1<<20) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	records, err = LoadHostMemory(path)
	if err != nil {
		t.Fatal(err)
	}
	check(records, "rotated", "current", "writer1", "writer2")
}

func TestHostMemoryExpiresAndKeepsHostWrites(t *testing.T) {
	now := time.Now()
	rows := []Record{
		{Kind: KindStep, Time: now.Add(-Retention - time.Second), HostGitRule: 3, HostWroteKey: "old"},
		{Kind: KindStep, Time: now.Add(-Retention + time.Hour), Here: hostWrotePrefix + "file", HostWroteKey: "wrote"},
	}
	rows = compactHostMemory(rows, now)
	if len(rows) != 1 || rows[0].HostWroteKey != "wrote" {
		t.Fatalf("records=%+v", rows)
	}
}

func TestHostMemoryRecoversCorruptIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	rec := Record{Kind: KindStep, Time: time.Now(), HostGitRule: 3, HostWroteKey: "remembered"}
	if err := Append(path, rec, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".host-memory.json", []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	records, err := LoadHostMemory(path)
	if err != nil || len(records) != 1 || records[0].HostWroteKey != rec.HostWroteKey {
		t.Fatalf("records=%+v err=%v", records, err)
	}
}
