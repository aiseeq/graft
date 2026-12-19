package loadgate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// schedstatVersion is the format of /proc/schedstat read here. Another one
// counts as no counters.
const schedstatVersion = "version 17"

// cpuCounter is the time, in nanoseconds, tasks have run and have waited in
// the run queue of each CPU since the boot, read at At. Its growth divided by
// the time passed is the mean number of runnable tasks.
type cpuCounter struct {
	At   time.Duration
	CPUs map[string]uint64
}

// parseSchedstat reads the counters of /proc/schedstat, nil in a format not
// known here. Fields 8 and 9 of a cpuN line are the run and the wait time.
func parseSchedstat(data string) (map[string]uint64, error) {
	version, rest, _ := strings.Cut(data, "\n")
	if version != schedstatVersion {
		return nil, nil
	}
	cpus := make(map[string]uint64)
	for line := range strings.SplitSeq(rest, "\n") {
		if !strings.HasPrefix(line, "cpu") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 9 {
			return nil, fmt.Errorf("schedstat: short line %q", line)
		}
		for _, field := range fields[7:9] {
			n, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("schedstat %s: %w", fields[0], err)
			}
			cpus[fields[0]] += n
		}
	}
	return cpus, nil
}

// readCounter reads the counters at now, nil when there are none.
func (m *machine) readCounter(now bootStamp) (*cpuCounter, error) {
	data, err := os.ReadFile(filepath.Join(m.proc, "schedstat"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading schedstat: %w", err)
	}
	cpus, err := parseSchedstat(string(data))
	if err != nil || len(cpus) == 0 {
		return nil, err
	}
	return &cpuCounter{At: now.At, CPUs: cpus}, nil
}

// since is the run and wait time counted from base to c, in seconds, and
// false when the two do not compare: another set of CPUs or a counter that
// went back.
func (c *cpuCounter) since(base *cpuCounter) (float64, bool) {
	if c == nil || base == nil || len(c.CPUs) != len(base.CPUs) {
		return 0, false
	}
	var work uint64
	for cpu, from := range base.CPUs {
		n, ok := c.CPUs[cpu]
		if !ok || n < from {
			return 0, false
		}
		work += n - from
	}
	return float64(work) / float64(time.Second), true
}

// counterGrounds says why the kernel counters stand in for a window that has
// a gap, "" when they do not, and how long until they can. They count from
// the last sample before the gap, or from the admission that followed it.
// A mean over the gap would hide a load that came at its end, so all the work
// counted is taken to have come within the last load.settle: while even that
// is below the limit, a full window would be too. So the gap needs no largest
// length and the limit no margin. An admission after the counters began, by a
// graft that keeps none, leaves the window to be filled.
func (m *machine) counterGrounds() (string, time.Duration) {
	base := m.window.Base
	work, ok := m.window.Counter.since(base)
	if !ok || m.decision.SinceLastS == nil || base.At < m.lastAdmittedAt || m.l.Settle <= 0 {
		return "", 0
	}
	worst := work / m.l.Settle.Seconds()
	if worst >= m.runnableLimit {
		return "", 0
	}
	gap := m.window.Counter.At - base.At
	return fmt.Sprintf("kernel counters: %.1f s of run and wait in the %s since the last sample, %.2f runnable if all of it came in the last %s, below the limit %g",
		work, gap.Round(100*time.Millisecond), worst, m.l.Settle, m.runnableLimit), max(0, m.l.Settle-gap)
}

// countFromAdmission takes the counters right after an admission, so that a
// gap that follows is counted from it, the load of the admitted task
// included. The admission stands without them.
func (m *machine) countFromAdmission(ctx context.Context, path string) {
	if len(m.window.Samples) == 0 || m.window.Counter == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, guardWait)
	defer cancel()
	if err := m.capture(ctx, path, false); err != nil {
		fmt.Fprintf(m.log, "graft: %s: kernel counters not kept for the next task: %v\n", m.name, err)
	}
}
