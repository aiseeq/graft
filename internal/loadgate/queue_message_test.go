package loadgate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestLoadQueueMessageThreeAheadUsesOnlySameForecastBand(t *testing.T) {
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
	line := queueWaitMessage("gate", 3, queueWaitEstimate(stats.CostForecast{CoreS: 60, By: "profile"}, path, now))
	if !strings.Contains(line, "graft: waiting in the load.lock queue: gate has not started; tasks ahead: 3") || !strings.Contains(line, "waited 3s in the median") || !strings.Contains(line, "1 in 10 over 5s") || strings.Contains(line, "1m40s") {
		t.Fatalf("queue message = %q", line)
	}
}

func TestLoadQueueMessageOmitsEstimateWithoutForecastOrJournal(t *testing.T) {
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
	line := queueWaitMessage("exec", 3, queueWaitEstimate(stats.CostForecast{CoreS: 0, By: "none"}, path, now))
	if strings.Contains(line, "median") || !strings.Contains(line, "tasks ahead: 3") {
		t.Fatalf("unknown forecast queue message = %q", line)
	}
	line = queueWaitMessage("exec", 3, queueWaitEstimate(stats.CostForecast{CoreS: 60, By: "profile"}, filepath.Join(t.TempDir(), "missing.jsonl"), now))
	if strings.Contains(line, "median") || !strings.Contains(line, "tasks ahead: 3") {
		t.Fatalf("missing journal queue message = %q", line)
	}
	line = queueWaitMessage("exec", 3, queueWaitEstimate(stats.CostForecast{CoreS: 60, By: "profile"}, t.TempDir(), now))
	if !strings.Contains(line, "how long such tasks wait is unknown: ") {
		t.Errorf("a journal that cannot be read: %q", line)
	}
	line = queueWaitMessage("deploy", 3, queueWaitEstimate(stats.CostForecast{CoreS: 60, By: "profile"}, path, now))
	if !strings.Contains(line, ": deploy has not started") {
		t.Fatalf("queue message does not name its caller: %q", line)
	}
	if strings.Contains(line, "median") {
		t.Fatalf("different forecast band got an estimate: %q", line)
	}
}

func TestLoadQueueMessageKeepsItsEstimateForTenMinutes(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	statsPath, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(statsPath), "admissions.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	journal := func(waited string) {
		row := `{"time":"` + time.Now().UTC().Add(-time.Minute).Format(time.RFC3339) + `","verdict":"admitted","waited_s":` + waited + `,"forecast_core_s":60}` + "\n"
		if err := os.WriteFile(path, []byte(strings.Repeat(row, 5)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := &machine{name: "gate", forecast: stats.CostForecast{CoreS: 60, By: "profile"}}
	journal("7")
	if line := m.loadQueueMessage(3); !strings.Contains(line, "waited 7s in the median") {
		t.Fatalf("first queue message = %q", line)
	}
	journal("9")
	if line := m.loadQueueMessage(2); !strings.Contains(line, "tasks ahead: 2") || !strings.Contains(line, "waited 7s") {
		t.Fatalf("the estimate was read again at once: %q", line)
	}
	m.queueEstimateAt = m.queueEstimateAt.Add(-queueEstimateAge)
	if line := m.loadQueueMessage(2); !strings.Contains(line, "waited 9s") {
		t.Fatalf("the old estimate was kept: %q", line)
	}
}
