package taskcache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUnrecordedRuns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache[prod]")
	if runs, err := UnrecordedRuns(dir, "projectA", "e2e"); err != nil || len(runs) != 0 {
		t.Fatalf("no directory: %v, %v", runs, err)
	}
	now := time.Now()
	for _, u := range []Unrecorded{
		{Project: "projectA", Task: "e2e", Head: "a", Reason: "replaced", Time: now.Add(-3 * time.Minute)},
		{Project: "projectA", Task: "e2e", Head: "a", Reason: "first", Time: now.Add(-2 * time.Minute)},
		{Project: "projectA", Task: "e2e", Reason: "last", Time: now},
		{Project: "projectA", Task: "e2e", Head: "b", Reason: "old", Time: now.Add(-keep - time.Hour)},
		{Project: "projectA", Task: "unit", Head: "a", Reason: "another task", Time: now},
		{Project: "projectB", Task: "e2e", Head: "a", Reason: "another tree", Time: now},
	} {
		if err := StoreUnrecorded(dir, u); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := UnrecordedRuns(dir, "projectA", "e2e")
	if err != nil || len(runs) != 2 || runs[0].Reason != "last" || runs[1].Reason != "first" {
		t.Errorf("got %v, %v; want last and first", runs, err)
	}
}

func TestStoreUnrecordedPrunes(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "unrecorded-old.json")
	if err := os.WriteFile(old, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-keep - time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	if err := StoreUnrecorded(dir, Unrecorded{Project: "projectA", Task: "e2e", Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old file is still there: %v", err)
	}
}
