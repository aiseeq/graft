package tasks

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func appendSamples(t *testing.T, path, task string, rows []stats.HeavySample) {
	t.Helper()
	for i, row := range rows {
		row.Time = time.Now().Add(-time.Duration(len(rows)-i) * time.Minute)
		if err := stats.AppendHeavySample(path, "task", "repo\x00"+task, row); err != nil {
			t.Fatal(err)
		}
	}
}

func samples(n int, own, cpu float64) []stats.HeavySample {
	rows := make([]stats.HeavySample, n)
	for i := range rows {
		rows[i] = stats.HeavySample{OwnS: own, CPUS: cpu}
	}
	return rows
}

// cpuRuns are runs of a task that awaits another machine, of 20 minutes each.
func cpuRuns(cpus ...float64) []stats.HeavySample {
	rows := make([]stats.HeavySample, len(cpus))
	for i, cpu := range cpus {
		rows[i] = stats.HeavySample{OwnS: 1200, CPUS: cpu, Awaits: true}
	}
	return rows
}

func onHost(rows []stats.HeavySample) []stats.HeavySample {
	for i := range rows {
		rows[i].Host = true
	}
	return rows
}

// A task that awaits another machine is refused by the CPU its runs took here
// since it awaits, however long it waited: while the last run was over the
// limit or three of the last five were. The refusal says how many runs under
// the limit end it, and they do.
func TestAwaitsIsJudgedByCPUHere(t *testing.T) {
	outsideHeavyWork(t)
	last, three := "its last run", "3 or more of its last 5 runs"
	for name, tc := range map[string]struct {
		rows  []stats.HeavySample
		clean int // runs under the limit that end the refusal
		why   string
		cpu   string // of the last run
	}{
		"no runs":                        {nil, 0, "", ""},
		"twenty minutes, 2 s of CPU":     {cpuRuns(2, 2, 2, 2, 2, 2), 0, "", ""},
		"CPU at the limit":               {cpuRuns(10, 10, 10, 10, 10), 0, "", ""},
		"11 s of CPU":                    {cpuRuns(11), 1, last, "11.0"},
		"then a run under the limit":     {cpuRuns(11, 2), 0, "", ""},
		"five over":                      {cpuRuns(11, 11, 11, 11, 11), 3, last, "11.0"},
		"five over, one under":           {cpuRuns(11, 11, 11, 11, 11, 2), 2, three, "2.0"},
		"five over, two under":           {cpuRuns(11, 11, 11, 11, 11, 2, 2), 1, three, "2.0"},
		"five over, three under":         {cpuRuns(11, 11, 11, 11, 11, 2, 2, 2), 0, "", ""},
		"by turns, over last":            {cpuRuns(11, 2, 11, 2, 11), 1, last, "11.0"},
		"by turns, under last":           {cpuRuns(2, 11, 2, 11, 2), 0, "", ""},
		"heavy before it awaited":        {samples(200, 1200, 300), 0, "", ""},
		"and a run under the limit":      {slices.Concat(samples(200, 1200, 300), cpuRuns(2)), 0, "", ""},
		"a run on the host does not end": {slices.Concat(cpuRuns(11), onHost(cpuRuns(0, 0, 0))), 1, last, "11.0"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "stats.jsonl")
			appendSamples(t, path, "suite", tc.rows)
			r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", LightLimit: 10 * time.Second, Stderr: io.Discard}
			task := &config.Task{Awaits: "host-b"}
			err := r.admitTaskByHistory("suite", task)
			if tc.clean == 0 {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			want := fmt.Sprintf("refused: suite awaits host-b, but %s took more than 10s of CPU on this machine (the last %ss, nested tasks included; user config limits.light); run it as graft suite --heavy: the refusal ends after %d such run(s) under the limit; work that belongs here needs heavy: true in place of awaits", tc.why, tc.cpu, tc.clean)
			if err == nil || err.Error() != want {
				t.Fatalf("refusal = %v\nwant %s", err, want)
			}
			r.ForceHeavyTask = "suite"
			if err := r.admitTaskByHistory("suite", task); err != nil {
				t.Fatalf("--heavy refused: %v", err)
			}
			r.ForceHeavyTask = ""
			for left := tc.clean; left > 0; left-- {
				if err := r.admitTaskByHistory("suite", task); err == nil {
					t.Fatalf("not refused with %d runs left", left)
				}
				row := cpuRuns(2)[0]
				row.Time = time.Now()
				if err := stats.AppendHeavySample(path, "task", "repo\x00suite", row); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.admitTaskByHistory("suite", task); err != nil {
				t.Fatalf("still refused: %v", err)
			}
		})
	}
}

