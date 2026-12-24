package tasks

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestWorkerJobInStepRecords(t *testing.T) {
	for _, tc := range []struct {
		name   string
		job    string
		remote bool
		want   string
	}{
		{name: "local", job: "X", want: "X"},
		{name: "remote", job: "X", remote: true, want: "X"},
		{name: "unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPCFirst(t)
			t.Setenv(stats.EnvWorkerJob, "")
			t.Setenv("WORKER_JOB", tc.job)
			if tc.name == "unset" {
				t.Setenv("WORKER_JOB", "")
			}
			if err := stats.StartRun(); err != nil {
				t.Fatal(err)
			}
			r := p.runner(&config.Config{}, io.Discard, io.Discard)
			if tc.remote {
				queueWorker(t, p, "direct")
			}
			if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "true"}, tc.remote, false); err != nil {
				t.Fatalf("exec: %v", err)
			}
			got := stepRecords(t)
			if len(got) != 1 {
				t.Fatalf("step records: %+v", got)
			}
			if got[0].WorkerJob != tc.want {
				t.Fatalf("worker_job = %q, want %q (record: %+v)", got[0].WorkerJob, tc.want, got[0])
			}
		})
	}
}

func TestWorkerJobHostProcess(t *testing.T) {
	if want, child := os.LookupEnv("TEST_EXPECT_HOST_JOB"); child {
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		t.Setenv(loadgate.ProcEnv, t.TempDir())
		stageDir := t.TempDir()
		t.Setenv("J", stageDir)
		if err := os.WriteFile(stageDir+"/cmd", []byte("env\x00GRAFT_PLACEMENT=step:1\x00env\x00GRAFT_WORKER_JOB="+want+"\x00exec\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := stats.StartRun(); err != nil {
			t.Fatal(err)
		}
		if got := stats.WorkerJob(); got != "HOST" {
			t.Fatalf("host StartRun worker job = %q, want host fallback HOST", got)
		}
		t.Setenv(HeavyEnv, "local")
		t.Setenv(HeavyOriginEnv, "exec")
		t.Setenv(HeavyByEnv, os.Getenv(stats.EnvRun))
		root := t.TempDir()
		r := NewRunner(root, &config.Config{}, io.Discard, io.Discard)
		t.Cleanup(func() { _ = r.Close() })
		r.Stats = stats.NewRecorder(os.Stderr)
		if err := r.Exec(t.Context(), root, []string{"bash", "-c", `test -r "$J/cmd"`}, true, false); err != nil {
			t.Fatal(err)
		}
		r.Stats.Write(stats.CommandRecord(time.Now(), root, "", "exec", "exec", os.Getenv(stats.EnvRun), 0, 0, 0, 0, false))
		path, err := stats.Path()
		if err != nil {
			t.Fatal(err)
		}
		recs, _, err := stats.LoadTail(path, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range recs {
			if rec.Kind == stats.KindCommand && rec.WorkerJob != want {
				t.Fatalf("host command record=%+v, want worker_job %q", rec, want)
			}
			if rec.Kind == stats.KindCommand {
				return
			}
		}
		t.Fatalf("host command record missing; records=%+v", recs)
		return
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKER_JOB", "X")
	t.Setenv(stats.EnvWorkerJob, "")
	if err := stats.StartRun(); err != nil {
		t.Fatal(err)
	}
	host := exec.Command(bin, "-test.run=^TestWorkerJobHostProcess$")
	hostEnv := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "WORKER_JOB=") || strings.HasPrefix(entry, stats.EnvWorkerJob+"=") {
			continue
		}
		hostEnv = append(hostEnv, entry)
	}
	host.Env = append(hostEnv, "WORKER_JOB=HOST", "TEST_EXPECT_HOST_JOB=X", "XDG_CACHE_HOME="+t.TempDir())
	if out, err := host.CombinedOutput(); err != nil {
		t.Fatalf("host process: %v: %s", err, out)
	}
}
