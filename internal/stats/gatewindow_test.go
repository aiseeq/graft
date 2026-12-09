package stats

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadWindowAppliesByteAgeAndNeedleLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	write := func(project string, at time.Time, run string) []byte {
		t.Helper()
		b, err := json.Marshal(Record{Time: at, Kind: KindStep, Task: "gate", Project: project, Profile: "repo:gate", Step: "check", Run: run})
		if err != nil {
			t.Fatal(err)
		}
		return append(b, '\n')
	}
	data := append(write("repoA", now.Add(-time.Hour), "fresh"), write("repoB", now.Add(-time.Minute), "foreign")...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	rows, _, err := LoadWindow(path, now.Add(-24*time.Hour), "repoA", int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Run != "fresh" {
		t.Fatalf("window rows = %+v, want only fresh matching row", rows)
	}
	rows, _, err = LoadWindow(path, now.Add(-time.Minute), "repoA", int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("expired row remains: %+v", rows)
	}
	rows, _, err = LoadWindow(path, now.Add(-24*time.Hour), "repoA", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("row beyond raw byte limit returned: %+v", rows)
	}
}

func TestLoadTailMatchingHandlesEscapedProfileNeedles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	rec := Record{Time: time.Now(), Kind: KindStep, Task: "gate", Project: "repo", Profile: `repo:<&"gate`, Step: "check"}
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, _, err := LoadTailMatching(path, 1<<20, `repo:<&"`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Profile != rec.Profile {
		t.Fatalf("escaped needle records = %+v", rows)
	}
}

func TestDecodeRecordsAcceptsObjectDelimiterInString(t *testing.T) {
	line := objectDelimiterStepRecord(t, "projectA", "projectA:gate", "wanted")
	rows, malformed, err := decodeRecords(bytes.NewReader(line))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || malformed != 0 {
		t.Fatalf("full read returned %d rows and %d malformed lines, want 1 and 0", len(rows), malformed)
	}
}

func TestDecodeRecordsRejectsConcatenatedObjects(t *testing.T) {
	line := objectDelimiterStepRecord(t, "projectA", "projectA:gate", "wanted")
	joined := append(bytes.TrimSuffix(line, []byte{'\n'}), line...)
	rows, malformed, err := decodeRecords(bytes.NewReader(joined))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || malformed != 1 {
		t.Fatalf("full read returned %d rows and %d malformed lines, want 0 and 1", len(rows), malformed)
	}
}

func TestReadersUseOneRuleForRecordTime(t *testing.T) {
	tests := []struct {
		name      string
		timeField string
		wantRows  int
		wantBad   int
	}{
		{name: "missing", wantBad: 1},
		{name: "unreadable", timeField: `,"time":"not-a-time"`, wantBad: 1},
		{name: "zero", timeField: `,"time":"0001-01-01T00:00:00Z"`, wantBad: 1},
		{name: "valid", timeField: `,"time":"2026-11-24T12:00:00Z"`, wantRows: 1},
		{name: "case-insensitive time key", timeField: `,"TIME":"2026-11-24T12:00:00Z"`, wantRows: 1},
		{name: "duplicate time key with unreadable value", timeField: `,"time":"2026-11-24T12:00:00Z","TIME":"not-a-time"`, wantBad: 1},
		{name: "duplicate time key unreadable first", timeField: `,"TIME":"not-a-time","time":"2026-11-24T12:00:00Z"`, wantBad: 1},
		{name: "field unknown to Record", timeField: `,"time":"2026-11-24T12:00:00Z","package":42`, wantRows: 1},
		{name: "Record field of another type", timeField: `,"time":"2026-11-24T12:00:00Z","host":42`, wantBad: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line := []byte(`{"kind":"step","task":"gate","project":"projectA","profile":"projectA:gate","step":"check"` + tt.timeField + `}` + "\n")
			path := filepath.Join(t.TempDir(), "stats.jsonl")
			if err := os.WriteFile(path, line, 0o600); err != nil {
				t.Fatal(err)
			}

			check := func(reader string, rows []Record, malformed int, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s read: %v", reader, err)
				}
				if len(rows) != tt.wantRows || malformed != tt.wantBad {
					t.Errorf("%s read = %d records, %d malformed; want %d and %d", reader, len(rows), malformed, tt.wantRows, tt.wantBad)
				}
			}

			rows, malformed, err := decodeRecords(bytes.NewReader(line))
			check("full", rows, malformed, err)
			rows, malformed, err = decodeRecordsProject(bytes.NewReader(line), "projectA")
			check("filtered", rows, malformed, err)
			rows, malformed, err = LoadWindow(path, time.Time{}, "projectA", int64(len(line)))
			check("window", rows, malformed, err)
			rows, malformed, err = LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "projectA:gate", Step: "check"}}, int64(len(line)))
			check("window matching", rows, malformed, err)

			// A foreign line is not decoded as a record, but its time
			// follows the same rule.
			foreignBad := func(reader string, rows []Record, malformed int, err error) {
				t.Helper()
				if err != nil || len(rows) != 0 || malformed != tt.wantBad {
					t.Errorf("%s foreign read = %d records, %d malformed, %v; want 0 and %d", reader, len(rows), malformed, err, tt.wantBad)
				}
			}
			rows, malformed, err = decodeRecordsProject(bytes.NewReader(line), "projectB")
			foreignBad("filtered", rows, malformed, err)
			rows, malformed, err = LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "projectB:gate", Step: "check"}}, int64(len(line)))
			foreignBad("window matching", rows, malformed, err)
		})
	}
}