// Runs record that the task awaits, with --heavy too, so that a run over the
// limit refuses the next one and a run under it with --heavy ends that.
func TestAwaitsRefusalEndsByAHeavyRun(t *testing.T) {
	r, admitted, out := awaitsRunner(t, "  suite:\n    awaits: host-b\n    run: [[true]]\n")
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	r.HeavyHistoryPath, r.LightLimit = path, 500*time.Millisecond
	r.Repo, r.Stats = &gitx.Repo{Root: r.Root, CommonDir: "repo"}, stats.NewRecorder(io.Discard)
	run := func(script string) error {
		delete(r.done, "suite") // as another graft process
		r.Config.Tasks["suite"].Run = []config.Step{{Shell: script, Source: "step"}}
		return r.Run(context.Background(), "suite", nil)
	}
	if err := run(`i=0; while [ $i -lt 600000 ]; do i=$((i+1)); done`); err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	if err := run("true"); err == nil || !strings.Contains(err.Error(), "the refusal ends after 1 such run(s)") {
		t.Fatalf("run after a heavy one: %v", err)
	}
	r.ForceHeavyTask = "suite"
	if err := run("true"); err != nil || len(*admitted) != 1 {
		t.Fatalf("--heavy: admitted %v, %v\n%s", *admitted, err, out)
	}
	r.ForceHeavyTask = ""
	if err := run("true"); err != nil || len(*admitted) != 1 {
		t.Fatalf("after a light run with --heavy: admitted %v, %v\n%s", *admitted, err, out)
	}
	if rows, err := stats.LoadHeavyHistory(path, "task", "repo\x00suite", time.Now()); err != nil || len(rows) != 3 {
		t.Fatalf("history = %+v, %v, want the three runs", rows, err)
	}
}

// The same history without the field refuses, as it always did.
func TestWithoutAwaitsOwnTimeStillRefuses(t *testing.T) {
	outsideHeavyWork(t)
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	appendSamples(t, path, "suite", samples(5, 1200, 2))
	r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", LightLimit: 10 * time.Second, Stderr: io.Discard}
	err := r.admitTaskByHistory("suite", &config.Task{})
	want := "refused: suite is heavy by its history (20m0s by p90 without waits, 5 runs) and has no heavy mark; run it as graft suite --heavy, and mark it heavy: true in .graft.yaml"
	if err == nil || err.Error() != want {
		t.Fatalf("refusal = %v\nwant %s", err, want)
	}
}

// awaitsRunner runs tasks of the config without this machine's queue and
// notes whom the queue admitted.
func awaitsRunner(t *testing.T, tasksYAML string) (r *Runner, admitted *[]string, out *bytes.Buffer) {
	t.Helper()
	r = heavyGraphRunner(t, tasksYAML)
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", loadgate.ProcEnv} {
		t.Setenv(name, t.TempDir())
	}
	for _, name := range []string{LightParentEnv, HeavyEnv, HeavyByEnv} {
		t.Setenv(name, "")
	}
	oldConfigure, oldHalf := configureHeavy, halfMode
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	halfMode = func() (int64, int, time.Time, error) { return 0, 0, time.Time{}, nil }
	t.Cleanup(func() { configureHeavy, halfMode = oldConfigure, oldHalf })
	out = &bytes.Buffer{}
	r = NewRunner(r.Root, r.Config, out, out)
	t.Cleanup(func() { _ = r.Close() })
	r.HeavyHistoryPath = filepath.Join(t.TempDir(), "stats.jsonl")
	r.HeavyHistoryKeyPrefix, r.LightLimit = "repo", 10*time.Second
	admitted = &[]string{}
	r.admitTask = func(_ context.Context, name string) (loadgate.Admission, func() error, error) {
		*admitted = append(*admitted, name)
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	return r, admitted, out
}

