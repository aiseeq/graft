package tasks

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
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
		return host.costKey(&frame{task: ExecTask, program: "bash", worker: step, argv: outer})
	}
	want := stats.NewCostKey(r.profile(r.frames[0]), []string{"go", "test", "./a"})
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
		f := &frame{task: "test", releaseAdmission: func() error { return nil }}
		r.forecastCost(f)
		if err := r.recordCost(f, &rec, use); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	if rec := run(stats.Record{Interrupted: true}); rec.CoreS != 0 || rec.ForecastBy != "none" {
		t.Errorf("interrupted: cost %g, forecast by %q", rec.CoreS, rec.ForecastBy)
	}
	if rec := run(stats.Record{Host: "hostA"}); rec.CoreS != 0 || rec.ForecastBy != "" {
		t.Errorf("done on a host: cost %g, forecast by %q", rec.CoreS, rec.ForecastBy)
	}
	if rec := run(stats.Record{}); rec.CoreS != 100 || rec.ForecastBy != "none" {
		t.Errorf("the first whole run: cost %g, forecast by %q; want 100 by none", rec.CoreS, rec.ForecastBy)
	}
	if rec := run(stats.Record{}); rec.ForecastCoreS != 100 || rec.ForecastBy != "profile" {
		t.Errorf("the next run: forecast %g by %q; want 100 by profile", rec.ForecastCoreS, rec.ForecastBy)
	}
}
