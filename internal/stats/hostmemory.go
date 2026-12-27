package stats

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/graft/v2/internal/atomicfile"
)

// Host memory is local to the machine deciding placement. The index is built
// once from the retained journal, then maintained by writers under its lock.
const hostMemoryVersion = 1
const hostWrotePrefix = "wrote files on the host: "

// hostWroteRetention is how long a step that wrote files on the host stays
// here. Then it is tried there again: one that still writes costs a second run
// each term, one that was mended would else stay here for good.
const hostWroteRetention = 3 * 24 * time.Hour

// errRebuildHostMemory marks an index this graft cannot use as it is: damaged,
// or kept by another version. The next reader builds it again from the journal.
var errRebuildHostMemory = errors.New("host memory index to rebuild")

// hostMemoryMarkers are the texts a journal line of host memory holds: the
// Git rule field (omitted when zero) or the host-write reason. A line without
// either is skipped before it is decoded.
var hostMemoryMarkers = [][]byte{[]byte(`"host_git_rule":`), []byte(hostWrotePrefix)}

func hostMemoryCandidate(line []byte) bool {
	for _, m := range hostMemoryMarkers {
		if bytes.Contains(line, m) {
			return true
		}
	}
	return false
}

// LoadHostMemoryTail reads the host memory in the newest maxBytes of the
// journal: it decodes only the few lines that hold any, and leaves a damaged
// one out.
func LoadHostMemoryTail(path string, maxBytes int64) ([]Record, error) {
	paths, err := Files(path, time.Time{})
	if err != nil {
		return nil, err
	}
	files, err := openWindowFiles(paths)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, x := range files {
			_ = x.f.Close()
		}
	}()
	now := time.Now()
	var newestFirst [][]Record
	for i := len(files) - 1; i >= 0 && maxBytes > 0; i-- {
		n := min(files[i].size, maxBytes)
		data := make([]byte, n)
		if _, err := files[i].f.ReadAt(data, files[i].size-n); err != nil {
			return nil, fmt.Errorf("reading the stats tail: %w", err)
		}
		if n < files[i].size {
			_, data, _ = bytes.Cut(data, []byte{'\n'})
		}
		var records []Record
		for line := range bytes.Lines(data) {
			var rec Record
			if hostMemoryCandidate(line) && json.Unmarshal(line, &rec) == nil && hostMemoryLive(rec, now) {
				records = append(records, rec)
			}
		}
		newestFirst = append(newestFirst, records)
		maxBytes -= n
	}
	slices.Reverse(newestFirst)
	return slices.Concat(newestFirst...), nil
}

type hostMemoryIndex struct {
	Version int      `json:"version"`
	Records []Record `json:"records"`
}

func hostMemoryRelevant(r Record) bool {
	return r.Kind == KindStep && (r.HostGitRule != 0 || strings.HasPrefix(r.Here, hostWrotePrefix) && !r.HostRemembered)
}

func hostMemoryLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating host memory directory: %w", err)
	}
	lock, err := filelock.Lock(context.Background(), path+".host-memory.lock", filelock.Exclusive) //nolint:context-first // Journal APIs have no caller context.
	if err != nil {
		return nil, fmt.Errorf("locking host memory: %w", err)
	}
	return lock, nil
}

func readHostMemory(path string) (hostMemoryIndex, error) {
	var idx hostMemoryIndex
	data, err := os.ReadFile(path + ".host-memory.json")
	if err != nil {
		return idx, fmt.Errorf("reading host memory index: %w", err)
	}
	if err = json.Unmarshal(data, &idx); err != nil {
		return idx, errors.Join(errRebuildHostMemory, fmt.Errorf("corrupt host memory index: %w", err))
	}
	if idx.Version != hostMemoryVersion {
		return idx, fmt.Errorf("%w: version %d, want %d", errRebuildHostMemory, idx.Version, hostMemoryVersion)
	}
	return idx, nil
}

func hostMemoryLive(r Record, now time.Time) bool {
	term := Retention
	if strings.HasPrefix(r.Here, hostWrotePrefix) {
		term = hostWroteRetention
	}
	return hostMemoryRelevant(r) && !r.Time.IsZero() && now.Sub(r.Time) <= term
}

// hostMemoryKey names what a record remembers. Git rules and rules of host
// writes are kept apart; a record with a step key is the same memory in
// every work tree of the repository, so the tree's path is not part of it,
// while a record without one is told apart by project, task and step.
func hostMemoryKey(r Record) string {
	kind := fmt.Sprintf("git:%d", r.HostGitRule)
	if strings.HasPrefix(r.Here, hostWrotePrefix) {
		kind = fmt.Sprintf("wrote:%d", r.HostWroteRule)
	}
	identity := []string{kind, r.HostWroteKey}
	if r.HostWroteKey == "" {
		identity = append(identity, r.Project, r.Task, r.Step)
	}
	keyBytes, _ := json.Marshal(identity) //nolint:ignored-error // This fixed string slice is always JSON-encodable.
	return string(keyBytes)
}

