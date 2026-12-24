package stats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestForecastCost: one run of a command tells its cost, more of them do by
// their geometric mean, which one long run among short ones moves little;
// before any its profile does, then nothing.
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
	check("one run", short, CostForecast{10, "step"})
	add(short, 40)
	check("two runs", short, CostForecast{20, "step"})
	check("another command", other, CostForecast{20, "profile"})
	check("another project", elsewhere, CostForecast{UnknownCoreS, "none"})
	add(short, 5, 1000, 5)
	check("a long run among short ones", short, CostForecast{25.119, "step"})
	add(short, 5, 5, 5, 5, 5)
	check("mostly short", short, CostForecast{11.207, "step"})
	add(short, 900, 900, 900, 900, 900)
	check("half of the last ten are long", short, CostForecast{67.082, "step"})
	add(short, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	check("runs of nothing", short, CostForecast{0.1, "step"})

	for range costProfileRuns {
		add(other, 7)
	}
	check("the last of the profile", NewCostKey("projectA:exec:go", []string{"go", "vet"}), CostForecast{7, "profile"})

	if err := os.WriteFile(short.path(path, short.Step), []byte("[1,"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("a damaged file", short, CostForecast{7, "profile"})
	add(short, 3)
	check("written anew", short, CostForecast{3, "step"})
}

// TestForecastCostByKind: a command without runs costs what its form does in
// the repository, then its class anywhere, then any graft exec, and only then
// its profile. A task has no kinds.
func TestForecastCostByKind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	key := func(repo, class, form string, argv ...string) CostKey {
		return NewCostKey(repo+":exec:"+argv[0], argv).OfExec(repo, class, form)
	}
	add := func(k CostKey, coreS ...float64) {
		t.Helper()
		for _, c := range coreS {
			if err := AddCost(path, k, c); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(when string, k CostKey, want CostForecast) {
		t.Helper()
		if got, err := ForecastCost(path, k); err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", when, got, err, want)
		}
	}
	add(key("projectA", "go test", "go test -run ./a", "go", "test", "-run", "One", "./a"), 3)
	check("one graft exec of another class", key("projectB", "tool", "tool", "tool"), CostForecast{UnknownCoreS, "none"})
	add(key("projectA", "go test", "go test -run ./a", "go", "test", "-run", "Two", "./a"), 3)
	check("two of another class", key("projectB", "tool", "tool", "tool"), CostForecast{3, "exec"})
	add(key("projectA", "go test", "go test ./...", "go", "test", "./..."), 700, 700, 700)
	add(key("projectA", "go run", "go run ./tool", "go", "run", "./tool"), 90, 90, 90, 90, 90, 90)
	check("its form", key("projectA", "go test", "go test -run ./a", "go", "test", "-run", "New", "./a"), CostForecast{3, "form"})
	check("the form of another repository", key("projectB", "go test", "go test -run ./a", "go", "test", "-run", "New", "./a"), CostForecast{79.051, "class"})
	add(key("projectA", "go vet", "go vet ./a", "go", "vet", "./a"), 1)
	check("one run of its form", key("projectA", "go vet", "go vet ./a", "go", "vet", "-tags", "one", "./a"), CostForecast{1, "form"})
	check("one run of its class", key("projectA", "go vet", "go vet ./...", "go", "vet", "./..."), CostForecast{58.602, "exec"})
	check("a new class", key("projectA", "go vet", "go vet ./...", "go", "vet", "./..."), CostForecast{58.602, "exec"})
	check("no kinds", NewCostKey("projectA:exec:go", []string{"go", "vet", "./..."}), CostForecast{58.602, "profile"})
	check("a task", NewCostKey("projectA:gate", nil), CostForecast{UnknownCoreS, "none"})
}

// TestCostKindsShareFiles: a thousand forms take no more than 256 files, and
// one that has not run for the window leaves its file at the next run of
// another there.
func TestCostKindsShareFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	for i := range 1000 {
		form := strings.Repeat("x", i%100) + string(rune('a'+i/100))
		if err := AddCost(path, CostKey{Profile: "projectA:exec:tool"}.OfExec("projectA", "tool", form), 1); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(filepath.Join(filepath.Dir(path), "heavy-history", "cost-kinds"))
	if err != nil || len(files) > 256 {
		t.Errorf("%d files, %v; want 256 at most", len(files), err)
	}
	file := costKindPath(path, "ab")
	now := time.Now()
	for key, at := range map[string]time.Time{"abold": now.Add(-HeavyHistoryWindow - time.Hour), "abfresh": now.Add(-HeavyHistoryWindow + time.Hour)} {
		if err := addCostKind(file, key, 1, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := addCostKind(file, "abnew", 1, now); err != nil {
		t.Fatal(err)
	}
	kinds, err := readCostKinds(file)
	if _, old := kinds["abold"]; old || err != nil {
		t.Errorf("the old kind stays: %v, %v", kinds, err)
	}
	if _, fresh := kinds["abfresh"]; !fresh {
		t.Errorf("the fresh kind is gone: %v", kinds)
	}
}

// TestCostKeyBetweenVersions: a key without kinds is read as ever, and a graft
// that knows no kinds reads one with them: it takes all before the first colon
// for the step, the rest for the profile, 200 bytes at most.
func TestCostKeyBetweenVersions(t *testing.T) {
	plain := NewCostKey("projectA:exec:go", []string{"go", "test", "./a"})
	if got, ok := ParseCostKey(plain.Step + ":projectA:exec:go"); !ok || got != plain {
		t.Errorf("the key of the older graft is read as %+v, %t; want %+v", got, ok, plain)
	}
	sent := plain.OfExec("projectA", "go test", "go test ./a")
	if got, ok := ParseCostKey(sent.String()); !ok || got != sent {
		t.Errorf("the key arrives as %+v, %t; want %+v", got, ok, sent)
	}
	step, profile, ok := strings.Cut(sent.String(), ":")
	if !ok || step == "" || profile != plain.Profile || len(sent.String()) > 200 {
		t.Errorf("the older graft reads %q as step %q of %q", sent, step, profile)
	}
	for _, bad := range []string{"0011.22:projectA:exec:go", "0011..33:projectA:exec:go", "0011.22.33.44:projectA:exec:go"} {
		if got, ok := ParseCostKey(bad); ok {
			t.Errorf("%q is taken for a key: %+v", bad, got)
		}
	}
}

// BenchmarkForecastCost is a command without runs, whose forecast reads the
// most files, in a history of 5000 forms.
func BenchmarkForecastCost(b *testing.B) {
	path := filepath.Join(b.TempDir(), "stats.jsonl")
	profile := "projectA:exec:tool"
	for i := range 5000 {
		form := strings.Repeat("x", i%100) + strings.Repeat("y", i/100)
		if err := AddCost(path, CostKey{Profile: profile}.OfExec("projectA", "class "+form, form), 1); err != nil {
			b.Fatal(err)
		}
	}
	key := NewCostKey(profile, []string{"tool", "new"}).OfExec("projectA", "new", "tool new")
	b.Run("forecast", func(b *testing.B) {
		for b.Loop() {
			if _, err := ForecastCost(path, key); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("add", func(b *testing.B) {
		for b.Loop() {
			if err := AddCost(path, key, 1); err != nil {
				b.Fatal(err)
			}
		}
	})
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
	script := strings.Repeat("я", 3*costTextRunes)
	if key(script, "go", "test", "./a") == key(script, "go", "test", "./b") {
		t.Error("two commands one wrapper runs have one key")
	}
	if key(script, "./a") == key("set -e; "+script, "./a") {
		t.Error("two wrappers of one command have one key")
	}
	if middle := strings.Repeat("я", costTextRunes); key(middle, "a", middle) != key(middle, "b", middle) {
		t.Error("the middle of a long command tells it from another")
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
