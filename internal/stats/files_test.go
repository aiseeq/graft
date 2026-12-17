package stats

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeLog writes one task line at at to path, dated at too.
func writeLog(t *testing.T, path, task string, at time.Time) {
	t.Helper()
	line, err := json.Marshal(Record{Kind: KindTask, Task: task, Time: at})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestRecordWritesCgroupPeakMB(t *testing.T) {
	line, err := json.Marshal(Record{Kind: KindTask, Task: "build", CgroupPeakMB: new(600.0)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(line), `"cgroup_peak_mb":600`) {
		t.Fatalf("record omits cgroup_peak_mb: %s", line)
	}
}

func TestRecordReadsLegacyLineWithoutWorkerJob(t *testing.T) {
	var rec Record
	if err := json.Unmarshal([]byte(`{"kind":"step","task":"test","time":"2026-01-05T10:00:03Z"}`), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.WorkerJob != "" {
		t.Fatalf("legacy worker_job = %q", rec.WorkerJob)
	}
	line, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(line), `"worker_job"`) {
		t.Fatalf("legacy record gained worker_job: %s", line)
	}
}

// TestLoadReadsTheCopiesOldestFirst: the old copies come before the file,
// the highest number first; a copy that ends before since is left out.
func TestLoadReadsTheCopiesOldestFirst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now()
	day := 24 * time.Hour
	writeLog(t, path+".3", "a", now.Add(-5*day))
	writeLog(t, path+".2", "b", now.Add(-3*day))
	writeLog(t, path+".1", "c", now.Add(-day))
	writeLog(t, path, "d", now)
	tasks := func(since time.Time) []string {
		recs, malformed, err := Load(path, since)
		if err != nil || malformed != 0 {
			t.Fatalf("Load: %v, %d malformed", err, malformed)
		}
		var names []string
		for _, r := range recs {
			names = append(names, r.Task)
		}
		return names
	}
	if got := tasks(time.Time{}); !slices.Equal(got, []string{"a", "b", "c", "d"}) {
		t.Errorf("every copy: %v", got)
	}
	if got := tasks(now.Add(-2 * day)); !slices.Equal(got, []string{"c", "d"}) {
		t.Errorf("since 2 days ago: %v, want only the copies that reach it", got)
	}
}

func TestLoadSkipsBodyOfOldestCopyOutsideWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now()
	day := 24 * time.Hour
	writeLog(t, path+".2", "old", now.Add(-5*day))
	f, err := os.OpenFile(path+".2", os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString(strings.Repeat("not-json\n", 128*1024))
	closeErr := f.Close()
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	old := now.Add(-5 * day)
	if err := os.Chtimes(path+".2", old, old); err != nil {
		t.Fatal(err)
	}
	writeLog(t, path+".1", "recent-copy", now.Add(-day))
	writeLog(t, path, "current", now)

	recs, malformed, err := Load(path, now.Add(-2*day))
	if err != nil || malformed != 0 || len(recs) != 2 || recs[0].Task != "recent-copy" || recs[1].Task != "current" {
		t.Fatalf("Load = %v, %d malformed, %v; want only window records", recs, malformed, err)
	}
}

func TestLoadIgnoresLegacyDiskProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := `{"kind":"task","task":"build","disk_profile":{"kind":"projectA:build"},"time":"2026-11-24T12:00:00Z"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	recs, malformed, err := Load(path, time.Time{})
	if err != nil || malformed != 0 || len(recs) != 1 || recs[0].Task != "build" {
		t.Fatalf("Load = %v, %d malformed, %v", recs, malformed, err)
	}
}

// TestAppendWritesWhenAnOldCopyStays: an expired copy that cannot be
// removed is reported, and the line is written all the same.
func TestAppendWritesWhenAnOldCopyStays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	writeLog(t, path, "full", time.Now())
	// A directory with a file in it is not removed.
	stuck := path + ".1"
	if err := os.MkdirAll(filepath.Join(stuck, "held"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-Retention - 24*time.Hour)
	if err := os.Chtimes(stuck, old, old); err != nil {
		t.Fatal(err)
	}
	err := Append(path, Record{Kind: KindTask, Task: "next", Time: time.Now()}, 1)
	if err == nil || !strings.Contains(err.Error(), "removing the old copy") {
		t.Errorf("Append: %v, want the copy it could not remove", err)
	}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.Contains(string(data), `"task":"next"`) {
		t.Errorf("the line was not written: %q", data)
	}
	if _, serr := os.Stat(path + ".2"); serr != nil {
		t.Errorf("the stuck copy was not shifted to .2: %v", serr)
	}
}
