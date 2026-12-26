package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCoveredByNoCacheReachesNestedGate: --no-cache of a task reaches the gate
// its step starts, where a pass of the full task would skip the quick one.
func TestCoveredByNoCacheReachesNestedGate(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
tasks:
  quick:
    cache: {covered_by: [full]}
    run: [{sh: 'echo quick >> ran'}]
  full:
    cache: {}
    run: [[true]]
  outer:
    run: [[graft, gate]]
gate: [{task: quick}]
`,
	})
	if out, code := f.graft("", "full"); code != 0 {
		t.Fatalf("full: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "outer"); code != 0 || !strings.Contains(out, "quick: covered by full") {
		t.Fatalf("outer with the cache: exit %d, want the quick task covered\n%s", code, out)
	}
	out, code := f.graft("", "outer", "--no-cache")
	if code != 0 {
		t.Fatalf("outer: exit %d\n%s", code, out)
	}
	got, err := os.ReadFile(filepath.Join(f.work, "ran"))
	if err != nil || string(got) != "quick\n" {
		t.Fatalf("nested quick task ran %q (read error %v); output:\n%s", got, err, out)
	}
	if strings.Contains(out, "quick: covered by full") {
		t.Fatalf("nested gate used the full pass despite --no-cache:\n%s", out)
	}
}
