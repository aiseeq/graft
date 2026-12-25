package stats

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

func TestCommandRecordWithoutTaskIsValidForEveryReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := `{"time":"2026-11-24T12:00:00Z","kind":"command","project":"projectA","command":"stats"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := Load(path, time.Time{})
	if err != nil || malformed != 0 || len(rows) != 1 || rows[0].Kind != KindCommand || rows[0].Task != "" {
		t.Fatalf("reader returned rows=%+v malformed=%d err=%v", rows, malformed, err)
	}
	if _, valid := decodeIndexedGateRecord([]byte(strings.TrimSpace(line))); !valid {
		t.Fatal("indexed gate decoder rejected command row without task")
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
