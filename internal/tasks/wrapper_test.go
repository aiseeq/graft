package tasks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"go.yaml.in/yaml/v3"
)

// heldWrapper is a runner whose admission here comes on grant.
type heldWrapper struct {
	*Runner
	grant  chan struct{}
	stderr *bytes.Buffer
}

func newHeldWrapper(t *testing.T, tasks map[string]*config.Task) *heldWrapper {
	t.Helper()
	t.Setenv(AdmissionEnv, "")
	t.Setenv(HeavyRefusalEnv, "")
	w := &heldWrapper{grant: make(chan struct{}), stderr: &bytes.Buffer{}}
	w.Runner = newPCFirst(t).runner(&config.Config{Tasks: tasks}, w.stderr, w.stderr)
	w.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		select {
		case <-w.grant:
			return loadgate.Admission{}, func() error { return nil }, nil
		case <-ctx.Done():
			return loadgate.Admission{}, nil, ctx.Err()
		}
	}
	return w
}

// runFor gives up on a run that waits for an admission nobody grants.
func (w *heldWrapper) runFor(t *testing.T, name string) error {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	return w.Run(ctx, name, nil)
}

func touch(path string) []config.Step {
	return []config.Step{{Argv: []string{"touch", path}, Source: "touch"}}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// innerTook gives the task inner a history of runs of own seconds.
func (w *heldWrapper) innerTook(t *testing.T, own float64) {
	t.Helper()
	w.HeavyHistoryPath, w.HeavyHistoryKeyPrefix, w.LightLimit = filepath.Join(t.TempDir(), "history.jsonl"), "repo", 10*time.Second
	for _, row := range historySamples(own, own) {
		if err := stats.AppendHeavySample(w.HeavyHistoryPath, "task", "repo\x00inner", row); err != nil {
			t.Fatal(err)
		}
	}
}

// Only a wrapper that holds nothing while it waits, and whose first step may
// go to the host, begins before its admission.
func TestWrapperStartsEarlyOnlyWhenNothingIsHeld(t *testing.T) {
	first := []config.Step{{Task: "sent"}, {Argv: []string{"make"}}}
	for _, tc := range []struct {
		name  string
		task  config.Task
		with  func(*testing.T, *Runner, *frame)
		early bool
	}{
		{name: "task first", task: config.Task{Run: first}, early: true},
		{name: "graft first", task: config.Task{Run: []config.Step{{Argv: []string{"bin/graft", "gate"}}}}, early: true},
		{name: "deps first", task: config.Task{Deps: []string{"sent"}, Run: []config.Step{{Argv: []string{"make"}}}}, early: true},
		{name: "command first", task: config.Task{Run: []config.Step{{Argv: []string{"make"}}, {Task: "sent"}}}},
		{name: "nothing to run"},
		{name: "lock", task: config.Task{Run: first, Lock: &config.TaskLock{Name: "db"}}},
		{name: "test_db", task: config.Task{Run: first, TestDB: true}},
		{name: "confirm", task: config.Task{Run: first, Confirm: "sudo"}},
		{name: "rerun", task: config.Task{Run: first}, with: func(_ *testing.T, _ *Runner, f *frame) { f.rerun = &rerunRequest{} }},
		{name: "no host", task: config.Task{Run: first}, with: func(_ *testing.T, r *Runner, _ *frame) { r.remoteHeavy = nil }},
		{name: "local only", task: config.Task{Run: first}, with: func(_ *testing.T, r *Runner, _ *frame) { r.LocalOnly = true }},
		{name: "asked here", task: config.Task{Run: first}, with: func(t *testing.T, _ *Runner, _ *frame) { t.Setenv(HeavyEnv, "local") }},
		{name: "inside heavy", task: config.Task{Run: first}, with: func(_ *testing.T, r *Runner, _ *frame) { r.heavy = 1 }},
		{name: "inside admitted", task: config.Task{Run: first}, with: func(t *testing.T, _ *Runner, _ *frame) { t.Setenv(AdmittedEnv, "1") }},
		{name: "inside early", task: config.Task{Run: first}, with: func(_ *testing.T, r *Runner, _ *frame) { r.early = &earlyStart{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newHeldWrapper(t, nil)
			w.remoteHeavy = &config.RemoteHeavy{When: "always"}
			f := &frame{task: "outer"}
			if tc.with != nil {
				tc.with(t, w.Runner, f)
			}
			tc.task.Heavy = true
			if got := w.startsEarly(f, "outer", &tc.task); got != tc.early {
				t.Errorf("startsEarly = %t, want %t", got, tc.early)
			}
		})
	}
	t.Run("stack", func(t *testing.T) {
		w := newHeldWrapper(t, nil)
		w.remoteHeavy = &config.RemoteHeavy{When: "always"}
		w.Config.Verify = &config.Verify{Stack: config.Stack{Tasks: []string{"outer"}, Build: []string{"image"}}}
		for _, name := range []string{"outer", "image"} {
			if w.startsEarly(&frame{task: name}, name, &config.Task{Heavy: true, Run: first}) {
				t.Errorf("%s of a stack started early", name)
			}
		}
	})
}

func TestWrapperStepAdmitsItself(t *testing.T) {
	for line, want := range map[string]bool{
		"graft gate":                       true,
		"bin/graft gate":                   true,
		`"$PWD/bin/graft" pilot -- {args}`: true,
		"'/opt/a b/graft' gate":            true,
		"graft exec -- make":               false,
		"graft -C sub exec -- make":        false,
		"graft gate && make":               false,
		"graft gate; make":                 false,
		"graft gate | tee log":             false,
		"graft gate &":                     false,
		"! graft gate":                     false,
		"graft gate > log":                 false,
		"graft $(make) gate":               false,
		"graft \"`make`\"":                 false,
		"graft <(make)":                    false,
		"X=$(make) graft gate":             false,
		"make graft":                       false,
		"X=1 graft gate":                   false,
		"graft 'open":                      false,
		"$GRAFT gate":                      false,
		`graft"$X" gate`:                   false,
	} {
		if got := admitsItself(config.Step{Shell: line}); got != want {
			t.Errorf("%s: %t, want %t", line, got, want)
		}
	}
	for want, steps := range map[bool][]config.Step{
		true:  {{Task: "x"}, {Argv: []string{"graft"}}, {Argv: []string{"/opt/graft", "gate"}}},
		false: {{Argv: []string{"go", "run", ".", "gate"}}, {Argv: []string{"graft", "exec", "make"}}, {ServiceAction: "start"}, {Install: &config.InstallStep{}}},
	} {
		for _, step := range steps {
			if got := admitsItself(step); got != want {
				t.Errorf("%+v: %t, want %t", step, got, want)
			}
		}
	}
}

// What a light task on the way to a heavy one holds, it would hold for as long
// as the queue: the wrapper waits first. One that holds nothing over a task that
// needs this machine does not keep it.
func TestWrapperWaitsFirstWhenATaskBelowHoldsSomething(t *testing.T) {
	db := &config.TaskLock{Name: "db", Mode: "write"}
	run := func(names ...string) (steps []config.Step) {
		for _, name := range names {
			steps = append(steps, config.Step{Task: name})
		}
		return steps
	}
	command := config.Step{Argv: []string{"make"}}
	for _, tc := range []struct {
		name  string
		outer config.Task
		tasks map[string]*config.Task
		early bool
	}{
		{name: "nothing held", tasks: map[string]*config.Task{"mid": {Run: run("here")}}, early: true},
		{name: "lock", tasks: map[string]*config.Task{"mid": {Lock: db, Run: run("here")}}},
		{name: "test_db", tasks: map[string]*config.Task{"mid": {TestDB: true, Run: run("here")}}},
		{name: "confirm", tasks: map[string]*config.Task{"mid": {Confirm: "sudo", Run: run("here")}}},
		{name: "stack", tasks: map[string]*config.Task{"mid": {}, "stack": {Run: run("here")}}, outer: config.Task{Run: run("mid", "stack")}},
		{name: "stack build", tasks: map[string]*config.Task{"stack-build": {Run: run("here")}}, outer: config.Task{Run: run("stack-build")}},
		{name: "in deps", tasks: map[string]*config.Task{"mid": {Lock: db, Run: run("here")}}, outer: config.Task{Deps: []string{"mid"}}},
		{name: "in deps of a step", tasks: map[string]*config.Task{"mid": {Deps: []string{"low"}}, "low": {Lock: db, Run: run("here")}}},
		{name: "in a step of a step", tasks: map[string]*config.Task{"mid": {Run: run("low")}, "low": {Lock: db, Run: run("here")}}},
		{name: "deeper", tasks: map[string]*config.Task{"mid": {Lock: db, Run: run("low")}, "low": {Deps: []string{"here"}}}},
		{name: "through graft", tasks: map[string]*config.Task{"mid": {Lock: db, Run: []config.Step{{Argv: []string{"graft", "here"}}}}}},
		{name: "graft on its own line", tasks: map[string]*config.Task{"mid": {Lock: db, Run: run("here")}}, outer: config.Task{Run: []config.Step{{Argv: []string{"graft", "mid"}}}}},
		{name: "graft it cannot follow", tasks: map[string]*config.Task{"mid": {Lock: db, Run: []config.Step{{Shell: "bin/graft here | tee log"}}}}},
		{name: "deeper graft it cannot follow", tasks: map[string]*config.Task{"mid": {Lock: db, Run: run("low")}, "low": {Run: []config.Step{{Shell: "bin/graft here | tee log"}}}}},
		{name: "placed by what it runs", tasks: map[string]*config.Task{"mid": {Lock: db, Run: run("heavy")}, "heavy": {Heavy: true}}},
		{name: "sent with a step kept here", tasks: map[string]*config.Task{"mid": {Heavy: true, Remote: new(true), Lock: db, Run: run("here")}}},
		{name: "second step", tasks: map[string]*config.Task{"light": {}, "mid": {Lock: db, Run: run("here")}}, outer: config.Task{Run: run("light", "mid")}},
		{name: "cycle", tasks: map[string]*config.Task{"mid": {Lock: db, Run: run("low")}, "low": {Run: run("mid"), Deps: []string{"outer"}}, "outer": {Heavy: true, Run: run("mid")}}},

		{name: "nothing heavy below", tasks: map[string]*config.Task{"mid": {Lock: db, TestDB: true, Confirm: "sudo", Run: []config.Step{command, {Task: "light"}}}, "light": {}}, early: true},
		{name: "sent below", tasks: map[string]*config.Task{"mid": {Lock: db, Run: run("sent")}, "sent": {Heavy: true, Remote: new(true)}}, early: true},
		{name: "database of the host", tasks: map[string]*config.Task{"mid": {Heavy: true, Remote: new(true), TestDB: true, Run: run("here")}}, early: true},
		{name: "heavy in its deps", tasks: map[string]*config.Task{"mid": {Lock: db, Deps: []string{"here"}, Run: []config.Step{command}}}, early: true},
		{name: "heavy holder", tasks: map[string]*config.Task{"mid": {Heavy: true, Remote: new(false), Lock: db, Run: run("here")}}, early: true},
		{name: "heavy stack holder", tasks: map[string]*config.Task{"stack": {Heavy: true, Run: run("here")}}, outer: config.Task{Run: run("stack")}, early: true},
		{name: "after the admission", tasks: map[string]*config.Task{"light": {}, "mid": {Lock: db, Run: run("here")}}, outer: config.Task{Run: []config.Step{{Task: "light"}, command, {Task: "mid"}}}, early: true},
		{name: "cycle that holds nothing", tasks: map[string]*config.Task{"mid": {Run: run("low")}, "low": {Run: run("mid", "here")}}, early: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newHeldWrapper(t, tc.tasks)
			w.remoteHeavy = &config.RemoteHeavy{When: "always"}
			w.Config.Verify = &config.Verify{Stack: config.Stack{Tasks: []string{"stack"}, Build: []string{"stack-build"}}}
			w.Config.Tasks["here"] = &config.Task{Heavy: true, Remote: new(false)}
			outer := tc.outer
			if outer.Heavy = true; len(outer.Run)+len(outer.Deps) == 0 {
				outer.Run = run("mid")
			}
			if got := w.startsEarly(&frame{task: "outer"}, "outer", &outer); got != tc.early {
				t.Errorf("startsEarly = %t, want %t", got, tc.early)
			}
		})
	}
}

// An unmarked task under a waiting wrapper runs as it would alone; one its own
// runs prove heavy waits, whichever graft runs the wrapper.
func TestWrapperUnmarkedTaskWaitsByItsHistory(t *testing.T) {
	for _, nested := range []bool{false, true} {
		for name, own := range map[string]float64{"light": 1, "heavy": 20} {
			t.Run(name, func(t *testing.T) {
				mark := filepath.Join(t.TempDir(), "ran")
				w := newHeldWrapper(t, map[string]*config.Task{
					"outer": {Heavy: true, Remote: new(false), Run: []config.Step{{Task: "inner"}}},
					"inner": {Run: touch(mark)},
				})
				w.innerTook(t, own)
				run, grant := "outer", func() { close(w.grant) }
				if nested {
					path, forget, err := lock.ReserveNamed(t.TempDir(), "outer.*", []byte("waiting"))
					if err != nil {
						t.Fatal(err)
					}
					defer forget()
					t.Setenv(AdmissionEnv, path)
					run, grant = "inner", func() { writeTestFile(t, path, admissionGranted) }
				}
				done := make(chan error, 1)
				go func() { done <- w.runFor(t, run) }()
				if own < 10 {
					if err := <-done; err != nil {
						t.Fatalf("%v\n%s", err, w.stderr)
					}
				} else {
					select {
					case err := <-done:
						t.Fatalf("ended before the admission: %v\n%s", err, w.stderr)
					case <-time.After(300 * time.Millisecond):
					}
					if exists(mark) {
						t.Error("the step began before the admission")
					}
					grant()
					if err := <-done; err != nil {
						t.Fatalf("%v\n%s", err, w.stderr)
					}
				}
				if !exists(mark) {
					t.Error("the step did not run")
				}
			})
		}
	}
}

func TestWrapperAwaitsOnlyBeforeTheAdmission(t *testing.T) {
	for _, tc := range []struct {
		early               bool
		heavy               int
		admission, admitted string
		want                bool
	}{
		{},
		{early: true, want: true},
		{admission: "/cache/outer", want: true},
		{admission: "/cache/outer", admitted: "1"},
		{early: true, heavy: 1},
		{admission: "/cache/outer", heavy: 1},
	} {
		t.Setenv(AdmissionEnv, tc.admission)
		t.Setenv(AdmittedEnv, tc.admitted)
		t.Setenv(GateBaseEnv, "")
		r := &Runner{heavy: tc.heavy, frames: []*frame{{task: "inner"}}}
		if tc.early {
			r.early = &earlyStart{}
		}
		if got := r.awaitsOuter(); got != tc.want {
			t.Errorf("%+v: %t", tc, got)
		}
		if parent := r.stepLightParent(); tc.want && parent != "" {
			t.Errorf("%+v: the steps of %s refuse heavy work", tc, parent)
		}
	}
}

// The steps before the admission run under the ceiling the task asked for.
func TestWrapperHoldsItsCeilingFromTheStart(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "ran")
	w := newHeldWrapper(t, map[string]*config.Task{
		"outer": {Heavy: true, Remote: new(false), MemoryMax: yamlScalar("3G"), Run: []config.Step{{Task: "light"}}},
		"light": {Run: touch(mark)},
	})
	var asked []string
	old := configureHeavy
	t.Cleanup(func() { configureHeavy = old })
	configureHeavy = func(_ context.Context, _ int, _ string, req iosched.Request) (iosched.Placement, error) {
		if !exists(mark) {
			asked = append(asked, req.Value)
		}
		return iosched.Placement{}, nil
	}
	if err := w.runFor(t, "outer"); err != nil {
		t.Fatalf("%v\n%s", err, w.stderr)
	}
	if !slices.Equal(asked, []string{"3G"}) {
		t.Errorf("ceilings asked for before the first step: %q\n%s", asked, w.stderr)
	}
}

