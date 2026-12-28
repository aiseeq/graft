package cpucount

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPhysicalCountsACoreOnce(t *testing.T) {
	dir := t.TempDir()
	for cpu, siblings := range map[string]string{"cpu0": "0,2\n", "cpu1": "1\n", "cpu2": "0,2\n"} {
		topology := filepath.Join(dir, cpu, "topology")
		if err := os.MkdirAll(topology, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(topology, "core_cpus_list"), []byte(siblings), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := physical(dir); got != 2 {
		t.Errorf("cores = %d, want 2: cpu0 and cpu2 share one", got)
	}
	if got := physical(t.TempDir()); got != runtime.NumCPU() {
		t.Errorf("cores without a topology = %d, want the logical ones, %d", got, runtime.NumCPU())
	}
}
