package app

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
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
