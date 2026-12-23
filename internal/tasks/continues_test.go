package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// stagingArgv is how a worker runs the command it staged in $J/cmd: started
// appears just before the command does.
var stagingArgv = []string{"bash", "-c", `mapfile -d '' -t cmd <"$J/cmd"; : >"$J/started"; exec "${cmd[@]}"`}

// continueHosts are the machine that sends steps and the one that runs them.
type continueHosts struct {
	*pcFirst
	m   *heavyMachine
	log bytes.Buffer
}

func newContinueHosts(t *testing.T) *continueHosts {
	h := &continueHosts{pcFirst: newPCFirst(t), m: newHeavyMachine(t, lateStart)}
	// The quiet samples of the machine, without a systemd scope.
	if err := os.Remove(filepath.Join(h.m.procRoot, "self", "cgroup")); err != nil {
		t.Fatal(err)
	}
	h.m.write(t, "meminfo", "MemTotal: 32000000 kB\nMemAvailable: 20000000 kB\nDirty: 1024 kB\nWriteback: 0 kB\n")
	t.Setenv(placementEnv, "")
	resetLastRemoteStep(t)
	return h
}

func resetLastRemoteStep(t *testing.T) {
	old := swapLastRemoteStep("")
	t.Cleanup(func() { swapLastRemoteStep(old) })
}

// sender is a Runner whose steps go to the host.
func (p *pcFirst) sender() *Runner {
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{Run: []string{"worker", "pc", "--"}}
	r.frames = []*frame{{remote: true}}
	return r
}

// send builds the worker command of a new step of r.
func send(t *testing.T, r *Runner, argv ...string) *exec.Cmd {
	t.Helper()
	r.frames[0].placement = stepPlacement{}
	return r.remoteCmd(t.Context(), exec.Command(argv[0], argv[1:]...), nil, nil, "")
}

func continuesOf(cmd *exec.Cmd) string {
	for _, arg := range cmd.Args {
		if id, ok := strings.CutPrefix(arg, continuesEnv+"="); ok {
			return id
		}
	}
	return ""
}

// receive runs the sent command as the worker of the host does, by argv.
func (h *continueHosts) receive(t *testing.T, ctx context.Context, cmd *exec.Cmd, argv []string) error {
	t.Helper()
	job := t.TempDir()
	writeTestFile(t, filepath.Join(job, "cmd"), strings.Join(cmd.Args[len([]string{"worker", "pc", "--"}):], "\x00")+"\x00")
	t.Setenv("J", job)
	t.Setenv(HeavyEnv, "local")
	t.Setenv(HeavyOriginEnv, "exec")
	defer func() {
		t.Setenv(HeavyEnv, "")
		t.Setenv(HeavyOriginEnv, "")
	}()
	pc := h.runner(&config.Config{}, io.Discard, &h.log)
	pc.admitTask = nil
	pc.Load = func() (userconfig.MachineLoad, error) {
		l, err := h.m.runner(&h.log).Load()
		l.Continue = new(userconfig.DefaultContinue)
		return l, err
	}
	return pc.Exec(ctx, h.root, argv, true, false)
}