func TestPackageReadersUseOneRuleForRecordTime(t *testing.T) {
	tests := []struct {
		name      string
		timeField string
		wantRows  int
		wantBad   int
	}{
		{name: "missing", wantBad: 1},
		{name: "zero", timeField: `,"time":"0001-01-01T00:00:00Z"`, wantBad: 1},
		{name: "valid", timeField: `,"time":"2026-11-24T12:00:00Z"`, wantRows: 1},
		{name: "case-insensitive time key", timeField: `,"TIME":"2026-11-24T12:00:00Z"`, wantRows: 1},
		{name: "duplicate time key with unreadable value", timeField: `,"time":"2026-11-24T12:00:00Z","TIME":"not-a-time"`, wantBad: 1},
		{name: "duplicate time key unreadable first", timeField: `,"TIME":"not-a-time","time":"2026-11-24T12:00:00Z"`, wantBad: 1},
		{name: "field unknown to PackageRun", timeField: `,"time":"2026-11-24T12:00:00Z","extra":42`, wantRows: 1},
		{name: "PackageRun field of another type", timeField: `,"time":"2026-11-24T12:00:00Z","package":42`, wantBad: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line := []byte(`{"package":"pkgA","result":"pass","project":"projectA"` + tt.timeField + `}` + "\n")
			check := func(reader string, runs []PackageRun, malformed int, err error, wantRows int) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s read: %v", reader, err)
				}
				if len(runs) != wantRows || malformed != tt.wantBad {
					t.Errorf("%s read = %d runs, %d malformed; want %d and %d", reader, len(runs), malformed, wantRows, tt.wantBad)
				}
			}

			runs, malformed, err := decodePackageRuns(bytes.NewReader(line))
			check("full", runs, malformed, err, tt.wantRows)
			runs, malformed, err = decodePackageRunsProject(bytes.NewReader(line), "projectA")
			check("filtered", runs, malformed, err, tt.wantRows)
			runs, malformed, err = decodePackageRunsProject(bytes.NewReader(line), "projectB")
			check("filtered foreign", runs, malformed, err, 0)
		})
	}
}

func TestDecodeRecordsProjectAcceptsForeignObjectDelimiterInString(t *testing.T) {
	line := objectDelimiterStepRecord(t, "projectB", "projectB:gate", "other")
	rows, malformed, err := decodeRecordsProject(bytes.NewReader(line), "projectA")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || malformed != 0 {
		t.Fatalf("project-filtered read returned %d rows and %d malformed lines, want 0 and 0", len(rows), malformed)
	}
}

func TestDecodePackageRunsProjectAcceptsForeignObjectDelimiterInString(t *testing.T) {
	line, err := json.Marshal(PackageRun{
		Time:    time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC),
		Project: "projectB",
		Task:    "other",
		Top:     "gate",
		Runner:  "go",
		Package: "example/other",
		Result:  ResultPass,
		Reason:  "valid writer text: }{",
	})
	if err != nil {
		t.Fatal(err)
	}
	line = append(line, '\n')
	runs, malformed, err := decodePackageRunsProject(bytes.NewReader(line), "projectA")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 || malformed != 0 {
		t.Fatalf("project-filtered package read returned %d rows and %d malformed lines, want 0 and 0", len(runs), malformed)
	}
}

