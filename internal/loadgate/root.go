package loadgate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/graft/v2/internal/proc"
)

// RootEnv links graft's descendants to the outermost graft that started them.
const RootEnv = "GRAFT_ROOT"

// NewProcessRushRun tracks the CLI command and can publish its root for
// children. Git hooks and the rush project can publish it at startup.
func NewProcessRushRun(dir string, hook, checkRush bool, log io.Writer) *RushRun {
	run := &RushRun{process: true}
	if inheritedRootIsLive(log) {
		return run
	}
	if err := os.Unsetenv(RootEnv); err != nil {
		fmt.Fprintf(log, "graft: warning: clearing an inactive root: %v\n", err)
	}
	w := rushWatch{dir: dir, log: log, suppressReadWarning: true}
	if hook || checkRush && w.fresh().eligible() {
		run.startRoot(log)
	}
	return run
}

// startRoot keeps a live inherited root. With no such root, the CLI can
// publish its own identity once it has passed the entry check or admission.
func (r *RushRun) startRoot(log io.Writer) {
	if !r.process || inheritedRootIsLive(log) {
		return
	}
	r.rootOnce.Do(func() {
		pid := os.Getpid()
		stat, err := proc.ReadProcessStat(pid)
		if err != nil {
			fmt.Fprintf(log, "graft: warning: identifying the root process: %v\n", err)
			return
		}
		if err := os.Setenv(RootEnv, fmt.Sprintf("%d:%d", pid, stat.StartTime)); err != nil {
			fmt.Fprintf(log, "graft: warning: recording the root process: %v\n", err)
		}
	})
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
	stat, err := akitproc.ReadStat("/proc", pid)
	if errors.Is(err, os.ErrNotExist) {
		// A descendant can outlive a root whose procfs entry has gone.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading process stat: %w", err)
	}
	return stat.Start == strconv.FormatUint(start, 10) && !stat.Ended(), nil
}
