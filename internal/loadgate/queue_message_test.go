package loadgate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestQueueWaitEstimateUsesOnlySameForecastBand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admissions.jsonl")
	now := time.Date(2026, 12, 24, 13, 6, 0, 0, time.UTC)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{
		`{"time":"2026-12-24T12:00:00Z","verdict":"admitted","waited_s":1,"forecast_core_s":60}`,
		`{"time":"2026-12-24T12:01:00Z","verdict":"admitted","waited_s":2,"forecast_core_s":60}`,
		`{"time":"2026-12-24T12:02:00Z","verdict":"admitted","waited_s":3,"forecast_core_s":60}`,
		`{"time":"2026-12-24T12:03:00Z","verdict":"admitted","waited_s":4,"forecast_core_s":60}`,
		`{"time":"2026-12-24T12:04:00Z","verdict":"admitted","waited_s":5,"forecast_core_s":60}`,
		`{"time":"2026-12-24T12:05:00Z","verdict":"admitted","waited_s":100,"forecast_core_s":59}`,
		`{"time":"2026-12-24T12:05:00Z","verdict":"admitted","waited_s":200,"forecast_core_s":300}`,
	} {
		if _, err := f.WriteString(row + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	estimate := queueWaitEstimate(stats.CostForecast{CoreS: 60, By: "profile"}, path, now)
	if !strings.Contains(estimate, "waited 3s in the median") || !strings.Contains(estimate, "1 in 10 over 5s") || strings.Contains(estimate, "1m40s") {
		t.Fatalf("estimate = %q", estimate)
	}
}

func TestQueueWaitEstimateIsOmittedWithoutForecastOrJournal(t *testing.T) {
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "admissions.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		if _, err := f.WriteString(`{"time":"` + now.Format(time.RFC3339) + `","verdict":"admitted","waited_s":4,"forecast_core_s":0}` + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if estimate := queueWaitEstimate(stats.CostForecast{CoreS: 0, By: "none"}, path, now); estimate != "" {
		t.Errorf("without a forecast: %q", estimate)
	}
	known := stats.CostForecast{CoreS: 60, By: "profile"}
	if estimate := queueWaitEstimate(known, filepath.Join(t.TempDir(), "missing.jsonl"), now); estimate != "" {
		t.Errorf("without a journal: %q", estimate)
	}
	if estimate := queueWaitEstimate(known, t.TempDir(), now); !strings.Contains(estimate, "how long such tasks wait is unknown: ") {
		t.Errorf("a journal that cannot be read: %q", estimate)
	}
	if estimate := queueWaitEstimate(known, path, now); estimate != "" {
		t.Errorf("only tasks of another cost: %q", estimate)
	}
}

// TestQueueDetailNamesTheTaskAndItsEstimate: the line about the queue tells what
// has not started and how long tasks of its cost waited lately.
func TestQueueDetailNamesTheTaskAndItsEstimate(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	statsPath, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(statsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	row := `{"time":"` + time.Now().UTC().Add(-time.Minute).Format(time.RFC3339) + `","verdict":"admitted","waited_s":7,"forecast_core_s":60}` + "\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(statsPath), "admissions.jsonl"), []byte(strings.Repeat(row, 5)), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &machine{name: "gate", now: time.Now, forecast: stats.CostForecast{CoreS: 60, By: "profile"}}
	if detail := m.queueDetail(); !strings.HasPrefix(detail, ": gate has not started; tasks of this cost waited 7s in the median") {
		t.Errorf("detail = %q", detail)
	}
	t.Setenv("XDG_CACHE_HOME", "not/absolute")
	if detail := m.queueDetail(); !strings.HasPrefix(detail, ": gate has not started; how long such tasks wait is unknown: ") {
		t.Errorf("without a cache directory: detail = %q", detail)
	}
}

// TestLoadQueueWaitIsCountedOnTheMachinesClock moves the machine's clock
// alone: the wait is the time that clock went on, none of the real one.
func TestLoadQueueWaitIsCountedOnTheMachinesClock(t *testing.T) {
	start := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
	now := start
	m := &machine{name: "gate", now: func() time.Time { return now }, waits: Waits{}}
	now = now.Add(90 * time.Second)
	if !m.loadQueueResult(start, lock.FIFOWait{Behind: "graft other", Quiet: 30 * time.Second}) {
		t.Fatal("the wait behind another task was not counted")
	}
	if m.waits[WhyQueue] != time.Minute || m.waits[WhyQuiet] != 30*time.Second {
		t.Errorf("waits = %v; want a minute in the queue and 30s of quiet mode", m.waits)
	}
	for _, span := range m.waitSpans {
		if span.Start.Before(start) || span.End.After(now) {
			t.Errorf("span %v leaves the wait from %v to %v", span, start, now)
		}
	}
}
