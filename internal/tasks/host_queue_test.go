package tasks

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/cpucount"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// withHostQueue gives the user's remote_heavy a queue command that prints
// minutes of work queued on hostA, a machine of 10 cores.
func (p *pcFirst) withHostQueue(t *testing.T, minutes float64) {
	t.Helper()
	p.withQueueCommand(t, fmt.Sprintf(`echo '{"cores":10,"waits":[{"kind":"rush","alive":true},{"kind":"ticket","alive":false,"core_s":90000},{"kind":"ticket","alive":true,"core_s":%g}]}'`, minutes*600))
}

func (p *pcFirst) withQueueCommand(t *testing.T, script string) {
	t.Helper()
	queue := filepath.Join(t.TempDir(), "queue.sh")
	writeTestFile(t, queue, script+"\n")
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, strings.Replace(string(data), "remote_heavy: {", "remote_heavy: {queue: [sh, '"+queue+"'], ", 1))
}

// queueHere puts a ticket with minutes of work for this machine in its queue.
func queueHere(t *testing.T, minutes float64) {
	t.Helper()
	path, err := LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := lock.JoinFIFO(context.Background(), path, "graft test", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ticket.Leave(); err != nil {
			t.Error(err)
		}
	})
	cost := minutes * 60 * float64(cpucount.Physical())
	if err := ticket.SetQueueState(context.Background(), lock.QueueState{CoreS: &cost}); err != nil {
		t.Fatal(err)
	}
}

