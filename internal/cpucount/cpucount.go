// Package cpucount counts the cores of the machine.
package cpucount

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Physical is the number of physical cores, or that of logical ones where the
// system does not tell which of them share a core.
func Physical() int { return physical("/sys/devices/system/cpu") }

func physical(dir string) int {
	files, err := filepath.Glob(filepath.Join(dir, "cpu[0-9]*", "topology", "core_cpus_list"))
	if err != nil || len(files) == 0 { //nolint:masked-error-in-or-condition // The system does not tell: the logical cores count.
		return runtime.NumCPU()
	}
	cores := make(map[string]bool)
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil { //nolint:silent-error-handling // The system does not tell: the logical cores count.
			return runtime.NumCPU()
		}
		cores[strings.TrimSpace(string(data))] = true
	}
	return len(cores)
}
