package proc

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	// comm is parenthesized and can itself contain spaces or parentheses.
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return ProcessStat{}, fmt.Errorf("malformed process stat")
	}
	fields := strings.Fields(string(data[end+1:])) // state, ppid, ..., starttime
	if len(fields) <= 19 {
		return ProcessStat{}, fmt.Errorf("malformed process stat")
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil {
		return ProcessStat{}, fmt.Errorf("parsing parent PID for process %d: %w", pid, err)
	}
	tty, err := strconv.Atoi(fields[4])
	if err != nil {
		return ProcessStat{}, fmt.Errorf("parsing the terminal of process %d: %w", pid, err)
	}
	flags, err := strconv.ParseUint(fields[6], 10, 64)
	if err != nil {
		return ProcessStat{}, fmt.Errorf("parsing the flags of process %d: %w", pid, err)
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	return ProcessStat{StartTime: start, Parent: parent, TTY: tty, State: fields[0], Flags: flags}, err
}
