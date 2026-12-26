package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/taskcache"
)

func coveredByProject(t *testing.T) *recordProject {
	t.Helper()
	return newRecordProject(t, `tasks:
  quick:
    cache: {covered_by: [full]}
    run: [[true, '{args}']]
  full:
    cache: {}
    run: [[true]]
`)
}

func TestCacheCoveredByPassSkipsQuickTask(t *testing.T) {
	p := coveredByProject(t)
	p.run("full", false, nil)
	out := p.run("quick", true, nil)
	if !strings.Contains(out, "quick: covered by full, passed on this tree ") {
		t.Fatalf("missing covering task in cache hit: %s", out)
	}

}

func TestCacheCoveredByArgsRunQuickTask(t *testing.T) {
	p := coveredByProject(t)
	p.run("full", false, nil)
	var out strings.Builder
	r := NewRunner(p.root, p.cfg, &out, &out)
	r.GraftVersion = "1.0.0"
	if err := r.Run(p.t.Context(), "quick", []string{"argument"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "covered by full") || strings.Contains(out.String(), "skipped (cache") {
		t.Fatalf("arguments used a covering pass: %s", out.String())
	}
}

func TestCacheCoveredByNoCacheRunsQuickTask(t *testing.T) {
	p := coveredByProject(t)
	p.run("full", false, nil)
	out := p.run("quick", false, func(r *Runner) { r.NoCache = true })
	if strings.Contains(out, "covered by full") {
		t.Fatalf("--no-cache used coverage: %s", out)
	}
}

func TestCacheCoveredByChangedTreeRunsQuickTask(t *testing.T) {
	p := coveredByProject(t)
	p.run("full", false, nil)
	p.write("change", "changed\n")
	out := p.run("quick", false, nil)
	if strings.Contains(out, "covered by full") {
		t.Fatalf("changed tree used coverage: %s", out)
	}
}

func TestCacheCoveredByFailedFullRunsQuickTask(t *testing.T) {
	p := newRecordProject(t, `tasks:
  quick:
    tests: go
    cache: {covered_by: [full]}
    run: [{sh: "echo quick >> ran"}]
  full:
    tests: go
    cache: {}
    run: [[true]]
`)
	coveredByStoreRun(t, p, "full", "fail", time.Now())
	var out strings.Builder
	r := NewRunner(p.root, p.cfg, &out, &out)
	r.GraftVersion = "1.0.0"
	if err := r.Run(t.Context(), "quick", nil); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(p.root, "ran"))
	if err != nil || string(got) != "quick\n" {
		t.Fatalf("quick task did not run: %q, %v; output: %s", got, err, out.String())
	}
}

func TestCacheCoveredByNewerQuickFailureRuns(t *testing.T) {
	p := coveredByRecordProject(t)
	coveredByStoreRun(t, p, "full", "pass", time.Now().Add(-time.Minute))
	coveredByStoreRun(t, p, "quick", "fail", time.Now())
	if coveredByHit(t, p, "quick") {
		t.Fatal("a newer quick failure was covered by an older full pass")
	}
}

func TestCacheCoveredByOlderQuickFailureSkips(t *testing.T) {
	p := coveredByRecordProject(t)
	coveredByStoreRun(t, p, "quick", "fail", time.Now().Add(-time.Minute))
	coveredByStoreRun(t, p, "full", "pass", time.Now())
	if !coveredByHit(t, p, "quick") {
		t.Fatal("an older quick failure prevented a newer full pass from covering it")
	}
}

func coveredByRecordProject(t *testing.T) *recordProject {
	t.Helper()
	return newRecordProject(t, `tasks:
  quick:
    tests: go
    cache: {covered_by: [full]}
    run: [[true]]
  full:
    tests: go
    cache: {}
    run: [[true]]
`)
}

func coveredByStoreRun(t *testing.T, p *recordProject, name, result string, at time.Time) {
	t.Helper()
	r := NewRunner(p.root, p.cfg, &strings.Builder{}, &strings.Builder{})
	defer r.Close()
	check, err := r.checkInputs(t.Context(), name, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	check.Result = result
	check.Full = true
	dir, err := taskcache.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := taskcache.Store(dir, check.Key, taskcache.Entry{Task: name, Project: p.root, Time: at, Record: &check.Record}); err != nil {
		t.Fatal(err)
	}
}

func coveredByHit(t *testing.T, p *recordProject, name string) bool {
	t.Helper()
	var out strings.Builder
	r := NewRunner(p.root, p.cfg, &out, &out)
	r.GraftVersion = "1.0.0"
	key, hit := r.taskCache(t.Context(), name, nil, p.cfg.Tasks[name])
	_ = key
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return hit
}

func TestCacheCoveredByCleanCloneNeedsTests(t *testing.T) {
	p := newRecordProject(t, `tasks:
  quick:
    cache: {covered_by: [full]}
    run: [[true]]
  quick-tests:
    tests: go
    cache: {covered_by: [full]}
    run: [[true]]
  full:
    cache: {}
    run: [[true]]
`)
	p.run("full", false, nil)
	var out strings.Builder
	r := NewRunner(p.root, p.cfg, &out, &out)
	r.snapshot = &installSnapshot{}
	quickHit, err := r.cacheProbe(t.Context(), "quick", nil, p.cfg.Tasks["quick"])
	if err != nil {
		t.Fatal(err)
	}
	if quickHit {
		t.Fatal("a quick task without tests skipped in a clean clone")
	}
	testsHit, err := r.cacheProbe(t.Context(), "quick-tests", nil, p.cfg.Tasks["quick-tests"])
	if err != nil {
		t.Fatal(err)
	}
	if !testsHit {
		t.Fatalf("a tests task did not use full pass in a clean clone:\\n%s", out.String())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCacheCoveredByProbeAgreesWithRun(t *testing.T) {
	p := coveredByProject(t)
	p.run("full", false, nil)
	var out strings.Builder
	r := NewRunner(p.root, p.cfg, &out, &out)
	r.GraftVersion = "1.0.0"
	probe, err := r.cacheProbe(t.Context(), "quick", nil, p.cfg.Tasks["quick"])
	if err != nil {
		t.Fatal(err)
	}
	_, run := r.taskCache(t.Context(), "quick", nil, p.cfg.Tasks["quick"])
	if probe != run || !probe {
		t.Fatalf("probe hit=%t, run hit=%t; output: %s", probe, run, out.String())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}
