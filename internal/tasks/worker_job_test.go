package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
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
			t.Setenv("WORKER_JOB", tc.job)
			if tc.name == "unset" {
				if err := os.Unsetenv("WORKER_JOB"); err != nil {
					t.Fatal(err)
				}
			}
			r := p.runner(&config.Config{}, io.Discard, io.Discard)
			if tc.remote {
				queueWorker(t, p, "direct")
			}
			if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "true"}, tc.remote, false); err != nil {
				t.Fatalf("exec: %v", err)
			}
			path, err := stats.Path()
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var got []map[string]json.RawMessage
			for line := range bytes.SplitSeq(data, []byte{'\n'}) {
				var rec map[string]json.RawMessage
				if len(line) == 0 {
					continue
				}
				if err := json.Unmarshal(line, &rec); err != nil {
					t.Fatal(err)
				}
				if string(rec["kind"]) == `"step"` {
					got = append(got, rec)
				}
			}
			if len(got) != 1 {
				t.Fatalf("step records: %+v", got)
			}
			var job string
			if raw, ok := got[0]["worker_job"]; ok {
				if err := json.Unmarshal(raw, &job); err != nil {
					t.Fatal(err)
				}
			}
			if job != tc.want {
				t.Fatalf("worker_job = %q, want %q (record: %+v)", job, tc.want, got[0])
			}
			if tc.want == "" {
				if _, ok := got[0]["worker_job"]; ok {
					t.Fatalf("unset worker job was written: %+v", got[0])
				}
			}
		})
	}
}
