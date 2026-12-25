package tasks

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// TestSentStepCarriesItsCostKey: the host reads from the arguments of a sent
// step the key of its command, not of the wrapper it comes in, and the step
// itself does not see the key.
func TestSentStepCarriesItsCostKey(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{Run: []string{"worker", "pc", "--"}}
	r.userRemote = true
	r.frames = []*frame{{task: "test", remote: true}}
	sent := func(argv ...string) []string {
		t.Helper()
		cmd := r.remoteCmd(t.Context(), exec.Command(argv[0], argv[1:]...), nil, nil, "")
		return cmd.Args[slices.Index(cmd.Args, "--")+1:]
	}
	t.Setenv("J", t.TempDir())
	t.Setenv(placementEnv, "")
	t.Setenv(costEnv, "")
	outer := []string{"bash", "-c", `mapfile -d '' -t cmd <"$J/cmd"`}
	key := func(args []string) stats.CostKey {
		t.Helper()
		writeTestFile(t, filepath.Join(os.Getenv("J"), "cmd"), strings.Join(args, "\x00")+"\x00")
		step, err := workerTicket(outer)
		if err != nil || step == nil {
			t.Fatalf("step %v, %v", step, err)
		}
		host := p.runner(&config.Config{}, io.Discard, io.Discard)
		k := host.costKey(&frame{task: ExecTask, program: "bash", worker: step, argv: outer})
		if ours := !strings.HasPrefix(k.Profile, filepath.Base(p.root)+":exec:bash"); k.Sent != ours {
			t.Errorf("key %+v: sent %t", k, k.Sent)
		}
		return k
	}
	want := stats.NewCostKey(r.profile(r.frames[0]), []string{"go", "test", "./a"})
	want.Sent = true
	args := sent("go", "test", "./a")
	if got := key(args); got != want {
		t.Errorf("the host keeps the cost under %+v; want %+v", got, want)
	}
	if got := key(sent("go", "test", "./b")); got == want {
		t.Error("two commands sent have one key")
	}
	if i := slices.Index(args, costEnv); i < 1 || args[i-1] != "-u" {
		t.Errorf("the step sees the key: %q", args)
	}
	// Graft before it sent no key: the step is told by the wrapper, as ever.
	older := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return strings.HasPrefix(a, costEnv+"=") })
	if got := key(older); got.Profile != filepath.Base(p.root)+":exec:bash" {
		t.Errorf("a step without a key is kept under %+v", got)
	}
}

