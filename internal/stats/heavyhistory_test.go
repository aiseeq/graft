package stats

import (
	"encoding/json"
	"os"
	"path/filepath"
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

// A writer that took its time before another writer got the lock appends an
// older row; the newer rows stay.
func TestAppendHeavySampleKeepsRowsNewerThanTheAppendedOne(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	now := time.Now()
	for i := range 5 {
		if err := AppendHeavySample(path, "task", "repoA\x00build", HeavySample{Time: now.Add(time.Duration(i) * time.Second), OwnS: 20}); err != nil {
			t.Fatal(err)
		}
	}
	if err := AppendHeavySample(path, "task", "repoA\x00build", HeavySample{Time: now.Add(-time.Millisecond), OwnS: 1}); err != nil {
		t.Fatal(err)
	}
	rows, err := LoadHeavyHistory(path, "task", "repoA\x00build", now.Add(time.Minute))
	if err != nil || len(rows) != 6 || rows[0].OwnS != 1 || rows[5].OwnS != 20 {
		t.Fatalf("history after an out-of-order append = %+v, %v; want 6 rows, oldest first", rows, err)
	}
}

func touchHeavyHistoryFile(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func heavyHistoryExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// The sweep of expired files runs at most once a day: it removes history
// files untouched for fourteen days and temporary files older than a day.
func TestAppendHeavySampleSweepsExpiredFilesOnceADay(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	// The sweep goes by the time of the appended run, not the clock.
	now := time.Now().Add(-72 * time.Hour)
	root := filepath.Join(filepath.Dir(path), "heavy-history")
	expired := filepath.Join(root, "exec", "expired.jsonl")
	fresh := filepath.Join(root, "task", "fresh.jsonl")
	oldTemp := filepath.Join(root, "task", ".fresh.jsonl.tmp-123")
	newTemp := filepath.Join(root, "task", ".fresh.jsonl.tmp-456")
	touchHeavyHistoryFile(t, expired, now.Add(-15*24*time.Hour))
	touchHeavyHistoryFile(t, fresh, now.Add(-13*24*time.Hour))
	touchHeavyHistoryFile(t, oldTemp, now.Add(-25*time.Hour))
	touchHeavyHistoryFile(t, newTemp, now.Add(-23*time.Hour))
	if err := AppendHeavySample(path, "task", "repoA\x00build", HeavySample{Time: now, OwnS: 1}); err != nil {
		t.Fatal(err)
	}
	if heavyHistoryExists(expired) || heavyHistoryExists(oldTemp) {
		t.Fatal("the sweep left an expired history file or an old temporary file")
	}
	if !heavyHistoryExists(fresh) || !heavyHistoryExists(newTemp) {
		t.Fatal("the sweep removed a live history file or a recent temporary file")
	}
	mark, err := os.Stat(filepath.Join(root, heavyHistoryPruneMark))
	if err != nil || mark.ModTime().Sub(now).Abs() > time.Second {
		t.Fatalf("sweep mark = %v, %v; want modified at the append", mark, err)
	}
	// Within the day the next append does not list the directory again.
	touchHeavyHistoryFile(t, expired, now.Add(-15*24*time.Hour))
	if err := AppendHeavySample(path, "task", "repoA\x00build", HeavySample{Time: now.Add(23 * time.Hour), OwnS: 1}); err != nil {
		t.Fatal(err)
	}
	if !heavyHistoryExists(expired) {
		t.Fatal("a second sweep ran within a day")
	}
	// A day later it does.
	if err := AppendHeavySample(path, "task", "repoA\x00build", HeavySample{Time: now.Add(25 * time.Hour), OwnS: 1}); err != nil {
		t.Fatal(err)
	}
	if heavyHistoryExists(expired) {
		t.Fatal("no sweep a day after the last one")
	}
}

// A command row carries the graft that started this one, like other rows.
func TestCommandRecordCarriesTopAndParent(t *testing.T) {
	saved := parent
	t.Cleanup(func() { parent = saved })
	parent = "parent-run"
	rec := CommandRecord(time.Now(), "/srv/projectA", "", "commit -m feat: x", "commit", "this-run", 1, 0, 0, 0, false)
	if rec.Top != "commit" || rec.Parent != "parent-run" || rec.Run != "this-run" || rec.Command != "commit -m feat: x" {
		t.Fatalf("command record = %+v", rec)
	}
}

// Reading two days after the last run drops the rows that aged past fourteen
// days since the write, and a row from the future is not read.
func TestLoadHeavyHistoryWindowIsFourteenDaysBeforeNow(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	last := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	// The row from the future goes first: a write trims the file by the time
	// of its own run, and that run would trim the older rows.
	for _, sample := range []HeavySample{
		{Time: last.Add(3 * 24 * time.Hour), OwnS: 99},
		{Time: last.Add(-13 * 24 * time.Hour), OwnS: 13},
		{Time: last.Add(-12*24*time.Hour - time.Hour), OwnS: 12},
		{Time: last.Add(-11 * 24 * time.Hour), OwnS: 11},
		{Time: last, OwnS: 1},
	} {
		if err := AppendHeavySample(path, "task", "repoA\x00build", sample); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := LoadHeavyHistory(path, "task", "repoA\x00build", last.Add(2*24*time.Hour))
	if err != nil || len(rows) != 2 || rows[0].OwnS != 11 || rows[1].OwnS != 1 {
		t.Fatalf("history read two days after the last run = %+v, %v; want the rows of 11s and 1s", rows, err)
	}
}

// A sweep mark from the future (a clock set back) does not stop the sweep.
func TestAppendHeavySampleSweepsUnderAMarkFromTheFuture(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	now := time.Now().Add(-72 * time.Hour)
	root := filepath.Join(filepath.Dir(path), "heavy-history")
	expired := filepath.Join(root, "task", "expired.jsonl")
	touchHeavyHistoryFile(t, expired, now.Add(-15*24*time.Hour))
	touchHeavyHistoryFile(t, filepath.Join(root, heavyHistoryPruneMark), now.Add(time.Hour))
	if err := AppendHeavySample(path, "task", "repoA\x00build", HeavySample{Time: now, OwnS: 1}); err != nil {
		t.Fatal(err)
	}
	if heavyHistoryExists(expired) {
		t.Fatal("a sweep mark from the future stopped the sweep")
	}
}
