package tasks

import (
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestInstallGateNestedWaitIsInParentRecordAndHistory(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root, _, _, _ := snapshotProject(t, nil)
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	const waited = 40 * time.Millisecond
	parent := &Runner{
		Root: root, Repo: repo, Config: &config.Config{}, Stats: stats.NewRecorder(io.Discard),
		Stderr: io.Discard, Stdout: io.Discard, noRepoName: true,
		installGateRunMu: make(chan struct{}, 1),
	}
	parent.InstallGate = func(ctx context.Context, _ *gitx.Repo) error {
		var child *Runner
		child = &Runner{
			Root: root,
			Config: &config.Config{Tasks: map[string]*config.Task{
				"gate-child": {Run: []config.Step{{ServiceAction: "wait"}}},
			}},
			Stderr: io.Discard, Stdout: io.Discard, done: map[string]bool{},
			Service: func(context.Context, string, string) error {
				time.Sleep(waited)
				child.Waited(WhyLock, waited)
				return nil
			},
		}
		return child.Run(ctx, "gate-child", nil)
	}

	f := parent.begin(context.Background(), "install")
	if err := parent.runInstallGate(context.Background()); err != nil {
		t.Fatal(err)
	}
	use := parent.end(f, nil)
	if use.Wait < waited-5*time.Millisecond {
		t.Fatalf("install usage wait = %s, want at least %s", use.Wait, waited-5*time.Millisecond)
	}
	rec, ok := parent.Stats.LastTask("install")
	if !ok || rec.WaitS < (waited-5*time.Millisecond).Seconds() {
		t.Fatalf("install stats record = %+v, found=%v; want nested wait", rec, ok)
	}
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Clean(rec.Repo)
	if key == "." || key == "" {
		key = rec.Project
	}
	history, err := stats.LoadHeavyHistory(path, "task", key+"\x00install", time.Now().Add(time.Minute))
	if err != nil || len(history) != 1 {
		t.Fatalf("install history = %+v, %v", history, err)
	}
	if delta := history[0].OwnS - (rec.WallS - rec.WaitS); delta < -0.01 || delta > 0.01 {
		t.Errorf("history own %.3fs differs from wall-wait %.3fs", history[0].OwnS, rec.WallS-rec.WaitS)
	}
}

func TestNestedTaskAndDependencyWaitsAreInParentRecordAndHistory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		parent *config.Task
	}{
		{name: "task step", parent: &config.Task{Run: []config.Step{{Task: "child"}}}},
		{name: "dependency", parent: &config.Task{Deps: []string{"child"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			root, _, _, _ := snapshotProject(t, nil)
			repo, err := gitx.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			const waited = 40 * time.Millisecond
			cfg := &config.Config{Tasks: map[string]*config.Task{
				"parent": tc.parent,
				"child":  {Run: []config.Step{{ServiceAction: "start"}}},
			}}
			r := NewRunner(root, cfg, io.Discard, io.Discard)
			defer r.Close()
			r.Repo = repo
			r.Stats = stats.NewRecorder(io.Discard)
			r.noRepoName = true
			r.Service = func(context.Context, string, string) error {
				time.Sleep(waited)
				r.Waited(WhyLock, waited)
				return nil
			}
			if err := r.Run(context.Background(), "parent", nil); err != nil {
				t.Fatal(err)
			}
			rec, ok := r.Stats.LastTask("parent")
			if !ok || rec.WaitS < (waited-5*time.Millisecond).Seconds() {
				t.Fatalf("parent stats record = %+v, found=%v; want nested wait", rec, ok)
			}
			path, err := stats.Path()
			if err != nil {
				t.Fatal(err)
			}
			key := filepath.Clean(rec.Repo)
			if key == "." || key == "" {
				key = rec.Project
			}
			history, err := stats.LoadHeavyHistory(path, "task", key+"\x00parent", time.Now().Add(time.Minute))
			if err != nil || len(history) != 1 {
				t.Fatalf("parent history = %+v, %v", history, err)
			}
			if delta := history[0].OwnS - (rec.WallS - rec.WaitS); delta < -0.01 || delta > 0.01 {
				t.Errorf("history own %.3fs differs from wall-wait %.3fs", history[0].OwnS, rec.WallS-rec.WaitS)
			}
		})
	}
}