// A split gate under a waiting wrapper still picks a place for each process
// step, and a rerun there claims no place of its own in the queue.
func TestWrapperPlacesNestedWork(t *testing.T) {
	w := newHeldWrapper(t, nil)
	w.innerTook(t, 20)
	path, forget, err := lock.ReserveNamed(t.TempDir(), "outer.*", []byte("waiting"))
	if err != nil {
		t.Fatal(err)
	}
	defer forget()
	t.Setenv(AdmissionEnv, path)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	f := &frame{task: "inner"}
	w.frames, w.gateSplit = []*frame{f}, true
	if _, err := w.placeTask(ctx, f, "inner", &config.Task{Run: []config.Step{{Argv: []string{"true"}}}}, nil); err != nil {
		t.Errorf("the task of a split gate waited whole: %v\n%s", err, w.stderr)
	}
	w.gateSplit = false
	f.rerun = &rerunRequest{source: "e2e", block: t.TempDir()} // claimed: another claim says so
	short, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	_, err = w.placeTask(short, f, "inner", &config.Task{Heavy: true, Remote: new(false), Run: []config.Step{{Argv: []string{"true"}}}}, nil)
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(w.stderr.String(), "rerun priority") {
		t.Errorf("a nested rerun did not wait for the wrapper: %v\n%s", err, w.stderr)
	}
}