// A step of an awaiting task has no light parent, so that graft <heavy task>
// there queues for itself; a heavy dep is refused as under any light task.
func TestAwaitsStepsHaveNoLightParent(t *testing.T) {
	for field, want := range map[string]string{"    awaits: host-b\n": "parent=[]", "": "parent=[suite]"} {
		r, _, out := awaitsRunner(t, "  suite:\n"+field+"    run: [{sh: 'echo \"parent=[$GRAFT_LIGHT_PARENT]\"'}]\n  unit:\n    heavy: true\n    run: [[true]]\n")
		if err := r.Run(context.Background(), "suite", nil); err != nil || !strings.Contains(out.String(), want) {
			t.Fatalf("%q: want %s: %v\n%s", field, want, err, out)
		}
		r.Config.Tasks["suite"].Deps = []string{"unit"}
		if err := r.Run(context.Background(), "suite", nil); err == nil || !strings.Contains(err.Error(), "its heavy dependency unit cannot be skipped") {
			t.Fatalf("%q: heavy dep: %v", field, err)
		}
	}
}

// The CPU a run is judged by covers the children of its step: those it waits
// for, and those whose parent ended first while the step still ran.
func TestAwaitsCPUCoversTheProcessTree(t *testing.T) {
	const burn = `i=0; while [ $i -lt 400000 ]; do i=$((i+1)); done`
	for name, script := range map[string]string{
		"grandchild": `sh -c 'sh -c "$BURN"; true'; true`,
		"orphan":     `mkfifo done.fifo; sh -c '(sh -c "$BURN"; echo > done.fifo) &'; read x < done.fifo; sleep 0.1`,
	} {
		t.Run(name, func(t *testing.T) {
			r, _, out := awaitsRunner(t, "  suite:\n    awaits: host-b\n    run: [[true]]\n")
			t.Setenv("BURN", burn)
			r.Config.Tasks["suite"].Run = []config.Step{{Shell: script, Source: name}}
			r.Repo, r.Stats = &gitx.Repo{Root: r.Root, CommonDir: "repo"}, stats.NewRecorder(io.Discard)
			if err := r.Run(context.Background(), "suite", nil); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			path, err := stats.Path()
			if err != nil {
				t.Fatal(err)
			}
			rows, err := stats.LoadHeavyHistory(path, "task", "repo\x00suite", time.Now())
			if err != nil || len(rows) != 1 || rows[0].CPUS < .1 {
				t.Fatalf("history = %+v, %v: the loop's CPU is missing", rows, err)
			}
		})
	}
}

// Containers run outside the step's processes, where their CPU is not seen: a
// step graft knows to run them here is refused, unless the task queues whole.
// A task without awaits starts as it did.
func TestAwaitsRefusesContainersHere(t *testing.T) {
	for step, refused := range map[string]bool{
		"docker run img":                 true,
		"{sh: 'cd x && podman run img'}": true,
		"sh up.sh":                       true,
		"ssh host-b docker run img":      false,
		"go vet ./...":                   false,
	} {
		for _, mode := range []string{"awaits", "awaits --heavy", "plain"} {
			heavy, field := mode == "awaits --heavy", "    awaits: host-b\n"
			if mode == "plain" {
				field = ""
			}
			r, admitted, _ := awaitsRunner(t, "  suite:\n"+field+"    dir: sub\n    run: [[true], "+step+"]\n")
			if err := os.MkdirAll(filepath.Join(r.Root, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(r.Root, "sub", "up.sh"), []byte("docker compose up\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if heavy {
				r.ForceHeavyTask = "suite"
			}
			leave, err := r.placeTask(context.Background(), &frame{task: "suite"}, "suite", r.task("suite"), nil)
			if refused && mode == "awaits" {
				if err == nil || !strings.HasPrefix(err.Error(), "task suite awaits host-b, but ") || !strings.Contains(err.Error(), "containers run on this machine") {
					t.Errorf("%s: error = %v", step, err)
				}
			} else if err != nil || leave() != nil || (len(*admitted) == 1) != heavy {
				t.Errorf("%s, %s: admitted %v, %v", step, mode, *admitted, err)
			}
		}
	}
}
