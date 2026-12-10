package tasks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestHeavyGraphSkipsBuildOnlyForRunningServiceStart(t *testing.T) {
	outsideHeavyWork(t)
	for _, tc := range []struct {
		name, action string
		running      bool
		wantRefusal  bool
	}{
		{name: "running start", action: "start", running: true},
		{name: "stopped start", action: "start", wantRefusal: true},
		{name: "running restart", action: "restart", running: true, wantRefusal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				Tasks:    map[string]*config.Task{"check": {Run: []config.Step{{ServiceAction: tc.action, ServiceName: "api"}}}, "build": {Heavy: true}},
				Services: map[string]*config.Service{"api": {Build: "build"}},
			}
			r := &Runner{Config: cfg, Stderr: &strings.Builder{}, ServiceRunning: func(context.Context, string) (bool, error) {
				return tc.running, nil
			}}
			err := r.refuseHeavyGraph(context.Background(), "check", nil, cfg.Tasks["check"])
			if tc.wantRefusal && err == nil {
				t.Fatal("heavy build was not refused")
			}
			if !tc.wantRefusal && err != nil {
				t.Fatalf("running service needs no build: %v", err)
			}
		})
	}
}

func TestServiceBuildRechecksHeavyRuleWhenServiceStopsAfterGraphCheck(t *testing.T) {
	for _, history := range []bool{false, true} {
		name := "marked"
		if history {
			name = "history"
		}
		t.Run(name, func(t *testing.T) {
			outsideHeavyWork(t)
			cache := t.TempDir()
			t.Setenv("XDG_CACHE_HOME", cache)
			root := t.TempDir()
			built := filepath.Join(root, "built")
			cfg := &config.Config{
				Tasks: map[string]*config.Task{
					"check": {Run: []config.Step{{ServiceAction: "start", ServiceName: "api"}}},
					"build": {Heavy: !history, Run: []config.Step{{Argv: []string{"sh", "-c", "touch " + built}}}},
				},
				Services: map[string]*config.Service{"api": {Build: "build"}},
			}
			wasRunning := true
			r := NewRunner(root, cfg, &strings.Builder{}, &strings.Builder{})
			r.ServiceRunning = func(context.Context, string) (bool, error) { return wasRunning, nil }
			if err := r.refuseHeavyGraph(context.Background(), "check", nil, cfg.Tasks["check"]); err != nil {
				t.Fatalf("running service should skip its build in graph check: %v", err)
			}
			wasRunning = false
			if history {
				r.HeavyHistoryPath = filepath.Join(root, "history.jsonl")
				r.HeavyHistoryKeyPrefix = "repo"
				r.LightLimit = 10 * time.Second
				for i := range 5 {
					if err := stats.AppendHeavySample(r.HeavyHistoryPath, "task", "repo\x00build", stats.HeavySample{Time: time.Now().Add(time.Duration(i-5) * time.Minute), OwnS: 12}); err != nil {
						t.Fatal(err)
					}
				}
			}
			r.frames = []*frame{{task: "check"}}
			err := r.Run(context.Background(), "build", nil)
			if err == nil || !strings.Contains(err.Error(), "refused: nested task build is heavy under light task check") || !strings.Contains(err.Error(), "graft check --heavy") {
				t.Fatalf("service build refusal = %v", err)
			}
			if _, err := os.Stat(built); !os.IsNotExist(err) {
				t.Fatalf("heavy build ran despite refusal: %v", err)
			}
			lock := filepath.Join(cache, "graft", "load.lock")
			if _, err := os.Stat(lock); !os.IsNotExist(err) {
				t.Fatalf("refused service build took heavy queue lock: %v", err)
			}
		})
	}
}

func TestHeavyGraphServiceBuildOrderMatchesManager(t *testing.T) {
	outsideHeavyWork(t)
	cfg := &config.Config{Tasks: map[string]*config.Task{}, Services: map[string]*config.Service{}}
	for _, name := range []string{"alpha", "beta", "gamma", "delta", "epsilon"} {
		cfg.Tasks[name] = &config.Task{Heavy: true}
		cfg.Services[name] = &config.Service{Build: name}
	}
	for range 100 {
		w := heavyGraphWalker{runner: &Runner{Config: cfg, Stderr: &strings.Builder{}}, ctx: context.Background(), seen: map[string]bool{}}
		w.visitServiceBuilds(config.Step{ServiceAction: "start"})
		var got []string
		for _, miss := range w.misses {
			got = append(got, miss.name)
		}
		if strings.Join(got, ",") != "alpha,beta,delta,epsilon,gamma" {
			t.Fatalf("refusal order %v differs from manager order", got)
		}
	}
}
