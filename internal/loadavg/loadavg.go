// Package loadavg reads the machine's load average.
package loadavg

import (
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"

	"github.com/aiseeq/akit/v2/pressure"
)

// FileEnv, when set, is read instead of /proc/loadavg: for tests.
const FileEnv = "GRAFT_LOADAVG"

const procLoadavg = "/proc/loadavg"

// ErrNone: the system has no /proc/loadavg to read.
var ErrNone = errors.New(runtime.GOOS + " has no " + procLoadavg)

// Read is the 1-minute load average, the first field of the file.
func Read() (float64, error) {
	path := procLoadavg
	if p := os.Getenv(FileEnv); p != "" {
		path = p
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && path == procLoadavg {
		return 0, ErrNone
	}
	if err != nil {
		return 0, fmt.Errorf("the load average: %w", err)
	}
	load, err := Parse(string(data))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return load, nil
}

// Parse returns the 1-minute load average from a /proc/loadavg line.
func Parse(line string) (float64, error) {
	load, err := pressure.ParseLoadAvg(line)
	if err != nil {
		return 0, fmt.Errorf("load average: %w", err)
	}
	if math.IsNaN(load.Avg1) || math.IsInf(load.Avg1, 0) || load.Avg1 < 0 {
		return 0, fmt.Errorf("invalid load average %q", line)
	}
	return load.Avg1, nil
}
