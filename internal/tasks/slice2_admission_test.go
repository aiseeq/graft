package tasks

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestHeavyRefusalBypassedUsesLocalAndInheritedState(t *testing.T) {
	for _, name := range []string{AdmittedEnv, ExecHeavyEnv, "GRAFT_DEPLOY_ACTIVE", GateBaseEnv, HeavyOriginEnv} {
		t.Run(name, func(t *testing.T) {
			for _, env := range []string{AdmittedEnv, ExecHeavyEnv, "GRAFT_DEPLOY_ACTIVE", GateBaseEnv, HeavyRefusalEnv} {
				t.Setenv(env, "")
			}
			value := "1"
			if name == HeavyOriginEnv {
				value = "host"
			}
			t.Setenv(name, value)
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
		_ = r.applyTaskHistoryAdmission("job", &config.Task{Heavy: true}, 1, 1, 0, 5, tc.own, tc.cpu, 5)
		if got := r.LightByHistory["job"]; got != tc.light {
			t.Errorf("history own %.3fs cpu %.3fs light=%v, want %v", tc.own, tc.cpu, got, tc.light)
		}
	}
	r := &Runner{LightLimit: limit, Stderr: &strings.Builder{}}
	threshold := .8 * limit.Seconds()
	_ = r.applyTaskHistoryAdmission("boundary", &config.Task{Heavy: true}, 1, 1, 0, 5, threshold, threshold, 5)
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
			err := r.applyTaskHistoryAdmission("job", tc.task, tc.own, tc.cpu, tc.recent, tc.count, localOwn, localCPU, localCount)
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
	r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", LightLimit: 10 * time.Second, Stderr: &strings.Builder{}}
	heavy, err := (&heavyGraphWalker{runner: r, ctx: context.Background()}).heavyByMarkOrHistory("lightdep", &config.Task{Heavy: true})
	if err != nil || heavy {
		t.Fatalf("marked light task considered heavy: heavy=%v err=%v", heavy, err)
	}
	// The walk's verdict is the one the dependency then runs by: without the
	// queue.
	if !r.LightByHistory["lightdep"] || !strings.Contains(r.Stderr.(*strings.Builder).String(), "lightdep: light by its history") {
		t.Fatalf("marked light dependency not recorded as light: %v\n%s", r.LightByHistory, r.Stderr)
	}
}

// Toward light only this machine's runs count: five quick runs on the
// remote_heavy host leave a marked task heavy, in the walk and at its own
// admission alike.
func TestMarkedTaskLightHistoryCountsOnlyLocalRuns(t *testing.T) {
	outsideHeavyWork(t)
	path := t.TempDir() + "/stats.jsonl"
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "task", "repo\x00hostdep", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 1, Host: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", LightLimit: 10 * time.Second, Stderr: &strings.Builder{}}
	heavy, err := (&heavyGraphWalker{runner: r, ctx: context.Background()}).heavyByMarkOrHistory("hostdep", &config.Task{Heavy: true})
	if err != nil || !heavy {
		t.Fatalf("marked task light only on the host: heavy=%v err=%v, want heavy", heavy, err)
	}
	if err := r.admitTaskByHistory("hostdep", &config.Task{Heavy: true}); err != nil {
		t.Fatal(err)
	}
	if r.LightByHistory["hostdep"] {
		t.Fatal("host runs made a marked task light")
	}
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "task", "repo\x00hostdep", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Second), OwnS: 1, CPUS: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.admitTaskByHistory("hostdep", &config.Task{Heavy: true}); err != nil || !r.LightByHistory["hostdep"] {
		t.Fatalf("five quick local runs left the marked task heavy: %v", err)
	}
}

// outsideHeavyWork clears what the heavy work running the tests passes down,
// so that refusals apply.
func outsideHeavyWork(t *testing.T) {
	t.Helper()
	for _, name := range []string{AdmittedEnv, ExecHeavyEnv, deploystate.Env, GateBaseEnv, HeavyRefusalEnv, HeavyOriginEnv} {
		t.Setenv(name, "")
	}
}

// heavyGraphRunner is a Runner on a fresh git tree with the given tasks, its
// task cache in a directory of its own, outside any heavy work the test run
// itself is in.
func heavyGraphRunner(t *testing.T, tasksYAML string) *Runner {
	t.Helper()
	outsideHeavyWork(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("projectA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte("schema: 1\nversion: {mode: none}\ntasks:\n" + tasksYAML))
	if err != nil {
		t.Fatal(err)
	}
	return &Runner{Root: root, Config: cfg, GraftVersion: "test", Stderr: &strings.Builder{}}
}

func TestLightCommandRefusalSkipsOnTopCacheHit(t *testing.T) {
	r := heavyGraphRunner(t, "  lint:\n    deps: [unit]\n    cache: tree\n    run: [[true]]\n"+
		"  unit:\n    heavy: true\n    run: [[true]]\n")
	ctx := context.Background()
	if err := r.refuseHeavyGraph(ctx, "lint", nil, r.Config.Tasks["lint"]); err == nil {
		t.Fatal("light lint with an uncached heavy dependency was not refused on a cache miss")
	}
	key, _, err := r.cacheKey(ctx, "lint", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.keep(ctx, key, "lint", nil, stats.Usage{})
	if err := r.refuseHeavyGraph(ctx, "lint", nil, r.Config.Tasks["lint"]); err != nil {
		t.Fatalf("cache hit of the light command itself still refused: %v", err)
	}
}

func TestLightCommandRefusalOffInsideHeavyWork(t *testing.T) {
	r := heavyGraphRunner(t, "  lint:\n    deps: [unit]\n    run: [[true]]\n  unit:\n    heavy: true\n    run: [[true]]\n")
	r.heavy = 1
	if err := r.refuseHeavyGraph(context.Background(), "lint", nil, r.Config.Tasks["lint"]); err != nil {
		t.Fatalf("refused inside admitted heavy work: %v", err)
	}
}

func TestLightCommandRefusalListsMissesInRunOrder(t *testing.T) {
	cached := "    heavy: true\n    cache: tree\n    run: [[true]]\n"
	r := heavyGraphRunner(t, "  lint:\n    deps: [zeta, alpha]\n    run: [{task: mid}]\n"+
		"  zeta:\n    deps: [inner]\n"+cached+"  inner:\n"+cached+"  alpha:\n"+cached+"  mid:\n"+cached)
	err := r.refuseHeavyGraph(context.Background(), "lint", nil, r.Config.Tasks["lint"])
	want := "refused: lint is light; its dep inner is heavy and has no pass on this tree. Run it explicitly, then lint again:\n" +
		"  graft inner\n  graft zeta\n  graft alpha\n  graft mid\nor run all of it as heavy: graft lint --heavy"
	if err == nil || err.Error() != want {
		t.Fatalf("refusal = %v\nwant:\n%s", err, want)
	}
}

// A cache.commands command that fails and install steps keep no pass: only
// the whole command as heavy helps, and the failed check of the light
// command's own cache is said.
func TestLightCommandRefusalUnskippableCacheCommandAndInstall(t *testing.T) {
	r := heavyGraphRunner(t, "  lint:\n    deps: [probe]\n    run: [[true]]\n"+
		"  probe:\n    heavy: true\n    cache: {commands: [[false]]}\n    run: [[true]]\n"+
		"  top:\n    deps: [unit]\n    cache: {commands: [[false]]}\n    run: [[true]]\n"+
		"  unit:\n    heavy: true\n    cache: tree\n    run: [[true]]\n"+
		"  deliver:\n    deps: [installer]\n    run: [[true]]\n"+
		"  installer:\n    heavy: true\n    cache: tree\n    run: [{install: bin/tool}]\n")
	ctx := context.Background()
	for parent, dep := range map[string]string{"lint": "probe", "deliver": "installer"} {
		err := r.refuseHeavyGraph(ctx, parent, nil, r.Config.Tasks[parent])
		want := "refused: " + parent + " is light; its heavy dependency " + dep + " cannot be skipped. Run all of it as heavy: graft " + parent + " --heavy"
		if err == nil || err.Error() != want {
			t.Errorf("refusal = %v, want %q", err, want)
		}
	}
	if err := r.refuseHeavyGraph(ctx, "top", nil, r.Config.Tasks["top"]); err == nil {
		t.Fatal("top with a failing cache command and a heavy dependency was not refused")
	}
	if !strings.Contains(r.Stderr.(*strings.Builder).String(), "graft: cache check unavailable for top: cache.commands") {
		t.Fatalf("failed top cache check not said:\n%s", r.Stderr)
	}
}

func TestHeavyStartLineNamesMedianThenP90(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	for i := range 10 {
		if err := stats.AppendHeavySample(path, "task", "repo\x00job", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(10-i) * time.Minute), OwnS: float64(i + 1), CPUS: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", Stderr: &strings.Builder{}}
	line, err := r.heavyStartLine("job")
	if want := "graft: job: heavy, ~5s by median (p90 9s) without waits"; err != nil || line != want {
		t.Fatalf("start line = %q, %v; want %q", line, err, want)
	}
}

func TestHeavyAdmissionWarningsHistoryReadFailureWithoutFailingRun(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	if err := os.MkdirAll(stats.HeavyHistoryPath(path, "task", "repo\x00task"), 0o700); err != nil {
		t.Fatal(err)
	}
	outsideHeavyWork(t)
	r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", LightLimit: 10 * time.Second, Stderr: &strings.Builder{}}
	err := r.admitTaskByHistory("task", &config.Task{})
	if err != nil {
		t.Fatalf("history read failure stopped task: %v", err)
	}
}

func TestMarkedTaskLightHistoryIncludesRecentRemoteRuns(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	key := "repo\x00lightdep"
	for i := range 8 {
		sample := stats.HeavySample{Time: time.Now().Add(-time.Duration(8-i) * time.Minute), OwnS: 1, CPUS: 1}
		if i >= 5 {
			sample.OwnS, sample.CPUS, sample.Host = 12, 0, true
		}
		if err := stats.AppendHeavySample(path, "task", key, sample); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", LightLimit: 10 * time.Second}
	heavy, err := (&heavyGraphWalker{runner: r, ctx: context.Background()}).heavyByMarkOrHistory("lightdep", &config.Task{Heavy: true})
	if err != nil || !heavy {
		t.Fatalf("marked task with three recent remote runs: heavy=%v err=%v, want heavy", heavy, err)
	}
}

func TestHeavyDependencyWithoutCacheIsUnskippable(t *testing.T) {
	path := t.TempDir() + "/stats.jsonl"
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "task", "repo\x00uncached", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 12, CPUS: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{
		Config:                &config.Config{Tasks: map[string]*config.Task{"uncached": {}}},
		HeavyHistoryPath:      path,
		HeavyHistoryKeyPrefix: "repo",
		LightLimit:            10 * time.Second,
		Stderr:                &strings.Builder{},
	}
	w := &heavyGraphWalker{runner: r, ctx: context.Background(), seen: map[string]bool{"check": true}}
	w.visit("uncached")
	if len(w.misses) != 1 || w.misses[0].name != "uncached" || !w.misses[0].unskippable {
		t.Fatalf("uncached heavy dependency misses = %+v, want one unskippable miss", w.misses)
	}
	err := formatHeavyGraphRefusal(r.Config, "check", w.misses)
	if err == nil || !strings.Contains(err.Error(), "graft check --heavy") {
		t.Fatalf("uncached dependency refusal = %v", err)
	}
}

func TestExplicitUnmarkedHeavyKeepsStepThreadEnvironmentInHalfMode(t *testing.T) {
	r := &Runner{ForceHeavyTask: "task", Config: &config.Config{Tasks: map[string]*config.Task{"task": {}}}, frames: []*frame{{task: "task"}}, heavy: 1, halfProcs: 4}
	env, err := r.heavyEnv(nil, nil, &config.Task{}, "8")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range env {
		if strings.HasPrefix(value, ThreadsEnv+"=") || strings.HasPrefix(value, "GOMAXPROCS=") {
			t.Fatalf("explicit unmarked task changed threads in half mode: %v", env)
		}
	}
}