// What a step of a waiting wrapper is told, and of an admitted one.
func TestWrapperStepEnvironment(t *testing.T) {
	w := newHeldWrapper(t, nil)
	f := &frame{task: "outer", heavy: true}
	w.frames = []*frame{f}
	w.heavyPlace.Scope = "heavy.scope"
	w.early = &earlyStart{frame: f, path: "/cache/outer"}
	env, err := w.heavyAdmissionEnv(nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{AdmissionEnv + "=/cache/outer", HeavyRefusalEnv + "=1", HeldScopeEnv + "=heavy.scope"}; !slices.Equal(env, want) {
		t.Errorf("waiting: %q, want %q", env, want)
	}
	if !w.HeavyRefusalBypassed() || w.stepLightParent() != "" {
		t.Error("a waiting wrapper refuses heavy work")
	}
	w.heavy, w.early = 1, nil
	if env, err = w.heavyAdmissionEnv(nil); err != nil || !slices.Equal(env, []string{AdmittedEnv + "=1", AdmissionEnv + "=", HeldScopeEnv + "=heavy.scope"}) {
		t.Errorf("admitted: %q, %v", env, err)
	}
	f.remote = true
	if env, err = w.heavyAdmissionEnv(nil); err != nil || len(env) > 0 {
		t.Errorf("on the host: %q, %v", env, err)
	}
}

// A verdict half written, or a file that cannot be read, is no admission; a
// queue that failed is not one either.
func TestWrapperVerdict(t *testing.T) {
	old := verdictPoll
	verdictPoll = 10 * time.Millisecond
	t.Cleanup(func() { verdictPoll = old })
	path, forget, err := lock.ReserveNamed(t.TempDir(), "outer.*", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	own := 0
	wait := outerAdmission(path, "inner", &bytes.Buffer{}, func(context.Context) (loadgate.Admission, func() error, error) {
		own++
		return loadgate.Admission{Waits: loadgate.Waits{loadgate.WhyLoad: time.Second}}, func() error { return nil }, nil
	})
	for _, text := range []string{"", "waiting", "admit", "waiting\ngraft: outer: bu"} {
		writeTestFile(t, path, text)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		if adm, _, err := wait(ctx); !errors.Is(err, context.DeadlineExceeded) || adm.Waits[loadgate.WhyQueue] < 40*time.Millisecond {
			t.Errorf("%q: waits %v, %v, want a wait to the deadline", text, adm.Waits, err)
		}
		cancel()
	}
	time.AfterFunc(50*time.Millisecond, func() { writeTestFile(t, path, admissionGranted) })
	if adm, _, err := wait(ctx); err != nil || own != 0 || len(adm.WaitSpans) != 1 || adm.WaitSpans[0].Why != loadgate.WhyQueue {
		t.Errorf("granted: waits %v, %v, own queue asked %d times", adm.WaitSpans, err, own)
	}
	if adm, _, err := wait(ctx); err != nil || own != 0 || len(adm.WaitSpans) != 0 {
		t.Errorf("granted before: waits %v, %v, own queue asked %d times", adm.WaitSpans, err, own)
	}
	writeTestFile(t, path, "waiting")
	time.AfterFunc(50*time.Millisecond, func() {
		if err := forget(); err != nil {
			t.Error(err)
		}
	})
	if adm, _, err := wait(ctx); err != nil || own != 1 || adm.Waits[loadgate.WhyLoad] != time.Second || adm.Waits[loadgate.WhyQueue] < 40*time.Millisecond || len(adm.WaitSpans) != 1 {
		t.Errorf("gone: waits %v %v, %v, own queue asked %d times", adm.Waits, adm.WaitSpans, err, own)
	}
}

// A nested graft says what the task around it waits for as soon as that is known,
// once for as long as it holds, and never half of it.
func TestWrapperVerdictSaysTheReason(t *testing.T) {
	old := verdictPoll
	verdictPoll = time.Millisecond
	t.Cleanup(func() { verdictPoll = old })
	path, forget, err := lock.ReserveNamed(t.TempDir(), "outer.*", []byte(admissionPending))
	if err != nil {
		t.Fatal(err)
	}
	// Dropped, it lets the garbage collector close the file: the task looks gone.
	t.Cleanup(func() {
		if err := forget(); err != nil {
			t.Error(err)
		}
	})
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	var out bytes.Buffer
	log := &stepLog{dst: &out}
	said := func() string {
		time.Sleep(50 * time.Millisecond)
		log.mu.Lock()
		defer log.mu.Unlock()
		return out.String()
	}
	done := make(chan error, 1)
	go func() {
		_, err := outerVerdict(ctx, path, "inner", log)
		done <- err
	}()
	const (
		place = "graft: inner: waiting for this machine in the queue place of the heavy task around it\n"
		busy  = "graft: outer: runnable 30, waiting\n"
		quiet = "graft: outer: quiet mode, waiting\n"
		want  = place + busy + quiet
	)
	for _, step := range []struct{ text, want string }{
		{admissionPending, place},
		{admissionPending + "\ngraft: outer: runnab", place},
		{admissionPending + "\n" + busy, place + busy},
		{admissionPending + "\n" + quiet, want},
	} {
		writeTestFile(t, path, step.text)
		if got := said(); got != step.want {
			t.Errorf("%q: said\n%swant\n%s", step.text, got, step.want)
		}
	}
	writeTestFile(t, path, admissionGranted)
	if err := <-done; err != nil || said() != want {
		t.Errorf("granted: %v, said\n%swant\n%s", err, said(), want)
	}
}

// A task at work keeps only the last thing its admission waits for, passes it on,
// and forgets it with the end of the wait; its other messages come out later.
func TestStepLogKeepsTheLastReason(t *testing.T) {
	const note, first = "graft: a: no io.max, not checked\n", "graft: waiting in the load.lock queue: a has not started\n"
	for _, last := range []string{
		"graft: a: runnable 30, waiting\n", "graft: a: quiet mode, waiting; `busy --quiet-off` ends it\n",
		"graft: waiting for the write lock load.lock (b)\n", "graft: still waiting for the write lock load.lock (b)\n",
	} {
		for _, tc := range []struct {
			settle, untold bool
			want           string
		}{
			{want: note + last},
			{settle: true, want: note + last},
			{settle: true, untold: true, want: first + note + last + last},
		} {
			var out bytes.Buffer
			var told []string
			log := &stepLog{dst: &out}
			log.holdBut(func(reason string) error {
				if tc.untold {
					return errors.New("disk full")
				}
				told = append(told, reason)
				return nil
			})
			fmt.Fprint(log, first+note)
			fmt.Fprint(log, last)
			if tc.settle {
				log.settle()
				fmt.Fprint(log, last) // written late: nobody waits by it
			}
			if !tc.untold && !slices.Equal(told, []string{first, last}) {
				t.Errorf("told %q", told)
			}
			if out.Len() > 0 {
				t.Errorf("said at work: %s", &out)
			}
			if err := log.flush(); err != nil || out.String() != tc.want {
				t.Errorf("%+v: %v, said\n%swant\n%s", tc, err, &out, tc.want)
			}
			out.Reset()
			if fmt.Fprint(log, last); out.String() != last {
				t.Errorf("after the flush said %q", &out)
			}
		}
	}
}

// Once the queue let the wrapper in, its next step has the admission itself:
// a graft of any version then knows not to queue.
func TestWrapperStepAfterTheAdmissionHasIt(t *testing.T) {
	dir := t.TempDir()
	script, seen := filepath.Join(dir, "graft"), filepath.Join(dir, "seen")
	writeTestFile(t, script, "#!/bin/sh\necho \"admitted=$"+AdmittedEnv+" admission=$"+AdmissionEnv+"\" > '"+seen+"'\n")
	w := newHeldWrapper(t, map[string]*config.Task{
		"outer": {Heavy: true, Remote: new(false), Run: []config.Step{{Task: "light"}, {Argv: []string{script}}}},
		"light": {Run: []config.Step{{Argv: []string{"sleep", "0.2"}}}},
	})
	close(w.grant)
	if err := w.runFor(t, "outer"); err != nil {
		t.Fatalf("%v\n%s", err, w.stderr)
	}
	if got, err := os.ReadFile(seen); err != nil || string(got) != "admitted=1 admission=\n" {
		t.Errorf("the step saw %q, %v", got, err)
	}
}

// A step the host refused comes back under the wrapper's ticket: it does not
// join the queue a second time to retry the host.
func TestWrapperStepTheHostRefusedTakesNoTicket(t *testing.T) {
	t.Setenv(AdmissionEnv, "")
	p := newPCFirst(t)
	dir := queueWorker(t, p, "pc")
	var log bytes.Buffer
	r := p.runner(&config.Config{Tasks: map[string]*config.Task{
		"outer": {Heavy: true, Remote: new(false), Run: []config.Step{{Task: "sent"}}},
		"sent":  {Heavy: true, Run: []config.Step{{Argv: queuePayload(), Source: "run checks"}}},
	}}, &log, &log)
	r.remoteRetryDelay = time.Millisecond
	admissions := 0
	r.admitTask = func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		admissions++
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
		}
		return loadgate.Admission{}, func() error { return nil }, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := r.Run(ctx, "outer", nil); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if asked := strings.Count(readTestFile(t, filepath.Join(dir, "paths")), "\n"); asked != 1 || admissions != 1 {
		t.Errorf("the host asked %d times, %d admissions here, want one of each\n%s", asked, admissions, log.String())
	}
}

func TestWrapperOnlyExecUnderItWaits(t *testing.T) {
	w := newHeldWrapper(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := w.Exec(ctx, w.Root, []string{"true"}, false, false); err != nil {
		t.Errorf("a light command waited: %v\n%s", err, w.stderr)
	}
}

// The queue failing stops the wrapper at the first step that needs it, and
// the steps after it too.
func TestWrapperQueueFailureStopsItsSteps(t *testing.T) {
	dir := t.TempDir()
	w := newHeldWrapper(t, map[string]*config.Task{
		"outer": {Heavy: true, Remote: new(false), KeepGoing: true, Run: slices.Concat([]config.Step{{Task: "slow"}, {Task: "light"}}, touch(filepath.Join(dir, "one")), touch(filepath.Join(dir, "two")))},
		"slow":  {Run: []config.Step{{Argv: []string{"sleep", "0.2"}}}},
		"light": {Run: touch(filepath.Join(dir, "light"))},
	})
	w.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, nil, errors.New("queue broken")
	}
	err := w.runFor(t, "outer")
	if err == nil || !strings.Contains(w.stderr.String(), "queue broken") {
		t.Errorf("run: %v\n%s", err, w.stderr)
	}
	if !exists(filepath.Join(dir, "light")) || exists(filepath.Join(dir, "one")) || exists(filepath.Join(dir, "two")) {
		t.Errorf("wrong steps ran\n%s", w.stderr)
	}
}

func TestWrapperKeepsOnlyTheWaitItStood(t *testing.T) {
	start := time.Now()
	at := func(s int) time.Time { return start.Add(time.Duration(s) * time.Second) }
	adm := loadgate.Admission{WaitedBehind: "graft all", WaitSpans: []stats.WaitSpan{
		stats.NewWaitSpan(at(-9), at(-5), loadgate.WhyQueue),
		stats.NewWaitSpan(at(-5), at(2), loadgate.WhyQueue),
		stats.NewWaitSpan(at(2), at(5), loadgate.WhyLoad),
	}}
	late := adm
	keepWaitsAfter(&adm, start)
	if len(adm.WaitSpans) != 2 || adm.Waits[loadgate.WhyQueue] != 2*time.Second || adm.Waits[loadgate.WhyLoad] != 3*time.Second || adm.WaitedBehind == "" {
		t.Errorf("kept %+v", adm)
	}
	if keepWaitsAfter(&late, at(6)); len(late.WaitSpans) != 0 || late.Waits.Total() != 0 || late.WaitedBehind != "" {
		t.Errorf("an admission taken at once keeps %+v", late)
	}
}

// graft's own wrappers reach the host before anything of theirs needs this
// machine.
func TestWrapperOfThisRepositoryWaitsLate(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	var firstHere func(steps []config.Step) string
	firstHere = func(steps []config.Step) string {
		for _, s := range steps {
			if !admitsItself(s) {
				return s.Source
			}
			if s.Task == "" { // graft gate
				if name := firstHere(cfg.Gate); name != "" {
					return name
				}
				continue
			}
			task := cfg.Tasks[s.Task]
			if task.Heavy && task.Remote != nil && !*task.Remote {
				return s.Task
			}
			for _, inner := range task.Run {
				if inner.Task != "" {
					if name := firstHere([]config.Step{inner}); name != "" {
						return name
					}
				}
			}
		}
		return ""
	}
	for name, want := range map[string]string{"all": "test-race-services", "install": "test-race-services"} {
		task := cfg.Tasks[name]
		steps := task.Run
		for _, dep := range slices.Backward(task.Deps) {
			steps = append([]config.Step{{Task: dep}}, steps...)
		}
		if got := firstHere(steps); got != want {
			t.Errorf("%s waits first at %q, want %q", name, got, want)
		}
		if (&Runner{Config: cfg}).holdsThroughQueue(task) {
			t.Errorf("%s would wait before its first step", name)
		}
	}
}

func yamlScalar(value string) yaml.Node {
	return yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}
