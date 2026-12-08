package stats

import (
	"testing"
	"time"
)

func TestHeavyHistoryKeepsFourteenDaysAndSeparatesKeys(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	now := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	for _, sample := range []HeavySample{
		{Time: now.Add(-15 * 24 * time.Hour), OwnS: 20},
		{Time: now.Add(-time.Hour), OwnS: 3, CPUS: 1},
	} {
		if err := AppendHeavySample(path, "task", "projectA\x00build", sample); err != nil {
			t.Fatal(err)
		}
	}
	got, err := LoadHeavyHistory(path, "task", "projectA\x00build", now)
	if err != nil || len(got) != 1 || got[0].OwnS != 3 || got[0].CPUS != 1 {
		t.Fatalf("history = %+v, %v", got, err)
	}
	other, err := LoadHeavyHistory(path, "task", "projectA\x00test", now)
	if err != nil || len(other) != 0 {
		t.Fatalf("other task history = %+v, %v", other, err)
	}
}
