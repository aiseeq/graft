package tasks

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestWorkerPlacementCommand(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{Run: []string{"worker", "pc", "--tree", config.RootPlaceholder, "--"}}
	r.userRemote = true
	f := &frame{remote: true}
	r.frames = []*frame{f}
	t.Setenv(placementEnv, "")
	t.Setenv("J", t.TempDir())
	outer := []string{"bash", "-c", `mapfile -d '' -t cmd <"$J/cmd"`}
	if got, err := workerTicket(outer); err != nil || got != nil {
		t.Fatalf("older worker: %+v, %v", got, err)
	}
	for _, attempt := range []int{1, 3} {
		cmd := r.remoteCmd(t.Context(), exec.Command("go", "vet", "./..."), nil, nil, "")
		key := f.placement.last
		want := placementEnv + "=" + key.StepID + ":" + strconv.Itoa(attempt)
		if key.StepID == "" || key.Attempt != attempt || !slices.Contains(cmd.Args, want) || !slices.Contains(cmd.Env, want) {
			t.Fatalf("worker did not carry %q for attempt %d", want, key.Attempt)
		}
		payload := cmd.Args[len(r.remoteHeavy.Run):]
		path := filepath.Join(os.Getenv("J"), "cmd")
		writeTestFile(t, path, strings.Join(payload, "\x00")+"\x00")
		if got, err := workerTicket(outer); err != nil || got == nil || got.key != key {
			t.Fatalf("outer admission got %+v, want %+v", got, key)
		}
		writeTestFile(t, path, "env\x00other=x\x00"+want+"\x00")
		if got, err := workerTicket(outer); err != nil || got != nil {
			t.Fatalf("accepted unrelated argument: %+v", got)
		}
		if attempt == 1 {
			r.localPlacement()
		}
	}
}

func TestRemoteCommandPassesGraftWorkerJobOnly(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{Run: []string{"worker", "pc", "--tree", config.RootPlaceholder, "--"}}
	r.userRemote = true
	r.frames = []*frame{{remote: true}}
	t.Cleanup(func() {
		if err := stats.StartRun(); err != nil {
			t.Errorf("restore stats environment: %v", err)
		}
	})
	t.Setenv("WORKER_JOB", "HOST")
	t.Setenv(stats.EnvWorkerJob, "X")
	if err := stats.StartRun(); err != nil {
		t.Fatal(err)
	}
	cmd := r.remoteCmd(t.Context(), exec.Command("go", "vet", "./..."), nil, nil, "")
	want := stats.EnvWorkerJob + "=X"
	if !slices.Contains(cmd.Args, want) {
		t.Fatalf("remote command lacks coordinator identity %q: %q", want, cmd.Args)
	}
	if slices.Contains(cmd.Args, "WORKER_JOB=X") || slices.Contains(cmd.Args, "WORKER_JOB=HOST") {
		t.Fatalf("remote command exported host WORKER_JOB: %q", cmd.Args)
	}
}

func TestStagedWorkerJob(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{Run: []string{"worker", "pc", "--tree", config.RootPlaceholder, "--"}}
	r.userRemote = true
	r.frames = []*frame{{remote: true}}
	outer := []string{"bash", "-c", `mapfile -d '' -t cmd <"$J/cmd"`}
	t.Setenv("J", t.TempDir())
	t.Setenv(placementEnv, "")
	for _, tc := range []struct {
		name          string
		data          string
		wantPlacement string
		wantWorkerJob string
	}{
		{name: "present", data: "env\x00" + placementEnv + "=synthetic:1\x00env\x00GRAFT_WORKER_JOB=X\x00", wantPlacement: "synthetic:1", wantWorkerJob: "X"},
		{name: "absent", data: "env\x00" + placementEnv + "=synthetic:1\x00env\x00GRAFT_HEAVY=local\x00", wantPlacement: "synthetic:1"},
		{name: "truncated", data: "env\x00" + placementEnv + "=synthetic:1\x00env\x00GRAFT_WORKER_JOB=X", wantPlacement: "synthetic:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeTestFile(t, filepath.Join(os.Getenv("J"), "cmd"), tc.data)
			placement, job, continues, _, err := stagedWorkerValues(outer)
			if err != nil || placement != tc.wantPlacement || job != tc.wantWorkerJob || continues != "" {
				t.Fatalf("staged values=(%q, %q, %q), err=%v; want (%q, %q, empty)", placement, job, continues, err, tc.wantPlacement, tc.wantWorkerJob)
			}
		})
	}
}

