package stats

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func loadGateHistoryWithoutIndex(t *testing.T, path, project string, since time.Time) ([]Record, error) {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "index-disabled")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		return nil, fmt.Errorf("creating disabled-index blocker: %w", err)
	}
	previous, wasSet := os.LookupEnv("GRAFT_GATE_INDEX_DIR")
	if err := os.Setenv("GRAFT_GATE_INDEX_DIR", blocker); err != nil {
		return nil, fmt.Errorf("disabling gate index: %w", err)
	}
	records, loadErr := LoadGateHistory(path, project, since)
	if wasSet {
		_ = os.Setenv("GRAFT_GATE_INDEX_DIR", previous)
	} else {
		_ = os.Unsetenv("GRAFT_GATE_INDEX_DIR")
	}
	if info, err := os.Stat(blocker); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("legacy reference created an index: info=%v err=%v", info, err)
	}
	if loadErr != nil {
		return nil, loadErr
	}
	return records, nil
}

func TestGateHistoryReadersAcceptCommandWithoutTask(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	line := `{"time":"2026-11-24T12:00:00Z","kind":"command","project":"projectA","command":"leaks"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	unindexed, err := loadGateHistoryWithoutIndex(t, path, "projectA", time.Time{})
	if err != nil || len(unindexed) != 1 || unindexed[0].Kind != KindCommand || unindexed[0].Task != "" {
		t.Fatalf("unindexed gate history = %+v, %v", unindexed, err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", filepath.Join(t.TempDir(), "index"))
	indexed, err := LoadGateHistory(path, "projectA", time.Time{})
	if err != nil || len(indexed) != 1 || indexed[0].Kind != KindCommand || indexed[0].Task != "" {
		t.Fatalf("indexed gate history = %+v, %v", indexed, err)
	}
}

func TestLoadGateHistoryMatchesFullJournal(t *testing.T) {
	const project = `projectA/<&"`
	now := time.Now()
	mem := 12.0
	for _, mode := range []string{"light", "foreign-cache", "foreign-cache-escaped-reason", "foreign-remote", "foreign-step", "escaped-link", "failed"} {
		t.Run(mode, func(t *testing.T) {
			var records []Record
			for i := range LightGateRuns {
				run := string(rune('a' + i))
				records = append(records,
					Record{Kind: KindStep, Task: GateTask, Project: project, Run: run, Step: "check", UserS: .1, TreeMemMB: &mem},
					Record{Kind: KindTask, Task: GateTask, Project: project, Run: run, Steps: 1, UserS: .1, TreeMemMB: &mem, Time: now.Add(time.Duration(i) * time.Second)},
					Record{Kind: KindTask, Task: "other", Project: "projectB", Run: "other" + run},
				)
			}
			switch mode {
			case "foreign-cache", "foreign-cache-escaped-reason":
				reason := ""
				if mode == "foreign-cache-escaped-reason" {
					reason = "\x1b failure"
				}
				records = append(records, Record{Kind: KindTask, Task: "nested", Project: "projectB", Run: "child", Parent: "e", Reason: reason}, Record{Kind: KindCacheHit, Task: "nested", Project: "projectB", Run: "grandchild", Parent: "child", Reason: reason})
			case "foreign-remote":
				records = append(records, Record{Kind: KindTask, Task: "nested", Project: "projectB", Run: "child", Parent: "e"}, Record{Kind: KindStep, Task: "nested", Project: "projectB", Run: "child", Host: "hostA"})
			case "foreign-step":
				records = append(records, Record{Kind: KindStep, Task: "nested", Project: "projectB", Run: "e", Step: "check", UserS: 5, TreeMemMB: &mem})
			case "failed":
				records[len(records)-2].Exit = 1
				records[len(records)-2].UserS = 5
			}
			path := filepath.Join(t.TempDir(), "stats.jsonl")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range records {
				if r.Time.IsZero() {
					r.Time = now
				}
				if err := json.NewEncoder(f).Encode(r); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "escaped-link" {
				for _, line := range []string{
					fmt.Sprintf(`{"kind":"task","project":"projectB","task":"nested","\u0072un":"child","PARENT":"e","time":%q}`, now.Format(time.RFC3339Nano)),
					fmt.Sprintf(`{"kind":"cache-hit","project":"projectB","task":"nested","run":"child","time":%q}`, now.Format(time.RFC3339Nano)),
				} {
					if _, err := f.WriteString(line + "\n"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := f.WriteString(`{"kind":"step","project":"projectB","task":"broken"` + "\n"); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			since := now.Add(-time.Hour)
			full, malformed, err := Load(path, since)
			if err != nil || malformed != 1 {
				t.Fatalf("full: malformed=%d error=%v", malformed, err)
			}
			selected, err := LoadGateHistory(path, project, since)
			if err != nil {
				t.Fatal(err)
			}
			for _, steps := range [][]string{{"check"}, {"other"}, nil} {
				if a, b := LightGate(full, project, since), LightGate(selected, project, since); a != b {
					t.Fatalf("LightGate full=%v selected=%v", a, b)
				}
				if a, b := SplitLightGate(full, project, since, steps), SplitLightGate(selected, project, since, steps); a != b {
					t.Fatalf("SplitLightGate %v full=%v selected=%v", steps, a, b)
				}
			}
			if len(selected) >= len(full) {
				t.Fatalf("no filtering: %d of %d", len(selected), len(full))
			}
		})
	}
}

func TestGateHistorySnapshotAcrossAppendAndRotation(t *testing.T) {
	for _, rotate := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotation_%t", rotate), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "stats.jsonl")
			now := time.Now()
			since := now.Add(-time.Hour)
			mem := 12.0
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			enc := json.NewEncoder(f)
			for i := range LightGateRuns - 1 {
				run := fmt.Sprintf("run%d", i)
				for _, rec := range []Record{
					{Kind: KindStep, Task: GateTask, Project: "projectA", Run: run, Step: "check", UserS: .1, TreeMemMB: &mem},
					{Kind: KindTask, Task: GateTask, Project: "projectA", Run: run, Steps: 1, UserS: .1, TreeMemMB: &mem, Time: now.Add(time.Duration(i) * time.Second)},
				} {
					if rec.Time.IsZero() {
						rec.Time = now
					}
					if err := enc.Encode(rec); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			closedRow, err := json.Marshal(Record{Kind: KindCacheHit, Task: "nested", Project: "projectB", Run: "child", Parent: "run0", Time: now})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+".1", append(closedRow, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			before, _, err := Load(path, since)
			if err != nil {
				t.Fatal(err)
			}
			selected, err := loadGateHistory(path, "projectA", since, func() {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				for _, rec := range []Record{
					{Kind: KindCacheHit, Task: "nested", Project: "projectB", Run: "child", Parent: "new"},
					{Kind: KindStep, Task: GateTask, Project: "projectA", Run: "new", Step: "check", UserS: .1, TreeMemMB: &mem},
					{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "new", Steps: 1, UserS: .1, TreeMemMB: &mem, Time: now.Add(5 * time.Second)},
				} {
					if rec.Time.IsZero() {
						rec.Time = now
					}
					if err := json.NewEncoder(f).Encode(rec); err != nil {
						t.Fatal(err)
					}
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
				if rotate {
					if err := os.Rename(path+".1", path+".2"); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(path, path+".1"); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			after, _, err := Load(path, since)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(selected, before) {
				t.Fatalf("snapshot changed: got %+v, before %+v", selected, before)
			}
			for _, decision := range []func([]Record) bool{
				func(r []Record) bool { return LightGate(r, "projectA", since) },
				func(r []Record) bool { return SplitLightGate(r, "projectA", since, []string{"check"}) },
			} {
				if decision(selected) != decision(before) || decision(selected) || decision(after) {
					t.Fatal("unexpected light decision for snapshot or complete append")
				}
				var inconsistent []Record
				for _, rec := range after {
					if rec.Project == "projectA" {
						inconsistent = append(inconsistent, rec)
					}
				}
				if !decision(inconsistent) {
					t.Fatal("fixture does not expose inconsistent mixed snapshot")
				}
			}
		})
	}
}

func TestGateHistoryRejectsTruncationDuringSnapshotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	data, err := json.Marshal(Record{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "run1", Steps: 1, Time: now})
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = loadGateHistory(path, "projectA", now.Add(-time.Hour), func() {
		if err := os.Truncate(path, 1); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncation during snapshot read error = %v, want unexpected EOF", err)
	}
}

func TestGateHistoryRechecksIndexedSourceAfterRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	writeGateTestRecords(t, path+".1", Record{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "run1", Steps: 1, Time: now})
	writeGateTestRecords(t, path)
	indexDir := filepath.Join(t.TempDir(), "index")
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	buildTestGateIndexes(t, path)
	want, err := loadGateHistoryWithoutIndex(t, path, "projectA", now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got, err := loadGateHistory(path, "projectA", now.Add(-time.Hour), func() {
		f, err := os.OpenFile(path+".1", os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(`{"kind":"task","task":"nested","project":"projectB","run":"child"}` + "\n")); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("source recheck result differs from snapshot: got=%+v want=%+v", got, want)
	}
}

func TestGateHistoryRecheckRejectsChangedIndexedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl.1")
	writeGateTestRecords(t, path, Record{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "run1", Steps: 1, Time: time.Now().UTC()})
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	key, err := gateIndexMetadata(f)
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(make([]byte, info.Size()), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	err = recheckGateHistoryFiles([]gateFile{{file: f, size: info.Size()}}, []bool{true}, []gateIndexKey{key})
	if err == nil {
		t.Fatal("accepted changed indexed source")
	}
}

func TestGateHistoryRejectsIndexKeyChangedBetweenPasses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl.1")
	writeGateTestRecords(t, path, Record{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "run1", Steps: 1, Time: time.Now().UTC()})
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	key, err := gateIndexStat(f)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := buildGateIndex(gateFile{file: f, size: info.Size()}, key)
	if err != nil {
		t.Fatal(err)
	}
	foreignKey := key
	foreignKey.Source += "-foreign"
	_, err = loadGateHistoryRecords([]gateFile{{file: f, size: info.Size()}}, "projectA", []byte(`"projectA"`), []byte(`"projectA"`), []bool{true}, []gateIndexKey{foreignKey}, []*gateFileIndex{idx}, map[string]bool{"run1": true})
	if err == nil {
		t.Fatal("accepted index whose key changed between passes")
	}
}

func TestGateHistoryDoesNotBuildIndexesBeforeDecision(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "stats.jsonl")
	now := time.Now().UTC()
	for i := 1; i <= 4; i++ {
		row := Record{Kind: KindTask, Task: GateTask, Project: "projectA", Run: fmt.Sprintf("run%d", i), Steps: 1, Time: now}
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fmt.Sprintf("%s.%d", path, i), append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(t.TempDir(), "disabled-index")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", blocker)
	want, err := LoadGateHistory(path, "projectA", now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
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
	got, err := LoadGateHistory(path, "projectA", now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("decision synchronously built %d indexes, want none", calls)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("failed-index fallback differs: got %d records, want %d", len(got), len(want))
	}
}

func makeGateIndexCollisions(t *testing.T, indexDir string, files []string) {
	t.Helper()
	for _, file := range files {
		if !rotated(filepath.Base(file)) {
			continue
		}
		opened, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		key, err := gateIndexStat(opened)
		_ = opened.Close()
		if err != nil {
			t.Fatal(err)
		}
		collision := gateIndexPath(indexDir, key)
		if err := os.Mkdir(collision, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(collision, "keep"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func newGateIndexCollisionDir(t *testing.T, path string) string {
	t.Helper()
	indexDir := filepath.Join(t.TempDir(), "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	files, err := Files(path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	makeGateIndexCollisions(t, indexDir, files)
	return indexDir
}

func TestGateHistoryUnusualSelection(t *testing.T) {
	for _, tc := range []struct {
		name, line          string
		edgeRun, edgeParent string
		match               bool
	}{
		{"parent case", `{"run":"child","Parent":"root"}`, "child", "root", true},
		{"duplicate run", `{"run":"wrong","parent":"root","run":"child"}`, "child", "root", true},
		{"escaped run key", `{"\u0072un":"child","parent":"root"}`, "child", "root", true},
		{"plain unrelated", `{"run":"other","parent":"root"}`, "other", "root", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := []byte(tc.line)
			unusual := unusualJSON(line)
			run, parent, fast := gateEdge(line, unusual)
			if !fast {
				var edge struct {
					Run    string `json:"run"`
					Parent string `json:"parent"`
				}
				if err := json.Unmarshal(line, &edge); err != nil {
					t.Fatal(err)
				}
				run, parent = edge.Run, edge.Parent
			}
			if run != tc.edgeRun || parent != tc.edgeParent {
				t.Fatalf("edge = %q, %q", run, parent)
			}
			if got := gateRunMatches(line, map[string]bool{"child": true}, unusual); got != tc.match {
				t.Fatalf("match = %t, want %t", got, tc.match)
			}
		})
	}
}

func TestGateHistoryIndexedUnusualLinesMatchLegacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	rows := []string{
		fmt.Sprintf(`{"kind":"task","task":"gate","project":"projectA","run":"root","steps":1,"time":%q}`, now.Format(time.RFC3339Nano)),
		`{"kind":"task","task":"nested","project":"projectB","run":"child","Parent":"root"}`,
		`{"kind":"task","task":"nested","project":"projectB","run":"wrong","parent":"root","run":"child"}`,
		`{"kind":"task","task":"nested","project":"projectB","\u0072un":"child","parent":"root"}`,
		`{"kind":"task","task":"unrelated","project":"project\u0042"}`,
	}
	if err := os.WriteFile(path+".1", []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	since := now.Add(-time.Hour)
	want, err := loadGateHistoryWithoutIndex(t, path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", filepath.Join(t.TempDir(), "index"))
	buildTestGateIndexes(t, path)
	got, err := LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unusual-line indexed records differ: got=%+v want=%+v", got, want)
	}
}

func TestGateIndexRejectsFileChangedDuringBuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl.1")
	if err := os.WriteFile(path, []byte(`{"kind":"step","task":"gate"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "index")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", dir)
	previousBuilder := gateIndexBuildForCache
	gateIndexBuildForCache = func(file gateFile, key gateIndexKey) (*gateFileIndex, error) {
		idx, buildErr := previousBuilder(file, key)
		mutator, openErr := os.OpenFile(path, os.O_WRONLY, 0)
		if openErr == nil {
			at := bytes.Index([]byte(`{"kind":"step","task":"gate"}`+"\n"), []byte("step"))
			_, openErr = mutator.WriteAt([]byte("task"), int64(at))
			_ = mutator.Close()
		}
		if buildErr != nil {
			return nil, buildErr
		}
		return idx, openErr
	}
	t.Cleanup(func() { gateIndexBuildForCache = previousBuilder })
	if _, ok := buildMissingGateIndex(gateFile{file: f, size: info.Size()}); ok {
		t.Fatal("accepted index after source changed during build")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("stored index for changed source: %v", entries)
	}
	_ = f.Close()
}

func TestGateIndexRejectsExactMiBUnterminatedLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl.1")
	line := bytes.Repeat([]byte{'x'}, 1<<20)
	if err := os.WriteFile(path, line, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildGateIndex(gateFile{file: f, size: info.Size()}, gateIndexKey{}); err == nil {
		t.Fatal("accepted unterminated line at Scanner's exact token limit")
	}
}

func TestGateHistoryIndexAndCorruptionFallback(t *testing.T) {
	indexDir := filepath.Join(t.TempDir(), "cache")
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	write := func(dst string, rows ...Record) {
		t.Helper()
		f, err := os.Create(dst)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.Time.IsZero() {
				row.Time = now
			}
			if err := json.NewEncoder(f).Encode(row); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var rows []Record
	for i := range LightGateRuns {
		run := fmt.Sprintf("run%d", i)
		rows = append(rows,
			Record{Kind: KindStep, Task: GateTask, Project: "projectA", Run: run, Step: "check"},
			Record{Kind: KindTask, Task: GateTask, Project: "projectA", Run: run, Steps: 1, Time: now},
		)
	}
	rows = append(rows,
		Record{Kind: KindCacheHit, Task: "nested", Project: "example.com/PROJ-123", Run: "child", Parent: "run0"},
	)
	write(path+".1", rows...)
	write(path)
	since := now.Add(-time.Hour)
	legacyDir := filepath.Join(t.TempDir(), "legacy-cache-is-a-file")
	if err := os.WriteFile(legacyDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", legacyDir)
	want, err := loadGateHistory(path, "projectA", since, nil)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(legacyDir); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("legacy reference created an index: info=%v err=%v", info, err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	buildTestGateIndexes(t, path)
	var wg sync.WaitGroup
	gotConcurrent := make([][]Record, 2)
	concurrentErr := make([]error, 2)
	for i := range gotConcurrent {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			gotConcurrent[i], concurrentErr[i] = LoadGateHistory(path, "projectA", since)
		}(i)
	}
	wg.Wait()
	for i := range gotConcurrent {
		if concurrentErr[i] != nil {
			t.Fatal(concurrentErr[i])
		}
		if !reflect.DeepEqual(gotConcurrent[i], want) {
			t.Fatalf("concurrent build %d differs", i)
		}
	}
	entries, err := os.ReadDir(indexDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("index directory: entries=%d err=%v", len(entries), err)
	}
	got, err := LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("indexed history differs: got %d records, want %d", len(got), len(want))
	}
	indexPath := filepath.Join(indexDir, entries[0].Name())
	data, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := decodeGateIndexEnvelope(data)
	if err != nil {
		t.Fatal(err)
	}
	validData := bytes.Clone(data)
	validKey := envelope.Key
	envelope.Key.Source = "foreign-source"
	foreignData, err := encodeGateIndexEnvelope(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(indexPath, foreignData, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadGateIndex(indexPath, validKey); err == nil {
		t.Fatal("foreign journal index key was accepted")
	}
	if err := os.WriteFile(indexPath, validData, 0600); err != nil {
		t.Fatal(err)
	}
	envelope, err = decodeGateIndexEnvelope(validData)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(envelope.Body))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if err := zr.Close(); err != nil {
		t.Fatal(err)
	}
	altered, err := decodeGateIndexBody(plain)
	if err != nil {
		t.Fatal(err)
	}
	delete(altered.Projects, "projectA")
	altered.Roots = nil
	var body bytes.Buffer
	encoded, err := encodeGateIndexBody(altered)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(&body)
	if _, err := zw.Write(encoded); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	envelope.Body = body.Bytes()
	// Leave the original digest so a semantic but untrusted body must fall back.
	data, err = encodeGateIndexEnvelope(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(indexPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadGateHistory(path, "projectA", since)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("checksum mismatch: records=%d err=%v", len(got), err)
	}
	file, err := os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	if _, ok := buildMissingGateIndex(gateFile{file: file, size: info.Size()}); !ok {
		file.Close()
		t.Fatal("could not rebuild index before the corruption check")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 0x40
	if err := os.WriteFile(indexPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("corrupt index changed result: got %d records, want %d", len(got), len(want))
	}
	if _, err := os.Stat(indexPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt current-version index was not discarded: %v", err)
	}
	file, err = os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	info, err = file.Stat()
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	if _, ok := buildMissingGateIndex(gateFile{file: file, size: info.Size()}); !ok {
		file.Close()
		t.Fatal("could not rebuild index for the next version check")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err = decodeGateIndexEnvelope(data)
	if err != nil {
		t.Fatal(err)
	}
	envelope.Version++
	data, err = encodeGateIndexEnvelope(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(indexPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadGateHistory(path, "projectA", since)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("foreign index version: records=%d err=%v", len(got), err)
	}
	withLate := append(rows, Record{Kind: KindStep, Task: GateTask, Project: "projectA", Run: "late", Step: "check"}, Record{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "late", Steps: 1, Time: now.Add(time.Second)})
	write(path+".1", withLate...)
	got, err = LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	want, err = loadGateHistoryWithoutIndex(t, path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("late append changed result: got %d records, want %d", len(got), len(want))
	}
	write(path+".1", rows[:2]...)
	got, err = LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	want, err = loadGateHistoryWithoutIndex(t, path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("truncate changed result: got %d records, want %d", len(got), len(want))
	}
	info, err = os.Stat(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte("projectA"), []byte("projectB"))
	if bytes.Contains(data, []byte("projectA")) {
		t.Fatal("same-size rewrite fixture still contains the old project")
	}
	if err := os.WriteFile(path+".1", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path+".1", info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	got, err = LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	want, err = loadGateHistoryWithoutIndex(t, path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 0 {
		t.Fatalf("same-size rewrite fixture selected %d legacy records, want none", len(want))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("same-size rewrite changed result: got %d records, want %d", len(got), len(want))
	}
}

func TestGateHistoryCRLFAfterProjectLineMatchesLegacy(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	mem := 12.0
	var data bytes.Buffer
	var heavyOffset int64
	rows := []Record{
		{Kind: KindTask, Task: "build", Project: "projectB", Run: "other", Time: now},
		{Kind: KindStep, Task: GateTask, Project: "projectA", Run: "heavy", Step: "check", UserS: 50, TreeMemMB: &mem, Time: now},
		{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "heavy", Steps: 1, UserS: 50, TreeMemMB: &mem, Time: now},
	}
	for i, row := range rows {
		line, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		data.Write(line)
		if i == 0 {
			data.WriteByte('\r')
			heavyOffset = int64(data.Len() + 1)
		}
		data.WriteByte('\n')
	}
	if err := os.WriteFile(path+".1", data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := openGateFiles([]string{path + ".1"})
	if err != nil {
		t.Fatal(err)
	}
	defer files[0].file.Close()
	key, err := gateIndexStat(files[0].file)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := buildGateIndex(files[0], key)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Lines) != len(rows) || idx.Lines[1].Offset != heavyOffset {
		t.Fatalf("raw CRLF offset = %d, want %d", idx.Lines[1].Offset, heavyOffset)
	}
	since := now.Add(-time.Hour)
	blocker := filepath.Join(t.TempDir(), "index-is-a-file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", blocker)
	want, err := LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", filepath.Join(t.TempDir(), "index"))
	got, err := LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) || LightGate(got, "projectA", since) != LightGate(want, "projectA", since) {
		t.Fatalf("CRLF indexed result differs: records=%d/%d light=%t/%t", len(got), len(want), LightGate(got, "projectA", since), LightGate(want, "projectA", since))
	}
}

func TestGateIndexCleanupIsScopedToJournal(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index")
	t.Setenv("GRAFT_GATE_INDEX_DIR", dir)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(t.TempDir(), "stats.jsonl"), filepath.Join(t.TempDir(), "stats.jsonl")
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path+".1", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sourceA, err := gateIndexSource(a)
	if err != nil {
		t.Fatal(err)
	}
	indexA := filepath.Join(dir, sourceA+"-1-2-3.gidx")
	if err := os.WriteFile(indexA, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanGateIndexes(b); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(indexA); err != nil {
		t.Fatalf("journal B cleanup removed journal A index: %v", err)
	}
}

func TestGateIndexCleanupPreservesLookalikeForeignFiles(t *testing.T) {
	dir := t.TempDir()
	source := "journal-source"
	path := filepath.Join(dir, source+"-unrelated.gidx")
	if err := os.WriteFile(path, []byte("not a gate index"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sweepGateIndexes(dir, source, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lookalike foreign file was removed: %v", err)
	}
}

func TestGateIndexCleanupRemovesPreviousVersionAndExactTempNames(t *testing.T) {
	dir := t.TempDir()
	source := "journal-source"
	key := gateIndexKey{Source: source}
	body := []byte("fixture")
	checksum := sha256.Sum256(body)
	data, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: key, Checksum: hex.EncodeToString(checksum[:]), Body: body})
	if err != nil {
		t.Fatal(err)
	}
	data[7] = '1'
	data[11] = 1
	old := filepath.Join(dir, "34-25c5c689-16c.gidx")
	if err := os.WriteFile(old, data, 0600); err != nil {
		t.Fatal(err)
	}
	temp, err := os.CreateTemp(dir, ".gate-index-"+source+"-*")
	if err != nil {
		t.Fatal(err)
	}
	tempName := temp.Name()
	if err := temp.Close(); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(tempName, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	lookalike := filepath.Join(dir, ".gate-index-"+source+"-abcdefghijkl")
	if err := os.WriteFile(lookalike, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lookalike, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	longNumeric := filepath.Join(dir, ".gate-index-"+source+"-123456789012")
	if err := os.WriteFile(longNumeric, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(longNumeric, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := sweepGateIndexes(dir, source, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("previous index version remains: %v", err)
	}
	if _, err := os.Stat(tempName); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("valid stale temp remains: %v", err)
	}
	if _, err := os.Stat(lookalike); err != nil {
		t.Fatalf("lookalike temp was removed: %v", err)
	}
	if _, err := os.Stat(longNumeric); err != nil {
		t.Fatalf("out-of-template numeric temp was removed: %v", err)
	}
}

func TestGateIndexCleanupKeepsIndexCreatedAfterSnapshot(t *testing.T) {
	dir := t.TempDir()
	source := "journal-source"
	body := []byte("fixture")
	sum := sha256.Sum256(body)
	data, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: gateIndexKey{Source: source}, Checksum: hex.EncodeToString(sum[:]), Body: body})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, source+"-new.gidx")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	sweepStart := time.Now().Add(-time.Second)
	if err := sweepGateIndexesAt(dir, source, nil, sweepStart); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("index created after snapshot was removed: %v", err)
	}
}

func TestGateIndexCleanupKeepsIndexForFileShiftedAfterListing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", dir)
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	if err := os.WriteFile(path+".1", []byte("old history\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("current history\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	key, err := gateIndexMetadata(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	body, err := encodeGateIndexBody(&gateFileIndex{Runs: map[string][]int64{}, Projects: map[string][]int64{}})
	if err != nil {
		t.Fatal(err)
	}
	checksum := sha256.Sum256(body)
	data, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: key, Checksum: hex.EncodeToString(checksum[:]), Body: body})
	if err != nil {
		t.Fatal(err)
	}
	indexPath := gateIndexPath(dir, key)
	if err := os.WriteFile(indexPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	oldHook := gateIndexCleanupAfterFilesForTest
	gateIndexCleanupAfterFilesForTest = func() {
		if err := os.Rename(path+".1", path+".2"); err != nil {
			t.Errorf("rotate oldest copy: %v", err)
		}
		if err := os.Rename(path, path+".1"); err != nil {
			t.Errorf("shift current copy: %v", err)
		}
		if err := os.WriteFile(path, []byte("new current\n"), 0o600); err != nil {
			t.Errorf("write current copy: %v", err)
		}
	}
	t.Cleanup(func() { gateIndexCleanupAfterFilesForTest = oldHook })
	if err := cleanGateIndexes(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(indexPath); err != nil {
		t.Fatalf("index for rotated history file was removed: %v", err)
	}
}

func TestGateIndexRootTimeSupportsYear2300(t *testing.T) {
	want := time.Date(2300, 1, 1, 0, 0, 0, 123456789, time.UTC)
	idx := &gateFileIndex{
		Roots: []gateIndexRoot{{Project: "projectA", Run: "run1", Time: want, Steps: 1}},
		Runs:  map[string][]int64{}, Projects: map[string][]int64{},
	}
	body, err := encodeGateIndexBody(idx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeGateIndexBody(body)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Roots[0].Time.Equal(want) {
		t.Fatalf("root time round trip = %s, want %s", got.Roots[0].Time, want)
	}
}

func TestGateIndexSelectsDecodedProjectWithU2028(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl")
	project := "project\u2028tail"
	rows := make([]Record, 5)
	for i := range rows {
		rows[i] = Record{Kind: KindTask, Task: GateTask, Project: project, Run: fmt.Sprintf("run-%d", i), Steps: 1, Time: time.Now()}
	}
	writeGateTestRecords(t, path+".1", rows...)
	f, err := os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := buildMissingGateIndex(gateFile{file: f, size: info.Size()})
	if !ok {
		t.Fatal("failed to build decoded-field index")
	}
	if got := len(idx.Projects[project]); got != 5 {
		t.Fatalf("decoded project offsets = %d, want 5", got)
	}
	lines, err := indexedGateLines(gateFile{file: f, size: info.Size()}, idx, nil, project)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 5 {
		t.Fatalf("selected lines = %d, want 5", len(lines))
	}
}

func TestGateHistoryYear2300RootKeepsConnectedCacheHit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := time.Now().UTC()
	mem := 20.0
	var journal bytes.Buffer
	for i := range LightGateRuns {
		row := Record{Kind: KindTask, Task: GateTask, Project: "projectA", Run: fmt.Sprintf("light%d", i), Steps: 1, Time: now.Add(time.Duration(i) * time.Second), UserS: 0.1, TreeMemMB: &mem}
		line, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		journal.Write(append(line, '\n'))
	}
	heavyMem := 500.0
	heavy := Record{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "future-root", Steps: 1, Time: time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC), UserS: 10, TreeMemMB: &heavyMem}
	line, err := json.Marshal(heavy)
	if err != nil {
		t.Fatal(err)
	}
	journal.Write(append(line, '\n'))
	cacheHit := Record{Kind: KindCacheHit, Task: "nested", Project: "example.com/PROJ-123", Run: "foreign-child", Parent: "future-root", Time: now}
	line, err = json.Marshal(cacheHit)
	if err != nil {
		t.Fatal(err)
	}
	journal.Write(append(line, '\n'))
	if err := os.WriteFile(path+".1", journal.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(t.TempDir(), "disabled-index")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", blocker)
	full, err := LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", filepath.Join(t.TempDir(), "index"))
	indexed, err := LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := LightGateForKey(indexed, "projectA", since, time.Time{}, ""), LightGateForKey(full, "projectA", since, time.Time{}, ""); got != want {
		t.Fatalf("year-2300 root decision: indexed=%t full=%t", got, want)
	}
	if !LightGate(full, "projectA", since) {
		t.Fatal("fixture does not exercise connected cache hit")
	}
}

func TestGateHistoryYearZeroRootKeepsConnectedCacheHit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	since := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)
	root := time.Date(0, 1, 2, 0, 0, 0, 0, time.UTC)
	rows := []Record{
		{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "year-zero", Steps: 1, Time: root},
		{Kind: KindCacheHit, Task: "nested", Project: "example.com/PROJ-123", Run: "child", Parent: "year-zero", Time: root},
	}
	writeGateTestRecords(t, path+".1", rows...)
	writeGateTestRecords(t, path)
	indexDir := filepath.Join(t.TempDir(), "indexes")
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	blocker := filepath.Join(t.TempDir(), "disabled")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", blocker)
	want, err := LoadGateHistory(path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != len(rows) {
		t.Fatalf("legacy returned %d rows, want %d", len(want), len(rows))
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	buildTestGateIndexes(t, path)
	got, err := LoadGateHistory(path, "projectA", since)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("year-zero indexed result differs: records=%d/%d err=%v", len(got), len(want), err)
	}
}

func TestGateHistoryFallsBackWhenIndexedReadFails(t *testing.T) {
	indexDir := filepath.Join(t.TempDir(), "cache")
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	rows := []Record{
		{Kind: KindStep, Task: GateTask, Project: "projectA", Run: "run1", Step: "check", Time: now},
		{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "run1", Steps: 1, Time: now},
	}
	var journal bytes.Buffer
	for _, row := range rows {
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		journal.Write(b)
		journal.WriteByte('\n')
	}
	if err := os.WriteFile(path+".1", journal.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	buildTestGateIndexes(t, path)
	since := now.Add(-time.Hour)
	want, err := loadGateHistoryWithoutIndex(t, path, "projectA", since)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGateHistory(path, "projectA", since); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(indexDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("index directory: entries=%d err=%v", len(entries), err)
	}
	indexPath := filepath.Join(indexDir, entries[0].Name())
	data, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := decodeGateIndexEnvelope(data)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(envelope.Body))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if err := zr.Close(); err != nil {
		t.Fatal(err)
	}
	idx, err := decodeGateIndexBody(plain)
	if err != nil {
		t.Fatal(err)
	}
	idx.Lines[0].Length = 2 << 20
	var body bytes.Buffer
	encoded, err := encodeGateIndexBody(idx)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(&body)
	if _, err := zw.Write(encoded); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	envelope.Body = body.Bytes()
	sum := sha256.Sum256(envelope.Body)
	envelope.Checksum = hex.EncodeToString(sum[:])
	data, err = encodeGateIndexEnvelope(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(indexPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadGateHistory(path, "projectA", since)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("failed indexed read did not fall back: records=%d err=%v", len(got), err)
	}
}

func TestGateHistoryReadOnlyIndexDirectoryFallsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	rows := []Record{
		{Kind: KindStep, Task: GateTask, Project: "projectA", Run: "run1", Step: "check", Time: now},
		{Kind: KindTask, Task: GateTask, Project: "projectA", Run: "run1", Steps: 1, Time: now},
	}
	for _, dst := range []string{path + ".1", path} {
		f, err := os.Create(dst)
		if err != nil {
			t.Fatal(err)
		}
		if dst == path+".1" {
			for _, row := range rows {
				if err := json.NewEncoder(f).Encode(row); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	indexDir := filepath.Join(t.TempDir(), "readonly")
	if err := os.Mkdir(indexDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(indexDir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(indexDir, 0700); err != nil {
			t.Errorf("restore index directory permissions: %v", err)
		}
	})
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	want, err := loadGateHistoryWithoutIndex(t, path, "projectA", now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got, err := LoadGateHistory(path, "projectA", now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read-only cache changed result: got=%d want=%d", len(got), len(want))
	}
}

func TestGateHistoryCurrentFileStaysOnLegacyPath(t *testing.T) {
	indexDir := filepath.Join(t.TempDir(), "index")
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	var data bytes.Buffer
	for i := range LightGateRuns {
		for _, rec := range []Record{
			{Kind: KindStep, Task: GateTask, Project: "projectA", Run: fmt.Sprintf("run%d", i), Step: "check", Time: now},
			{Kind: KindTask, Task: GateTask, Project: "projectA", Run: fmt.Sprintf("run%d", i), Steps: 1, Time: now},
		} {
			if err := json.NewEncoder(&data).Encode(rec); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	current, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := current.Stat()
	if err != nil {
		_ = current.Close()
		t.Fatal(err)
	}
	if _, ok := buildMissingGateIndex(gateFile{file: current, size: info.Size()}); ok {
		_ = current.Close()
		t.Fatal("indexed current journal file")
	}
	_ = current.Close()
	if _, err := LoadGateHistory(path, "projectA", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(indexDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("current journal created index directory: %v", err)
	}
}

func buildTestGateIndexes(t *testing.T, path string) {
	t.Helper()
	files, err := Files(path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if !rotated(name) {
			continue
		}
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_, ok := buildMissingGateIndex(gateFile{file: f, size: info.Size()})
		_ = f.Close()
		if !ok {
			t.Fatalf("building fixture index for rotated file failed")
		}
	}
}

func writeGateTestRecords(t *testing.T, path string, rows ...Record) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if err := json.NewEncoder(f).Encode(row); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestGateHistorySelectsEscapedProjectWithoutLiteral(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now()
	var lines bytes.Buffer
	for i := range LightGateRuns {
		fmt.Fprintf(&lines, `{"kind":"step","task":"gate","project":"project\u0041","run":"r%d","step":"check","user_s":0.1,"tree_mem_mb":12,"time":%q}`+"\n", i, now.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
		fmt.Fprintf(&lines, `{"kind":"task","task":"gate","project":"project\u0041","run":"r%d","steps":1,"user_s":0.1,"tree_mem_mb":12,"time":%q}`+"\n", i, now.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
	}
	if err := os.WriteFile(path, lines.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	since := now.Add(-time.Hour)
	full, malformed, err := Load(path, since)
	if err != nil || malformed != 0 || !LightGate(full, "projectA", since) {
		t.Fatalf("fixture: %v malformed=%d records=%+v", err, malformed, full)
	}
	selected, err := LoadGateHistory(path, "projectA", since)
	if err != nil || !LightGate(selected, "projectA", since) || !SplitLightGate(selected, "projectA", since, []string{"check"}) {
		t.Fatalf("escaped project lost: %v records=%+v", err, selected)
	}
}

func TestGateHistoryEscapesOnlyInRelevantFields(t *testing.T) {
	for _, tc := range []struct {
		line string
		want bool
	}{
		{`{"project":"projectB","reason":"\u001b[31m failure"}`, false},
		{`{"project":"projectB","reason":"escaped \\\"quote\\\" \u001b"}`, false},
		{`{"project":"projectB","reason":"\/tmp"}`, false},
		{`{"project":"project\u0041"}`, true},
		{`{"project":"projectB","\u0072un":"child"}`, true},
		{`{"project":"projectB","RUN":"child\u0031"}`, true},
		{`{"project":"projectB","parent":"child\/one"}`, true},
		{`{"project":"projectB","reason":{"run":"a\u0031"}}`, false},
		{`{"project":"projectB","reason":"broken \u0041`, true},
	} {
		if got := unusualJSON([]byte(tc.line)); got != tc.want {
			t.Errorf("unusualJSON(%s) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

func TestGateHistoryAcrossRotatedFiles(t *testing.T) {
	now := time.Now()
	since := now.Add(-time.Hour)
	const project = "projectA"
	mem := 12.0
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested_older_%t", nested), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "stats.jsonl")
			current, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			for i := range LightGateRuns {
				run := string(rune('a' + i))
				for _, rec := range []Record{
					{Kind: KindStep, Task: GateTask, Project: project, Run: run, Step: "check", UserS: .1, TreeMemMB: &mem, Time: now.Add(time.Duration(i) * time.Second)},
					{Kind: KindTask, Task: GateTask, Project: project, Run: run, Steps: 1, UserS: .1, TreeMemMB: &mem, Time: now.Add(time.Duration(i) * time.Second)},
				} {
					if err := json.NewEncoder(current).Encode(rec); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := current.Close(); err != nil {
				t.Fatal(err)
			}
			old, err := os.Create(path + ".1")
			if err != nil {
				t.Fatal(err)
			}
			if nested {
				for _, rec := range []Record{
					{Kind: KindTask, Task: "nested", Project: "projectB", Run: "child", Parent: "e"},
					{Kind: KindCacheHit, Task: "nested", Project: "projectB", Run: "grandchild", Parent: "child"},
				} {
					if rec.Time.IsZero() {
						rec.Time = now
					}
					if err := json.NewEncoder(old).Encode(rec); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				rec := Record{Kind: KindTask, Task: GateTask, Project: project, Run: "old", Steps: 1, UserS: 20, TreeMemMB: &mem, Time: now.Add(-time.Minute)}
				if err := json.NewEncoder(old).Encode(rec); err != nil {
					t.Fatal(err)
				}
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			full, _, err := Load(path, since)
			if err != nil {
				t.Fatal(err)
			}
			selected, err := LoadGateHistory(path, project, since)
			if err != nil {
				t.Fatal(err)
			}
			for _, decision := range []struct {
				name                 string
				full, selected, want bool
			}{
				{"LightGate", LightGate(full, project, since), LightGate(selected, project, since), !nested},
				{"SplitLightGate", SplitLightGate(full, project, since, []string{"check"}), SplitLightGate(selected, project, since, []string{"check"}), !nested},
			} {
				if decision.full != decision.want || decision.selected != decision.full {
					t.Errorf("%s full=%t selected=%t want=%t", decision.name, decision.full, decision.selected, decision.want)
				}
			}
		})
	}
}

// A journal line may carry the project with < and & unescaped: valid JSON
// that Load decodes. LoadGateHistory selects it as Load does.
func TestLoadGateHistorySelectsUnescapedProject(t *testing.T) {
	const project = "projectA/<&"
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now()
	var lines bytes.Buffer
	for i := range LightGateRuns {
		fmt.Fprintf(&lines, `{"kind":"step","task":"gate","project":"%s","run":"r%d","step":"check","user_s":0.1,"tree_mem_mb":12,"time":%q}`+"\n", project, i, now.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
		fmt.Fprintf(&lines, `{"kind":"task","task":"gate","project":"%s","run":"r%d","steps":1,"user_s":0.1,"tree_mem_mb":12,"time":%q}`+"\n", project, i, now.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
	}
	if err := os.WriteFile(path, lines.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	since := now.Add(-time.Hour)
	full, malformed, err := Load(path, since)
	if err != nil || malformed != 0 {
		t.Fatalf("fixture: %v malformed=%d", err, malformed)
	}
	selected, err := LoadGateHistory(path, project, since)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := LightGate(full, project, since), LightGate(selected, project, since); a != b || !a {
		t.Fatalf("LightGate full=%v selected=%v (%d of %d records)", a, b, len(selected), len(full))
	}
}
