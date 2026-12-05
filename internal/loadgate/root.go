package loadgate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/aiseeq/graft/v2/internal/proc"
)

// RootEnv links graft's descendants to the outermost graft that started them.
const RootEnv = "GRAFT_ROOT"

// StartRoot gives graft's children the live inherited root, or this process
// as their new root. A missing procfs leaves descendants on the usual entry
// path for an external process.
func StartRoot(log io.Writer) error {
	if inheritedRootIsLive(log) {
		return nil
	}
	pid := os.Getpid()
	stat, err := proc.ReadProcessStat(pid)
	if err != nil {
		fmt.Fprintf(log, "graft: warning: identifying the root process: %v\n", err)
		return os.Unsetenv(RootEnv)
	}
	return os.Setenv(RootEnv, fmt.Sprintf("%d:%d", pid, stat.StartTime))
}

func inheritedRootIsLive(log io.Writer) bool {
	live, err := nestedRoot()
	if err != nil {
		fmt.Fprintf(log, "graft: warning: checking the inherited root process: %v\n", err)
	}
	return live
}

func nestedRoot() (bool, error) {
	pidText, startText, ok := strings.Cut(os.Getenv(RootEnv), ":")
	if !ok {
		return false, nil
	}
	pid, err := strconv.Atoi(pidText)
	if err != nil {
		return false, fmt.Errorf("parsing root PID: %w", err)
	}
	if pid <= 0 || pid == os.Getpid() {
		return false, nil
	}
	start, err := strconv.ParseUint(startText, 10, 64)
	if err != nil {
		return false, fmt.Errorf("parsing root start time: %w", err)
	}
	stat, err := proc.ReadProcessStat(pid)
	if errors.Is(err, os.ErrNotExist) {
		// A descendant can outlive a root whose procfs entry has gone.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return stat.StartTime == start && stat.State != "Z" && stat.State != "X", nil
}
