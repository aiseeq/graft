package tasks

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
)

func TestHalfModeHeavyEnv(t *testing.T) {
	r := &Runner{halfProcs: 4, base: []string{}}
	got, err := r.heavyEnv(nil, nil, &config.Task{Heavy: true}, "8")
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := lookupEnv(got, "GOMAXPROCS"); !ok || value != "4" {
		t.Errorf("half-mode GOMAXPROCS = %q, %v; want 4", value, ok)
	}
	r.base = []string{"GOMAXPROCS=6"}
	got, err = r.heavyEnv([]string{"GOMAXPROCS=6"}, nil, &config.Task{Heavy: true}, "8")
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := lookupEnv(got, "GOMAXPROCS"); !ok || value != "6" {
		t.Errorf("caller GOMAXPROCS = %q, %v; want 6", value, ok)
	}
}

func TestHeavyEnvUsesGOMAXPROCSAndKeepsTaskP(t *testing.T) {
	t.Run("inherited GOFLAGS", func(t *testing.T) {
		task := &config.Task{Heavy: true}
		for _, threads := range []string{"2", "12"} {
			r := &Runner{base: []string{"GOFLAGS=-modcacherw -p=16"}}
			got, err := r.heavyEnv(nil, nil, task, threads)
			if err != nil {
				t.Fatal(err)
			}
			if value, ok := lookupEnv(got, "GOFLAGS"); !ok || value != "-modcacherw" {
				t.Errorf("threads %s GOFLAGS = %q, %v; want -modcacherw", threads, value, ok)
			}
			if value, ok := lookupEnv(got, "GOMAXPROCS"); !ok || value != threads {
				t.Errorf("threads %s GOMAXPROCS = %q, %v; want %s", threads, value, ok, threads)
			}
		}
	})

	t.Run("task GOFLAGS", func(t *testing.T) {
		task := &config.Task{Heavy: true, Env: map[string]string{goFlagsEnv: "-modcacherw -p=3"}}
		own := []string{"GOFLAGS=-p=16 -modcacherw -p=3"}
		got, err := (&Runner{base: []string{"GOFLAGS=-p=16"}}).heavyEnv(slices.Clone(own), own, task, "8")
		if err != nil {
			t.Fatal(err)
		}
		if value, ok := lookupEnv(got, goFlagsEnv); !ok || value != "-modcacherw -p=3" {
			t.Errorf("task GOFLAGS = %q, %v; want -modcacherw -p=3", value, ok)
		}
		if value, ok := lookupEnv(got, "GOMAXPROCS"); !ok || value != "8" {
			t.Errorf("task GOMAXPROCS = %q, %v; want 8", value, ok)
		}
	})
}

func TestLookupEnvNameCaseByOS(t *testing.T) {
	env := []string{"GOMAXPROCS=1", "gomaxprocs=2"}
	for _, tc := range []struct {
		goos string
		want string
		ok   bool
	}{
		{"linux", "1", true},
		{"windows", "2", true},
	} {
		got, ok := lookupEnvForOS(env, "GOMAXPROCS", tc.goos)
		if got != tc.want || ok != tc.ok {
			t.Errorf("lookupEnvForOS on %s = %q, %v; want %q, %v", tc.goos, got, ok, tc.want, tc.ok)
		}
	}
}

