package tasks

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestGateAdmissionPlacementReachesFirstNestedLocalStep(t *testing.T) {
	for _, split := range []bool{false, true} {
		name := "whole"
		if split {
			name = "split"
		}
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			m := newHeavyMachine(t, lateStart)
			if err := os.Remove(filepath.Join(m.procRoot, "self", "cgroup")); err != nil {
				t.Fatal(err)
			}
			off := false
			cfg := &config.Config{
				GoFmt: config.GoFmt{Enabled: &off},
				GoVet: config.GoVet{Enabled: &off},
				Gate: []config.Step{
					{Task: "check"},
					{Argv: []string{"test", "-s", "go.mod"}, Source: "second"},
				},
				Tasks: map[string]*config.Task{
					"check": {Heavy: true, Remote: &off, Run: []config.Step{{Argv: []string{"test", "-f", "go.mod"}, Source: "first"}}},
				},
			}
			if split {
				queueWorker(t, p, "direct")
				cfg.Tasks["before"] = &config.Task{Heavy: true, Run: []config.Step{{Argv: []string{"bash", "check.sh"}, Source: "before"}}}
				writeTestFile(t, filepath.Join(p.root, "check.sh"), "test -f go.mod\n")
				cfg.Gate = append([]config.Step{{Task: "before"}}, cfg.Gate...)
			}
			var log bytes.Buffer
			r := p.runner(cfg, io.Discard, &log)
			r.admitTask = nil
			r.Load = m.runner(&log).Load
			r.repoName = "testrepo"
			if err := r.Gate(context.Background()); err != nil {
				t.Fatalf("gate: %v\n%s", err, log.String())
			}
			gate := readGateRecord(t)
			matches := 0
			for _, step := range stepRecords(t) {
				if step.Step == "first" && step.Placement == gate.Placement {
					matches++
				}
			}
			path, err := stats.Path()
			if err != nil {
				t.Fatal(err)
			}
			report, err := stats.LoadAdmissions(path, time.Time{}, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if matches != 1 || report.Groups["C2"].Tickets != 1 || report.Unlinked != 0 {
				t.Fatalf("first-step matches=%d, C2=%d, U=%d, unlinked=%d; want 1, 1, 0, 0; balance=%v", matches, report.Groups["C2"].Tickets, report.Groups["U"].Tickets, report.Unlinked, report.Check())
			}
		})
	}
}