func (h *continueHosts) marks(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(h.m.cache, "graft", "continues", "*.mark"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range files {
		files[i] = strings.TrimSuffix(filepath.Base(files[i]), ".mark")
	}
	return files
}

// admittedPast tells of every admission of the host whether it was a pass.
func (h *continueHosts) admittedPast(t *testing.T) (passes []bool) {
	t.Helper()
	for line := range strings.Lines(readTestFile(t, filepath.Join(h.m.cache, "graft", "admissions.jsonl"))) {
		var rec struct {
			Verdict   string
			Continues bool
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Verdict != "admitted" {
			t.Fatalf("admission %s: %v", line, err)
		}
		passes = append(passes, rec.Continues)
	}
	return passes
}

// TestContinuesAfterFailedOrCancelledStep: a check can go on after a step
// that failed or was stopped, so either leaves its mark.
func TestContinuesAfterFailedOrCancelledStep(t *testing.T) {
	h := newContinueHosts(t)
	r := h.sender()
	failed := send(t, r, "sh", "-c", "exit 3")
	if err := h.receive(t, t.Context(), failed, stagingArgv); err == nil {
		t.Fatal("the failed step passed")
	}
	id := r.frames[0].placement.last.StepID
	if got := h.marks(t); !slices.Equal(got, []string{id}) {
		t.Fatalf("marks after a failed step %q, want %q\n%s", got, id, h.log.String())
	}
	r.noteRemoteStep(failed)

	running := filepath.Join(t.TempDir(), "running")
	stopped := send(t, r, "sh", "-c", `: >"$0"; exec sleep 30`, running)
	if continuesOf(stopped) != id {
		t.Fatalf("the step after a failed one continues %q, want %q", continuesOf(stopped), id)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(running); err == nil {
				cancel() // what SIGTERM does to the graft of the host
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if err := h.receive(t, ctx, stopped, stagingArgv); err == nil {
		t.Fatal("the stopped step passed")
	}
	if got, want := h.marks(t), r.frames[0].placement.last.StepID; !slices.Equal(got, []string{want}) {
		t.Fatalf("marks after a stopped step %q, want %q\n%s", got, want, h.log.String())
	}
	if got := h.admittedPast(t); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("passes %v, want the second step alone\n%s", got, h.log.String())
	}
}

// TestContinuesNotStartedLeavesNoMark: neither a step the worker gave up
// before its command ran, nor one whose program is missing, has ended.
func TestContinuesNotStartedLeavesNoMark(t *testing.T) {
	h := newContinueHosts(t)
	r := h.sender()
	for name, argv := range map[string][]string{
		"cancelled before the command": {"bash", "-c", `[ -f "$J/cmd" ] && exit 125`},
		"no program":                   {filepath.Join(t.TempDir(), "missing")},
	} {
		cmd := send(t, r, "true")
		if name == "no program" {
			t.Setenv(placementEnv, "synthetic:1")
		}
		if err := h.receive(t, t.Context(), cmd, argv); err == nil {
			t.Errorf("%s: the step passed", name)
		}
		t.Setenv(placementEnv, "")
		if got := h.marks(t); len(got) != 0 {
			t.Errorf("%s: marks %q", name, got)
		}
	}

	// The sender learns of it by the status of the worker.
	for name, status := range map[string]remoteWorkerStatusResult{
		"not started": {valid: true},
		"started":     {valid: true, status: stats.WorkerStatus{Started: true}},
		"no status":   {},
	} {
		cmd := send(t, r, "true")
		r.remoteStatuses = map[*exec.Cmd]remoteWorkerStatusResult{cmd: status}
		r.noteRemoteStep(cmd)
		if got := continuesOf(send(t, r, "true")); (got == "") != (name == "not started") {
			t.Errorf("%s: the next step continues %q", name, got)
		}
	}
}

// TestContinuesNestedAndParallel: a graft inside a step takes no part, and of
// two parallel steps of one process a single one continues the last.
func TestContinuesNestedAndParallel(t *testing.T) {
	h := newContinueHosts(t)
	r := h.sender()
	first := send(t, r, "true")
	if err := h.receive(t, t.Context(), first, stagingArgv); err != nil {
		t.Fatalf("first step: %v\n%s", err, h.log.String())
	}
	id := r.frames[0].placement.last.StepID
	r.noteRemoteStep(first)

	senders := []*Runner{h.sender(), h.sender()}
	next := make([]*exec.Cmd, len(senders))
	var wg sync.WaitGroup
	for i, sender := range senders {
		wg.Go(func() {
			next[i] = sender.remoteCmd(context.Background(), exec.Command("true"), nil, nil, "")
		})
	}
	wg.Wait()
	got := []string{continuesOf(next[0]), continuesOf(next[1])}
	slices.Sort(got)
	if !slices.Equal(got, []string{"", id}) {
		t.Fatalf("two parallel steps continue %q, want %q once", got, id)
	}

	// The environment of a step on the host: nothing in it is a sent step.
	t.Setenv(HeavyOriginEnv, "host")
	t.Setenv("J", t.TempDir())
	writeTestFile(t, filepath.Join(os.Getenv("J"), "cmd"), strings.Join(next[0].Args[3:], "\x00")+"\x00")
	if step, err := workerTicket(stagingArgv); err != nil || step != nil {
		t.Fatalf("a graft inside a step is a sent step itself: %+v, %v", step, err)
	}
}

// TestContinuesNotInStepEnv: the name of the last step reaches the admission
// of the host and no command, by the prefix and by the environment alike.
func TestContinuesNotInStepEnv(t *testing.T) {
	h := newContinueHosts(t)
	t.Setenv(PassEnvEnv, continuesEnv)
	t.Setenv(continuesEnv, "callers")
	env, err := BaseEnv()
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, continuesEnv+"=") }) {
		t.Error("the environment of the steps has it")
	}

	swapLastRemoteStep("previous_step")
	r := h.sender()
	check := `test -z "${GRAFT_CONTINUES+x}"`
	cmd := r.remoteCmd(t.Context(), exec.Command("sh", "-c", check), nil, map[string]string{continuesEnv: "tasks"}, "")
	var sent []string
	for _, arg := range cmd.Args {
		if strings.HasPrefix(arg, continuesEnv+"=") {
			sent = append(sent, arg)
		}
	}
	if !slices.Equal(sent, []string{continuesEnv + "=previous_step"}) {
		t.Fatalf("sent %q", sent)
	}
	payload := exec.Command(cmd.Args[3], cmd.Args[4:]...)
	if out, err := payload.CombinedOutput(); err != nil {
		t.Fatalf("the command sees it: %v\n%s", err, out)
	}
	repeat := r.remoteCmd(t.Context(), exec.Command("true"), nil, nil, "")
	swapLastRemoteStep("other_step")
	again := r.remoteCmd(t.Context(), exec.Command("true"), nil, nil, "")
	if continuesOf(repeat) != "" || continuesOf(again) != "" {
		t.Errorf("repeats of a step continue %q and %q", continuesOf(repeat), continuesOf(again))
	}
}

