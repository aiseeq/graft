package tasks

import (
	"context"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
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