// TestMemoryKills: a kill at the scope's own ceiling names the ceiling and how
// to raise it; a kill without the scope's oom names the limit above; no kill
// is no error.
func TestMemoryKills(t *testing.T) {
	p := iosched.Placement{Ceiling: 12 << 30, Source: "34% of RAM, the default", Scope: "graft-heavy-7.scope", Slice: "agents-graft.slice", SliceMax: 15 << 30}
	before := map[string]uint64{"oom": 2, "oom_kill": 4}
	for _, c := range []struct {
		name  string
		after map[string]uint64
		task  string
		want  []string
	}{
		{"own ceiling", map[string]uint64{"oom": 3, "oom_kill": 5}, "test", []string{"graft-heavy-7.scope hit its memory ceiling 12.0 GiB (34% of RAM, the default)", "killed 1 process", "memory_max of task test"}},
		{"own ceiling, exec", map[string]uint64{"oom": 3, "oom_kill": 5}, ExecTask, []string{"pass --memory-max above 12.0 GiB to graft exec"}},
		{"limit above", map[string]uint64{"oom": 2, "oom_kill": 6}, "test", []string{"killed 2 process(es) of heavy scope graft-heavy-7.scope", "below its own ceiling 12.0 GiB", "agents-graft.slice", "15.0 GiB"}},
		{"no kill", map[string]uint64{"oom": 3, "oom_kill": 4}, "test", nil},
		{"counter went back", map[string]uint64{"oom": 0, "oom_kill": 1}, "test", nil},
	} {
		err := memoryKills(p, before, c.after, c.task)
		if c.want == nil {
			if err != nil {
				t.Errorf("%s: %v, want none", c.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: no error", c.name)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %q lacks %q", c.name, err, w)
			}
		}
	}
}

func TestPIDsLimitWarning(t *testing.T) {
	for _, tc := range []struct {
		before, after uint64
		want          string
	}{
		{before: 2, after: 5, want: "(TasksMax=4096) or a cgroup inside it; process or thread creation was refused 3 time(s), which may have caused the command to fail"},
		{before: 2, after: 2},
		{before: 2, after: 1},
	} {
		got := pidsLimitWarning("build", pidsMaxGrowth(map[string]uint64{"max": tc.before}, map[string]uint64{"max": tc.after}))
		if tc.want == "" {
			if got != "" {
				t.Errorf("warning = %q, want silence", got)
			}
			continue
		}
		if !strings.Contains(got, tc.want) {
			t.Errorf("warning = %q, want substring %q", got, tc.want)
		}
	}
}