// TestQueuedWorkChoosesTheMachine: neither machine gets a task that can go to
// both while it has more than ten minutes queued and the other one is idle.
func TestQueuedWorkChoosesTheMachine(t *testing.T) {
	heavy := func() *config.Task {
		return &config.Task{Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo x"}}}}
	}
	for name, c := range map[string]struct {
		host, here float64
		setup      func(*testing.T, *Runner, *config.Task)
		why        string // of a task that stays
		says       string
	}{
		"both idle":                 {says: "heavy, on hostA"},
		"host busy, short queue":    {host: 2, says: "heavy, on hostA"},
		"host has a long queue":     {host: 11, why: "hostA has 11m0s of work queued, this machine 0s"},
		"long queue here":           {here: 11, says: "heavy, on hostA"},
		"both have long queues":     {host: 11, here: 8, says: "heavy, on hostA"},
		"the queue here is shorter": {host: 11, here: 4, why: "hostA has 11m0s of work queued, this machine 4m0s"},
		"a step of a deploy": {host: 11, says: "heavy, on hostA", setup: func(t *testing.T, _ *Runner, _ *config.Task) {
			t.Setenv(loadgate.EnvQueueFirst, "deploy")
		}},
		"inside an admitted task": {host: 11, why: "hostA has 11m0s of work queued, this machine 0s", setup: func(_ *testing.T, r *Runner, _ *config.Task) {
			r.heavy = 1
		}},
		"in a graft of an admitted task": {host: 11, why: "hostA has 11m0s of work queued, this machine 0s", setup: func(t *testing.T, _ *Runner, _ *config.Task) {
			t.Setenv(AdmittedEnv, "1")
		}},
		"inside an admitted task, a long queue here": {host: 11, here: 8, says: "heavy, on hostA", setup: func(_ *testing.T, r *Runner, _ *config.Task) {
			r.heavy = 1
		}},
		"without a heavy mark": {host: 11, says: "heavy, on hostA", setup: func(_ *testing.T, _ *Runner, task *config.Task) {
			task.Heavy = false
		}},
		"--local": {here: 11, why: "the task must run on this machine", setup: func(_ *testing.T, r *Runner, _ *config.Task) {
			r.LocalOnly = true
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			p.withHostQueue(t, c.host)
			if c.here > 0 {
				queueHere(t, c.here)
			}
			var stderr bytes.Buffer
			r, task := p.runner(&config.Config{}, io.Discard, &stderr), heavy()
			if c.setup != nil {
				c.setup(t, r, task)
			}
			remote, why, err := r.placeHeavy(context.Background(), "check", task, p.root, nil)
			reason := c.why
			if strings.HasPrefix(reason, "hostA has ") {
				reason = "hostA has much more work queued" // the stats count by it
			}
			if err != nil || remote == (c.why != "") || why != reason {
				t.Fatalf("placement = (%v, %q, %v), want why %q\n%s", remote, why, err, c.why, stderr.String())
			}
			if says := c.says; says != "" && !strings.Contains(stderr.String(), says) || c.why != "" && !strings.Contains(stderr.String(), "heavy, on this machine: "+c.why) {
				t.Errorf("the line does not name the machine and why:\n%s", stderr.String())
			}
		})
	}
}

// TestStuckQueueHereSendsTheTask: a queue here with little work in it that has
// not moved for longer than the host's queue lasts is no shorter one.
func TestStuckQueueHereSendsTheTask(t *testing.T) {
	for name, c := range map[string]struct {
		waited time.Duration
		remote bool
	}{
		"moves":           {waited: 2 * time.Minute},
		"moves slowly":    {waited: 8 * time.Minute},
		"no shorter":      {waited: 12 * time.Minute, remote: true},
		"stands":          {waited: 40 * time.Minute, remote: true},
		"clock went back": {waited: -time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			p.withHostQueue(t, 11)
			queueHere(t, 1)
			path, err := LoadLock()
			if err != nil {
				t.Fatal(err)
			}
			names, err := filepath.Glob(path + ".queue.*.lticket")
			if err != nil || len(names) != 1 {
				t.Fatalf("tickets %v, %v", names, err)
			}
			text, _, ok := strings.Cut(readTestFile(t, names[0]), "queued since ")
			if !ok {
				t.Fatalf("the ticket names no time: %q", text)
			}
			writeTestFile(t, names[0], text+"queued since "+time.Now().Add(-c.waited).Format(time.RFC3339))
			var stderr bytes.Buffer
			task := &config.Task{Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo x"}}}}
			remote, _, err := p.runner(&config.Config{}, io.Discard, &stderr).placeHeavy(context.Background(), "check", task, p.root, nil)
			if err != nil || remote != c.remote {
				t.Fatalf("placement = (%v, %v), want remote %v\n%s", remote, err, c.remote, stderr.String())
			}
		})
	}
}

// TestVolleyIsSharedByQueuedWork: tasks started at the same moment see each
// other's choice, though none stands in a queue yet, and take their cost from
// the runs on the host, which this machine has no record of.
func TestVolleyIsSharedByQueuedWork(t *testing.T) {
	p := newPCFirst(t)
	cores := cpucount.Physical()
	// Two minutes of a whole machine, for the one command asked about.
	p.withQueueCommand(t, fmt.Sprintf(`[ "$#" = 2 ] && [ "$1" = --cost ] || { echo "asked: $*" >&2; exit 2; }
echo '{"cores":%d,"waits":[],"costs":[{"core_s":%d,"by":"step"}]}'`, cores, 2*60*cores))
	var wg sync.WaitGroup
	var mu sync.Mutex
	stayed := 0
	for range 10 {
		wg.Go(func() {
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			task := &config.Task{Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo x; exit"}}}}
			f := r.begin(context.Background(), "check")
			remote, _, err := r.placeHeavy(context.Background(), "check", task, p.root, nil)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || strings.Contains(stderr.String(), "unknown") || strings.Contains(stderr.String(), "not compared") {
				t.Errorf("placing: %v\n%s", err, stderr.String())
			}
			if !remote {
				stayed++
				if got := r.forecastCost(f); got.CoreS != float64(2*60*cores) || got.By != stats.ForecastPlaced {
					t.Errorf("the queue here is told %+v, want the cost by the runs on the host", got)
				}
			}
		})
	}
	wg.Wait()
	// 7 of them are 14 minutes on the host and 3 are 6 here.
	if stayed != 3 {
		t.Errorf("%d of 10 tasks stayed here, want 3", stayed)
	}
}

// TestTaskStaysWholeByQueuedWork: what a task left here by the queues starts
// stays with it, under its one admission: deps, task steps and a graft in a
// step. One sent to the host lets its parts choose.
func TestTaskStaysWholeByQueuedWork(t *testing.T) {
	part := func() *config.Task {
		return &config.Task{Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo part"}}}}
	}
	tasks := map[string]*config.Task{
		"a": part(), "b": part(), "c": part(),
		"deps":  {Heavy: true, Deps: []string{"a", "b", "c"}},
		"bound": {Heavy: true, Remote: new(false), Deps: []string{"a", "b", "c"}},
		"steps": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo own $GRAFT_HEAVY"}}, {Task: "a"}, {Task: "b"}}},
	}
	for _, name := range []string{"deps", "steps", "bound"} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			p.withHostQueue(t, 30)
			var stdout, stderr bytes.Buffer
			r := p.runner(&config.Config{Tasks: tasks}, &stdout, &stderr)
			r.Load = func() (userconfig.MachineLoad, error) { return userconfig.MachineLoad{Threads: 1}, nil }
			if err := r.Run(context.Background(), name, nil); err != nil {
				t.Fatalf("%v\n%s", err, stderr.String())
			}
			if p.sent(t) != "" || p.admitted != 1 {
				t.Errorf("sent %q, admitted here %d times; want all of it here under one admission\n%s", p.sent(t), p.admitted, stderr.String())
			}
			if name == "steps" && !strings.Contains(stdout.String(), "own local\n") {
				t.Errorf("a graft in a step is not told to stay:\n%s", stdout.String())
			}
		})
	}
	t.Run("on the host", func(t *testing.T) {
		p := newPCFirst(t)
		p.withHostQueue(t, 0)
		r := p.runner(&config.Config{Tasks: tasks}, io.Discard, io.Discard)
		if err := r.Run(context.Background(), "deps", nil); err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(p.sent(t), "echo part"); got != 3 || p.admitted != 0 {
			t.Errorf("sent %d parts, admitted here %d times; want 3 and 0", got, p.admitted)
		}
	})
}

