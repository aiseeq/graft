package stats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestForecastCost: two runs of a command tell its cost, its mean, a long run
// among short ones included; before them its profile does, then nothing.
func TestForecastCost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	short := NewCostKey("projectA:exec:go", []string{"go", "test", "./a"})
	other := NewCostKey("projectA:exec:go", []string{"go", "test", "./b"})
	elsewhere := NewCostKey("projectB:exec:go", []string{"go", "test", "./a"})
	check := func(when string, k CostKey, want CostForecast) {
		t.Helper()
		if got, err := ForecastCost(path, k); err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", when, got, err, want)
		}
	}
	add := func(k CostKey, coreS ...float64) {
		t.Helper()
		for _, c := range coreS {
			if err := AddCost(path, k, c); err != nil {
				t.Fatal(err)
			}
		}
	}
	check("no runs", short, CostForecast{UnknownCoreS, "none"})
	add(short, 10)
	check("one run", short, CostForecast{10, "profile"})
	add(short, 40)
	check("two runs", short, CostForecast{25, "step"})
	check("another command", other, CostForecast{25, "profile"})
	check("another project", elsewhere, CostForecast{UnknownCoreS, "none"})
	add(short, 1000, 5, 5, 5, 5, 5, 5, 5, 5)
	check("the last ten", short, CostForecast{108, "step"})
	add(short, 5, 5)
	check("the long run is ten runs ago", short, CostForecast{5, "step"})

	for range costProfileRuns {
		add(other, 7)
	}
	check("the last of the profile", NewCostKey("projectA:exec:go", []string{"go", "vet"}), CostForecast{7, "profile"})

	if err := os.WriteFile(short.path(path, short.Step), []byte("[1,"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("a damaged file", short, CostForecast{7, "profile"})
	add(short, 3, 3)
	check("written anew", short, CostForecast{3, "step"})
}

// TestSentStepsDoNotTellTheWholeTask: the steps another machine sends are
// parts of the task whose profile they name. A command costs the same sent or
// not.
func TestSentStepsDoNotTellTheWholeTask(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	task := NewCostKey("projectA:gate", nil)
	step := NewCostKey("projectA:gate", []string{"go", "vet"})
	step.Sent = true
	unknown := NewCostKey("projectA:gate", []string{"go", "test"})
	unknown.Sent = true
	for k, cost := range map[CostKey]float64{task: 2500, step: 5} {
		for range 3 {
			if err := AddCost(path, k, cost); err != nil {
				t.Fatal(err)
			}
		}
	}
	here := step
	here.Sent = false
	for k, want := range map[CostKey]CostForecast{task: {2500, "profile"}, unknown: {5, "profile"}, step: {5, "step"}, here: {5, "step"}} {
		if got, err := ForecastCost(path, k); err != nil || got != want {
			t.Errorf("%+v: %+v, %v; want %+v", k, got, err, want)
		}
	}
}

// TestCostKey: numbers and hashes do not make another command of one, its
// words do; a key survives the way to another machine, a damaged one does not
// arrive.
func TestCostKey(t *testing.T) {
	key := func(argv ...string) CostKey { return NewCostKey("projectA:exec:bash", argv) }
	a := key("run.sh", "7", "/tmp/build-0a1b2c3d")
	if b := key("run.sh", "12", "/tmp/build-99887766ff"); a != b {
		t.Errorf("numbers and hashes tell %v from %v", a, b)
	}
	if b := key("test.sh", "7", "/tmp/build-0a1b2c3d"); a == b {
		t.Error("two commands have one key")
	}
	if long := strings.Repeat("я", 2*costTextRunes); key(long, "a") != key(long, "b") {
		t.Error("the end of a long command tells it from another")
	}
	task := NewCostKey("projectA:gate", nil)
	for _, k := range []CostKey{a, task} {
		if got, ok := ParseCostKey(k.String()); !ok || got != k {
			t.Errorf("key %+v arrives as %+v, %t", k, got, ok)
		}
	}
	for _, bad := range []string{"", "projectA", "0011:", "0011:a\nb", "0011:\xff", "0011:" + strings.Repeat("a", costKeyMax)} {
		if got, ok := ParseCostKey(bad); ok {
			t.Errorf("%q is taken for a key: %+v", bad, got)
		}
	}
}

// TestCoreS: a run that mostly waits still holds its place.
func TestCoreS(t *testing.T) {
	if got := CoreS(100, 250); got != 250 {
		t.Errorf("a busy run costs %g; want its CPU", got)
	}
	if got := CoreS(100, 1); got != 30 {
		t.Errorf("a waiting run costs %g; want 30", got)
	}
}

// TestCostHistoryIsSwept: the daily sweep takes the files of commands that no
// longer run.
func TestCostHistoryIsSwept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	old, fresh := CostKey{Profile: "old"}, CostKey{Profile: "fresh"}
	for _, k := range []CostKey{old, fresh} {
		if err := AddCost(path, k, 1); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	past := now.Add(-HeavyHistoryWindow - time.Hour)
	if err := os.Chtimes(old.path(path, ""), past, past); err != nil {
		t.Fatal(err)
	}
	if err := AppendHeavySample(path, "exec", "any", HeavySample{Time: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old.path(path, "")); !os.IsNotExist(err) {
		t.Errorf("the old file stays: %v", err)
	}
	if _, err := os.Stat(fresh.path(path, "")); err != nil {
		t.Errorf("the fresh file is gone: %v", err)
	}
}
