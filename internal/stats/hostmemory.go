package stats

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
	"github.com/gofrs/flock"
)

// Host memory is local to the machine deciding placement. The index is built
// once from the retained journal, then maintained by writers under its lock.
const hostMemoryVersion = 1
const hostWrotePrefix = "wrote files on the host: "

var errCorruptHostMemory = errors.New("corrupt host memory index")

type hostMemoryIndex struct {
	Version int      `json:"version"`
	Records []Record `json:"records"`
}

func hostMemoryRelevant(r Record) bool {
	return r.Kind == KindStep && (r.HostGitRule != 0 || strings.HasPrefix(r.Here, hostWrotePrefix))
}

func hostMemoryLock(path string) (*flock.Flock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	lock := flock.New(path + ".host-memory.lock")
	if err := lock.Lock(); err != nil {
		return nil, err
	}
	return lock, nil
}

func readHostMemory(path string) (hostMemoryIndex, error) {
	var idx hostMemoryIndex
	data, err := os.ReadFile(path + ".host-memory.json")
	if err != nil {
		return idx, err
	}
	if err = json.Unmarshal(data, &idx); err != nil {
		return idx, fmt.Errorf("%w: %v", errCorruptHostMemory, err)
	}
	if idx.Version != hostMemoryVersion {
		return idx, fmt.Errorf("unsupported host memory version %d", idx.Version)
	}
	return idx, nil
}

func compactHostMemory(records []Record, now time.Time) []Record {
	latest := make(map[string]Record)
	for _, r := range records {
		if !hostMemoryRelevant(r) || r.Time.IsZero() || now.Sub(r.Time) > Retention {
			continue
		}
		// Keep Git rules and host-write reasons independently, including legacy keys.
		kind := fmt.Sprintf("git:%d", r.HostGitRule)
		if strings.HasPrefix(r.Here, hostWrotePrefix) {
			kind = "wrote"
		}
		identity := []string{kind, r.Project, r.HostWroteKey}
		if r.HostWroteKey == "" {
			identity = append(identity, r.Task, r.Step)
		}
		keyBytes, _ := json.Marshal(identity)
		key := string(keyBytes)
		if old, ok := latest[key]; ok && old.Time.After(r.Time) {
			continue
		}
		latest[key] = Record{Kind: r.Kind, Time: r.Time, Project: r.Project, Task: r.Task, Step: r.Step, Here: r.Here, HostWroteKey: r.HostWroteKey, HostGitRule: r.HostGitRule}
	}
	out := make([]Record, 0, len(latest))
	for _, r := range latest {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}

func writeHostMemory(path string, records []Record) error {
	idx := hostMemoryIndex{Version: hostMemoryVersion, Records: compactHostMemory(records, time.Now())}
	data, err := json.Marshal(idx)
	if err != nil {
		return err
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
	defer lock.Unlock()
	idx, err := readHostMemory(path)
	if err == nil {
		return compactHostMemory(idx.Records, time.Now()), nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errCorruptHostMemory) {
		return nil, fmt.Errorf("reading host memory index: %w", err)
	}
	// Prevent renames during the initial scan. Relevant writers hold the
	// memory lock, while unrelated writers may still append to the journal.
	rotation := flock.New(path + ".lock")
	if err := rotation.Lock(); err != nil {
		return nil, err
	}
	defer rotation.Unlock()
	files, err := Files(path, time.Now().Add(-Retention))
	if err != nil {
		return nil, err
	}
	var records []Record
	for _, name := range files {
		f, err := os.Open(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		reader := bufio.NewReader(f)
		for {
			line, readErr := reader.ReadBytes('\n')
			var rec Record
			if len(line) > 0 && json.Unmarshal(line, &rec) == nil && hostMemoryRelevant(rec) {
				records = append(records, rec)
			}
			if readErr != nil {
				if readErr != io.EOF {
					f.Close()
					return nil, readErr
				}
				break
			}
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
	}
	records = compactHostMemory(records, time.Now())
	if err := writeHostMemory(path, records); err != nil {
		return nil, err
	}
	return records, nil
}

// appendHostMemory updates an initialized index while its caller holds the
// memory lock. A missing index is left for the first reader to initialize.
func appendHostMemory(path string, rec Record) error {
	idx, err := readHostMemory(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return writeHostMemory(path, append(idx.Records, rec))
}