// TestGateStaysWholeByQueuedWork: a gate is compared by the queues once, before
// it is split. Left here, it runs all its steps under one admission and names
// the queue in its record; a deploy's gate is split whatever the queues hold.
func TestGateStaysWholeByQueuedWork(t *testing.T) {
	for name, c := range map[string]struct {
		host, here float64
		deploy     bool
		stays      bool
	}{
		"host has a long queue": {host: 11, stays: true},
		"host busy, short":      {host: 2},
		"both have long queues": {host: 11, here: 8},
		"a gate of a deploy":    {host: 11, deploy: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			p.withHostQueue(t, c.host)
			if c.here > 0 {
				queueHere(t, c.here)
			}
			if c.deploy {
				t.Setenv(loadgate.EnvQueueFirst, "deploy")
			}
			step := func(text string) config.Step {
				return config.Step{Argv: []string{"sh", "-c", text}, Source: text}
			}
			cfg := &config.Config{
				GoFmt: config.GoFmt{Enabled: new(false)},
				GoVet: config.GoVet{Enabled: new(false)},
				Gate:  []config.Step{step("echo own"), {Task: "check"}, {Task: "more"}},
				Tasks: map[string]*config.Task{
					"check": {Heavy: true, Run: []config.Step{step("echo check")}},
					"more":  {Heavy: true, Run: []config.Step{step("echo more")}},
				},
			}
			var stdout, stderr bytes.Buffer
			if err := p.runner(cfg, &stdout, &stderr).Gate(context.Background()); err != nil {
				t.Fatalf("%v\n%s", err, stderr.String())
			}
			sent, here := p.sent(t), readGateRecord(t).Here
			if !c.stays {
				if !strings.Contains(sent, "echo check") || !strings.Contains(sent, "echo more") || strings.Contains(here, "work queued") {
					t.Errorf("sent %q, here %q; want both tasks on the host\n%s", sent, here, stderr.String())
				}
				return
			}
			if sent != "" || p.admitted != 1 || here != "hostA has much more work queued" {
				t.Errorf("sent %q, admitted here %d times, here %q; want the whole gate here under one admission\n%s", sent, p.admitted, here, stderr.String())
			}
			if want := "graft: gate: heavy, on this machine whole: hostA has 11m0s of work queued, this machine 0s"; !strings.Contains(stderr.String(), want) {
				t.Errorf("the line does not say why:\n%s", stderr.String())
			}
			for _, out := range []string{"own\n", "check\n", "more\n"} {
				if !strings.Contains(stdout.String(), out) {
					t.Errorf("no output %q of a step:\n%s", out, stdout.String())
				}
			}
		})
	}
}