func TestLoadTailMatchingAcceptsForeignObjectDelimiterInString(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := objectDelimiterStepRecord(t, "projectB", "projectB:gate", "other")
	if err := os.WriteFile(path, line, 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := LoadTailMatching(path, int64(len(line)), "projectA:gate")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || malformed != 0 {
		t.Fatalf("tail read returned %d rows and %d malformed lines, want 0 and 0", len(rows), malformed)
	}
}

func TestLoadWindowDeduplicatesInodeAndRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	rec := Record{Time: time.Now().UTC(), Kind: KindStep, Task: "gate", Project: "repo", Profile: "repo:gate", Step: "check", Run: "same"}
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	data := append(append(append([]byte{}, b...), '\n'), append(b, '\n')...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	rows, _, err := LoadWindow(path, time.Time{}, "repo:", int64(len(data))*2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("duplicate rows = %d, want one", len(rows))
	}
}

func TestLoadWindowKeepsOpenedFilesAcrossRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	row := func(run string, wall float64) []byte {
		t.Helper()
		b, err := json.Marshal(Record{Time: now, Kind: KindStep, Task: "gate", Project: "repo", Profile: "repo:gate", Step: run, Run: run, WallS: wall})
		if err != nil {
			t.Fatal(err)
		}
		return append(b, '\n')
	}
	lows := append(append(row("one", 1), row("two-low", 1)...), row("three-low", 1)...)
	if err := os.WriteFile(path+".1", lows, 0o600); err != nil {
		t.Fatal(err)
	}
	current := append(append(append([]byte{}, lows...), row("four", 20)...), row("five", 20)...)
	if err := os.WriteFile(path, current, 0o600); err != nil {
		t.Fatal(err)
	}
	loadBoundedAfterOpen = func() {
		if err := shift(path); err != nil {
			t.Errorf("rotate during read: %v", err)
		}
	}
	defer func() { loadBoundedAfterOpen = nil }()
	rows, _, err := LoadWindow(path, time.Time{}, "repo:", int64(len(current)+len(lows)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("records across rotation = %d, want 5 unique rows: %+v", len(rows), rows)
	}
	var walls []float64
	for _, rec := range rows {
		walls = append(walls, rec.WallS)
	}
	if got := Median(walls); got != 1 {
		t.Fatalf("median after rotation = %v, want 1 from [1 1 1 20 20]", got)
	}
}

func TestLoadWindowReportsTruncationAfterOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	makeRow := func(step string, wall float64) []byte {
		b, err := json.Marshal(Record{Time: time.Now(), Kind: KindStep, Task: "gate", Project: "repo", Profile: "repo:gate", Step: step, Run: step, WallS: wall})
		if err != nil {
			t.Fatal(err)
		}
		return append(b, '\n')
	}
	data := append(append([]byte(nil), makeRow("one", 1)...), makeRow("two", 2)...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	loadBoundedAfterOpen = func() {
		if err := os.Truncate(path, 0); err != nil {
			t.Errorf("truncate: %v", err)
		}
	}
	defer func() { loadBoundedAfterOpen = nil }()
	_, _, err := LoadWindow(path, time.Time{}, "repo", int64(len(data)))
	if err == nil || !strings.Contains(err.Error(), "short read") {
		t.Fatalf("truncated journal error = %v, want explicit short read", err)
	}
}

func TestLoadWindowMatchingReturnsErrorOnShortSnapshotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	data := []byte("{\"time\":\"2026-11-24T12:00:00Z\",\"kind\":\"task\",\"task\":\"other\"}\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	_, _, err = readMatchedWindowFile(f, 0, int64(len(data)), nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short snapshot read error = %v, want unexpected EOF", err)
	}
}