func compactHostMemory(records []Record, now time.Time) []Record {
	latest := make(map[string]*Record)
	for i := range records {
		r := &records[i]
		if !hostMemoryLive(*r, now) {
			continue
		}
		key := hostMemoryKey(*r)
		if old, ok := latest[key]; ok && old.Time.After(r.Time) {
			continue
		}
		latest[key] = &Record{Kind: r.Kind, Time: r.Time, Project: r.Project, Task: r.Task, Step: r.Step, Host: r.Host, Here: r.Here, HostWroteKey: r.HostWroteKey, HostWroteRule: r.HostWroteRule, HostGitRule: r.HostGitRule}
	}
	out := make([]Record, 0, len(latest))
	for _, r := range latest {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}

func writeHostMemory(path string, records []Record) error {
	idx := hostMemoryIndex{Version: hostMemoryVersion, Records: compactHostMemory(records, time.Now())}
	data, err := json.Marshal(idx)
	if err != nil {
		return fmt.Errorf("encoding host memory index: %w", err)
	}
	return atomicfile.Write(path+".host-memory.json", data, 0o600)
}

// LoadHostMemory initializes the index from all retained journal files only
// on its first use. Subsequent reads do not scan older journal contents.
func LoadHostMemory(path string) ([]Record, error) {
	lock, err := hostMemoryLock(path)
	if err != nil {
		return nil, err
	}
	defer filelock.Unlock(lock)
	idx, err := readHostMemory(path)
	if err == nil {
		return compactHostMemory(idx.Records, time.Now()), nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errRebuildHostMemory) {
		return nil, err
	}
	// Prevent renames during the initial scan. Relevant writers hold the
	// memory lock, while unrelated writers may still append to the journal.
	rotation, err := filelock.Lock(context.Background(), path+".lock", filelock.Exclusive) //nolint:context-first // Journal APIs have no caller context.
	if err != nil {
		return nil, fmt.Errorf("locking host memory journal: %w", err)
	}
	defer filelock.Unlock(rotation)
	files, err := Files(path, time.Now().Add(-Retention))
	if err != nil {
		return nil, fmt.Errorf("listing host memory journals: %w", err)
	}
	var records []Record
	for _, name := range files {
		f, err := os.Open(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("opening host memory journal: %w", err)
		}
		reader := bufio.NewReader(f)
		for {
			line, readErr := reader.ReadBytes('\n')
			var rec Record
			if hostMemoryCandidate(line) && json.Unmarshal(line, &rec) == nil && hostMemoryRelevant(rec) {
				records = append(records, rec)
			}
			if readErr != nil {
				if readErr != io.EOF {
					f.Close()
					return nil, fmt.Errorf("reading host memory journal: %w", readErr)
				}
				break
			}
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("closing host memory journal: %w", err)
		}
	}
	records = compactHostMemory(records, time.Now())
	if err := writeHostMemory(path, records); err != nil {
		return nil, err
	}
	return records, nil
}

// appendHostMemory updates an initialized index while its caller holds the
// memory lock. A missing or unusable index is left for the next reader to
// build again from the journal, which the caller writes the record to.
func appendHostMemory(path string, rec Record) error {
	idx, err := readHostMemory(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errRebuildHostMemory) {
		return nil
	}
	if err != nil {
		return err
	}
	return writeHostMemory(path, append(idx.Records, rec))
}

// hostMemoryMissing reports whether tail holds live memory that indexed has
// not, or has only older.
func hostMemoryMissing(indexed, tail []Record, now time.Time) bool {
	latest := make(map[string]time.Time, len(indexed))
	for i := range indexed {
		r := &indexed[i]
		if t, ok := latest[hostMemoryKey(*r)]; !ok || r.Time.After(t) {
			latest[hostMemoryKey(*r)] = r.Time
		}
	}
	for i := range tail {
		r := &tail[i]
		if !hostMemoryLive(*r, now) {
			continue
		}
		if t, ok := latest[hostMemoryKey(*r)]; !ok || r.Time.After(t) {
			return true
		}
	}
	return false
}

// MergeHostMemory adds to the index the memory of the journal tail it lacks:
// lines written by a graft that kept no index (an older binary, a run from an
// older checkout) would otherwise never reach it. indexed is what
// LoadHostMemory returned; when tail holds nothing newer, the index is not
// locked or written.
func MergeHostMemory(path string, indexed, tail []Record) error {
	now := time.Now()
	if !hostMemoryMissing(indexed, tail, now) {
		return nil
	}
	lock, err := hostMemoryLock(path)
	if err != nil {
		return err
	}
	defer filelock.Unlock(lock)
	idx, err := readHostMemory(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errRebuildHostMemory) {
		// The next reader builds it from the journal, the tail included.
		return nil
	}
	if err != nil {
		return err
	}
	if !hostMemoryMissing(idx.Records, tail, now) {
		return nil
	}
	return writeHostMemory(path, append(idx.Records, tail...))
}
