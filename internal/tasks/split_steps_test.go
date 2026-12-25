package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestSplitGateNestedRemoteStepsRecordHostPlacement(t *testing.T) {
	remote := true
	r := busyGateRunner(t)
	r.repoName = "repo"
	r.remoteHeavy = &config.RemoteHeavy{Host: "pc"}
	const one = "go test -json -p {threads} ./one"
	const two = "go test -json -p {threads} ./two"
	r.Config.Tasks = map[string]*config.Task{
		"smoke": {Run: []config.Step{{Task: "smoke-go"}}},
		"smoke-go": {Remote: &remote, Run: []config.Step{
			{Source: one, Argv: strings.Fields(one)},
			{Source: two, Argv: strings.Fields(two)},
		}},
	}
	for _, source := range []string{one, two} {
		step := config.Step{Source: source, Argv: strings.Fields(source)}
		remote, reason, err := r.gateStepPlacement(step, r.Config.Tasks["smoke-go"], "smoke-go", false)
		if err != nil || !remote || reason != "" {
			t.Errorf("nested step %q placement = (%v, %q, %v), want host placement", source, remote, reason, err)
		}
		r.frames = []*frame{{task: stats.GateTask}, {task: "smoke"}, {task: "smoke-go", remote: true}}
		r.recordStep(source, stats.Usage{Wall: time.Second}, 0, "")
	}
	records := readNestedGateStepRecords(t)
	if len(records) != 2 {
		t.Fatalf("recorded nested steps = %d, want 2", len(records))
	}
	for _, rec := range records {
		if rec.Host != "pc" || rec.Here != "" {
			t.Errorf("nested step %q stats placement = host %q, here %q; want host decision", rec.Step, rec.Host, rec.Here)
		}
	}
}

func TestSplitGateNestedStepUsesThreadsAtItsPlacement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		want   string
		remote bool
	}{
		{name: "remote host", want: "7", remote: true},
		{name: "here", want: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := busyGateRunner(t)
			stderr := &bytes.Buffer{}
			r.Stderr = stderr
			r.repoName = "repo"
			capture := filepath.Join(t.TempDir(), "remote-argv")
			r.remoteHeavy = &config.RemoteHeavy{
				Host: "pc", Threads: 7,
				Run: []string{"sh", "-c", "printf '%s\\n' \"$@\" > " + capture + "; case \"$*\" in *'false 7'*) exit 3;; esac", "sh", "{root}"},
			}
			task := &config.Task{Remote: &tc.remote, Run: []config.Step{{Source: "printf %s {threads}", Shell: "printf %s {threads}"}}}
			r.Config.Tasks = map[string]*config.Task{"smoke-go": task}
			r.gateSplit = true
			f := r.begin(context.Background(), "smoke-go")
			if err := r.steps(f.ctx, "smoke-go", task, nil); err != nil {
				t.Fatalf("nested steps: %v", err)
			}
			r.end(f, nil)

			records := readNestedGateStepRecords(t)
			if len(records) != 1 {
				t.Fatalf("recorded nested steps = %d, want 1", len(records))
			}
			if records[0].Step != "printf %s "+tc.want {
				t.Errorf("recorded step = %q, want command with %s threads", records[0].Step, tc.want)
			}
			if tc.remote {
				argv, err := os.ReadFile(capture)
				if err != nil {
					t.Fatalf("read remote argv: %v", err)
				}
				if !strings.Contains(string(argv), "printf %s 7") {
					t.Errorf("remote host command %q does not contain host thread count 7", argv)
				}
			} else if _, err := os.Stat(capture); !os.IsNotExist(err) {
				t.Errorf("remote host command ran for local placement: stat err %v", err)
			}
			if !strings.Contains(stderr.String(), "graft: smoke-go: printf %s "+tc.want) {
				t.Errorf("step log %q does not name the command with %s threads", stderr.String(), tc.want)
			}

			task.Run = []config.Step{{Source: "false {threads}", Shell: "false {threads}"}}
			f = r.begin(context.Background(), "smoke-go")
			err := r.steps(f.ctx, "smoke-go", task, nil)
			r.end(f, err)
			if err == nil || !strings.Contains(err.Error(), `failed at "false `+tc.want+`"`) {
				t.Errorf("error %v does not name the failed command with %s threads", err, tc.want)
			}
		})
	}
}

// The gate prints a numbered line for each of its own steps; a second one
// naming the same command is noise.
func TestSplitGateOwnStepsAreNamedOnce(t *testing.T) {
	r := busyGateRunner(t)
	stderr := &bytes.Buffer{}
	r.Stderr = stderr
	r.repoName = "repo"
	r.remoteHeavy = &config.RemoteHeavy{Host: "pc", Threads: 7, Run: []string{"true"}}
	r.gateSplit = true
	f := r.begin(context.Background(), stats.GateTask)
	err := r.step(f.ctx, config.Step{Source: "printf %s {threads}", Shell: "printf %s {threads}"}, &config.Task{}, nil, "", false)
	r.end(f, err)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "graft: gate: printf") {
		t.Errorf("the gate named its step again:\n%s", stderr)
	}
}

func readNestedGateStepRecords(t *testing.T) []stats.Record {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []stats.Record
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec stats.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind == stats.KindStep && rec.Profile == "repo:smoke-go" {
			records = append(records, rec)
		}
	}
	return records
}
