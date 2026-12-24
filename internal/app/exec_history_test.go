package app

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

func TestExecClassHistoryIsMachineWideAndLocalFormCanOverride(t *testing.T) {
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	path := filepath.Join(cacheHome, "graft", "stats.jsonl")
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "exec", "npm run", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 12, CPUS: 11,
		}); err != nil {
			t.Fatal(err)
		}
	}
	opts := ExecOptions{Class: "npm run", Form: "npm run test"}
	err := refuseHeavyExec(opts, "repoA", []string{"npm", "run", "test"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "refused:") {
		t.Fatalf("machine-wide heavy class history was not refused: %v", err)
	}
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "exec", "repoA\x00npm run\x00npm run test", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 1, CPUS: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := refuseHeavyExec(opts, "repoA", []string{"npm", "run", "test"}, io.Discard); err != nil {
		t.Fatalf("light exact form in this repository did not override class history: %v", err)
	}
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "exec", "repoA\x00npm run\x00npm run boundary", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 8, CPUS: 8,
		}); err != nil {
			t.Fatal(err)
		}
	}
	boundary := ExecOptions{Class: "npm run", Form: "npm run boundary"}
	if err := refuseHeavyExec(boundary, "repoA", []string{"npm", "run", "boundary"}, io.Discard); err == nil {
		t.Fatal("form at exactly 0.8 of the limit overrode heavy class history")
	}
}

func TestExecCPUClassHistoryAndStrictLocalOverrideBoundary(t *testing.T) {
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	path := filepath.Join(cacheHome, "graft", "stats.jsonl")
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "exec", "npm run", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 1, CPUS: 12,
		}); err != nil {
			t.Fatal(err)
		}
	}
	opts := ExecOptions{Class: "npm run", Form: "npm run build"}
	if err := refuseHeavyExec(opts, "repoB", []string{"npm", "run", "build"}, io.Discard); err == nil {
		t.Fatal("machine-wide CPU p90 above the light limit was not refused")
	}
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "exec", "repoB\x00npm run\x00npm run build", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 8, CPUS: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := refuseHeavyExec(opts, "repoB", []string{"npm", "run", "build"}, io.Discard); err == nil {
		t.Fatal("form at exactly 0.8 of the local light limit overrode heavy class history")
	}
}

// Known test and build runners are heavy before any history; a class that is
// neither known nor heavy by history is not.
func TestExecKnownRunnersRefuseWithoutHistory(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, tc := range []struct {
		class, form string
		refused     bool
	}{
		{"go test", "go test ./x", true},
		{"go build", "go build ./cmd/a", true},
		{"go vet", "go vet ./x", true},
		{"playwright test", "playwright test e2e/a.spec.ts", true},
		{"jest", "jest unit", true},
		{"go run", "go run ./cmd/a", false},
	} {
		argv := strings.Fields(tc.form)
		err := refuseHeavyExec(ExecOptions{Class: tc.class, Form: tc.form}, "repoA", argv, io.Discard)
		if refused := err != nil && strings.Contains(err.Error(), "graft exec --heavy -- "+tc.form); refused != tc.refused {
			t.Errorf("%s without history: refusal %v, want refused=%v", tc.class, err, tc.refused)
		}
	}
}

// TestExecRunnerKnowsTheKindsOfItsCommand: the queue expects the cost of a
// command by them.
func TestExecRunnerKnowsTheKindsOfItsCommand(t *testing.T) {
	var a App
	r := &tasks.Runner{}
	if err := a.configureExecRunner(r, t.TempDir(), &config.Config{}, ExecOptions{Heavy: true, Class: "go test", Form: "go test ./a"}); err != nil {
		t.Fatal(err)
	}
	if r.ExecClass != "go test" || r.ExecForm != "go test ./a" {
		t.Errorf("class %q, form %q", r.ExecClass, r.ExecForm)
	}
}
