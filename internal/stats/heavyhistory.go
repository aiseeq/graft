package stats

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/gofrs/flock"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
)

const HeavyHistoryWindow = 14 * 24 * time.Hour

// HeavySample is one completed, uninterrupted run used by the explicit heavy
// rollout report. Host runs retain their own time and have zero CPU.
type HeavySample struct {
	Time time.Time `json:"time"`
	OwnS float64   `json:"own_s"`
	CPUS float64   `json:"cpu_s"`
	Host bool      `json:"host,omitempty"`
}

// HeavyHistoryPath returns the private file for one task or exec form.
func HeavyHistoryPath(statsPath, kind, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(filepath.Dir(statsPath), "heavy-history", kind, hex.EncodeToString(sum[:])+".jsonl")
}

// AppendHeavySample keeps only the rolling fourteen-day window for a key.
func AppendHeavySample(statsPath, kind, key string, sample HeavySample) error {
	path := HeavyHistoryPath(statsPath, kind, key)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating heavy history directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("making heavy history directory private: %w", err)
	}
	historyRoot := filepath.Dir(dir)
	if err := os.Chmod(historyRoot, 0o700); err != nil {
		return fmt.Errorf("making heavy history root private: %w", err)
	}
	lock := flock.New(filepath.Join(historyRoot, ".lock"))
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("locking heavy history: %w", err)
	}
	defer lock.Unlock()
	rows, err := readHeavySamples(path)
	if err != nil {
		return err
	}
	cutoff := sample.Time.Add(-HeavyHistoryWindow)
	kept := rows[:0]
	for _, row := range rows {
		if row.Time.After(cutoff) && !row.Time.After(sample.Time) {
			kept = append(kept, row)
		}
	}
	kept = append(kept, sample)
	sort.Slice(kept, func(i, j int) bool { return kept[i].Time.Before(kept[j].Time) })
	var data []byte
	for _, row := range kept {
		line, err := json.Marshal(row)
		if err != nil {
			return fmt.Errorf("encoding heavy history sample: %w", err)
		}
		data = append(data, line...)
		data = append(data, '\n')
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("writing heavy history: %w", err)
	}
	return pruneHeavyHistoryFiles(historyRoot, sample.Time.Add(-HeavyHistoryWindow))
}

// LoadHeavyHistory reads the unexpired samples for a key.
func LoadHeavyHistory(statsPath, kind, key string, now time.Time) ([]HeavySample, error) {
	path := HeavyHistoryPath(statsPath, kind, key)
	rows, err := readHeavySamples(path)
	if err != nil {
		return nil, err
	}
	var recent []HeavySample
	for _, row := range rows {
		if row.Time.After(now.Add(-HeavyHistoryWindow)) && !row.Time.After(now) {
			recent = append(recent, row)
		}
	}
	sort.Slice(recent, func(i, j int) bool { return recent[i].Time.Before(recent[j].Time) })
	return recent, nil
}

func readHeavySamples(path string) ([]HeavySample, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading heavy history: %w", err)
	}
	var rows []HeavySample
	for _, line := range bytesLines(data) {
		var row HeavySample
		if json.Unmarshal(line, &row) == nil && !row.Time.IsZero() {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func pruneHeavyHistoryFiles(dir string, cutoff time.Time) error {
	for _, kind := range []string{"task", "exec"} {
		entries, err := os.ReadDir(filepath.Join(dir, kind))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading heavy history files: %w", err)
		}
		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".jsonl" {
				continue
			}
			path := filepath.Join(dir, kind, entry.Name())
			info, err := entry.Info()
			if err != nil {
				return fmt.Errorf("checking heavy history file: %w", err)
			}
			if info.ModTime().Before(cutoff) {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("pruning heavy history file: %w", err)
				}
			}
		}
	}
	return nil
}

func bytesLines(data []byte) [][]byte {
	var lines [][]byte
	for len(data) > 0 {
		i := 0
		for i < len(data) && data[i] != '\n' {
			i++
		}
		if i > 0 {
			lines = append(lines, data[:i])
		}
		if i == len(data) {
			break
		}
		data = data[i+1:]
	}
	return lines
}
