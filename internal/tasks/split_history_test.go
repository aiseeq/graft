package tasks

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func seedSplitHistory(t *testing.T, path, task string, runs int, own, cpu float64) {
	t.Helper()
	for i := 0; i < runs; i++ {
		if err := stats.AppendHeavySample(path, "task", "projectA\x00"+task, stats.HeavySample{
			Time: time.Now().Add(-time.Duration(runs-i) * time.Minute), OwnS: own, CPUS: cpu, Args: stats.RunPlain,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func splitHistoryRunner(t *testing.T, runs int, own, cpu float64) *Runner {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	seedSplitHistory(t, path, "local", runs, own, cpu)
	return &Runner{
		HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "projectA", LightLimit: 10 * time.Second,
		Config: &config.Config{Tasks: map[string]*config.Task{"local": {Heavy: true, Run: []config.Step{{Argv: []string{"go", "test", "./..."}}}}}},
		Stderr: &bytes.Buffer{}, frames: []*frame{{task: stats.GateTask, args: stats.RunPlain}},
	}
}

func TestSplitGateLightStepSkipsQueue(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, log bytes.Buffer
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)}, GoVet: config.GoVet{Enabled: new(false)},
		Gate: []config.Step{{Task: "light"}, {Task: "host"}, {Task: "heavy"}},
	}
	r, p, _, held := splitHoldRunner(t, cfg, &out, &log)
	r.Stats = stats.NewRecorder(io.Discard)
	r.HeavyHistoryPath = filepath.Join(t.TempDir(), "stats.jsonl")
	r.HeavyHistoryKeyPrefix, r.LightLimit = "projectA", 10*time.Second
	seedSplitHistory(t, r.HeavyHistoryPath, "light", 5, 1, 1)
	lightStarted, heavyStarted := filepath.Join(t.TempDir(), "light-started"), filepath.Join(t.TempDir(), "heavy-started")
	gateWaiting, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	var calls int
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		calls++
		if calls == 1 {
			close(gateWaiting)
			<-release
		}
		if err := os.WriteFile(held, nil, 0o600); err != nil {
			return loadgate.Admission{}, nil, err
		}
		return loadgate.Admission{}, func() error { return os.Remove(held) }, nil
	}
	cfg.Tasks = map[string]*config.Task{
		"light": splitHoldTask(false, config.Step{Argv: []string{"sh", "-c", "touch '" + lightStarted + "'"}}),
		"host":  splitHoldTask(true, config.Step{Argv: []string{"true"}}),
		"heavy": splitHoldTask(false, config.Step{Argv: []string{"sh", "-c", "touch '" + heavyStarted + "'"}}),
	}
	done := make(chan error, 1)
	go func() { done <- r.Gate(t.Context()) }()
	defer releaseOnce.Do(func() { close(release) })
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(lightStarted); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("gate ended before local light step started: %v\n%s", err, log.String())
		case <-deadline:
			t.Fatalf("local light step did not start promptly\n%s", log.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	select {
	case <-gateWaiting:
	case <-time.After(5 * time.Second):
		t.Fatalf("heavy local step did not request admission\n%s", log.String())
	}
	if _, err := os.Stat(heavyStarted); !os.IsNotExist(err) {
		t.Fatalf("heavy local step started while admission was unavailable: %v", err)
	}
	releaseOnce.Do(func() { close(release) })
	if err := <-done; err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if _, err := os.Stat(heavyStarted); err != nil {
		t.Fatalf("heavy local step did not start after admission: %v\n%s", err, log.String())
	}
	if !strings.Contains(log.String(), "light by its history") {
		t.Fatalf("history reason missing from gate output\nlog: %s\nout: %s", log.String(), out.String())
	}
	if rec, ok := r.Stats.LastTask("light"); !ok || rec.Here != "the task has remote: false" {
		t.Fatalf("light task stats here = %q, %v; want why it is not on the host", rec.Here, ok)
	}
	if sent := p.sent(t); !strings.Contains(sent, "true") {
		t.Fatalf("split gate did not send its middle step to the host: %q", sent)
	}
}

func TestSplitGateCachedRunsDoNotMakeLight(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, log bytes.Buffer
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)}, GoVet: config.GoVet{Enabled: new(false)},
		Gate: []config.Step{{Task: "cached"}, {Task: "host"}},
		Tasks: map[string]*config.Task{
			"cached": {Heavy: true, Remote: new(false), Cache: &config.TaskCache{}, Run: []config.Step{{Argv: []string{"true"}}}},
			"host":   splitHoldTask(true, config.Step{Argv: []string{"true"}}),
		},
	}
	r, p, admissions, _ := splitHoldRunner(t, cfg, &out, &log)
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	r.HeavyHistoryPath, r.HeavyHistoryKeyPrefix, r.LightLimit = path, "projectA", 10*time.Second
	seedSplitHistory(t, path, "cached", 5, 12, 12)
	if err := r.Run(t.Context(), "cached", nil); err != nil {
		t.Fatalf("uncached task run: %v\n%s", err, log.String())
	}
	r.done = make(map[string]bool)
	rowsAfterWork, err := stats.LoadHeavyHistory(path, "task", "projectA\x00cached", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Run(t.Context(), "cached", nil); err != nil {
		t.Fatalf("cached task run: %v\n%s", err, log.String())
	}
	rowsAfterCache, err := stats.LoadHeavyHistory(path, "task", "projectA\x00cached", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(rowsAfterCache) != len(rowsAfterWork) || !strings.Contains(log.String(), "skipped (cache") {
		t.Fatalf("second real task run did not hit cache without adding history: rows %d -> %d\n%s", len(rowsAfterWork), len(rowsAfterCache), log.String())
	}
	r.NoCache = true // Exercise the split admission path after the cache-hit history was recorded.
	r.done = make(map[string]bool)
	if err := r.Gate(t.Context()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if *admissions != 2 {
		t.Fatalf("cached history skipped admission: admissions = %d, want 2 (first run and the gate)\n%s", *admissions, log.String())
	}
	if strings.Contains(log.String(), "cached: light by its history") {
		t.Fatalf("cached samples made the local step light\n%s", log.String())
	}
	if sent := p.sent(t); !strings.Contains(sent, "true") {
		t.Fatalf("split gate did not send host step: %q", sent)
	}
}

func TestSplitGateFewRunsWait(t *testing.T) {
	r := splitHistoryRunner(t, 4, 1, 1)
	light := r.splitStepLightByHistory("local")
	if light {
		t.Fatal("fewer than five local runs skipped admission")
	}
}

func TestSplitGateLightStepUnderAdmission(t *testing.T) {
	r := splitHistoryRunner(t, 5, 1, 1)
	released := false
	r.splitLeave = func() error { released = true; return nil }
	oldConfigureHeavy, oldHalfMode := configureHeavy, halfMode
	defer func() { configureHeavy, halfMode = oldConfigureHeavy, oldHalfMode }()
	configured := 0
	asked := false
	configureHeavy = func(_ context.Context, _ int, _ string, req iosched.Request) (iosched.Placement, error) {
		configured++
		asked = req.Value == "6G"
		return iosched.Placement{}, nil
	}
	halfMode = func() (int64, int, time.Time, error) { return 0, 0, time.Time{}, nil }
	if err := r.enterSplit(t.Context(), "local", "6G", "", false); err != nil {
		t.Fatal(err)
	}
	if configured != 1 || !asked || released || r.splitLeave == nil {
		t.Fatalf("light step under a held admission: configured=%d with its memory_max=%v released=%v splitLeave=%v, want its ceiling raised and the admission kept", configured, asked, released, r.splitLeave != nil)
	}
}

func TestSplitGateHostStepsAreNotLocalHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, log bytes.Buffer
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)}, GoVet: config.GoVet{Enabled: new(false)},
		Gate: []config.Step{{Task: "host"}, {Task: "here"}},
		Tasks: map[string]*config.Task{
			"host": splitHoldTask(true, config.Step{Argv: []string{"true"}}),
			"here": splitHoldTask(false, config.Step{Argv: []string{"true"}}),
		},
	}
	r, p, _, _ := splitHoldRunner(t, cfg, &out, &log)
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	r.Stats = stats.NewRecorder(io.Discard)
	r.HeavyHistoryPath, r.HeavyHistoryKeyPrefix, r.LightLimit = path, "projectA", 10*time.Second
	if err := r.Gate(t.Context()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if sent := p.sent(t); !strings.Contains(sent, "true") {
		t.Fatalf("split gate did not send its host step: %q", sent)
	}
	repo := r.project()
	if r.Repo != nil {
		repo = r.Repo.CommonDir
	}
	for task, host := range map[string]bool{"host": true, "here": false} {
		rows, err := stats.LoadHeavyHistory(path, "task", repo+"\x00"+task, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Host != host {
			t.Fatalf("history of %s = %+v, want one run with host %v", task, rows, host)
		}
	}
}

func TestSplitGateNarrowRunsDoNotMakeLight(t *testing.T) {
	r := splitHistoryRunner(t, 0, 0, 0)
	for i := range 5 {
		if err := stats.AppendHeavySample(r.HeavyHistoryPath, "task", "projectA\x00local", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 1, CPUS: 1, Args: stats.RunArgs,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if r.splitStepLightByHistory("local") {
		t.Fatal("runs with arguments made a run without them light")
	}
	r.frames[0].args = stats.RunArgs
	if !r.splitStepLightByHistory("local") {
		t.Fatal("runs with arguments did not make a run with them light")
	}
}

func TestTaskHistoryRecordsArguments(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{
		Root: t.TempDir(), Stats: stats.NewRecorder(io.Discard), Stdout: io.Discard, Stderr: io.Discard,
		Config: &config.Config{Tasks: map[string]*config.Task{"narrow": {Run: []config.Step{{Argv: []string{"true", config.ArgsPlaceholder}}}}}},
	}
	for _, args := range [][]string{nil, {"x"}} {
		r.done = make(map[string]bool)
		if err := r.Run(t.Context(), "narrow", args); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := stats.LoadHeavyHistory(path, "task", r.project()+"\x00narrow", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Args != stats.RunPlain || rows[1].Args != stats.RunArgs {
		t.Fatalf("history = %+v, want a run without arguments, then one with them", rows)
	}
}

func TestSplitGateLightHistoryUsesGraftCommandBinding(t *testing.T) {
	r := splitHistoryRunner(t, 5, 1, 1)
	r.Config.Tasks["local"].Run = []config.Step{{Argv: []string{"./cmd/graftool"}}}
	light := r.splitStepLightByHistory("local")
	if !light {
		t.Fatal("a harmless path containing graft was treated as a graft command")
	}
	r.Config.Tasks["local"].Run = []config.Step{{Argv: []string{"graft", "test"}}}
	light = r.splitStepLightByHistory("local")
	if light {
		t.Fatal("a step that runs graft was treated as light")
	}
	r.Config.Tasks["local"].Run = []config.Step{{Shell: "ssh hostA true; graft test"}}
	if r.splitStepLightByHistory("local") {
		t.Fatal("a step that runs graft after another machine-bound command was treated as light")
	}
}

func TestSplitGateOldSamplesDoNotMakeLight(t *testing.T) {
	r := splitHistoryRunner(t, 0, 0, 0)
	for i := range 5 {
		if err := stats.AppendHeavySample(r.HeavyHistoryPath, "task", "projectA\x00local", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 1, CPUS: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range []string{stats.RunPlain, stats.RunArgs} {
		r.frames[0].args = args
		if r.splitStepLightByHistory("local") {
			t.Fatalf("samples that do not tell their arguments made a run with arguments %q light", args)
		}
	}
}

func TestAwaitingTaskWithHostStepsIsNotLocalHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{
		Stats: stats.NewRecorder(io.Discard), LightLimit: 10 * time.Second, noRepoName: true,
		Config: &config.Config{Tasks: map[string]*config.Task{"remote": {Awaits: "hostA"}}},
	}
	for _, cpu := range []time.Duration{time.Second, 20 * time.Second} {
		r.write(stats.Record{Kind: stats.KindTask, Task: "remote", Repo: "projectA", PCSteps: 1}, stats.Usage{Wall: time.Second, User: cpu}, "remote")
	}
	rows, err := stats.LoadHeavyHistory(path, "task", "projectA\x00remote", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || !rows[0].Host || rows[1].Host {
		t.Fatalf("history = %+v, want the light run with a host step as one on the host, the one over the limit here as local", rows)
	}
}

func TestSplitGateUnmarkedLightTaskSkipsAdmission(t *testing.T) {
	r := splitHistoryRunner(t, 5, 1, 1)
	r.Config.Tasks["local"].Heavy = false
	if !r.splitStepLightByHistory("local") {
		t.Fatal("a light task waits for want of the heavy mark")
	}
	r = splitHistoryRunner(t, 5, 12, 12)
	r.Config.Tasks["local"].Heavy = false
	if r.splitStepLightByHistory("local") {
		t.Fatal("an unmarked task with heavy runs skipped admission")
	}
}

func TestSplitGateLightStepKeepsPlacementReason(t *testing.T) {
	r := splitHistoryRunner(t, 5, 1, 1)
	r.frames[0].stepHere = "cheaper here"
	if !r.splitStepLightByHistory("local") {
		t.Fatal("not light")
	}
	if got := r.frames[0].stepHere; got != "cheaper here" {
		t.Fatalf("placement reason replaced by %q", got)
	}
}

func TestSplitGateUnreadableHistoryQueues(t *testing.T) {
	r := splitHistoryRunner(t, 5, 1, 1)
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.HeavyHistoryPath = filepath.Join(parent, "stats.json")
	if r.splitStepLightByHistory("local") {
		t.Fatal("a step skipped admission on a history that cannot be read")
	}
	if log := r.Stderr.(*bytes.Buffer).String(); !strings.Contains(log, "task history unavailable for local") {
		t.Fatalf("history read error was not reported: %q", log)
	}
}