// TestMemoryKillsOuter: a ceiling an outer graft exec --memory-max holds is
// raised there, or by the task's memory_max above it.
func TestMemoryKillsOuter(t *testing.T) {
	// iosched names the source with the value it asked for.
	p := iosched.Placement{Ceiling: 1 << 30, Source: outerMemorySource + " 1G", Scope: "graft-heavy-7.scope"}
	err := memoryKills(p, map[string]uint64{}, map[string]uint64{"oom": 1, "oom_kill": 1}, "test")
	want := "pass --memory-max above 1.0 GiB to the graft exec that started this graft, or set memory_max of task test in .graft.yaml above 1.0 GiB"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

// TestSplitGateCeiling: each step of a split gate admitted already asks for
// its own task's memory_max with the outer exec's one, and a placement line
// printed once is not printed again.
func TestSplitGateCeiling(t *testing.T) {
	t.Setenv(ExecMemoryMaxEnv, "2G")
	t.Setenv(HeldScopeEnv, "graft-heavy-7.scope")
	var got []iosched.Request
	orig := configureHeavy
	t.Cleanup(func() { configureHeavy = orig })
	configureHeavy = func(_ context.Context, _ int, _ string, req iosched.Request) (iosched.Placement, error) {
		got = append(got, req)
		return iosched.Placement{Message: "memory ceiling " + req.Source + " not applied"}, nil
	}
	var stderr strings.Builder
	r := &Runner{Stderr: &stderr, noRepoName: true, splitLeave: func() error { return nil }}
	for _, step := range []struct{ task, max string }{{"lint", ""}, {"test", "6G"}, {"test", "6G"}} {
		if err := r.enterSplit(context.Background(), step.task, step.max, "", false); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 3 || got[1].Value != "6G" || got[1].Source != "memory_max of task test" || got[0].Outer != "2G" || got[0].OuterSource != outerMemorySource || got[0].Held != "graft-heavy-7.scope" {
		t.Fatalf("requests %+v", got)
	}
	if n := strings.Count(stderr.String(), "memory_max of task test not applied"); n != 1 {
		t.Errorf("line printed %d times, want once:\n%s", n, stderr.String())
	}
}

func TestMemoryHighFlagOverridesTask(t *testing.T) {
	t.Setenv(ExecMemoryHighEnv, "3G")
	var got iosched.Request
	orig := configureHeavy
	t.Cleanup(func() { configureHeavy = orig })
	configureHeavy = func(_ context.Context, _ int, _ string, req iosched.Request) (iosched.Placement, error) {
		got = req
		return iosched.Placement{}, nil
	}
	if err := (&Runner{Stderr: &bytes.Buffer{}, noRepoName: true}).holdCeiling(context.Background(), "scan", "8G", "2G"); err != nil {
		t.Fatal(err)
	}
	if got.High != "3G" || got.HighSource != outerMemoryHighSource {
		t.Fatalf("memory high request = %q (%q), want flag 3G", got.High, got.HighSource)
	}
}

// TestExecPassesTheHeldScopeToItsGraft: a heavy exec that leaves admission to
// the graft it starts hands it the scope a parent graft holds, which a scope
// that graft was alone in is known by; another command does not get it.
func TestExecPassesTheHeldScopeToItsGraft(t *testing.T) {
	t.Setenv(HeldScopeEnv, "run-7.scope")
	r := &Runner{Root: t.TempDir(), Config: &config.Config{}, frames: []*frame{{}}, noRepoName: true}
	held := func(inner, remote bool) bool {
		t.Helper()
		var remoteStderr bytes.Buffer
		cmd, err := r.execCommand(context.Background(), r.Root, []string{"graft", "inner"}, &config.Task{}, "the test", remote, inner, &remoteStderr)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(cmd.Env, HeldScopeEnv+"=run-7.scope")
	}
	if !held(true, false) {
		t.Error("the graft of a heavy exec did not get the held scope")
	}
	if held(false, false) {
		t.Error("another command got the held scope")
	}

	// The graft it starts asks for the ceiling with that scope, which
	// iosched's TestHolds and TestRaise take from there.
	var got iosched.Request
	orig := configureHeavy
	t.Cleanup(func() { configureHeavy = orig })
	configureHeavy = func(_ context.Context, _ int, _ string, req iosched.Request) (iosched.Placement, error) {
		got = req
		return iosched.Placement{}, nil
	}
	if err := (&Runner{Stderr: &bytes.Buffer{}, noRepoName: true}).holdCeiling(context.Background(), "inner", "", ""); err != nil {
		t.Fatal(err)
	}
	if got.Held != "run-7.scope" {
		t.Errorf("the inner graft asked with Held %q", got.Held)
	}
}

// TestHoldCeilingPassesHalfMode: in half mode holdCeiling asks the new scope
// for the CPU quota and keeps the GOMAXPROCS half for the child commands.
func TestHoldCeilingPassesHalfMode(t *testing.T) {
	origConf, origHalf := configureHeavy, halfMode
	t.Cleanup(func() { configureHeavy, halfMode = origConf, origHalf })
	until := time.Date(2026, 11, 14, 10, 30, 0, 0, time.UTC)
	halfMode = func() (int64, int, time.Time, error) { return 3_500_000, 4, until, nil }
	var got iosched.Request
	configureHeavy = func(_ context.Context, _ int, _ string, req iosched.Request) (iosched.Placement, error) {
		got = req
		return iosched.Placement{}, nil
	}
	r := &Runner{Stderr: &bytes.Buffer{}, noRepoName: true}
	if err := r.holdCeiling(context.Background(), "test", "", ""); err != nil {
		t.Fatal(err)
	}
	if got.CPUQuotaUSec != 3_500_000 || !got.HalfUntil.Equal(until) || r.halfProcs != 4 {
		t.Errorf("request quota %d until %s, halfProcs %d; want 3500000, %s, 4", got.CPUQuotaUSec, got.HalfUntil, r.halfProcs, until)
	}
}