// TestRecordCost: only a run that ended by itself on this machine tells the
// cost of the next one; the time it waited is not its own.
func TestRecordCost(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	use := stats.Usage{Wall: 3 * time.Minute, Wait: 2 * time.Minute, User: 90 * time.Second, Sys: 10 * time.Second}
	run := func(rec stats.Record) stats.Record {
		t.Helper()
		f := &frame{task: "test", admitted: true}
		r.forecastCost(f)
		if err := r.recordCost(f, &rec, use); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	if rec := run(stats.Record{Interrupted: true}); rec.CoreS != 0 || rec.ForecastBy != "none" {
		t.Errorf("interrupted: cost %g, forecast by %q", rec.CoreS, rec.ForecastBy)
	}
	if rec := run(stats.Record{Host: "hostA"}); rec.CoreS != 100 || rec.ForecastBy != "none" {
		t.Errorf("the first whole run, begun on a host and repeated here: cost %g, forecast by %q; want 100 by none", rec.CoreS, rec.ForecastBy)
	}
	if rec := run(stats.Record{}); rec.ForecastCoreS != 100 || rec.ForecastBy != "profile" {
		t.Errorf("the next run: forecast %g by %q; want 100 by profile", rec.ForecastCoreS, rec.ForecastBy)
	}
	// Two hours in the queue and ten seconds of its own.
	use = stats.Usage{Wall: 2*time.Hour + 10*time.Second, Wait: 2 * time.Hour}
	if rec := run(stats.Record{}); rec.CoreS != 3 {
		t.Errorf("after a long wait: cost %g; want 3", rec.CoreS)
	}
	// Failures tell the cost as any run does: quick ones make the task cheap.
	use = stats.Usage{Wall: 2 * time.Second}
	for range 4 {
		if rec := run(stats.Record{Exit: 1}); rec.CoreS != 0.6 {
			t.Errorf("a quick failure: cost %g; want 0.6 in the record", rec.CoreS)
		}
	}
	if after := r.forecastCost(&frame{task: "test"}).CoreS; after != 3.257 {
		t.Errorf("after quick failures the forecast is %g; want 3.257", after)
	}
	// Inside a heavy task, or all of it on a host: neither passed the queue.
	for _, rec := range []stats.Record{{}, {Host: "hostA"}} {
		f := &frame{task: "test"}
		r.forecastCost(f)
		if err := r.recordCost(f, &rec, use); err != nil || rec.CoreS != 0 || rec.ForecastBy != "" {
			t.Errorf("not admitted, host %q: cost %g, forecast by %q, %v", rec.Host, rec.CoreS, rec.ForecastBy, err)
		}
	}
}

// TestRecordCostStartsAtTheFirstAdmission: the gate an install ran before it queued
// is not what the queue lets in with it.
func TestRecordCostStartsAtTheFirstAdmission(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	// Two steps waited for the same half hour.
	start := time.Now()
	wait := stats.NewWaitSpan(start.Add(-time.Hour), start.Add(-30*time.Minute), WhyLock)
	for name, tc := range map[string]struct {
		before, after stats.Usage
		least, most   float64
	}{
		"CPU time":  {stats.Usage{User: time.Hour, Sys: time.Minute}, stats.Usage{User: 400 * time.Second, Sys: 10 * time.Second}, 410, 411},
		"wall time": {stats.Usage{Wait: time.Hour, WaitSpans: []stats.WaitSpan{wait, wait}}, stats.Usage{}, 0, 300},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPCFirst(t).runner(&config.Config{}, io.Discard, io.Discard)
			r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
				r.forecastCost(r.frames[0])
				return loadgate.Admission{}, func() error { return nil }, nil
			}
			f := r.begin(t.Context(), "install")
			// An hour of its own before the admission.
			f.start = f.start.Add(-time.Hour)
			f.use.User, f.use.Sys = tc.before.User, tc.before.Sys
			f.use.Wait, f.use.WaitSpans = tc.before.Wait, tc.before.WaitSpans
			leave, err := r.admitHeavy(t.Context(), "install", "", "")
			if err != nil {
				t.Fatal(err)
			}
			f.use.User += tc.after.User
			f.use.Sys += tc.after.Sys
			if err := leave(); err != nil {
				t.Fatal(err)
			}
			// A later step with an admission of its own takes nothing back.
			if leave, err = r.admitHeavy(t.Context(), "install", "", ""); err != nil {
				t.Fatal(err)
			}
			if err := leave(); err != nil {
				t.Fatal(err)
			}
			r.end(f, nil)
			if rec, ok := r.Stats.LastTask("install"); !ok || rec.CoreS < tc.least || rec.CoreS > tc.most {
				t.Errorf("cost %g core seconds, want %g to %g", rec.CoreS, tc.least, tc.most)
			}
		})
	}
}

// TestSplitGateKeepsTheCostOfItsTasks: a split gate gives the admission of a
// task up at its next host step, not at the end of the task; the task keeps its
// cost all the same.
func TestSplitGateKeepsTheCostOfItsTasks(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	r := newPCFirst(t).runner(&config.Config{}, io.Discard, io.Discard)
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		r.forecastCost(r.frames[0])
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	r.gateSplit = true
	f := r.begin(t.Context(), "smoke")
	for range 2 {
		if err := r.enterSplit(t.Context(), "smoke", "", "", false); err != nil {
			t.Fatal(err)
		}
		f.use.User += 100 * time.Second
		leave := r.splitLeave
		r.splitLeave = nil
		if err := leave(); err != nil {
			t.Fatal(err)
		}
	}
	r.end(f, nil)
	if rec, ok := r.Stats.LastTask("smoke"); !ok || rec.CoreS != 200 || rec.ForecastBy != "none" {
		t.Errorf("cost %g core seconds, forecast by %q; want 200 of both its admissions, by none", rec.CoreS, rec.ForecastBy)
	}
	if next := r.forecastCost(&frame{task: "smoke"}); next.By != "profile" {
		t.Errorf("the next run is forecast by %q; want its profile", next.By)
	}
}

