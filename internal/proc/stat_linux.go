package proc

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	akitproc "github.com/aiseeq/akit/v2/proc"
)

// ProcessStat identifies a process even when its PID can be reused.
type ProcessStat struct {
	StartTime uint64
	Parent    int
	TTY       int // the controlling terminal's device, 0 for none
	State     string
	Flags     uint64 // the kernel's PF_* bits
}

// ReadProcessStat reads the process identity and state from procfs; the id of
// a thread gives the thread's own state and flags.
func ReadProcessStat(pid int) (ProcessStat, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return ProcessStat{}, fmt.Errorf("reading /proc/%d/stat: %w", pid, err)
	}
	var stat ProcessStat
	var parseErr error
	err = akitproc.ScanStat(data, func(record akitproc.StatRecord) {
		start, err := strconv.ParseUint(string(record.Start), 10, 64)
		if err != nil {
			parseErr = err
			return
		}
		stat = ProcessStat{StartTime: start, Parent: record.Ppid, TTY: int(record.TTY), State: string(record.State), Flags: record.Flags}
	})
	if err != nil {
		return ProcessStat{}, fmt.Errorf("parsing /proc/%d/stat: %w", pid, err)
	}
	if parseErr != nil {
		return ProcessStat{}, fmt.Errorf("parsing /proc/%d/stat: %w", pid, parseErr)
	}
	return stat, nil
}
