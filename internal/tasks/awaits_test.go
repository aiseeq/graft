package tasks

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

func hostSamples(n int, own float64) []stats.HeavySample {
	rows := samples(n, own, 0)
	for i := range rows {
		rows[i].Host = true
	}
	return rows
}

// A task that awaits another machine is refused by the CPU its runs took
// here, however long it waited; from its first run on, since a p90 of a few
// runs is their largest.
func TestAwaitsIsJudgedByCPUHere(t *testing.T) {
	outsideHeavyWork(t)
	for name, tc := range map[string]struct {
		rows []stats.HeavySample
		want string
	}{
		"no runs":                      {nil, ""},
		"twenty minutes, 2 s of CPU":   {samples(20, 1200, 2), ""},
		"one long run":                 {samples(1, 1200, 2), ""},
		"CPU at the limit":             {samples(5, 1200, 10), ""},
		"11 s of CPU":                  {samples(5, 1200, 11), "11s CPU by p90, 5 runs"},
		"one run of 11 s of CPU":       {samples(1, 1200, 11), "11s CPU by p90, 1 runs"},
		"3 of the latest 5":            {append(samples(40, 1200, 1), samples(3, 1200, 11)...), "3 of the latest 5 runs were over the light limit by CPU"},
		"2 of the latest 5":            {append(samples(40, 1200, 1), samples(2, 1200, 11)...), ""},
		"host runs do not dilute":      {append(samples(5, 1200, 11), hostSamples(60, 1200)...), "11s CPU by p90, 5 runs"},
		"long host runs are no reason": {hostSamples(20, 1200), ""},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "stats.jsonl")
			appendSamples(t, path, "suite", tc.rows)
			r := &Runner{HeavyHistoryPath: path, HeavyHistoryKeyPrefix: "repo", LightLimit: 10 * time.Second, Stderr: io.Discard}
			task := &config.Task{Awaits: "host-b"}
			err := r.admitTaskByHistory("suite", task)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			want := "refused: suite awaits host-b, but its work is heavy on this machine (" + tc.want + " here); run it as graft suite --heavy, and mark it heavy: true in place of awaits, or move that work off this machine"
			if err == nil || err.Error() != want {
				t.Fatalf("refusal = %v\nwant %s", err, want)
			}
			r.ForceHeavyTask = "suite"
			if err := r.admitTaskByHistory("suite", task); err != nil {
				t.Fatalf("--heavy refused: %v", err)
			}
		})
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

// Heavy tasks in the graph of an awaiting task queue for themselves, with
// what they run, and the awaiting task holds no place; one heavy by its
// history without a mark would pass the queue by, and is refused.
func TestAwaitsHeavyDepsQueueForThemselves(t *testing.T) {
	r, admitted, out := awaitsRunner(t, "  suite:\n    awaits: host-b\n    deps: [unit]\n    run: [[true], {task: pack}]\n"+
		"  unit:\n    heavy: true\n    deps: [slow]\n    run: [[true]]\n"+
		"  slow:\n    run: [[true]]\n"+
		"  pack:\n    heavy: true\n    run: [[true]]\n")
	// slow has no mark, and runs inside the admission of unit.
	appendSamples(t, r.HeavyHistoryPath, "slow", samples(5, 12, 12))
	r.Config.Tasks["suite"].Run[0] = config.Step{Shell: `echo "parent=[$GRAFT_LIGHT_PARENT] admitted=[$GRAFT_ADMITTED]"`, Source: "echo"}
	if err := r.Run(context.Background(), "suite", nil); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := fmt.Sprint(*admitted); got != "[unit pack]" {
		t.Fatalf("admitted %s, want unit and pack\n%s", got, out)
	}
	if !strings.Contains(out.String(), "parent=[] admitted=[]") {
		t.Fatalf("the step got a light parent or an admission:\n%s", out)
	}
	r.Config.Tasks["suite"].Deps = []string{"slow"}
	if err := r.Run(context.Background(), "suite", nil); err == nil || !strings.Contains(err.Error(), "its heavy dependency slow cannot be skipped") {
		t.Fatalf("unmarked heavy dep: %v", err)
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
func TestAwaitsRefusesContainersHere(t *testing.T) {
	for step, refused := range map[string]bool{
		"docker run img":                 true,
		"{sh: 'cd x && podman run img'}": true,
		"sh up.sh":                       true,
		"ssh host-b docker run img":      false,
		"go vet ./...":                   false,
	} {
		for _, heavy := range []bool{false, true} {
			r, admitted, _ := awaitsRunner(t, "  suite:\n    awaits: host-b\n    dir: sub\n    run: [[true], "+step+"]\n")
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
			if refused && !heavy {
				if err == nil || !strings.HasPrefix(err.Error(), "task suite awaits host-b, but ") || !strings.Contains(err.Error(), "containers run on this machine") {
					t.Errorf("%s: error = %v", step, err)
				}
			} else if err != nil || leave() != nil || (len(*admitted) == 1) != heavy {
				t.Errorf("%s, heavy %v: admitted %v, %v", step, heavy, *admitted, err)
			}
		}
	}
}

// graft verify prints the command that runs: no --heavy for a marked dep of
// an awaiting task, which queues for itself.
func TestAwaitsVerifyCommandHasNoHeavyFlag(t *testing.T) {
	for field, want := range map[string]string{"    awaits: host-b\n": "graft suite", "": "graft suite --heavy"} {
		r, _, _ := awaitsRunner(t, "  suite:\n"+field+"    deps: [unit]\n    run: [[true]]\n  unit:\n    heavy: true\n    run: [[true]]\n")
		if got := r.verifyCommand(context.Background(), "suite", false); got != want {
			t.Errorf("%q: %s, want %s", field, got, want)
		}
	}
}

// The heavy build of a service started below an awaiting task runs in this
// process, and queues as any heavy task there.
func TestAwaitsServiceBuildQueues(t *testing.T) {
	r, admitted, out := awaitsRunner(t, "  suite:\n    awaits: host-b\n    run: [[true]]\n  build:\n    heavy: true\n    run: [[true]]\n")
	r.frames = []*frame{{task: "suite"}}
	if err := r.Run(context.Background(), "build", nil); err != nil || fmt.Sprint(*admitted) != "[build]" {
		t.Fatalf("admitted %v, %v\n%s", *admitted, err, out)
	}
}
