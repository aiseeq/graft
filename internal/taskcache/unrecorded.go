package taskcache

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
)

// Unrecorded is the last failed run of a task in a work tree on a commit that
// left no record, and why.
type Unrecorded struct {
	Project string    `json:"project"`
	Task    string    `json:"task"`
	Time    time.Time `json:"time"`
	Head    string    `json:"head"`
	Reason  string    `json:"reason"`
	// Stack says that the stack was the reason.
	Stack bool `json:"stack,omitempty"`
}

// unrecordedPrefix begins the names of the task in the work tree: one for each
// commit, so that a run on another branch hides none.
func unrecordedPrefix(project, task string) string {
	return fmt.Sprintf("unrecorded-%x-", sha256.Sum256([]byte(project+"\x00"+task)))
}

// StoreUnrecorded replaces what dir has of the task in the work tree on that
// commit.
func StoreUnrecorded(dir string, u Unrecorded) error {
	data, err := json.Marshal(u)
	if err != nil {
		return fmt.Errorf("encoding the unrecorded run of %s: %w", u.Task, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("the task cache: %w", err)
	}
	if err := atomicfile.Write(filepath.Join(dir, unrecordedPrefix(u.Project, u.Task)+u.Head+".json"), data, 0o600); err != nil {
		return fmt.Errorf("the unrecorded run of %s: %w", u.Task, err)
	}
	return nil
}

// UnrecordedRuns reads those of the task in the work tree, newest first.
func UnrecordedRuns(dir, project, task string) ([]Unrecorded, error) {
	files, err := filepath.Glob(filepath.Join(dir, unrecordedPrefix(project, task)+"*.json"))
	if err != nil {
		return nil, fmt.Errorf("listing the unrecorded runs of %s: %w", task, err)
	}
	var runs []Unrecorded
	for _, file := range files {
		data, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue // pruned since the listing
		}
		if err != nil {
			return nil, fmt.Errorf("reading an unrecorded run of %s: %w", task, err)
		}
		var u Unrecorded
		if err := json.Unmarshal(data, &u); err != nil {
			return nil, fmt.Errorf("an unrecorded run of %s: %s: %w", task, file, err)
		}
		if time.Since(u.Time) <= keep {
			runs = append(runs, u)
		}
	}
	slices.SortFunc(runs, func(a, b Unrecorded) int { return b.Time.Compare(a.Time) })
	return runs, nil
}
