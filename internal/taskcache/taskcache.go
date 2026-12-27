// Package taskcache keeps the tasks that passed, by the key of everything
// their result depends on, so a task need not run again on the same inputs.
// Checking tasks keep failures too. A failure always runs again.
package taskcache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/fsx"
)

// keep is how long a pass is kept.
const keep = 30 * 24 * time.Hour

// pruneMark is the file whose modification time is the last removal of old
// entries.
const pruneMark = ".pruned"

// PartNames are the independently hashed components of a task cache key.
var PartNames = []string{"tree", "definition", "inputs", "graft"}

// ChangedParts names the parts whose hashes differ, including a missing part.
func ChangedParts(previous, current map[string]string) []string {
	var changed []string
	for _, part := range PartNames {
		before, beforeOK := previous[part]
		after, afterOK := current[part]
		if !beforeOK || !afterOK || before != after {
			changed = append(changed, part)
		}
	}
	return changed
}

// Entry holds the result and cost of a run. Older passes have no Record.
type Entry struct {
	*Record
	Project string    `json:"project"`
	Task    string    `json:"task"`
	Time    time.Time `json:"time"`
	WallS   float64   `json:"wall_s"`
	UserS   float64   `json:"user_s"`
	SysS    float64   `json:"sys_s"`
	// CoveredBy is the full task whose pass this is, kept for another task.
	CoveredBy string `json:"covered_by,omitempty"`
	// Parts are hashes of the components of the key, used to explain a miss.
	Parts map[string]string `json:"parts,omitempty"`
}

// Dir is where the passes are kept, under the user's cache directory.
func Dir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the cache: %w", err)
	}
	return filepath.Join(dir, "graft", "passed"), nil
}

// Lookup finds the pass of key.
func Lookup(dir, key string) (Entry, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, key+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, fmt.Errorf("a cached pass: %w", err)
	}
	var e Entry
	if err := json.Unmarshal(data, &e); err != nil {
		return Entry{}, false, fmt.Errorf("%s: %w", key, err)
	}
	if time.Since(e.Time) > keep {
		return Entry{}, false, nil
	}
	return e, true, nil
}

// Forget removes the pass of key, if there is one.
func Forget(dir, key string) error {
	if err := os.Remove(filepath.Join(dir, key+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing a pass from the task cache: %w", err)
	}
	return nil
}

// Previous finds the last pass of task on project without scanning the pass
// cache. Older entries without Parts cannot explain a miss and are ignored.
func Previous(dir, project, task string) (Entry, bool, error) {
	return previous(dir, project, task, os.ReadFile)
}

func previous(dir, project, task string, readFile func(string) ([]byte, error)) (Entry, bool, error) {
	data, err := readFile(filepath.Join(dir, lastName(project, task)))
	if errors.Is(err, os.ErrNotExist) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, fmt.Errorf("reading last task cache entry: %w", err)
	}
	var e Entry
	if err := json.Unmarshal(data, &e); err != nil {
		return Entry{}, false, fmt.Errorf("last task cache entry: %w", err)
	}
	if e.Project != project || e.Task != task || len(e.Parts) == 0 || time.Since(e.Time) > keep {
		return Entry{}, false, nil
	}
	return e, true, nil
}

func lastName(project, task string) string {
	h := sha256.Sum256([]byte(project + "\x00" + task))
	return "last-" + hex.EncodeToString(h[:]) + ".json"
}

// Store replaces a regular pass or appends a run, and once a day removes old
// entries.
func Store(dir, key string, e Entry) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("the task cache: %w", err)
	}
	if e.Record != nil {
		e.Key = key
	}
	data, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("the pass of %s: %w", key, err)
	}
	tmp, err := os.CreateTemp(dir, key+".*.tmp")
	if err != nil {
		return fmt.Errorf("the pass of %s: %w", key, err)
	}
	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	name := key + ".json"
	if e.Record != nil {
		name = runName(e, tmp.Name())
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return fmt.Errorf("the pass of %s: %w", key, err)
	}
	// The runner may restore priority only after the complete record is
	// visible to other processes. An unsuccessful read keeps it disabled.
	if e.Record != nil && e.RerunOf != "" {
		stored, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("read back rerun of %s: %w", e.Task, err)
		}
		if !bytes.Equal(stored, data) {
			return fmt.Errorf("rerun record for %s changed during write", e.Task)
		}
	}
	if len(e.Parts) > 0 && (e.Record == nil || e.Result == "pass") {
		if e.Record != nil {
			// Only the key parts of a pass are needed to explain the next miss.
			e.Record = nil
			data, err = json.Marshal(e)
			if err != nil {
				return fmt.Errorf("encoding task cache key parts: %w", err)
			}
		}
		if err := storeLast(dir, lastName(e.Project, e.Task), data); err != nil {
			return fmt.Errorf("the last pass of %s: %w", e.Task, err)
		}
	}
	return fsx.Daily(filepath.Join(dir, pruneMark), time.Now(), func() error { return prune(dir) })
}

func storeLast(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, strings.TrimSuffix(name, ".json")+"-*.tmp")
	if err != nil {
		return fmt.Errorf("creating the last-pass file: %w", err)
	}
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	return nil
}

func prune(dir string) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("prune the task cache: %w", err)
	}
	var errs []error
	for _, f := range files {
		info, err := f.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if time.Since(info.ModTime()) > keep {
			if err := fsx.Remove(filepath.Join(dir, f.Name())); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
