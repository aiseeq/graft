package tasks

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestHeavyRefusalBypassedUsesLocalAndInheritedState(t *testing.T) {
	for _, name := range []string{AdmittedEnv, ExecHeavyEnv, "GRAFT_DEPLOY_ACTIVE", GateBaseEnv} {
		t.Run(name, func(t *testing.T) {
			for _, env := range []string{AdmittedEnv, ExecHeavyEnv, "GRAFT_DEPLOY_ACTIVE", GateBaseEnv, HeavyRefusalEnv} {
				t.Setenv(env, "")
			}
			t.Setenv(name, "1")
			if !(&Runner{}).HeavyRefusalBypassed() {
				t.Fatalf("%s did not bypass refusal", name)
			}
		})
	}
	r := &Runner{heavy: 1}
	if !r.HeavyRefusalBypassed() {
		t.Fatal("local admission did not bypass refusal")
	}
	for _, task := range []string{"deploy", "merge.after", "worktree.setup"} {
		r := &Runner{frames: []*frame{{task: task}}}
		if !r.HeavyRefusalBypassed() {
			t.Errorf("%s lifecycle task did not bypass refusal", task)
		}
	}
}

func TestMarkedLightHistoryUsesStrictEightTenthsBoundary(t *testing.T) {
	limit := time.Second
	for _, tc := range []struct {
		own, cpu float64
		light    bool
	}{
		{.799, .799, true},
		{.8, .7, false},
		{.7, .8, false},
		{.85, .85, false},
	} {
		r := &Runner{LightLimit: limit, Stderr: &strings.Builder{}}
		_ = r.applyTaskHistoryAdmission("job", &config.Task{Heavy: true}, 1, 1, 0, 5, tc.own, tc.cpu, 0, 5)
		if got := r.LightByHistory["job"]; got != tc.light {
			t.Errorf("history own %.3fs cpu %.3fs light=%v, want %v", tc.own, tc.cpu, got, tc.light)
		}
	}
	r := &Runner{LightLimit: limit, Stderr: &strings.Builder{}}
	threshold := .8 * limit.Seconds()
	_ = r.applyTaskHistoryAdmission("boundary", &config.Task{Heavy: true}, 1, 1, 0, 5, threshold, threshold, 0, 5)
	if r.LightByHistory["boundary"] {
		t.Fatalf("history exactly at 0.8 of the limit was marked light: %v", threshold)
	}
}

func TestTaskHistoryAdmissionAndExplicitLightHeavyMarks(t *testing.T) {
	limit := 10 * time.Second
	for _, tc := range []struct {
		name          string
		task          *config.Task
		own, cpu      float64
		recent, count int
		wantErr       string
	}{
		{name: "own p90", task: &config.Task{}, own: 11, cpu: 1, count: 5, wantErr: "heavy by its history"},
		{name: "cpu p90", task: &config.Task{}, own: 1, cpu: 11, count: 5, wantErr: "CPU by p90"},
		{name: "three of five", task: &config.Task{}, own: 9, cpu: 9, recent: 3, count: 20, wantErr: "3 of the latest 5"},
		{name: "below minimum", task: &config.Task{}, own: 12, cpu: 12, count: 4},
		{name: "marked light", task: &config.Task{Heavy: true}, own: 5, cpu: 5, count: 5},
		{name: "host sample counts toward heavy", task: &config.Task{}, own: 11, cpu: 11, count: 5, wantErr: "heavy by its history"},
		{name: "eight point five is not light", task: &config.Task{Heavy: true}, own: 8.5, cpu: 8.5, count: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{LightLimit: limit, Stderr: &strings.Builder{}}
			localOwn, localCPU, localCount := 5.0, 5.0, 5
			if tc.name == "host sample counts toward heavy" {
				localOwn, localCPU = 1, 1
			}
			if tc.name == "eight point five is not light" {
				localOwn, localCPU = 8.5, 8.5
			}
			err := r.applyTaskHistoryAdmission("job", tc.task, tc.own, tc.cpu, tc.recent, tc.count, localOwn, localCPU, 0, localCount)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("refusal = %v, want %q", err, tc.wantErr)
			}
			if tc.name == "marked light" && !r.LightByHistory["job"] {
				t.Fatal("marked light task was not recorded as light")
			}
			if tc.name == "eight point five is not light" && r.LightByHistory["job"] {
				t.Fatal("history inside the 8–10 second band was marked light")
			}
		})
	}
}

func TestMarkedLightTaskDoesNotEnterHeavyScope(t *testing.T) {
	r := &Runner{LightByHistory: map[string]bool{"task": true}}
	f := &frame{task: "task"}
	leave, err := r.placeTask(context.Background(), f, "task", &config.Task{Heavy: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	if r.heavy != 0 || f.heavy {
		t.Fatalf("light marked task entered heavy state: runner heavy=%d frame=%+v", r.heavy, f)
	}
	env, err := r.heavyEnv(nil, nil, &config.Task{Heavy: true}, "4")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range env {
		if strings.HasPrefix(value, AdmittedEnv+"=") {
			t.Fatalf("light marked task inherited heavy admission: %v", env)
		}
	}
}

func TestExplicitUnmarkedHeavyKeepsStepThreadEnvironment(t *testing.T) {
	r := &Runner{
		ForceHeavyTask: "task",
		Config:         &config.Config{Tasks: map[string]*config.Task{"task": {}}},
		frames:         []*frame{{task: "task"}},
		heavy:          1,
	}
	env, err := r.heavyEnv(nil, nil, &config.Task{Heavy: true}, "4")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range env {
		if strings.HasPrefix(value, ThreadsEnv+"=") || value == "GOMAXPROCS=4" {
			t.Fatalf("explicit unmarked task changed threads: %v", env)
		}
	}
}

func TestHeavyByMarkOrHistoryRespectsLightMarkedTask(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	key := "repo\x00lightdep"
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "task", key, stats.HeavySample{Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 1, CPUS: 1}); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", LightLimit: 10 * time.Second, LightByHistory: map[string]bool{"lightdep": true}}
	heavy, err := (&heavyGraphWalker{runner: r, ctx: context.Background()}).heavyByMarkOrHistory("lightdep", &config.Task{Heavy: true})
	if err != nil || heavy {
		t.Fatalf("marked light task considered heavy: heavy=%v err=%v", heavy, err)
	}
}

func TestHeavyAdmissionWarningsHistoryReadFailureWithoutFailingRun(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	if err := os.MkdirAll(stats.HeavyHistoryPath(path, "task", "repo\x00task"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", LightLimit: 10 * time.Second, Stderr: &strings.Builder{}}
	err := r.admitTaskByHistory("task", &config.Task{})
	if err != nil {
		t.Fatalf("history read failure stopped task: %v", err)
	}
}