// TestGateCommandsNameTheMachine: the choice of a gate counts on the host what
// the split sends there, the steps of its tasks too, and not its own steps
// that run here; left here it costs all of them, staticcheck too.
func TestGateCommandsNameTheMachine(t *testing.T) {
	p := newPCFirst(t)
	step := func(text string) config.Step {
		return config.Step{Argv: []string{"sh", "-c", text}, Source: text}
	}
	r := p.runner(&config.Config{Tasks: map[string]*config.Task{
		"check": {Heavy: true, Deps: []string{"dep"}, Run: []config.Step{{Task: "inner"}}},
		"inner": {Heavy: true, Run: []config.Step{step("echo inner")}},
		"dep":   {Heavy: true, Remote: new(false), Run: []config.Step{step("echo dep")}},
		"light": {Run: []config.Step{step("echo light")}},
	}}, io.Discard, io.Discard)
	rh, err := userconfig.RemoteHeavySettings()
	if err != nil {
		t.Fatal(err)
	}
	r.remoteHeavy, r.userRemote = rh, true
	commands, err := r.gateCommands([]gateStep{
		{step: step("echo own"), task: &config.Task{}},
		{step: config.Step{Source: StaticcheckSource}, task: &config.Task{}},
		{step: config.Step{Source: GoFmtSource}, task: &config.Task{}},
		{step: config.Step{Task: "check"}},
		{step: config.Step{Task: "inner"}},
		{step: config.Step{Task: "light"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// On the host: staticcheck and inner. Here: the gate's own step and dep.
	own, whole := placedCost(commands, nil)
	if own != 2*stats.UnknownCoreS || whole != 4*stats.UnknownCoreS {
		t.Errorf("sent to the host %g core seconds, the whole %g; want 2 and 4 commands of %d", own, whole, stats.UnknownCoreS)
	}

	gate := make([]gateStep, 0, askedCostsMax+1)
	for i := range askedCostsMax {
		gate = append(gate, gateStep{step: step(fmt.Sprintf("echo own %d", i)), task: &config.Task{}})
	}
	commands, err = r.gateCommands(append(gate, gateStep{step: config.Step{Task: "inner"}}))
	if err != nil {
		t.Fatal(err)
	}
	if own, whole := placedCost(commands, nil); !commands[0].own || own != stats.UnknownCoreS || whole != (askedCostsMax+1)*stats.UnknownCoreS {
		t.Errorf("after %d steps of its own the gate sends %g core seconds of %g; want its task counted and asked first", askedCostsMax, own, whole)
	}
}

// TestStepCostKeyIsTheOneSent: the host is asked by the key it will keep the
// step by, whatever the command holds.
func TestStepCostKeyIsTheOneSent(t *testing.T) {
	keyOf := func(t *testing.T, p *pcFirst) string {
		t.Helper()
		_, sent, _ := strings.Cut(p.sent(t), costEnv+"=")
		if key, _, ok := strings.Cut(sent, " env "); ok {
			return key
		}
		t.Fatalf("no key was sent: %q", p.sent(t))
		return ""
	}
	asked := func(t *testing.T, p *pcFirst) (says func() string) {
		t.Helper()
		out := filepath.Join(t.TempDir(), "asked")
		p.withQueueCommand(t, `printf '%s' "$2" > '`+out+`'; echo '{"cores":1,"waits":[]}'`)
		return func() string {
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			key, err := url.QueryUnescape(string(data))
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := stats.ParseCostKey(key); !ok {
				t.Errorf("the host cannot read the key %q", key)
			}
			return key
		}
	}
	for name, step := range map[string]config.Step{
		"plain":   {Argv: []string{"sh", "-c", "echo x"}},
		"threads": {Argv: []string{"sh", "-c", "echo x{threads}"}},
		"shell":   {Shell: "echo x{threads}"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			says := asked(t, p)
			r := p.runner(&config.Config{Tasks: map[string]*config.Task{"check": {Heavy: true, Run: []config.Step{step}}}}, io.Discard, io.Discard)
			if err := r.Run(context.Background(), "check", nil); err != nil {
				t.Fatal(err)
			}
			if got, want := says(), keyOf(t, p); got != want {
				t.Errorf("asked for %q, sent %q", got, want)
			}
		})
	}
	t.Run("exec with an expansion", func(t *testing.T) {
		p := newPCFirst(t)
		says := asked(t, p)
		r := p.runner(&config.Config{}, io.Discard, io.Discard)
		r.ExecForm, r.ExecClass = "sh -c", "sh"
		if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "i=ax; echo ${i%x} pre{args}"}, true, false); err != nil {
			t.Fatal(err)
		}
		if got, want := says(), keyOf(t, p); got != want {
			t.Errorf("asked for %q, sent %q", got, want)
		}
	})
}

// TestStuckChoiceDoesNotHoldTheTask: a graft stopped while it chooses keeps the
// others for a moment only.
func TestStuckChoiceDoesNotHoldTheTask(t *testing.T) {
	p := newPCFirst(t)
	loadLock, err := LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(loadLock), 0o755); err != nil {
		t.Fatal(err)
	}
	stuck, err := lock.Acquire(context.Background(), filepath.Join(filepath.Dir(loadLock), "placed.json.lock"), time.Second, "graft test", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := stuck.Release(); err != nil {
			t.Error(err)
		}
	}()
	previous := hostQueueTimeout
	hostQueueTimeout = 200 * time.Millisecond
	defer func() { hostQueueTimeout = previous }()
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := r.chooseByQueue(ctx, queuedWork{Cores: 1}, 1, 1); err == nil || ctx.Err() != nil {
		t.Errorf("chose beside a stuck graft: %v, %v", err, ctx.Err())
	}
}

