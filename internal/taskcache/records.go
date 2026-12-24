package taskcache

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Test identifies a test by runner, package and name.
type Test [3]string

// Record extends a cache entry for a real check, including failed runs.
// Content covers the entire tree even when Key selects just a part.
type Record struct {
	RerunOf      string              `json:"rerun_of,omitempty"`
	RerunMissed  []Test              `json:"rerun_missed,omitempty"`
	Declarations map[string][]string `json:"declarations,omitempty"`
	Repo         string              `json:"repo"`
	Passed       []Test              `json:"passed,omitempty"`
	Key          string              `json:"key"`
	Content      string              `json:"content"`
	Head         string              `json:"head"`
	Dirty        bool                `json:"dirty"`
	Run          string              `json:"run"`
	Host         string              `json:"host"`
	Stack        string              `json:"stack,omitempty"`
	Result       string              `json:"result"`
	Args         []string            `json:"args"`
	Failed       []Test              `json:"failed,omitempty"`
	Flaky        []Test              `json:"flaky,omitempty"`
	Skipped      []Test              `json:"skipped,omitempty"`
	Packages     int                 `json:"packages"`
	Tests        int                 `json:"tests"`
	SkipCount    int                 `json:"skip_count"`
	Full         bool                `json:"full"`
	// IgnoredSource is a source git ignores that was in the tree when the run
	// started or ended, looked for only where an install task has verify: full.
	IgnoredSource string `json:"ignored_source,omitempty"`
	// CachedPackages counts distinct packages replayed by go test.
	CachedPackages int `json:"cached_packages"`
}

// The name lets a lookup open only the newest matching record. The random
// suffix keeps simultaneous results, even at the same timestamp.
func runPrefix(task string) string {
	return fmt.Sprintf("run-%x-", sha256.Sum256([]byte(task)))
}

func runName(e Entry, tmp string) string {
	suffix := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(tmp), e.Key+"."), ".tmp")
	return fmt.Sprintf("%s%020d-%s-%s-%s.json", runPrefix(e.Task), e.Time.UnixNano(), e.Key, repoID(e.Repo), suffix)
}

func repoID(repo string) string {
	id := sha256.Sum256([]byte(repo))
	return fmt.Sprintf("%x", id[:16])
}

// Runs reads the task's records newest first. A nonempty key restricts it
// to that key, and a positive limit stops the read after that many records.
func Runs(dir, task, key string, limit int) ([]Entry, error) {
	return readRuns(dir, task, key, "", limit)
}

// FullPasses selects the recent baseline across worktrees of this repository.
func FullPasses(dir, task, repo string, limit int) ([]Entry, error) {
	return readRuns(dir, task, "", repo, limit)
}

func readRuns(dir, task, key, baselineRepo string, limit int) ([]Entry, error) {
	var entries []Entry
	err := visitRuns(dir, task, key, baselineRepo, false, func(e Entry) bool {
		if baselineRepo == "" || e.Full && e.Result == "pass" {
			entries = append(entries, e)
		}
		return limit <= 0 || len(entries) < limit
	})
	return entries, err
}

// VisitRuns visits records of one repository newest first until visit returns
// false. If a record is unreadable the visitor still sees older records,
// but the error is returned. Callers must not grant priority on partial data.
func VisitRuns(dir, task, repo string, visit func(Entry) bool) error {
	return visitRuns(dir, task, "", repo, true, visit)
}

func visitRuns(dir, task, key, repo string, allowPartial bool, visit func(Entry) bool) error {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("listing task cache records: %w", err)
	}
	prefix := runPrefix(task)
	filter := ""
	if key != "" {
		filter = "-" + key + "-"
	}
	if repo != "" {
		filter = "-" + repoID(repo) + "-"
	}
	var readErr error
	for i := len(files) - 1; i >= 0; i-- {
		name := files[i].Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") || !strings.Contains(name[len(prefix):], filter) {
			continue
		}
		e, err := readRun(filepath.Join(dir, name), task, key)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			if !allowPartial {
				return err
			}
			if readErr == nil {
				readErr = err
			}
			continue
		}
		if time.Since(e.Time) > keep {
			break
		}
		if repo != "" && e.Repo != repo {
			continue
		}
		if !visit(e) {
			break
		}
	}
	return readErr
}

func readRun(path, task, key string) (Entry, error) {
	var e Entry
	data, err := os.ReadFile(path)
	if err != nil {
		return e, fmt.Errorf("reading task cache record: %w", err)
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return e, fmt.Errorf("%s: %w", path, err)
	}
	if e.Record == nil || e.Task != task || key != "" && e.Key != key {
		return e, fmt.Errorf("invalid task cache record %s", path)
	}
	return e, nil
}
