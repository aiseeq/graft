package taskcache

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
)

// Unrecorded is the last failed run of a task in a work tree that left no
// record, and why.
type Unrecorded struct {
	Project string    `json:"project"`
	Task    string    `json:"task"`
	Time    time.Time `json:"time"`
	Head    string    `json:"head"`
	Reason  string    `json:"reason"`
	// Stack says that the stack was the reason.
	Stack bool `json:"stack,omitempty"`
}

func unrecordedName(project, task string) string {
	return fmt.Sprintf("unrecorded-%x.json", sha256.Sum256([]byte(project+"\x00"+task)))
}

// StoreUnrecorded replaces what dir has of the task in the work tree.
func StoreUnrecorded(dir string, u Unrecorded) error {
	data, err := json.Marshal(u)
	if err != nil {
		return fmt.Errorf("encoding the unrecorded run of %s: %w", u.Task, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("the task cache: %w", err)
	}
	if err := atomicfile.Write(filepath.Join(dir, unrecordedName(u.Project, u.Task)), data, 0o600); err != nil {
		return fmt.Errorf("the unrecorded run of %s: %w", u.Task, err)
	}
	return nil
}

// LastUnrecorded reads it back.
func LastUnrecorded(dir, project, task string) (Unrecorded, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, unrecordedName(project, task)))
	if errors.Is(err, os.ErrNotExist) {
		return Unrecorded{}, false, nil
	}
	if err != nil {
		return Unrecorded{}, false, fmt.Errorf("reading the unrecorded run of %s: %w", task, err)
	}
	var u Unrecorded
	if err := json.Unmarshal(data, &u); err != nil {
		return Unrecorded{}, false, fmt.Errorf("the unrecorded run of %s: %w", task, err)
	}
	if u.Project != project || u.Task != task || time.Since(u.Time) > keep {
		return Unrecorded{}, false, nil
	}
	return u, true, nil
}