// TestPlacedCost: the machine that has run a command knows its cost, the
// dearer of two counts, and an unmarked part of unknown cost does not.
func TestPlacedCost(t *testing.T) {
	known := func(coreS float64) stats.CostForecast { return stats.CostForecast{CoreS: coreS, By: "step"} }
	unknown := stats.CostForecast{CoreS: stats.UnknownCoreS, By: stats.ForecastUnknown}
	commands := []placedCommand{
		{own: true, heavy: true, here: known(10)},
		{own: true, heavy: true, here: unknown},
		{heavy: true, here: unknown},
		{here: unknown},
		{here: known(3)},
	}
	own, whole := placedCost(commands, []stats.CostForecast{known(200), unknown, known(1000), unknown, unknown})
	if own != 200+stats.UnknownCoreS || whole != own+1000+3 {
		t.Errorf("cost = %v of its own, %v in all", own, whole)
	}
	if own, whole := placedCost(commands[:2], nil); own != 10+stats.UnknownCoreS || whole != own {
		t.Errorf("without an answer of the host the cost = %v, %v", own, whole)
	}
}

// TestPlacedTaskIsForgotten: once a placed task stands in a queue, only the
// queue counts it.
func TestPlacedTaskIsForgotten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "placed.json")
	now := time.Now()
	writeTestFile(t, path, fmt.Sprintf(`[{"at":%q,"host":"hostA","core_s":5},{"at":%q,"host":"hostA","core_s":7},{"at":%q,"core_s":9}]`,
		now.Add(-placedUnseen).Format(time.RFC3339Nano), now.Add(-time.Second).Format(time.RFC3339Nano), now.Add(time.Hour).Format(time.RFC3339Nano)))
	if got := recentlyPlaced(path, now); len(got) != 1 || got[0].CoreS != 7 {
		t.Errorf("recently placed = %v, want the one of 7 core seconds", got)
	}
	writeTestFile(t, path, "[{")
	if got := recentlyPlaced(path, now); got != nil {
		t.Errorf("a torn file gives %v, want nothing", got)
	}
}

