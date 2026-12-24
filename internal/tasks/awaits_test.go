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
	"github.com/aiseeq/graft/v2/internal/testutil"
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
// limit or two of the last five were. The refusal says how many runs under
// the limit end it, and they do.
func TestAwaitsIsJudgedByCPUHere(t *testing.T) {
	outsideHeavyWork(t)
	last, two := "its last run", "2 or more of its last 5 runs"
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
		"five over":                      {cpuRuns(11, 11, 11, 11, 11), 4, last, "11.0"},
		"five over, one under":           {cpuRuns(11, 11, 11, 11, 11, 2), 3, two, "2.0"},
		"five over, three under":         {cpuRuns(11, 11, 11, 11, 11, 2, 2, 2), 1, two, "2.0"},
		"five over, four under":          {cpuRuns(11, 11, 11, 11, 11, 2, 2, 2, 2), 0, "", ""},
		"one over, then under":           {cpuRuns(2, 2, 11, 2), 0, "", ""},
		"each over ended before a light": {cpuRuns(11, 2, 11, 2), 2, two, "2.0"},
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
			want := fmt.Sprintf("refused: suite awaits host-b, but %s took more than 10s of CPU on this machine (the last %ss, nested tasks included; user config limits.light); run it as graft suite --heavy: the refusal ends after %d such run(s) that pass under the limit; work that belongs here needs heavy: true in place of awaits", tc.why, tc.cpu, tc.clean)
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

// The number of runs the refusal names is the least that ends it, for every
// history of up to nine runs.
func TestAwaitsCleanIsTheLeastThatEndsTheRefusal(t *testing.T) {
	refused := func(over []bool) bool {
		recent := 0
		for _, o := range over[max(0, len(over)-5):] {
			if o {
				recent++
			}
		}
		return recent >= 2 || len(over) > 0 && over[len(over)-1]
	}
	longest := 0
	for n := range 10 {
		for bits := range 1 << n {
			over := make([]bool, n)
			for i := range over {
				over[i] = bits>>i&1 == 1
			}
			want := 0
			for after := slices.Clone(over); refused(after); after = append(after, false) {
				want++
			}
			if got := awaitsClean(over); got != want {
				t.Fatalf("%v: %d runs end the refusal, want %d", over, got, want)
			}
			longest = max(longest, want)
		}
	}
	if longest != 4 {
		t.Fatalf("the longest way out is %d runs, want the 4 the README names", longest)
	}
}

// A run of an awaiting task that was interrupted or failed counts only when it
// took more CPU here than the limit: it is never a light one. Runs of other
// tasks are recorded as they were.
func TestAwaitsUnfinishedRunsCountOnlyOverTheLimit(t *testing.T) {
	burn := testutil.BurnCPU(300*time.Millisecond) + "; " // LightLimit is 100ms
	const block = `: > ready; sleep 60`
	for name, tc := range map[string]struct {
		field, script string
		rows          int
	}{
		"interrupted, over":        {"    awaits: host-b\n", burn + block, 1},
		"interrupted, under":       {"    awaits: host-b\n", block, 0},
		"interrupted, over, plain": {"", burn + block, 0},
		"failed, over":             {"    awaits: host-b\n", burn + "exit 3", 1},
		"failed, under":            {"    awaits: host-b\n", "exit 3", 0},
		"failed, under, plain":     {"", "exit 3", 1},
		"passed, under":            {"    awaits: host-b\n", "true", 1},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, out := awaitsRunner(t, "  suite:\n"+tc.field+"    run: [[true]]\n")
			r.Config.Tasks["suite"].Run = []config.Step{{Shell: tc.script, Source: "step"}}
			r.LightLimit = 100 * time.Millisecond
			r.Repo, r.Stats = &gitx.Repo{Root: r.Root, CommonDir: "repo"}, stats.NewRecorder(io.Discard)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if strings.Contains(tc.script, block) {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(filepath.Join(r.Root, "ready")); err == nil {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			if err := r.Run(ctx, "suite", nil); (err == nil) != (tc.script == "true") {
				t.Fatalf("run: %v\n%s", err, out)
			}
			path, err := stats.Path()
			if err != nil {
				t.Fatal(err)
			}
			rows, err := stats.LoadHeavyHistory(path, "task", "repo\x00suite", time.Now())
			if err != nil || len(rows) != tc.rows {
				t.Fatalf("history = %+v, %v, want %d runs", rows, err, tc.rows)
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
	burn := testutil.BurnCPU(300 * time.Millisecond) // the history must show 100ms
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
// step that starts one here is refused wherever it stands in the step, unless
// the task queues whole. One that ssh starts on the other machine is not here.
// A task without awaits starts as it did.
func TestAwaitsRefusesContainersHere(t *testing.T) {
	for step, refused := range map[string]bool{
		"docker run img":                                           true,
		"{sh: 'cd x && podman run img'}":                           true,
		"sh up.sh":                                                 true,
		"{sh: 'ssh host-b make; docker run img'}":                  true,
		"{sh: 'docker run img; ssh host-b make'}":                  true,
		"{sh: 'ssh host-b docker pull img; docker run img'}":       true,
		"{sh: 'rsync -a . host-b:x && sudo docker run img'}":       true,
		"{sh: 'go build ./... > log && docker run img'}":           true,
		"{sh: \"ssh host-b make\\ndocker run img\"}":               true,
		"{sh: 'ssh host-b make && docker run img'}":                true,
		"{sh: 'ssh host-b make | docker run img'}":                 true,
		"{sh: 'ssh host-b make; bash -c \"docker run img\"'}":      true,
		"{sh: 'ssh host-b make $(docker ps -q)'}":                  true,
		"sh ssh-first.sh":                                          true,
		"sh docker-first.sh":                                       true,
		"{sh: 'ssh host-b make; sh up.sh'}":                        true,
		"make up":                                                  true,
		"python3 lists.py":                                         true,
		"python3 here.py":                                          true,
		"python3 separated.py":                                     true,
		"python3 operator.py":                                      true,
		"[python3, -c, 'import os; os.system(\"docker ps\")']":     true,
		"{sh: 'ssh host-b make; docker run \"unclosed'}":           true,
		"ssh host-b docker run img":                                false,
		"{sh: 'ssh host-b \"cd x && docker run img\"'}":            false,
		"{sh: \"ssh host-b 'bash -s' < up.sh\"}":                   false,
		"{sh: 'sudo ssh host-b docker run img; echo done'}":        false,
		"{sh: 'echo no docker here; ssh host-b make'}":             false,
		"{sh: 'ssh host-b make; bash -c \"echo no docker here\"'}": false,
		"{sh: 'ssh host-b make; sh $UNKNOWN.sh'}":                  false,
		"{sh: 'ssh host-b make; sh locked.sh'}":                    false,
		"{sh: 'go build ./... > log && ssh host-b make'}":          false,
		"{sh: 'go build ./... && ssh host-b make'}":                false,
		"sh remote.sh":                                             false,
		"python3 remote.py":                                        false,
		"go vet ./...":                                             false,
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
			for file, text := range map[string]string{
				"up.sh":           "docker compose up\n",
				"ssh-first.sh":    "# runs the suite\nssh host-b make\nif true; then\n  docker run img\nfi\n",
				"docker-first.sh": "docker run img\nssh host-b make\n",
				"remote.sh":       "ssh host-b docker run img\nssh host-b <<'EOF'\ndocker ps\nEOF\n",
				"Makefile":        "up:\n\tssh host-b make\n\tdocker run img\n",
				"here.py":         "import subprocess\nsubprocess.run(['ssh', 'host-b', 'make'])\nsubprocess.run(['docker', 'run', 'img'])\n",
				"lists.py":        "build = ['ssh', 'host-b', 'make']\nrun = ['docker', 'run', 'img']\n",
				"separated.py":    "build = \"ssh host-b make\"\nrun = \"docker run img\"\n",
				"operator.py":     "script = \"ssh host-b make && docker run img\"\n",
				"remote.py":       "import subprocess\nsubprocess.run([\n    'ssh', 'host-b',\n    'docker', 'run', 'img',\n])  # no docker here\n",
			} {
				if err := os.WriteFile(filepath.Join(r.Root, "sub", file), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(r.Root, "sub", "locked.sh"), nil, 0o000); err != nil {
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

// The arguments of a task stand in the step that is read.
func TestContainerHereReadsTheArguments(t *testing.T) {
	r, _, _ := awaitsRunner(t, "  suite:\n    awaits: host-b\n    run: [[true]]\n")
	for _, step := range []config.Step{{Shell: "sudo {args}"}, {Argv: []string{"sudo", "{args}"}}} {
		for command, here := range map[string]bool{"docker": true, "make": false} {
			why, err := r.containerHere(step, r.Root, []string{command, "x"})
			if err != nil || strings.Contains(why, "containers run on this machine") != here {
				t.Errorf("%+v %s: %q, %v", step, command, why, err)
			}
		}
	}
	if why, err := r.containerHere(config.Step{Shell: "x{args}"}, r.Root, nil); err == nil {
		t.Errorf("arguments the step cannot take: %q, no error", why)
	}
}