func TestLoadWindowMatchingCountsMalformedJournalShapedRow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := `{"time":"2026-11-24T12:00:00Z","kind":"step","task":"other","profile":"foreign:gate","step":"other","wall_s":oops}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "repo:gate", Step: "wanted"}}, int64(len(line)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || malformed != 1 {
		t.Fatalf("matching read returned %d rows and %d malformed lines, want 0 and 1", len(rows), malformed)
	}
}

func TestCommandRecordWithoutTaskIsValidForEveryWindowReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := `{"time":"2026-11-24T12:00:00Z","kind":"command","project":"projectA","command":"stats"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, load := range map[string]func() ([]Record, int, error){
		"full":   func() ([]Record, int, error) { return Load(path, time.Time{}) },
		"window": func() ([]Record, int, error) { return LoadWindow(path, time.Time{}, "projectA", int64(len(line))) },
		"matching": func() ([]Record, int, error) {
			return LoadWindowMatching(path, time.Time{}, []RecordMatch{{Project: "projectA"}}, int64(len(line)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			rows, malformed, err := load()
			if err != nil || malformed != 0 || len(rows) != 1 || rows[0].Kind != KindCommand || rows[0].Task != "" {
				t.Fatalf("reader returned rows=%+v malformed=%d err=%v", rows, malformed, err)
			}
		})
	}
	if _, valid := decodeIndexedGateRecord([]byte(strings.TrimSpace(line))); !valid {
		t.Fatal("indexed gate decoder rejected command row without task")
	}
}

func TestLoadWindowMatchingCountsMalformedForeignRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	data := "{\"time\":\"2026-11-24T12:00:00Z\",\"kind\":\"\",\"task\":\"other\",\"profile\":\"foreign:gate\"}\n" +
		"{\"time\":\"not-a-time\",\"kind\":\"step\",\"task\":\"other\",\"profile\":\"foreign:gate\"}\n" +
		"{\"time\":\"2026-11-24T12:00:00Z\",\"kind\":null,\"task\":\"other\",\"profile\":\"foreign:gate\"}\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "repo:gate", Step: "wanted"}}, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || malformed != 3 {
		t.Fatalf("foreign rows = %d records and %d malformed lines, want 0 and 3", len(rows), malformed)
	}
}