// TestContinuesStagedPrefix: the host reads the word wherever the sender may
// put it, and takes a wrong one for none.
func TestContinuesStagedPrefix(t *testing.T) {
	t.Setenv("J", t.TempDir())
	for _, name := range []string{placementEnv, continuesEnv, stats.EnvWorkerJob, HeavyOriginEnv} {
		t.Setenv(name, "")
	}
	id := strings.Repeat("s", 64)
	key, job, word := "env\x00"+placementEnv+"="+id+":1\x00", "env\x00"+stats.EnvWorkerJob+"="+strings.Repeat("j", 200)+"\x00", "env\x00"+continuesEnv+"="
	wrapper := "sh\x00-c\x00" + hostEnvScript + "\x00graft-host-env\x00"
	for _, tc := range []struct{ name, data, want string }{
		{"after the job, in the wrapper", wrapper + key + job + word + id + "\x00", id},
		{"without a job", key + word + "previous\x00", "previous"},
		{"none", key + job + "env\x00-u\x00", ""},
		{"path", key + word + "../previous\x00", ""},
		{"too long", key + word + id + "s\x00", ""},
		{"cut", key + word + "previous", ""},
		{"in the command", key + "env\x00A=b\x00" + word + "previous\x00", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(stats.EnvWorkerJob, "")
			writeTestFile(t, filepath.Join(os.Getenv("J"), "cmd"), tc.data)
			step, err := workerTicket(stagingArgv)
			if err != nil || step == nil || step.key.StepID != id || step.continues != tc.want || step.started != filepath.Join(os.Getenv("J"), "started") {
				t.Fatalf("step %+v, %v; want to continue %q", step, err, tc.want)
			}
		})
	}
}

// TestGateLocalChecksBeforeVet: lex and gofmt run here before the steps of
// the host when a staticcheck goes there, and in their old places when not.
func TestGateLocalChecksBeforeVet(t *testing.T) {
	vet := []string{GoVetSource, GoVetSource + " (sub)", GoFixSource, GoFixSource + " (sub)"}
	for _, tc := range []struct {
		name   string
		onHost bool
		want   []string
	}{
		{"staticcheck on the host", true, slices.Concat([]string{LexOutputsSource, GoFmtSource}, vet, []string{staticcheckSubStep, staticcheckStep})},
		{"nothing to check", false, slices.Concat(vet, []string{LexOutputsSource, staticcheckStep, staticcheckSubStep, GoFmtSource})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStaticcheckGate(t)
			codex := t.TempDir()
			writeTestFile(t, filepath.Join(codex, "manifest", "built.yaml"), "")
			writeTestFile(t, filepath.Join(codex, "bin", "lex"), "#!/bin/sh\n")
			t.Setenv("PATH", filepath.Join(codex, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
			writeTestFile(t, filepath.Join(g.root, "built.md"), "<!-- lex: built from "+codex+"/manifest/built.yaml -->\ntext\n")
			g.cfg.GoFmt.Enabled = nil
			if tc.onHost {
				g.changeSub(t)
			}
			var out, log bytes.Buffer
			if err := g.runner(g.cfg, &out, &log).Gate(t.Context()); err != nil {
				t.Fatalf("gate: %v\n%s", err, log.String())
			}
			var got []string
			for line := range strings.Lines(out.String()) {
				if step, ok := strings.CutPrefix(line, "graft: gate "); ok {
					if _, step, ok := strings.Cut(strings.TrimSpace(step), ": "); ok {
						got = append(got, step)
					}
				}
			}
			if !slices.Equal(got, tc.want) || g.admitted != 0 {
				t.Fatalf("order %q, want %q; admitted here %d\n%s", got, tc.want, g.admitted, log.String())
			}
		})
	}
}

// TestCachedTaskNeverQueues: a task the cache answers for neither waits here
// nor goes to the host.
func TestCachedTaskNeverQueues(t *testing.T) {
	p := newPCFirst(t)
	cfg, err := config.Parse([]byte("schema: 1\nversion: {mode: none}\ntasks:\n  unit:\n    heavy: true\n    cache: tree\n    run: [[\"true\"]]\n"))
	if err != nil {
		t.Fatal(err)
	}
	gitCommitAll(t, p.root)
	for run := range 2 {
		var log bytes.Buffer
		r := p.runner(cfg, &log, &log)
		r.GraftVersion = "test"
		if err := r.Run(t.Context(), "unit", nil); err != nil {
			t.Fatalf("run %d: %v\n%s", run, err, log.String())
		}
		if p.callCount(t)+p.admitted != 1 {
			t.Fatalf("run %d: host calls %d, admitted here %d; want one run in all\n%s", run, p.callCount(t), p.admitted, log.String())
		}
	}
}

func gitCommitAll(t *testing.T, root string) {
	t.Helper()
	for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-qm", "base"}} {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}
