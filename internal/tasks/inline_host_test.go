package tasks

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func inlineHostRunner(t *testing.T, task *config.Task, samples []stats.HeavySample) (*Runner, *pcFirst, *frame, *int) {
	t.Helper()
	p := newPCFirst(t)
	r := p.runner(&config.Config{Tasks: map[string]*config.Task{"inner": task}}, io.Discard, io.Discard)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	r.HeavyHistoryPath, r.HeavyHistoryKeyPrefix, r.LightLimit = path, "repo", 10*time.Second
	for _, sample := range samples {
		if err := stats.AppendHeavySample(path, "task", "repo\x00inner", sample); err != nil {
			t.Fatal(err)
		}
	}
	parent := &frame{task: "outer", remote: true}
	r.frames = []*frame{parent}
	admissions := new(int)
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		*admissions++
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	return r, p, parent, admissions
}

func historySamples(own, cpu float64) []stats.HeavySample {
	rows := make([]stats.HeavySample, 5)
	for i := range rows {
		rows[i] = stats.HeavySample{Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: own, CPUS: cpu}
	}
	return rows
}

func TestInlineTaskHostPlacementAndLocalFallback(t *testing.T) {
	t.Run("unmarked follows host without history", func(t *testing.T) {
		r, _, _, admissions := inlineHostRunner(t, &config.Task{Run: []config.Step{{Argv: []string{"sh", "-c", "echo inner"}}}}, nil)
		f := &frame{task: "inner"}
		r.frames = append(r.frames, f)
		leave, err := r.placeTask(context.Background(), f, "inner", r.task("inner"), nil)
		if err != nil {
			t.Fatalf("placeTask: %v", err)
		}
		if err := leave(); err != nil {
			t.Fatal(err)
		}
		if !f.remote || !f.heavy || *admissions != 0 {
			t.Fatalf("placement remote=%t heavy=%t admissions=%d", f.remote, f.heavy, *admissions)
		}
	})

	t.Run("bound child stays here immediately without heavy history", func(t *testing.T) {
		r, _, _, admissions := inlineHostRunner(t, &config.Task{Run: []config.Step{{Argv: []string{"docker", "ps"}}}}, nil)
		f := &frame{task: "inner"}
		r.frames = append(r.frames, f)
		leave, err := r.placeTask(context.Background(), f, "inner", r.task("inner"), nil)
		if err != nil {
			t.Fatalf("placeTask: %v", err)
		}
		if err := leave(); err != nil {
			t.Fatal(err)
		}
		if f.remote || f.heavy || !strings.Contains(f.here, "containers run on this machine") || *admissions != 0 {
			t.Fatalf("placement remote=%t heavy=%t here=%q admissions=%d", f.remote, f.heavy, f.here, *admissions)
		}
	})

	t.Run("bound child with heavy history enters local queue", func(t *testing.T) {
		r, _, _, admissions := inlineHostRunner(t, &config.Task{Run: []config.Step{{Argv: []string{"docker", "ps"}}}}, historySamples(12, 12))
		f := &frame{task: "inner"}
		r.frames = append(r.frames, f)
		leave, err := r.placeTask(context.Background(), f, "inner", r.task("inner"), nil)
		if err != nil {
			t.Fatalf("placeTask: %v", err)
		}
		if err := leave(); err != nil {
			t.Fatal(err)
		}
		if f.remote || !f.heavy || !strings.Contains(f.here, "containers run on this machine") || *admissions != 1 {
			t.Fatalf("placement remote=%t heavy=%t here=%q admissions=%d", f.remote, f.heavy, f.here, *admissions)
		}
	})

	t.Run("local light history stays outside both queues", func(t *testing.T) {
		r, p, _, admissions := inlineHostRunner(t, &config.Task{Run: []config.Step{{Argv: []string{"sh", "-c", "echo inner"}}}}, historySamples(1, 1))
		f := &frame{task: "inner"}
		r.frames = append(r.frames, f)
		leave, err := r.placeTask(context.Background(), f, "inner", r.task("inner"), nil)
		if err != nil {
			t.Fatalf("placeTask: %v", err)
		}
		if err := leave(); err != nil {
			t.Fatal(err)
		}
		if f.remote || f.heavy || f.here != "" || p.sent(t) != "" || *admissions != 0 {
			t.Fatalf("placement remote=%t heavy=%t here=%q host calls=%q admissions=%d", f.remote, f.heavy, f.here, p.sent(t), *admissions)
		}
	})
}
