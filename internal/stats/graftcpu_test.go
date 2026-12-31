package stats

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func graftCPUManager(t *testing.T) (root, manager string) {
	t.Helper()
	root = t.TempDir()
	uid := strconv.Itoa(os.Getuid())
	manager = filepath.Join(root, "user.slice", "user-"+uid+".slice", "user@"+uid+".service")
	if err := os.MkdirAll(manager, 0700); err != nil {
		t.Fatal(err)
	}
	return root, manager
}

func writeGraftSlice(t *testing.T, dir, usec string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec "+usec+"\nuser_usec 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func sampleGraftCPU(t *testing.T, s *GraftCPUSampler) (GraftCPU, bool) {
	t.Helper()
	cpu, ok, err := s.Sample()
	if err != nil {
		t.Fatal(err)
	}
	return cpu, ok
}

func TestGraftCPUSamplerSeesSlicesCreatedLater(t *testing.T) {
	root, manager := graftCPUManager(t)
	s := NewGraftCPUSampler(root)
	if _, ok := sampleGraftCPU(t, s); ok {
		t.Fatal("sample without graft slices reported a value")
	}
	writeGraftSlice(t, filepath.Join(manager, "agents.slice", "agents-graft.slice"), "1000000")
	first, ok := sampleGraftCPU(t, s)
	if !ok || first.Seconds != 1 || first.Set == "" {
		t.Fatalf("first sample = %+v, %v; want 1 s with a set", first, ok)
	}
	// A slice made after the first sample, in its real place inside its parent.
	writeGraftSlice(t, filepath.Join(manager, "app.slice", "app-graft.slice"), "2000000")
	second, ok := sampleGraftCPU(t, s)
	if !ok || second.Seconds != 3 {
		t.Fatalf("second sample = %+v, %v; want 3 s", second, ok)
	}
	if second.Set == first.Set {
		t.Fatalf("set %q unchanged after a slice appeared", second.Set)
	}
	third, _ := sampleGraftCPU(t, s)
	if third.Set != second.Set {
		t.Fatalf("set changed between samples of the same slices: %q, %q", second.Set, third.Set)
	}
}

func TestGraftCPUSamplerSetChangesWhenSliceIsRecreated(t *testing.T) {
	root, manager := graftCPUManager(t)
	s := NewGraftCPUSampler(root)
	dir := filepath.Join(manager, "agents.slice", "agents-graft.slice")
	writeGraftSlice(t, dir, "5000000")
	before, _ := sampleGraftCPU(t, s)
	// The old cgroup moves out of the walk but stays alive, so the new one at
	// the same path cannot reuse its inode.
	if err := os.Rename(dir, filepath.Join(manager, "kept")); err != nil {
		t.Fatal(err)
	}
	writeGraftSlice(t, dir, "5000000")
	after, ok := sampleGraftCPU(t, s)
	if !ok || after.Seconds != before.Seconds {
		t.Fatalf("after = %+v, %v; want %v s", after, ok, before.Seconds)
	}
	if after.Set == before.Set {
		t.Fatalf("set %q unchanged although the slice was recreated", after.Set)
	}
}

func TestGraftCPUSamplerEntersOnlySlices(t *testing.T) {
	root, manager := graftCPUManager(t)
	writeGraftSlice(t, filepath.Join(manager, "app.slice", "app-graft.slice"), "1000000")
	// A directory named like a graft slice inside a scope is not a slice of
	// the manager's tree and must not be summed.
	writeGraftSlice(t, filepath.Join(manager, "app.slice", "graft-heavy-1.scope", "inner-graft.slice"), "9000000")
	cpu, ok := sampleGraftCPU(t, NewGraftCPUSampler(root))
	if !ok || cpu.Seconds != 1 {
		t.Fatalf("sample = %+v, %v; want 1 s", cpu, ok)
	}
}

// The CPU of a slice inside another one is in the counters of the outer.
func TestGraftCPUSamplerCountsInnerSliceOnce(t *testing.T) {
	root, manager := graftCPUManager(t)
	outer := filepath.Join(manager, "agents.slice", "agents-graft.slice")
	writeGraftSlice(t, outer, "5000000")
	writeGraftSlice(t, filepath.Join(outer, "agents-graft-inner-graft.slice"), "3000000")
	cpu, ok := sampleGraftCPU(t, NewGraftCPUSampler(root))
	if !ok || cpu.Seconds != 5 {
		t.Fatalf("sample = %+v, %v; want 5 s", cpu, ok)
	}
}

func TestGraftCPUSamplerWithoutUserManager(t *testing.T) {
	cpu, ok, err := NewGraftCPUSampler(t.TempDir()).Sample()
	if err != nil || ok {
		t.Fatalf("Sample() = %+v, %v, %v; want nothing and no error", cpu, ok, err)
	}
}
