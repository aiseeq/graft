package stats

import (
	"encoding/json"
	"os"
	"strings"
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

func TestAppendHeavySamplePhysicallyRetainsOnlyFourteenDays(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	now := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	for day := 30; day >= 1; day-- {
		if err := AppendHeavySample(path, "task", "repoA\x00build", HeavySample{Time: now.Add(-time.Duration(day) * 24 * time.Hour), OwnS: float64(day)}); err != nil {
			t.Fatal(err)
		}
	}
	historyPath := HeavyHistoryPath(path, "task", "repoA\x00build")
	data, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 14 {
		t.Fatalf("physical history has %d rows, want 14", len(lines))
	}
	var first, last HeavySample
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if !first.Time.Equal(now.Add(-14*24*time.Hour)) || !last.Time.Equal(now.Add(-24*time.Hour)) {
		t.Fatalf("physical history spans %s to %s, want days -14 through -1", first.Time, last.Time)
	}
}