// TestUnknownHostQueueSendsTheTask: a host that answers up but not queue, or
// whose graft is older, takes the task as without the setting; one that is down
// leaves it here.
func TestUnknownHostQueueSendsTheTask(t *testing.T) {
	for name, c := range map[string]struct{ script, says string }{
		"fails": {"echo no such command >&2; exit 2", "no such command"},
		"text":  {"echo queue", "does not print graft queue --json"},
		"older": {`echo '{"waits":[]}'`, "it is of an older version"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			p.withQueueCommand(t, c.script)
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "echo x"}, true, false); err != nil {
				t.Fatal(err)
			}
			if p.admitted != 0 || !strings.Contains(p.sent(t), "echo x") {
				t.Errorf("admitted here %d times, sent %q; want it on the host", p.admitted, p.sent(t))
			}
			if !strings.Contains(stderr.String(), "the queue of hostA is unknown, the task goes there: ") || !strings.Contains(stderr.String(), c.says) {
				t.Errorf("the reason is not said:\n%s", stderr.String())
			}
		})
	}
	t.Run("host down", func(t *testing.T) {
		p := newPCFirst(t)
		p.withHostQueue(t, 0)
		path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, path, strings.Replace(string(data), "/bin/true", "/bin/false", 1))
		r := p.runner(&config.Config{}, io.Discard, io.Discard)
		if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "echo x"}, true, false); err != nil {
			t.Fatal(err)
		}
		if p.admitted != 1 || p.sent(t) != "" {
			t.Errorf("admitted here %d times, sent %q; want it here", p.admitted, p.sent(t))
		}
	})
}

// TestExecStaysHereByQueuedWork: a graft exec left here by the queues waits for
// this machine's admission.
func TestExecStaysHereByQueuedWork(t *testing.T) {
	p := newPCFirst(t)
	p.withHostQueue(t, 30)
	var stdout bytes.Buffer
	r := p.runner(&config.Config{}, &stdout, io.Discard)
	r.Load = func() (userconfig.MachineLoad, error) { return userconfig.MachineLoad{Threads: 1}, nil }
	if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "echo here"}, true, false); err != nil {
		t.Fatal(err)
	}
	if p.admitted != 1 || p.sent(t) != "" || stdout.String() != "here\n" {
		t.Errorf("admitted here %d times, sent %q, printed %q; want it here", p.admitted, p.sent(t), stdout.String())
	}
}

// TestPartLeftHereQueuesInside: a part of an admitted task that the queues
// leave here waits for an admission of its own, in the graft of that task and
// in one its step starts; what the part starts goes under that admission.
func TestPartLeftHereQueuesInside(t *testing.T) {
	step := func(line string) config.Step { return config.Step{Argv: []string{"sh", "-c", line}} }
	tasks := map[string]*config.Task{
		"outer": {Heavy: true, Remote: new(false), Run: []config.Step{step("echo own"), {Task: "part"}}},
		"part":  {Heavy: true, Run: []config.Step{step("echo part"), {Task: "inner"}, step("echo rest")}},
		"inner": {Heavy: true, Run: []config.Step{step("echo inner")}},
	}
	load := func() (userconfig.MachineLoad, error) { return userconfig.MachineLoad{Threads: 1}, nil }
	t.Run("in one graft", func(t *testing.T) {
		p := newPCFirst(t)
		p.withHostQueue(t, 30)
		var stderr bytes.Buffer
		r := p.runner(&config.Config{Tasks: tasks}, io.Discard, &stderr)
		r.Load = load
		if err := r.Run(context.Background(), "outer", nil); err != nil {
			t.Fatalf("%v\n%s", err, stderr.String())
		}
		if p.sent(t) != "" || p.admitted != 2 || r.heavy != 0 {
			t.Errorf("sent %q, admitted here %d times, %d left running; want 2 admissions, of outer and part\n%s", p.sent(t), p.admitted, r.heavy, stderr.String())
		}
	})
	t.Run("in a graft of its step", func(t *testing.T) {
		p := newPCFirst(t)
		p.withHostQueue(t, 30)
		t.Setenv(AdmittedEnv, "1")
		var stderr bytes.Buffer
		r := p.runner(&config.Config{Tasks: tasks}, io.Discard, &stderr)
		r.Load, r.admitTask = load, nil // the real queue
		if err := r.Run(context.Background(), "part", nil); err != nil {
			t.Fatalf("%v\n%s", err, stderr.String())
		}
		path, err := stats.Path()
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(stats.AdmissionsPath(path))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(string(data), `"verdict":"admitted"`); p.sent(t) != "" || got != 1 {
			t.Errorf("sent %q, %d admissions; want the one of part\n%s", p.sent(t), got, stderr.String())
		}
	})
}