func TestWorkerPlacementAdmission(t *testing.T) {
	p := newPCFirst(t)
	t.Setenv(HeavyEnv, "local")
	t.Setenv(HeavyOriginEnv, "exec")
	t.Setenv(placementEnv, "synthetic:7")
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.admitTask = nil
	// A load refusal also records its key. Exercise the same admission
	// path as the outer wrapper without requiring a healthy host.
	err := r.Exec(t.Context(), p.root, []string{"sh", "-c", "test -f go.mod"}, true, false)
	path, pathErr := stats.Path()
	if pathErr != nil {
		t.Fatal(pathErr)
	}
	data, readErr := os.ReadFile(filepath.Join(filepath.Dir(path), "admissions.jsonl"))
	if readErr != nil {
		t.Fatalf("journal: %v, exec: %v", readErr, err)
	}
	var key struct {
		stats.Placement
		Verdict string `json:"verdict"`
	}
	if e := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &key); e != nil || key.StepID != "synthetic" || key.Attempt != 7 || (key.Verdict != "admitted" && key.Verdict != "refused") {
		t.Fatalf("admission key %+v (%v), exec: %v", key, e, err)
	}
}

func TestWorkerPlacementQueueBounds(t *testing.T) {
	start := time.Unix(0, 0).UTC()
	local := stats.NewWaitSpan(start.Add(10*time.Second), start.Add(20*time.Second), "queue")
	s := stats.WorkerStatus{QueueWaitMS: 10000, Started: true, Reason: "ok", QueueAt: local.Start.Format(time.RFC3339Nano), QueueEnd: local.End.Format(time.RFC3339Nano)}
	cmd := exec.Command("worker", "pc")
	r := &Runner{remoteStatuses: map[*exec.Cmd]remoteWorkerStatusResult{cmd: {valid: true, status: s, waitEnd: local.End}}}
	use := stats.Usage{WaitSpans: []stats.WaitSpan{local, stats.NewWaitSpan(start, local.Start, WhyHost)}}
	var code int
	var reason string
	var err error
	r.applyRemoteWorkerStatus(cmd, &use, start, &code, &reason, &err)
	if err != nil || use.Wait != 10*time.Second {
		t.Fatalf("transport entered union: %s (%v)", use.Wait, err)
	}
	s.QueueAt = ""
	rec := stats.Record{Host: "pc"}
	p := stepPlacement{status: &s, waitEnd: local.End}
	p.fill(&rec)
	if len(rec.HostWaits) != 0 {
		t.Fatal("exported a guessed interval")
	}
}

func TestWorkerPlacementReceipt(t *testing.T) {
	ready := time.Unix(20, 0).UTC()
	returned := ready.Add(40 * time.Second)
	for _, tc := range []struct {
		ready, started bool
		end            time.Time
	}{{true, true, ready}, {true, false, ready}, {false, false, returned}, {false, true, time.Time{}}} {
		c := &workerControl{}
		if tc.ready {
			c.readyAt.Store(&ready)
		}
		cmd := exec.Command("worker", "pc")
		s := stats.WorkerStatus{Started: tc.started, QueueWaitMS: 10000}
		f := &frame{remote: true}
		r := &Runner{frames: []*frame{f}, remoteStatuses: map[*exec.Cmd]remoteWorkerStatusResult{cmd: {valid: true, status: s}}}
		r.observeWorkerReply(cmd, c, returned)
		r.workerPlacement(cmd, c)
		rec := stats.Record{Host: "pc"}
		f.placement.fill(&rec)
		if !rec.HostWaitEnd.Equal(tc.end) || rec.Control.Ready != tc.ready {
			t.Fatalf("receipt %+v: %+v", tc, rec)
		}
		if tc.end.IsZero() {
			if len(rec.HostWaits) != 0 {
				t.Fatalf("payload completion used as queue end: %+v", rec)
			}
		} else if len(rec.HostWaits) != 1 || !rec.HostWaits[0].End.Equal(tc.end) || !rec.HostWaits[0].Start.Equal(tc.end.Add(-10*time.Second)) {
			t.Fatalf("wrong local span for %+v: %+v", tc, rec.HostWaits)
		}
	}
}
