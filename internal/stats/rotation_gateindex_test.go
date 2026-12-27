package stats

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func assertRotatedStatsIndex(t *testing.T, path string) {
	t.Helper()
	indexDir, err := gateIndexDir()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("rotation synchronously created %d gate indexes", len(entries))
	}
	gateIndexRecovery.Lock()
	gateIndexRecovery.attempted = false
	gateIndexRecovery.Unlock()
	if err := RebuildOneMissingGateIndex(path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := getGateIndex(gateFile{file: f, size: info.Size()})
	if !ok || idx == nil {
		t.Fatal("post-gate recovery did not create an index for the shifted file")
	}
}

func TestAppendTaskRotationBuildsStatsIndex(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl")
	if err := os.WriteFile(path, []byte(`{"kind":"task","task":"old"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rec := Record{Kind: KindTask, Task: GateTask, Project: "projectA", Profile: "projectA:check", WallS: 1, Time: time.Now()}
	if err := Append(path, rec, 1); err != nil {
		t.Fatal(err)
	}
	assertRotatedStatsIndex(t, path)
}

func TestGateIndexFallbackReportsMetadataSizeMismatch(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl.1")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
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
	var fallbackErr error
	fallback := func(err error) (*gateFileIndex, bool) {
		fallbackErr = err
		return nil, false
	}
	if _, ok := getGateIndexWithFallback(gateFile{file: f, size: info.Size() + 1}, true, fallback); ok {
		t.Fatal("fallback unexpectedly returned an index")
	}
	if fallbackErr == nil || !strings.Contains(fallbackErr.Error(), "size mismatch") {
		t.Fatalf("fallback cause = %v, want metadata/file size mismatch", fallbackErr)
	}
}

func TestAppendRotationBuildsStatsIndexAndSkipsAdmissions(t *testing.T) {
	t.Run("stats", func(t *testing.T) {
		dir := t.TempDir()
		indexDir := filepath.Join(dir, "index")
		if err := os.Mkdir(indexDir, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
		path := filepath.Join(dir, "stats.jsonl")
		if err := os.WriteFile(path, []byte("old\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Append(path, Record{Kind: KindTask, Task: GateTask, Project: "projectA", Time: time.Now()}, 1); err != nil {
			t.Fatal(err)
		}
		assertRotatedStatsIndex(t, path)
	})
	t.Run("admissions", func(t *testing.T) {
		dir := t.TempDir()
		indexDir := filepath.Join(dir, "index")
		if err := os.Mkdir(indexDir, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
		path := filepath.Join(dir, "admissions.jsonl")
		if err := os.WriteFile(path, []byte("old\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Append(path, map[string]string{"admitted": "yes"}, 1); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(indexDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("admissions rotation created %d gate indexes", len(entries))
		}
	})
}

func TestRebuildOneMissingGateIndexBuildsAtMostOne(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl")
	row := []byte(`{"kind":"task","task":"gate","project":"projectA","run":"run1","steps":1,"time":"2026-11-28T00:00:00Z"}` + "\n")
	for _, suffix := range []string{".1", ".2"} {
		if err := os.WriteFile(path+suffix, row, 0600); err != nil {
			t.Fatal(err)
		}
	}
	gateIndexRecovery.Lock()
	gateIndexRecovery.attempted = false
	gateIndexRecovery.Unlock()
	if err := RebuildOneMissingGateIndex(path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("recovery built %d indexes, want exactly one", len(entries))
	}
	if err := RebuildOneMissingGateIndex(path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	entries, err = os.ReadDir(indexDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("second recovery attempt changed index count: %d, %v", len(entries), err)
	}
}

func TestRebuildOneMissingGateIndexRebuildsCorruptCurrentCandidate(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl")
	if err := os.WriteFile(path+".1", []byte(`{"kind":"task","task":"gate","project":"projectA","run":"run1","steps":1,"time":"2026-11-28T00:00:00Z"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	key, err := gateIndexStat(file)
	if closeErr := file.Close(); err != nil {
		t.Fatal(err)
	} else if closeErr != nil {
		t.Fatal(closeErr)
	}
	indexPath := filepath.Join(indexDir, gateIndexFilename(key))
	corrupt := []byte("existing but unreadable")
	if err := os.WriteFile(indexPath, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	gateIndexRecovery.Lock()
	gateIndexRecovery.attempted = false
	gateIndexRecovery.Unlock()
	file, err = os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	if _, ok := getGateIndex(gateFile{file: file, size: info.Size()}); ok {
		file.Close()
		t.Fatal("corrupt candidate unexpectedly loaded before recovery")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := RebuildOneMissingGateIndex(path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) == string(corrupt) {
		t.Fatal("recovery left a corrupt current-version candidate in place")
	}
	if _, err := loadGateIndex(indexPath, key); err != nil {
		t.Fatalf("recovery did not install a valid current-version index: %v", err)
	}
}

func TestRebuildOneMissingGateIndexReplacesOldFormat(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl")
	row := []byte(`{"kind":"task","task":"gate","project":"projectA","run":"run1","steps":1,"time":"2026-11-28T00:00:00Z"}` + "\n")
	if err := os.WriteFile(path+".1", row, 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	key, err := gateIndexMetadata(file)
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	body := []byte("old format")
	sum := sha256.Sum256(body)
	old, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: 1, Key: key, Checksum: hex.EncodeToString(sum[:]), Body: body})
	if err != nil {
		t.Fatal(err)
	}
	old[7] = '1'
	binary.BigEndian.PutUint32(old[8:12], 1)
	oldPath := filepath.Join(indexDir, gateIndexFilename(key))
	if err := os.WriteFile(oldPath, old, 0600); err != nil {
		t.Fatal(err)
	}
	gateIndexFallbackLogged = sync.Once{}
	file, err = os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	stderr, restore := captureGateIndexStderr(t)
	if _, ok := getGateIndex(gateFile{file: file, size: info.Size()}); ok {
		restore()
		file.Close()
		t.Fatal("old index unexpectedly loaded")
	}
	if got := stderr(); got != "" {
		restore()
		file.Close()
		t.Fatalf("old-format decision wrote stderr: %q", got)
	}
	restore()
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		file.Close()
		t.Fatalf("old-format index was not removed quietly: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	gateIndexRecovery.Lock()
	gateIndexRecovery.attempted = false
	gateIndexRecovery.Unlock()
	if err := RebuildOneMissingGateIndex(path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	file, err = os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := getGateIndex(gateFile{file: file, size: info.Size()}); !ok {
		t.Fatal("recovery did not install a current-format index")
	}
}

func TestFailedGateIndexBuildExpiresOldMarker(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "source-1.gidx")
	marker := gateIndexFailureMarker(indexPath)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	failed, err := failedGateIndexBuild(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if failed {
		t.Fatal("expired marker still blocks a build")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired marker was not removed: %v", err)
	}
}

func TestRotatedGateIndexFailureDoesNotFailStatsAppend(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(indexDir, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Append(path, Record{Kind: KindTask, Task: GateTask, Project: "projectA", Profile: "projectA:check", WallS: 1, Time: time.Now()}, 1); err != nil {
		t.Fatalf("index failure was returned as append failure: %v", err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("test did not exercise a rotated stats file: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		t.Fatalf("append data = %q, err=%v", data, err)
	}
}

func TestRecoverySkipsIndexWhoseBuildFailedPreviously(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl")
	row := []byte(`{"kind":"task","task":"gate","project":"projectA","run":"run1","steps":1,"time":"2026-11-28T00:00:00Z"}` + "\n")
	for _, suffix := range []string{".1", ".2"} {
		if err := os.WriteFile(path+suffix, row, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gateIndexRecovery.Lock()
	gateIndexRecovery.attempted = false
	gateIndexRecovery.Unlock()
	t.Cleanup(func() {
		gateIndexRecovery.Lock()
		gateIndexRecovery.attempted = false
		gateIndexRecovery.Unlock()
	})
	oldBuilder := gateIndexBuildForCache
	t.Cleanup(func() { gateIndexBuildForCache = oldBuilder })
	gateIndexBuildForCache = func(gateFile, gateIndexKey) (*gateFileIndex, error) {
		return nil, errors.New("synthetic build error")
	}
	err := RebuildOneMissingGateIndex(path, time.Time{})
	gateIndexBuildForCache = oldBuilder
	if err == nil {
		t.Fatal("failed build was not reported")
	}
	first, err := os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	firstKey, err := gateIndexMetadata(first)
	first.Close()
	if err != nil {
		t.Fatal(err)
	}
	if failed, err := failedGateIndexBuild(gateIndexPath(indexDir, firstKey)); err != nil || !failed {
		t.Fatal("failed build marker missing")
	}
	gateIndexRecovery.Lock()
	gateIndexRecovery.attempted = false // model the next graft process
	gateIndexRecovery.Unlock()
	if err := RebuildOneMissingGateIndex(path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	second, err := os.Open(path + ".2")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	info, err := second.Stat()
	if err != nil {
		t.Fatal(err)
	}
	secondKey, err := gateIndexMetadata(second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(gateIndexPath(indexDir, secondKey)); err != nil {
		t.Fatalf("next missing index was not built: %v", err)
	}
	_ = info
}

func TestCleanupRemovesRealLegacyV1IndexQuietly(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("testdata/gateindex-v1.gidx")
	if err != nil {
		t.Fatal(err)
	}
	source, err := gateIndexSource(filepath.Join(dir, "stats.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	// Keep the real v1 envelope and its legacy dev-inode-size filename shape.
	legacy := filepath.Join(indexDir, "34-25c5c689-16c.gidx")
	if err := os.WriteFile(legacy, fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sweepGateIndexesAt(indexDir, source, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy v1 index remains: %v", err)
	}
}

func TestCleanupRemovesLegacyVersionWithUnrelatedFilenameQuietly(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("testdata/gateindex-v1.gidx")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(indexDir, "unrelated-name.gidx")
	if err := os.WriteFile(path, fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	gateIndexCleanupLogged = sync.Once{}
	stderr, restore := captureGateIndexStderr(t)
	defer restore()
	if err := sweepGateIndexes(indexDir, "another-source", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy-format index remains: %v", err)
	}
	if got := stderr(); got != "" {
		t.Fatalf("quiet cleanup wrote stderr: %q", got)
	}
}

func TestCleanupPreservesNewerVersionIndexSilently(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	key := gateIndexKey{Source: "another-source"}
	body := []byte("future fixture")
	sum := sha256.Sum256(body)
	data, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: key, Checksum: hex.EncodeToString(sum[:]), Body: body})
	if err != nil {
		t.Fatal(err)
	}
	data[7] = '6'
	binary.BigEndian.PutUint32(data[8:12], 6)
	path := filepath.Join(indexDir, "future.gidx")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	gateIndexCleanupLogged = sync.Once{}
	stderr, restore := captureGateIndexStderr(t)
	defer restore()
	if err := sweepGateIndexes(indexDir, "current-source", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("newer-version index was removed: %v", err)
	}
	if got := stderr(); got != "" {
		t.Fatalf("newer-version index cleanup wrote stderr: %q", got)
	}
}

func TestCleanupKeepsAtomicallyReplacedOrphanIndex(t *testing.T) {
	dir := t.TempDir()
	source := "journal-source"
	path := filepath.Join(dir, source+"-orphan.gidx")
	oldBody := []byte("stale index")
	oldChecksum := sha256.Sum256(oldBody)
	oldData, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: gateIndexKey{Source: source}, Checksum: hex.EncodeToString(oldChecksum[:]), Body: oldBody})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, oldData, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	body := []byte("fresh replacement")
	checksum := sha256.Sum256(body)
	newData, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: gateIndexKey{Source: source}, Checksum: hex.EncodeToString(checksum[:]), Body: body})
	if err != nil {
		t.Fatal(err)
	}
	oldHook := gateIndexCleanupBeforeRemoveForTest
	gateIndexCleanupBeforeRemoveForTest = func(target string) {
		temp := target + ".replacement"
		if err := os.WriteFile(temp, newData, 0o600); err != nil {
			t.Errorf("write replacement index: %v", err)
			return
		}
		if err := os.Rename(temp, target); err != nil {
			t.Errorf("atomically replace index: %v", err)
		}
	}
	t.Cleanup(func() { gateIndexCleanupBeforeRemoveForTest = oldHook })
	if err := sweepGateIndexes(dir, source, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("replacement index was removed: %v", err)
	}
	if !bytes.Equal(got, newData) {
		t.Fatalf("replacement index contents changed: got %q", got)
	}
}

func TestCleanupKeepsReplacementOfLegacyIndex(t *testing.T) {
	dir := t.TempDir()
	source := "journal-source"
	path := filepath.Join(dir, source+"-1-2.gidx")
	legacy, err := os.ReadFile("testdata/gateindex-v1.gidx")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	body := []byte("fresh replacement")
	checksum := sha256.Sum256(body)
	newData, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: gateIndexKey{Source: source}, Checksum: hex.EncodeToString(checksum[:]), Body: body})
	if err != nil {
		t.Fatal(err)
	}
	oldHook := gateIndexCleanupBeforeOldFormatRemoveForTest
	gateIndexCleanupBeforeOldFormatRemoveForTest = func(target string) {
		temp := target + ".replacement"
		if err := os.WriteFile(temp, newData, 0o600); err != nil {
			t.Errorf("write replacement index: %v", err)
			return
		}
		if err := os.Rename(temp, target); err != nil {
			t.Errorf("atomically replace legacy index: %v", err)
		}
	}
	t.Cleanup(func() { gateIndexCleanupBeforeOldFormatRemoveForTest = oldHook })
	if err := sweepGateIndexes(dir, source, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("replacement for legacy index was removed: %v", err)
	}
	if !bytes.Equal(got, newData) {
		t.Fatalf("legacy index replacement contents changed: got %q", got)
	}
}

func TestCleanupEEXISTRestorationRemovesClaimedTemporary(t *testing.T) {
	dir := t.TempDir()
	source := "journal-source"
	path := filepath.Join(dir, source+"-orphan.gidx")
	oldBody := []byte("old index")
	oldSum := sha256.Sum256(oldBody)
	oldData, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: gateIndexKey{Source: source}, Checksum: hex.EncodeToString(oldSum[:]), Body: oldBody})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, oldData, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	newBody := []byte("replacement")
	newSum := sha256.Sum256(newBody)
	newData, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: gateIndexKey{Source: source}, Checksum: hex.EncodeToString(newSum[:]), Body: newBody})
	if err != nil {
		t.Fatal(err)
	}
	oldRemoveHook := gateIndexCleanupBeforeRemoveForTest
	oldRestoreHook := gateIndexCleanupBeforeRestoreForTest
	gateIndexCleanupBeforeRemoveForTest = func(target string) {
		temp := target + ".replacement"
		if err := os.WriteFile(temp, newData, 0o600); err != nil {
			t.Errorf("write replacement index: %v", err)
			return
		}
		if err := os.Rename(temp, target); err != nil {
			t.Errorf("replace orphan index: %v", err)
		}
	}
	gateIndexCleanupBeforeRestoreForTest = func(target string) {
		if err := os.WriteFile(target, newData, 0o600); err != nil {
			t.Errorf("write competing replacement: %v", err)
		}
	}
	t.Cleanup(func() {
		gateIndexCleanupBeforeRemoveForTest = oldRemoveHook
		gateIndexCleanupBeforeRestoreForTest = oldRestoreHook
	})
	if err := sweepGateIndexes(dir, source, nil); err != nil {
		t.Fatalf("cleanup treated an already restored replacement as an error: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, newData) {
		t.Fatalf("competing replacement missing or changed: bytes=%q err=%v", got, err)
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".gate-index-cleanup-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("claimed temporary files remain: %v", leftovers)
	}
}

func TestCleanupRemovesOldClaimedTemporary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gate-index-cleanup-stale")
	if err := os.WriteFile(path, []byte("abandoned"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := sweepGateIndexes(dir, "journal-source", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old cleanup temporary remains: %v", err)
	}
}

func TestDecisionPreservesNewerVersionIndexSilently(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl.1")
	if err := os.WriteFile(path, []byte(`{"kind":"task","task":"gate","project":"projectA"}`+"\n"), 0o600); err != nil {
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
	key, err := gateIndexMetadata(f)
	if err != nil {
		t.Fatal(err)
	}
	indexPath := gateIndexPath(indexDir, key)
	body := []byte("future fixture")
	sum := sha256.Sum256(body)
	data, err := encodeGateIndexEnvelope(gateIndexEnvelope{Version: gateIndexVersion, Key: key, Checksum: hex.EncodeToString(sum[:]), Body: body})
	if err != nil {
		t.Fatal(err)
	}
	data[7] = '6'
	binary.BigEndian.PutUint32(data[8:12], 6)
	if err := os.WriteFile(indexPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	gateIndexFallbackLogged = sync.Once{}
	stderr, restore := captureGateIndexStderr(t)
	defer restore()
	if _, ok := getGateIndex(gateFile{file: f, size: info.Size()}); ok {
		t.Fatal("accepted an index from a newer version")
	}
	if got := stderr(); got != "" {
		t.Fatalf("newer-version decision wrote stderr: %q", got)
	}
	if _, err := os.Stat(indexPath); err != nil {
		t.Fatalf("newer-version index was removed: %v", err)
	}
}

func TestCleanupRemovesMissingAndExpiredFailureMarkers(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	missingSource := filepath.Join(indexDir, "source-a-1.gidx.failed")
	if err := os.WriteFile(missingSource, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	expired := filepath.Join(indexDir, "source-b-1.gidx.failed")
	if err := os.WriteFile(expired, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(expired, old, old); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(indexDir, "foreign-a-1.gidx.failed")
	if err := os.WriteFile(foreign, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sweepGateIndexes(indexDir, "source", map[string]bool{"source-b-1.gidx": true}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{missingSource, expired} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("failure marker %q was not swept: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("foreign journal failure marker was removed: %v", err)
	}
}

func TestRecoveryBuildsNewestMissingIndexFirst(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stats.jsonl")
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	for name, row := range map[string]string{
		path + ".1": `{"kind":"task","task":"gate","project":"newest"}` + "\n",
		path + ".2": `{"kind":"task","task":"gate","project":"middle"}` + "\n",
		path + ".3": `{"kind":"task","task":"gate","project":"oldest"}` + "\n",
	} {
		if err := os.WriteFile(name, []byte(row), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gateIndexRecovery.Lock()
	gateIndexRecovery.attempted = false
	gateIndexRecovery.Unlock()
	t.Cleanup(func() {
		gateIndexRecovery.Lock()
		gateIndexRecovery.attempted = false
		gateIndexRecovery.Unlock()
	})
	for rank, suffix := range []string{".1", ".2", ".3"} {
		if rank > 0 {
			gateIndexRecovery.Lock()
			gateIndexRecovery.attempted = false // model the next graft process
			gateIndexRecovery.Unlock()
		}
		if err := RebuildOneMissingGateIndex(path, time.Time{}); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		key, err := gateIndexMetadata(f)
		if err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(gateIndexPath(indexDir, key)); err != nil {
			t.Fatalf("recovery did not index %s on attempt %d: %v", suffix, rank+1, err)
		}
		for _, later := range []string{".1", ".2", ".3"}[:rank] {
			f, err := os.Open(path + later)
			if err != nil {
				t.Fatal(err)
			}
			laterKey, err := gateIndexMetadata(f)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(gateIndexPath(indexDir, laterKey)); err != nil {
				t.Fatalf("earlier attempt did not leave %s indexed: %v", later, err)
			}
		}
	}
}

func TestRecoveryFailureIncludesPrivateDirectoryReason(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stats.jsonl")
	if err := os.WriteFile(path+".1", []byte(`{"kind":"task","task":"gate","project":"projectA"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	gateIndexRecovery.Lock()
	gateIndexRecovery.attempted = false
	gateIndexRecovery.Unlock()
	err := RebuildOneMissingGateIndex(path, time.Time{})
	if err == nil || !strings.Contains(err.Error(), "not private") {
		t.Fatalf("recovery error lacks directory reason: %v", err)
	}
}

func captureGateIndexStderr(t *testing.T) (func() string, func()) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = w
	var captured []byte
	readDone := make(chan struct{})
	go func() {
		captured, _ = io.ReadAll(r)
		close(readDone)
	}()
	return func() string {
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			<-readDone
			os.Stderr = previous
			_ = r.Close()
			return string(captured)
		}, func() {
			if os.Stderr == w {
				_ = w.Close()
				<-readDone
				os.Stderr = previous
				_ = r.Close()
			}
		}
}

func TestConcurrentGateIndexBuildersPublishValidIndex(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_GATE_INDEX_DIR", indexDir)
	path := filepath.Join(dir, "stats.jsonl")
	var source strings.Builder
	for i := range 50000 {
		runID := sha256.Sum256([]byte(strconv.Itoa(i)))
		source.WriteString(`{"kind":"task","task":"gate","project":"projectA","run":"run-`)
		source.WriteString(hex.EncodeToString(runID[:]))
		source.WriteString(`","steps":1,"time":"2026-11-28T00:00:00Z"}` + "\n")
	}
	if err := os.WriteFile(path+".1", []byte(source.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	fileForKey, err := os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	key, err := gateIndexStat(fileForKey)
	if closeErr := fileForKey.Close(); err != nil {
		t.Fatal(err)
	} else if closeErr != nil {
		t.Fatal(closeErr)
	}
	indexPath := gateIndexPath(indexDir, key)
	stopWatch := make(chan struct{})
	var invalidPublication atomic.Bool
	var publicationErr error
	var watch sync.WaitGroup
	watch.Go(func() {
		ticker := time.NewTicker(100 * time.Microsecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case <-ticker.C:
				if _, err := os.Stat(indexPath); err == nil {
					if _, err := loadGateIndex(indexPath, key); err != nil {
						publicationErr = err
						invalidPublication.Store(true)
					}
				}
			}
		}
	})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			f, err := os.Open(path + ".1")
			if err != nil {
				errs <- err
				return
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				errs <- err
				return
			}
			if _, ok := buildMissingGateIndex(gateFile{file: f, size: info.Size()}); !ok {
				errs <- errors.New("concurrent gate index build failed")
			}
		})
	}
	wg.Wait()
	close(stopWatch)
	watch.Wait()
	if invalidPublication.Load() {
		t.Fatalf("reader observed an invalid published gate index: %v", publicationErr)
	}
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := getGateIndex(gateFile{file: f, size: info.Size()}); !ok {
		t.Fatal("atomic publication left an unreadable index")
	}
}

func TestStoreGateIndexReplacesCompleteIndex(t *testing.T) {
	indexDir := filepath.Join(t.TempDir(), "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	key := gateIndexKey{Source: "synthetic-source", Size: 7}
	path := gateIndexPath(indexDir, key)
	previous := &gateFileIndex{Key: key, Runs: map[string][]int64{"old": {1}}, Projects: map[string][]int64{}}
	if err := storeGateIndex(path, previous); err != nil {
		t.Fatal(err)
	}
	oldInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	current := &gateFileIndex{Key: key, Runs: map[string][]int64{"new": {2, 3}}, Projects: map[string][]int64{"project": {2}}}
	if err := storeGateIndex(path, current); err != nil {
		t.Fatal(err)
	}
	newInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(oldInfo, newInfo) {
		t.Fatal("replacing the gate index kept the old inode")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeGateIndexEnvelope(data)
	if err != nil || !reflect.DeepEqual(got.Key, key) {
		t.Fatalf("replacement index could not be read: %v", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(got.Body))
	if err != nil {
		t.Fatal(err)
	}
	bodyData, err := io.ReadAll(zr)
	if closeErr := zr.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	body, err := decodeGateIndexBody(bodyData)
	if err != nil || !reflect.DeepEqual(body.Runs, current.Runs) || !reflect.DeepEqual(body.Projects, current.Projects) {
		t.Fatalf("replacement index is incomplete: %+v, %v", body, err)
	}
	entries, err := os.ReadDir(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatalf("temporary index files remain: %v", entries)
	}
}

func TestCleanupRemovesUnrecognizedHeaderWithoutWarning(t *testing.T) {
	dir := t.TempDir()
	indexDir := filepath.Join(dir, "index")
	if err := os.Mkdir(indexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	source, err := gateIndexSource(filepath.Join(dir, "stats.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(indexDir, source+"-1-2.gidx")
	if err := os.WriteFile(path, []byte("not an index header"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sweepGateIndexesAt(indexDir, source, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unrecognized index remains: %v", err)
	}
}