func TestLoadWindowMatchingUsesVerifiedGateIndexForMalformedCount(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "legacy-index-path-is-a-file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", blocker)
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	data := []byte("{\"kind\":\"task\",\"task\":\"foreign\",\"time\":\"2026-11-26T12:00:00Z\"}\n" +
		"{\"kind\":\"task\",\"task\":\"foreign\",\"time\":\"bad\"}\n" +
		"{\"kind\":\"step\",\"task\":\"build\",\"profile\":\"projectA:gate\",\"step\":\"check\",\"project\":\"projectA\",\"time\":\"2026-11-26T12:00:01Z\",\"wall_s\":1,\"exit\":0}\n")
	if err := os.WriteFile(path+".1", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	matches := []RecordMatch{{Profile: "projectA:gate", Step: "check"}}
	wantRows, wantBad, err := LoadWindowMatching(path, time.Time{}, matches, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(blocker); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("legacy reference created an index: info=%v err=%v", info, err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", filepath.Join(t.TempDir(), "index"))
	for range 2 {
		rows, bad, err := LoadWindowMatching(path, time.Time{}, matches, int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(rows, wantRows) || bad != wantBad || bad != 1 {
			t.Fatalf("indexed result rows=%d malformed=%d, want rows=%d malformed=%d", len(rows), bad, len(wantRows), wantBad)
		}
	}
}

func TestLoadWindowMatchingStopsIndexBuildsAfterStoreFailure(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "stats.jsonl")
	line := []byte("{\"time\":\"2026-11-26T12:00:00Z\",\"kind\":\"step\",\"task\":\"build\",\"project\":\"projectA\",\"profile\":\"projectA:gate\",\"step\":\"check\",\"wall_s\":1}\n")
	for i := 1; i <= 4; i++ {
		if err := os.WriteFile(fmt.Sprintf("%s.%d", path, i), line, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	matches := []RecordMatch{{Profile: "projectA:gate", Step: "check"}}
	blocker := filepath.Join(t.TempDir(), "disabled-index")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", blocker)
	wantRows, wantBad, err := LoadWindowMatching(path, time.Time{}, matches, int64(len(line)*4))
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(blocker); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("legacy reference created an index: info=%v err=%v", info, err)
	}
	indexDir := newGateIndexCollisionDir(t, path)
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	previousBuilder := gateIndexBuildForCache
	calls := 0
	gateIndexBuildForCache = func(file gateFile, key gateIndexKey) (*gateFileIndex, error) {
		calls++
		return previousBuilder(file, key)
	}
	t.Cleanup(func() { gateIndexBuildForCache = previousBuilder })
	gotRows, gotBad, err := LoadWindowMatching(path, time.Time{}, matches, int64(len(line)*4))
	if err != nil {
		t.Fatal(err)
	}
	if calls > 1 {
		t.Fatalf("failed deepen index builds = %d, want stop after first failed store", calls)
	}
	if !reflect.DeepEqual(gotRows, wantRows) || gotBad != wantBad {
		t.Fatalf("failed-index fallback rows=%d malformed=%d, want rows=%d malformed=%d", len(gotRows), gotBad, len(wantRows), wantBad)
	}
}

func TestLoadWindowMatchingRejectsForeignRecordWithOnlyNestedTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := `{"time":123,"kind":"step","task":"other","profile":"foreign:gate","meta":{"time":"2026-11-24T12:00:00Z"}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "repo:gate", Step: "wanted"}}, int64(len(line)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || malformed != 1 {
		t.Fatalf("matching read returned %d rows and %d malformed lines, want 0 and 1", len(rows), malformed)
	}
}

func TestLoadWindowMatchingAcceptsForeignRecordWithoutPackage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := `{"time":"2026-11-24T12:00:00Z","kind":"step","task":"other","profile":"foreign:gate"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "repo:gate", Step: "wanted"}}, int64(len(line)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || malformed != 0 {
		t.Fatalf("matching read returned %d rows and %d malformed lines, want 0 and 0", len(rows), malformed)
	}
}

func TestLoadWindowMatchingAcceptsForeignRecordWithObjectDelimiterInString(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := objectDelimiterStepRecord(t, "projectB", "projectB:gate", "other")
	if err := os.WriteFile(path, line, 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "projectA:gate", Step: "wanted"}}, int64(len(line)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || malformed != 0 {
		t.Fatalf("matching read returned %d rows and %d malformed lines, want 0 and 0", len(rows), malformed)
	}
}

func TestLoadWindowMatchingRejectsConcatenatedForeignObjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := objectDelimiterStepRecord(t, "projectB", "projectB:gate", "other")
	joined := append(bytes.TrimSuffix(line, []byte{'\n'}), line...)
	if err := os.WriteFile(path, joined, 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "projectA:gate", Step: "wanted"}}, int64(len(joined)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || malformed != 1 {
		t.Fatalf("matching read returned %d rows and %d malformed lines, want 0 and 1", len(rows), malformed)
	}
}

func TestLoadWindowMatchingAcceptsMatchedRecordWithObjectDelimiterInString(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := objectDelimiterStepRecord(t, "projectA", "projectA:gate", "wanted")
	if err := os.WriteFile(path, line, 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "projectA:gate", Step: "wanted"}}, int64(len(line)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Step != "wanted" || malformed != 0 {
		t.Fatalf("matching read returned %d rows and %d malformed lines, want 1 and 0", len(rows), malformed)
	}
}

func objectDelimiterStepRecord(t *testing.T, project, profile, step string) []byte {
	t.Helper()
	line, err := json.Marshal(Record{
		Time:    time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC),
		Kind:    KindStep,
		Task:    "gate",
		Project: project,
		Profile: profile,
		Step:    step,
		Here:    "valid writer text: }{",
		WallS:   1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return append(line, '\n')
}

func TestLoadWindowMatchingStopsAfterFiveLocalRowsAcrossProjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	var current []byte
	for i := range 5 {
		project := "/repo/a"
		if i%2 != 0 {
			project = "/repo/b"
		}
		row, err := json.Marshal(Record{Time: now.Add(time.Duration(i) * time.Second), Kind: KindStep, Task: "gate", Project: project, Profile: "repo:gate", Step: "check", Run: string(rune('a' + i)), Exit: 0, WallS: 1})
		if err != nil {
			t.Fatal(err)
		}
		current = append(append(current, row...), '\n')
	}
	if err := os.WriteFile(path, current, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1", []byte("torn older row\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := LoadWindowMatching(path, time.Time{}, []RecordMatch{{Profile: "repo:gate", Step: "check"}}, int64(len(current)+len("torn older row\n")))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 || malformed != 0 {
		t.Fatalf("window returned %d rows and %d malformed lines, want 5 rows and no older read", len(rows), malformed)
	}
}
