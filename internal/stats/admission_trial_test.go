package stats

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAdmissionTrialHistoryFiltersPCAndRoutesSplit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	rows := []Record{
		{Kind: KindTask, Run: "r1", Profile: "repo:build", Task: "pc-task", Host: "pc", WallS: 10, UserS: 9},
		{Kind: KindTask, Run: "r2", Profile: "repo:build", Task: "split", WallS: 10, UserS: 8, PCSteps: 1},
		{Kind: KindTask, Run: "r3", Profile: "repo:build", Task: "local", WallS: 10, UserS: 4},
	}
	for _, rec := range rows {
		if err := appendTaskAndHistory(path, rec); err != nil {
			t.Fatal(err)
		}
	}
	history, err := seedClassHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(history["repo:build"].Samples) != 1 || history["repo:build"].Samples[0].Cores != .4 {
		t.Fatalf("local history = %+v", history["repo:build"])
	}
	if len(history["repo:build|split"].Samples) != 1 || history["repo:build|split"].Samples[0].Cores != .8 {
		t.Fatalf("split history = %+v", history["repo:build|split"])
	}
}

func TestAdmissionTrialBackfillsHistoryFromStats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	rows := []Record{
		{Kind: KindTask, Run: "pc", Profile: "repo:test", Task: "pc", Host: "pc", WallS: 10, UserS: 9},
		{Kind: KindStep, Run: "split", Profile: "repo:child", Task: "child", In: "gate", Host: "pc"},
		{Kind: KindTask, Run: "split", Profile: "repo:test", Task: "gate", WallS: 10, UserS: 5},
		{Kind: KindTask, Run: "local", Profile: "repo:test", Task: "local", WallS: 10, UserS: 2},
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(bytes.Repeat([]byte{'x'}, maxRetainedRecordSize+1)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{'\n'}); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		line, marshalErr := json.Marshal(row)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	history, err := seedClassHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(history["repo:test|split"].Samples) != 1 || history["repo:test|split"].Samples[0].Cores != .5 {
		t.Fatalf("hostless split task was not inferred from PC step: %+v", history)
	}
	if len(history["repo:test"].Samples) != 1 || history["repo:test"].Samples[0].Cores != .2 {
		t.Fatalf("local backfill = %+v", history["repo:test"])
	}
	if _, err := os.Stat(classHistoryPath(path)); err != nil {
		t.Fatalf("history was not seeded: %v", err)
	}
}

func TestReviewNestedSplit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	rows := []Record{
		{Kind: KindStep, Run: "nested", Profile: "repo:child", Task: "child", In: "parent", Host: "pc"},
		{Kind: KindTask, Run: "nested", Profile: "repo:gate", Task: "parent", WallS: 10, UserS: 5},
	}
	writeTrialRecords(t, path, rows)
	history, err := seedClassHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(history["repo:gate|split"].Samples) != 1 {
		t.Fatalf("nested parent was not split: %+v", history)
	}
}

func TestAdmissionTrialCVAboveThresholdUsesP90(t *testing.T) {
	samples := make([]CoreSample, 20)
	for i := range samples {
		samples[i] = CoreSample{Cores: 1}
	}
	samples[19].Cores = 10
	if !updateP90Mode(samples, false) {
		t.Fatal("high CV did not select P90 mode")
	}
	setTrialClassHistory(t, "repo:high", samples, true)
	got, _, ok, err := ExpectedClass("repo:high")
	if err != nil || !ok || got != 1 {
		t.Fatalf("high-CV candidate = %v, %v, %v", got, ok, err)
	}
}

func TestAdmissionTrialCVBelowThresholdUsesMeanAndLast(t *testing.T) {
	samples := make([]CoreSample, 20)
	for i := range samples {
		samples[i] = CoreSample{Cores: 2}
	}
	samples[19].Cores = 3
	if updateP90Mode(samples, false) {
		t.Fatal("low CV selected P90 mode")
	}
	setTrialClassHistory(t, "repo:low", samples, false)
	got, _, ok, err := ExpectedClass("repo:low")
	if err != nil || !ok || got != 3 {
		t.Fatalf("low-CV candidate = %v, %v, %v", got, ok, err)
	}
}

func TestAdmissionTrialCVHysteresis(t *testing.T) {
	makeSamples := func(cv float64) []CoreSample {
		out := make([]CoreSample, 20)
		for i := range out {
			value := 10 - cv*10
			if i >= len(out)/2 {
				value = 10 + cv*10
			}
			out[i] = CoreSample{Cores: value}
		}
		return out
	}
	if updateP90Mode(makeSamples(.50), false) {
		t.Fatal("entered P90 mode below upper threshold")
	}
	if !updateP90Mode(makeSamples(.50), true) {
		t.Fatal("left P90 mode above lower threshold")
	}
	if updateP90Mode(makeSamples(.44), true) {
		t.Fatal("did not leave P90 mode below lower threshold")
	}
}

func TestAdmissionTrialShortHistoryUsesOldP90(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	path := filepath.Join(cache, "graft", "stats.jsonl")
	rows := make([]Record, 4)
	for i := range rows {
		rows[i] = Record{Kind: KindTask, Run: "r", Profile: "repo:short", Task: string(rune('a' + i)), WallS: 10, UserS: float64(i + 1)}
	}
	writeTrialRecords(t, path, rows)
	legacy := coreHistory{"repo:short": {1, 2, 3, 4}}
	data, _ := json.Marshal(legacy)
	if err := os.WriteFile(historyPath(path), data, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := expectedTrialCandidate("repo:short", false)
	if err != nil || got != 4 {
		t.Fatalf("short-history candidate = %v, %v; want old P90 4", got, err)
	}
}

func TestAdmissionTrialDurationHistoryIsActiveTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	rec := Record{Kind: KindTask, Profile: "repo:duration", Task: "work", WallS: 100, WaitS: 70, UserS: 12}
	if err := appendTaskAndHistory(path, rec); err != nil {
		t.Fatal(err)
	}
	history, err := seedClassHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := history["repo:duration"].Samples[0].ActiveS; got != 30 {
		t.Fatalf("active duration = %v; want 30", got)
	}
}

func TestAdmissionTrialCorruptHistoryDoesNotBlockStatsTaskWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	if err := os.WriteFile(classHistoryPath(path), []byte(`{"truncated"`), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := Record{Kind: KindTask, Profile: "repo:broken", Task: "task", WallS: 2, UserS: 1}
	if err := appendTaskAndHistory(path, rec); err != nil {
		t.Fatalf("task stats write failed with bad class history: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got Record
	if err := json.Unmarshal(bytes.TrimSpace(data), &got); err != nil || got.Task != "task" {
		t.Fatalf("task stats row missing: %s (%v)", data, err)
	}
}

func setTrialClassHistory(t *testing.T, profile string, samples []CoreSample, p90 bool) {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	path := filepath.Join(cache, "graft", "stats.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(classCoreHistory{profile: {Samples: samples, P90Mode: p90}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(classHistoryPath(path), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeTrialRecords(t *testing.T, path string, rows []Record) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		line, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func expectedTrialCandidate(profile string, meanCandidate bool) (float64, error) {
	if !meanCandidate {
		return ExpectedCores(profile)
	}
	got, _, ok, err := ExpectedClass(profile)
	if err != nil {
		return 0, err
	}
	if ok {
		n, err := ClassHistoryCount(profile)
		if err != nil {
			return 0, err
		}
		if n >= 20 {
			return got, nil
		}
	}
	return ExpectedCores(profile)
}
