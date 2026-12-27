package stats

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/aiseeq/akit/v2/atomicfile"
)

const HeavyHistoryWindow = 14 * 24 * time.Hour

// The kinds of a task run in HeavySample.Args.
const (
	RunPlain = "none"
	RunArgs  = "given"
)

// HeavySample is one completed, uninterrupted run used by the explicit heavy
// rollout report. Host runs retain their own time and have zero CPU.
type HeavySample struct {
	Time time.Time `json:"time"`
	OwnS float64   `json:"own_s"`
	CPUS float64   `json:"cpu_s"`
	// Host marks a run on the remote_heavy host, in whole or in part.
	Host bool `json:"host,omitempty"`
	// Args is RunPlain for a run of a task without arguments and RunArgs for
	// one with them. It is empty in the samples of a graft that did not tell
	// them apart, which also took a run with steps on the host for one here.
	Args string `json:"args,omitempty"`
	// Awaits marks a run of a task that then awaited another machine.
	Awaits bool `json:"awaits,omitempty"`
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
	// Only age trims the file: a writer that took its time before another
	// writer got the lock appends an older row, and the newer rows stay.
	cutoff := sample.Time.Add(-HeavyHistoryWindow)
	kept := rows[:0]
	for _, row := range rows {
		if row.Time.After(cutoff) {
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
	return pruneHeavyHistoryDaily(historyRoot, sample.Time)
}

// LocalHeavySamples keeps the runs on this machine: a run on the
// remote_heavy host has a short own time here and no CPU.
func LocalHeavySamples(rows []HeavySample) []HeavySample {
	local := make([]HeavySample, 0, len(rows))
	for _, row := range rows {
		if !row.Host {
			local = append(local, row)
		}
	}
	return local
}

// HeavyHistoryP90 returns the 90th percentile of own time and CPU time, and
// the number of samples. The input is not modified.
func HeavyHistoryP90(rows []HeavySample) (own, cpu float64, count int) {
	if len(rows) == 0 {
		return 0, 0, 0
	}
	values, cpus := make([]float64, 0, len(rows)), make([]float64, 0, len(rows))
	for _, row := range rows {
		values = append(values, row.OwnS)
		cpus = append(cpus, row.CPUS)
	}
	sort.Float64s(values)
	sort.Float64s(cpus)
	i := max(0, (len(values)*90+99)/100-1)
	return values[i], cpus[i], len(rows)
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

// heavyHistoryPruneMark is the file in the history root whose modification
// time is the last sweep of expired files.
const heavyHistoryPruneMark = ".pruned"

// heavyHistoryPruneEvery spaces the sweeps: a file expires after fourteen days,
// so a sweep a day keeps the directory bounded without listing it on every run.
const heavyHistoryPruneEvery = 24 * time.Hour

// pruneHeavyHistoryDaily sweeps the history files at most once a day; the
// caller holds the history lock.
func pruneHeavyHistoryDaily(root string, now time.Time) error {
	mark := filepath.Join(root, heavyHistoryPruneMark)
	if info, err := os.Stat(mark); err == nil && now.Sub(info.ModTime()) < heavyHistoryPruneEvery && !info.ModTime().After(now) {
		return nil
	}
	if err := pruneHeavyHistoryFiles(root, now); err != nil {
		return err
	}
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		return fmt.Errorf("marking the heavy history sweep: %w", err)
	}
	if err := os.Chtimes(mark, now, now); err != nil {
		return fmt.Errorf("marking the heavy history sweep: %w", err)
	}
	return nil
}

// pruneHeavyHistoryFiles removes history files untouched for the whole window
// and temporary files a writer left behind more than a day ago.
func pruneHeavyHistoryFiles(dir string, now time.Time) error {
	for _, kind := range []string{"task", "exec", "cost", "cost-sent", "cost-kinds"} {
		entries, err := os.ReadDir(filepath.Join(dir, kind))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading heavy history files: %w", err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			var cutoff time.Time
			switch {
			case strings.HasSuffix(entry.Name(), ".jsonl"):
				cutoff = now.Add(-HeavyHistoryWindow)
			case heavyHistoryTempName(entry.Name()):
				cutoff = now.Add(-heavyHistoryPruneEvery)
			default:
				continue
			}
			info, err := entry.Info()
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("checking heavy history file: %w", err)
			}
			if info.ModTime().Before(cutoff) {
				if err := os.Remove(filepath.Join(dir, kind, entry.Name())); err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("pruning heavy history file: %w", err)
				}
			}
		}
	}
	return nil
}

func heavyHistoryTempName(name string) bool {
	marker := strings.LastIndex(name, ".tmp-")
	if marker < 1 || marker+len(".tmp-") == len(name) {
		return false
	}
	for _, r := range name[marker+len(".tmp-"):] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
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