// TestExecCostGoesByItsKinds: a graft exec no run of which is known is expected
// to cost what its form does, here and on the host its command is sent to; the
// step of a task goes by its profile.
func TestExecCostGoesByItsKinds(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{Run: []string{"worker", "pc", "--"}}
	r.userRemote = true
	r.ExecClass, r.ExecForm = "go test", "go test -run ./a"
	run := func(coreS time.Duration, argv ...string) {
		t.Helper()
		f := &frame{task: ExecTask, program: "go", argv: argv, admitted: true}
		r.forecastCost(f)
		if err := r.recordCost(f, &stats.Record{}, stats.Usage{Wall: coreS, User: coreS}); err != nil {
			t.Fatal(err)
		}
	}
	run(2*time.Second, "go", "test", "-run", "One", "./a")
	run(2*time.Second, "go", "test", "-run", "Two", "./a")
	r.ExecForm = "go test ./..."
	for range 3 {
		run(time.Hour, "go", "test", "./...")
	}
	r.ExecForm = "go test -run ./a"
	argv := []string{"go", "test", "-run", "New", "./a"}
	f := &frame{task: ExecTask, program: "go", argv: argv}
	want := stats.CostForecast{CoreS: 2, By: "form"}
	if got := r.forecastCost(f); got != want {
		t.Errorf("here: %+v; want %+v", got, want)
	}
	host := p.runner(&config.Config{}, io.Discard, io.Discard)
	f.remote = true
	r.frames = []*frame{f}
	args := r.remoteCmd(t.Context(), exec.Command(argv[0], argv[1:]...), nil, nil, "").Args
	i := slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, costEnv+"=") })
	if i < 0 {
		t.Fatalf("no key is sent: %q", args)
	}
	cost := strings.TrimPrefix(args[i], costEnv+"=")
	if got := host.forecastCost(&frame{task: ExecTask, program: "sh", worker: &workerStep{cost: cost}, argv: []string{"sh"}}); got != want {
		t.Errorf("on the host by the key %q: %+v; want %+v", cost, got, want)
	}
	if key := r.commandCostKey(&frame{task: "test"}, argv); key.Form != "" || key.Class != "" {
		t.Errorf("the step of a task has kinds: %+v", key)
	}
}

// TestStepsOnHostAreNotOwnTime: a task that sent its step to the host tells
// the graft above it when that step ran, and neither counts the time as its
// own.
func TestStepsOnHostAreNotOwnTime(t *testing.T) {
	p := newPCFirst(t)
	journal := filepath.Join(t.TempDir(), "waits")
	writeTestFile(t, journal, "")
	t.Setenv(childWaitEnv, journal)
	const ran = 300 * time.Millisecond
	step := func(heavy bool) stats.Usage {
		t.Helper()
		writeTestFile(t, journal, "")
		r := p.runner(&config.Config{Tasks: map[string]*config.Task{"wrapped": {Heavy: heavy, Run: []config.Step{{Argv: []string{"sleep", "0.3"}}}}}}, io.Discard, io.Discard)
		defer r.Close()
		if err := r.Run(t.Context(), "wrapped", nil); err != nil {
			t.Fatal(err)
		}
		use := stats.Usage{Wall: time.Minute}
		(&childWaits{path: journal}).addTo(&use, os.Stderr)
		return use
	}
	if use := step(true); use.Own() > time.Minute-ran || use.Own() < time.Minute-20*ran {
		t.Errorf("a step on the host: own time %v of a minute; want it less the %v there", use.Own(), ran)
	}
	if use := step(false); use.Own() != time.Minute {
		t.Errorf("a step here: own time %v; want the whole minute", use.Own())
	}
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	f := &frame{task: "test", admitted: true}
	r.forecastCost(f)
	start := time.Now()
	use := stats.Usage{Wall: time.Hour, User: time.Second, HostSpans: []stats.WaitSpan{stats.NewWaitSpan(start, start.Add(time.Hour-10*time.Second), WhyHost)}}
	var rec stats.Record
	if err := r.recordCost(f, &rec, use); err != nil || rec.CoreS != 3 {
		t.Errorf("an hour of which 10s here: cost %g, %v; want 3", rec.CoreS, err)
	}
}

// TestCostKeyNotInStepEnv: the key that came with a step reaches no command,
// and the caller does not pass a key of its own.
func TestCostKeyNotInStepEnv(t *testing.T) {
	p := newPCFirst(t)
	t.Setenv(PassEnvEnv, costEnv)
	t.Setenv(costEnv, "callers:key")
	env, err := BaseEnv()
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, costEnv+"=") }) {
		t.Error("the environment of the steps has it")
	}
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{Run: []string{"worker", "pc", "--"}}
	r.userRemote = true
	r.frames = []*frame{{task: "test", remote: true}}
	args := r.remoteCmd(t.Context(), exec.Command("true"), nil, nil, "").Args
	var keys []string
	for _, arg := range args {
		if strings.HasPrefix(arg, costEnv+"=") {
			keys = append(keys, arg)
		}
	}
	if want := costEnv + "=" + stats.NewCostKey(r.profile(r.frames[0]), []string{"true"}).String(); !slices.Equal(keys, []string{want}) {
		t.Errorf("sent %q; want %q", keys, want)
	}
}
