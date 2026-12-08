package stats

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAdmissionTrialLiveHistoryCreatesFileAndRoutesNestedSplit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	rows := []Record{
		{Kind: KindTask, Run: "gate", Profile: "repo:gate", Task: "gate", WallS: 10, UserS: 5, PCSteps: 1},
		{Kind: KindTask, Run: "middle", Profile: "repo:middle", Task: "middle", WallS: 10, UserS: 4, PCSteps: 1},
		{Kind: KindTask, Run: "local", Profile: "repo:local", Task: "local", WallS: 10, UserS: 2},
		{Kind: KindTask, Run: "pc", Profile: "repo:pc", Task: "pc", Host: "pc", WallS: 10, UserS: 9},
	}
	for _, rec := range rows {
		if err := appendTaskAndHistory(path, rec); err != nil {
			t.Fatal(err)
		}
	}
	history, err := readClassHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(history["repo:gate|split"].Samples) != 1 || len(history["repo:middle|split"].Samples) != 1 {
		t.Fatalf("nested live split history = %+v", history)
	}
	if len(history["repo:local"].Samples) != 1 || len(history["repo:pc"].Samples) != 0 {
		t.Fatalf("local/PC history = %+v", history)
	}
	if _, err := os.Stat(classHistoryPath(path)); err != nil {
		t.Fatalf("first append did not create history: %v", err)
	}
}

func TestAdmissionTrialEmptyHistoryUsesLegacyCandidate(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	path := filepath.Join(cache, "graft", "stats.jsonl")
	legacy := coreHistory{"repo:empty": {1, 2, 3, 4}}
	data, _ := json.Marshal(legacy)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(historyPath(path), data, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := expectedTrialCandidate("repo:empty", true)
	if err != nil || got != 4 {
		t.Fatalf("empty class history candidate = %v, %v; want legacy P90 4", got, err)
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

func TestAdmissionTrialNineteenSamplesUseOldP90(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	path := filepath.Join(cache, "graft", "stats.jsonl")
	rows := make([]Record, 19)
	for i := range rows {
		rows[i] = Record{Kind: KindTask, Run: "r", Profile: "repo:short", Task: string(rune('a' + i)), WallS: 10, UserS: float64(i + 1)}
	}
	writeTrialRecords(t, path, rows)
	legacy := coreHistory{"repo:short": {1, 2, 3, 4}}
	data, _ := json.Marshal(legacy)
	if err := os.WriteFile(historyPath(path), data, 0o644); err != nil {
		t.Fatal(err)
	}
	samples := make([]CoreSample, 19)
	for i := range samples {
		samples[i] = CoreSample{Cores: 10}
	}
	classData, _ := json.Marshal(classCoreHistory{"repo:short": {Samples: samples}})
	if err := os.WriteFile(classHistoryPath(path), classData, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := expectedTrialCandidate("repo:short", true)
	if err != nil || got != 4 {
		t.Fatalf("19-sample candidate = %v, %v; want old P90 4", got, err)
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
