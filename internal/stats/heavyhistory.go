package stats

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const HeavyHistoryWindow = 14 * 24 * time.Hour

// HeavySample is one completed, uninterrupted local run used by the explicit
// heavy rollout report.
type HeavySample struct {
	Time time.Time `json:"time"`
	OwnS float64   `json:"own_s"`
	CPUS float64   `json:"cpu_s"`
}

// HeavyHistoryPath returns the private file for one task or exec form.
func HeavyHistoryPath(statsPath, kind, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(filepath.Dir(statsPath), "heavy-history", kind, hex.EncodeToString(sum[:])+".jsonl")
}

// AppendHeavySample keeps only the rolling fourteen-day window for a key.
func AppendHeavySample(statsPath, kind, key string, sample HeavySample) error {
	path := HeavyHistoryPath(statsPath, kind, key)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating heavy history directory: %w", err)
	}
	line, err := json.Marshal(sample)
	if err != nil {
		return fmt.Errorf("encoding heavy history sample: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening heavy history: %w", err)
	}
	_, writeErr := f.Write(append(line, '\n'))
	if writeErr != nil {
		writeErr = fmt.Errorf("appending heavy history: %w", writeErr)
	}
	if closeErr := f.Close(); closeErr != nil {
		return fmt.Errorf("closing heavy history: %w", errors.Join(writeErr, closeErr))
	}
	return writeErr
}

// LoadHeavyHistory reads the unexpired samples for a key.
func LoadHeavyHistory(statsPath, kind, key string, now time.Time) ([]HeavySample, error) {
	path := HeavyHistoryPath(statsPath, kind, key)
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
		if json.Unmarshal(line, &row) == nil && row.Time.After(now.Add(-HeavyHistoryWindow)) && !row.Time.After(now) {
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Time.Before(rows[j].Time) })
	return rows, nil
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
