package stats

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHostMemoryBootstrapRotationAndIncrementalWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now()
	row := func(key string, at time.Time) Record {
		return Record{Kind: KindStep, Time: at, HostWroteKey: key, Project: "repo", HostGitRule: 3}
	}
	if err := Append(path, row("rotated", now.Add(-time.Hour)), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := Append(path, row("expired", now.Add(-Retention-time.Hour)), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := Append(path, row("current", now), 1<<20); err != nil {
		t.Fatal(err)
	}
	records, err := LoadHostMemory(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(records []Record, want ...string) {
		t.Helper()
		got := map[string]bool{}
		for _, r := range records {
			got[r.HostWroteKey] = true
		}
		if len(got) != len(want) {
			t.Fatalf("keys=%v want=%v", got, want)
		}
		for _, k := range want {
			if !got[k] {
				t.Fatalf("keys=%v missing %s", got, k)
			}
		}
	}
	check(records, "rotated", "current")
	// No deep journal read after initialization: removing history cannot remove
	// remembered entries, and concurrent writers must not overwrite each other.
	if err := os.Remove(path + ".1"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, key := range []string{"writer1", "writer2"} {
		wg.Go(func() { errs <- Append(path, row(key, now), 1<<20) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	records, err = LoadHostMemory(path)
	if err != nil {
		t.Fatal(err)
	}
	check(records, "rotated", "current", "writer1", "writer2")
}

func TestHostMemoryIndexKeepsHostAndReadsLegacyRecords(t *testing.T) {
	now := time.Now()
	rows := compactHostMemory([]Record{
		{Kind: KindStep, Time: now.Add(-time.Minute), Project: "repo", Step: "go test ./...", Task: "exec", HostGitRule: 3},
		{Kind: KindStep, Time: now, Host: "hostA", Project: "repo", Step: "go test ./...", Task: "exec", HostGitRule: 3},
	}, now)
	if len(rows) != 1 || rows[0].Host != "hostA" {
		t.Fatalf("records=%+v, want hostA retained", rows)
	}
	legacy := []byte(`{"version":1,"records":[{"kind":"step","host_git_rule":3}]}`)
	var idx hostMemoryIndex
	if err := json.Unmarshal(legacy, &idx); err != nil || len(idx.Records) != 1 || idx.Records[0].Host != "" {
		t.Fatalf("legacy index=%+v err=%v", idx, err)
	}
	data, err := json.Marshal(hostMemoryIndex{Version: 1, Records: rows})
	if err != nil {
		t.Fatal(err)
	}
	// Older grafts decode into the fields they know and ignore Host.
	var oldReader struct {
		Version int `json:"version"`
		Records []struct {
			HostGitRule int `json:"host_git_rule"`
		} `json:"records"`
	}
	if err := json.Unmarshal(data, &oldReader); err != nil || len(oldReader.Records) != 1 || oldReader.Records[0].HostGitRule != 3 {
		t.Fatalf("new index for old reader=%+v err=%v", oldReader, err)
	}
}

func TestHostMemoryExpiresAndKeepsHostWrites(t *testing.T) {
	now := time.Now()
	rows := []Record{
		{Kind: KindStep, Time: now.Add(-Retention - time.Second), HostGitRule: 3, HostWroteKey: "old"},
		{Kind: KindStep, Time: now.Add(-Retention + time.Hour), HostGitRule: 3, HostWroteKey: "git"},
		{Kind: KindStep, Time: now.Add(-hostWroteRetention - time.Second), Here: hostWrotePrefix + "file", HostWroteKey: "to try again"},
		{Kind: KindStep, Time: now.Add(-hostWroteRetention + time.Hour), Here: hostWrotePrefix + "file", HostWroteKey: "wrote"},
		{Kind: KindStep, Time: now, Here: hostWrotePrefix + "file", HostWroteKey: "to try again", HostRemembered: true},
	}
	rows = compactHostMemory(rows, now)
	if len(rows) != 2 || rows[0].HostWroteKey != "git" || rows[1].HostWroteKey != "wrote" {
		t.Fatalf("records=%+v", rows)
	}
}

// TestHostMemoryKeepsRulesOfHostWritesApart: a write recorded by a graft of
// an older rule does not take the place of one recorded by the current rule.
func TestHostMemoryKeepsRulesOfHostWritesApart(t *testing.T) {
	now := time.Now()
	rows := compactHostMemory([]Record{
		{Kind: KindStep, Time: now.Add(-time.Hour), Here: hostWrotePrefix + "a.txt", HostWroteKey: "step", HostWroteRule: 1},
		{Kind: KindStep, Time: now.Add(-time.Minute), Here: hostWrotePrefix + "b.txt", HostWroteKey: "step"},
		{Kind: KindStep, Time: now, Here: hostWrotePrefix + "c.txt", HostWroteKey: "step"},
	}, now)
	got := map[int]string{}
	for _, r := range rows {
		got[r.HostWroteRule] = r.Here
	}
	if len(rows) != 2 || got[0] != hostWrotePrefix+"c.txt" || got[1] != hostWrotePrefix+"a.txt" {
		t.Fatalf("records=%+v, want the newest of each rule", rows)
	}
}

func TestHostMemoryRecoversCorruptIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	rec := Record{Kind: KindStep, Time: time.Now(), HostGitRule: 3, HostWroteKey: "remembered"}
	if err := Append(path, rec, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".host-memory.json", []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	records, err := LoadHostMemory(path)
	if err != nil || len(records) != 1 || records[0].HostWroteKey != rec.HostWroteKey {
		t.Fatalf("records=%+v err=%v", records, err)
	}
}

func hostMemoryKeys(t *testing.T, path string) map[string]time.Time {
	t.Helper()
	records, err := LoadHostMemory(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]time.Time{}
	for _, r := range records {
		got[r.HostWroteKey] = r.Time
	}
	return got
}

// A line of a graft without the index, written after the index was built,
// reaches the index from the tail; a newer one replaces the indexed one.
func TestHostMemoryMergesLinesOfAGraftWithoutIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().Truncate(time.Second)
	if err := Append(path, Record{Kind: KindStep, Time: now.Add(-time.Hour), HostGitRule: 3, HostWroteKey: "renewed"}, 1<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHostMemory(path); err != nil {
		t.Fatal(err)
	}
	for _, rec := range []Record{
		{Kind: KindStep, Time: now, Run: "r1", Task: "t", HostGitRule: 3, HostWroteKey: "old-binary"},
		{Kind: KindStep, Time: now, Run: "r2", Task: "t", HostGitRule: 3, HostWroteKey: "renewed"},
		{Kind: KindStep, Time: now.Add(-Retention - time.Hour), Run: "r3", Task: "t", HostGitRule: 3, HostWroteKey: "expired"},
	} {
		if err := appendLine(path, rec, 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	if got := hostMemoryKeys(t, path); got["old-binary"] != (time.Time{}) {
		t.Fatalf("the index has the line before the merge: %v", got)
	}
	indexed, err := LoadHostMemory(path)
	if err != nil {
		t.Fatal(err)
	}
	tail, err := LoadHostMemoryTail(path, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := MergeHostMemory(path, indexed, tail); err != nil {
		t.Fatal(err)
	}
	got := hostMemoryKeys(t, path)
	if len(got) != 2 || !got["old-binary"].Equal(now) || !got["renewed"].Equal(now) {
		t.Fatalf("index after the merge: %v", got)
	}
	// Only a newer line of an indexed key: it replaces the indexed one.
	later := now.Add(time.Second)
	if err := appendLine(path, Record{Kind: KindStep, Time: later, Run: "r4", Task: "t", HostGitRule: 3, HostWroteKey: "renewed"}, 1<<20); err != nil {
		t.Fatal(err)
	}
	if indexed, err = LoadHostMemory(path); err != nil {
		t.Fatal(err)
	}
	if tail, err = LoadHostMemoryTail(path, 8<<20); err != nil {
		t.Fatal(err)
	}
	if err := MergeHostMemory(path, indexed, tail); err != nil {
		t.Fatal(err)
	}
	if got := hostMemoryKeys(t, path); !got["renewed"].Equal(later) {
		t.Fatalf("index after a newer line: %v", got)
	}
	// Nothing new in the tail: the index is not written again.
	before, err := os.Stat(path + ".host-memory.json")
	if err != nil {
		t.Fatal(err)
	}
	indexed, err = LoadHostMemory(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := MergeHostMemory(path, indexed, tail); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path + ".host-memory.json")
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("the index was rewritten with nothing to add")
	}
}

// An index of another version, or none at all, is built again from the
// journal instead of failing every read and write.
func TestHostMemoryRebuildsOtherVersion(t *testing.T) {
	for _, index := range []string{`{"version":2,"records":[]}`, `null`} {
		path := filepath.Join(t.TempDir(), "stats.jsonl")
		rec := Record{Kind: KindStep, Time: time.Now(), HostGitRule: 3, HostWroteKey: "kept"}
		if err := Append(path, rec, 1<<20); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".host-memory.json", []byte(index), 0o600); err != nil {
			t.Fatal(err)
		}
		next := Record{Kind: KindStep, Time: time.Now(), HostGitRule: 3, HostWroteKey: "next"}
		if err := Append(path, next, 1<<20); err != nil {
			t.Fatalf("%s: append: %v", index, err)
		}
		if got := hostMemoryKeys(t, path); len(got) != 2 {
			t.Fatalf("%s: index %v, want kept and next", index, got)
		}
		idx, err := readHostMemory(path)
		if err != nil || idx.Version != hostMemoryVersion {
			t.Fatalf("%s: rebuilt index version %d: %v", index, idx.Version, err)
		}
	}
}

// One step key in several work trees is one memory.
func TestHostMemoryKeyLeavesOutTheWorkTree(t *testing.T) {
	now := time.Now()
	rows := compactHostMemory([]Record{
		{Kind: KindStep, Time: now.Add(-time.Minute), Project: "/w/one", HostGitRule: 3, HostWroteKey: "k"},
		{Kind: KindStep, Time: now, Project: "/w/two", HostGitRule: 3, HostWroteKey: "k"},
		{Kind: KindStep, Time: now, Project: "/w/one", Step: "s", HostGitRule: 3},
		{Kind: KindStep, Time: now, Project: "/w/two", Step: "s", HostGitRule: 3},
	}, now)
	if len(rows) != 3 {
		t.Fatalf("records=%+v, want one keyed and two legacy", rows)
	}
}

// A failed index update is said as such: the line itself is written.
func TestRecorderSaysTheIndexNotTheLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	if err := os.MkdirAll(path+".host-memory.json", 0o755); err != nil {
		t.Fatal(err)
	}
	var warn strings.Builder
	r := &Recorder{warn: &warn, path: path}
	r.Write(Record{Kind: KindStep, Time: time.Now(), HostGitRule: 3, HostWroteKey: "k"})
	out := warn.String()
	if !strings.Contains(out, "memory of steps that need the host not updated") || strings.Contains(out, "resource stats not recorded") {
		t.Fatalf("warning: %q", out)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), `"host_wrote_key":"k"`) {
		t.Fatalf("journal %q: %v", data, err)
	}
}

// A writer that indexed its line after this process read the index is kept:
// the merge adds the tail to the index of the disk, not to its old snapshot.
func TestHostMemoryMergeKeepsWhatWasIndexedMeanwhile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().Truncate(time.Second)
	record := func(key string) Record {
		return Record{Kind: KindStep, Time: now, Run: "r", Task: "t", HostGitRule: 3, HostWroteKey: key}
	}
	if err := Append(path, record("first"), 1<<20); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadHostMemory(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Append(path, record("meanwhile"), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := MergeHostMemory(path, snapshot, []Record{record("tail")}); err != nil {
		t.Fatal(err)
	}
	got := hostMemoryKeys(t, path)
	for _, key := range []string{"first", "meanwhile", "tail"} {
		if !got[key].Equal(now) {
			t.Errorf("no %q in the index after the merge: %v", key, got)
		}
	}
}

// The newest bytes come first across the rotated files, a cut first line is
// left out, and so is a damaged one.
func TestLoadHostMemoryTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	line := func(key, extra string) string {
		return `{"time":"` + now + `","kind":"step","task":"t","host_wrote_key":"` + key + `","host_git_rule":3` + extra + "}\n"
	}
	other := `{"time":"` + now + `","kind":"step","task":"t","step":"no memory"}` + "\n"
	old, live := line("older", "")+line("old", ""), other+line("damaged", `,"wall_s":oops`)+line("new", "")
	for name, data := range map[string]string{path + ".1": old, path: live} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		bytes int
		want  []string
	}{
		{0, nil},
		{len(line("new", "")) + 5, []string{"new"}},
		{len(live), []string{"new"}},
		{len(live) + len(line("old", "")) + 5, []string{"old", "new"}},
		{1 << 20, []string{"older", "old", "new"}},
	} {
		records, err := LoadHostMemoryTail(path, int64(tc.bytes))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range records {
			got = append(got, r.HostWroteKey)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("the newest %d bytes: %v, want %v", tc.bytes, got, tc.want)
		}
	}
}
