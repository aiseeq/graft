package tasks

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestContainerCPUUnreadableIsUnknown(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.ExecClass, r.ExecForm = "tool run", "tool run input"
	f := &frame{task: ExecTask, program: "tool", argv: []string{"tool", "input"}, admitted: true}
	r.forecastCost(f)
	var rec stats.Record
	use := stats.Usage{Wall: time.Second, User: time.Second, ContainerSeen: true, ContainerCPU: 10 * time.Second}
	if err := r.recordCost(f, &rec, use); err != nil || rec.CoreS != 11 {
		t.Fatalf("cost %g, error %v; want 11", rec.CoreS, err)
	}
	if got := r.forecastCost(f); got.CoreS != 11 || got.By != "step" {
		t.Fatalf("forecast %+v; want command cost 11", got)
	}
	use.ContainerUnknown = true
	if err := r.recordCost(f, &rec, use); err != nil {
		t.Fatal(err)
	}
	if got := r.forecastCost(f); got.By != "step" || got.CoreS != 11 {
		t.Fatalf("forecast %+v; want previous command cost", got)
	}
	other := &frame{task: ExecTask, program: "tool", argv: []string{"tool", "other"}}
	if got := r.forecastCost(other); got.By != "form" || got.CoreS != 11 {
		t.Fatalf("form forecast %+v; want previous form cost", got)
	}
}

func TestContainerCPUForecastAcrossRunFolders(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	base := t.TempDir()
	first, second := filepath.Join(base, "run-123"), filepath.Join(base, "run-456")
	for _, dir := range []string{first, second} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	makeRunner := func(root string) *Runner {
		r := NewRunner(root, &config.Config{}, io.Discard, io.Discard)
		r.ExecClass, r.ExecForm = "tool run", "tool run "+filepath.Join(root, "input")
		return r
	}
	r := makeRunner(first)
	f := &frame{task: ExecTask, program: "tool", argv: []string{"tool", filepath.Join(first, "input")}, admitted: true}
	r.forecastCost(f)
	if err := r.recordCost(f, &stats.Record{}, stats.Usage{Wall: time.Second, ContainerSeen: true, ContainerCPU: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	next := makeRunner(second)
	g := &frame{task: ExecTask, program: "tool", argv: []string{"tool", filepath.Join(second, "input")}}
	if got := next.forecastCost(g); got.By != "step" || got.CoreS != 5 {
		t.Fatalf("forecast %+v", got)
	}
	g.argv = append(g.argv, "different")
	if got := next.forecastCost(g); got.By != "form" || got.CoreS != 5 {
		t.Fatalf("form forecast %+v", got)
	}
}

func TestContainerCPUForecastKeepsNeighbourFolders(t *testing.T) {
	for _, tc := range []struct{ text, root, want string }{
		{"/runs/run-1/input", "/runs/run-1", "<run>/input"},
		{"-dir=/runs/run-1", "/runs/run-1", "-dir=<run>"},
		{"/runs/run-12/input", "/runs/run-1", "/runs/run-12/input"},
		{"/usr/bin/tool", "/", "/usr/bin/tool"},
	} {
		if got := withoutRunFolder(tc.text, tc.root); got != tc.want {
			t.Errorf("withoutRunFolder(%q, %q) = %q, want %q", tc.text, tc.root, got, tc.want)
		}
	}
}
