package loadgate

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
)

// The pressure meter compares both instantaneous CPU measures with the
// runnable limit. Use the mean for runnable and la1Limit for LA1. If CPU hid
// a disk or swap verdict, recover it from this same reading, including the
// meter's unrounded IO counters.
func (m *machine) applyCPU(v pressure.Verdict) pressure.Verdict {
	m.rushPass = m.rushState.eligible() || m.hostRushTicket != ""
	m.runnable = 0
	if !m.ignoreCPUPressure && !slices.Contains(v.Skipped, pressure.ErrNoRunnable) {
		for _, sample := range m.window.Samples {
			m.runnable += float64(sample.Sum) / float64(sample.Readings)
		}
		if len(m.window.Samples) > 1 {
			m.runnable /= float64(len(m.window.Samples))
		}
	}
	if !m.ignoreCPUPressure && !m.passesCPU() && v.Measure != pressure.Quiet {
		limit := m.limits.RunnableLimit(v.Load)
		if limit > 0 && !slices.Contains(v.Skipped, pressure.ErrNoRunnable) && m.runnable >= limit {
			v.Measure, v.Value, v.Limit = pressure.CPU, m.runnable, limit
			return v
		}
		if la1, _ := la1Limit(m.limits, v.Load); la1 > 0 && !slices.Contains(v.Skipped, pressure.ErrNoLoadAvg) && v.Load.Avg1 >= la1 {
			v.Measure, v.Value, v.Limit = pressure.CPU, v.Load.Avg1, la1
			return v
		}
	}
	if v.Measure == pressure.CPU || m.ignoreCPUPressure || m.passesCPU() {
		v = v.WithoutCPU(m.limits)
	}
	return v
}

// la1Limit is the LA1 stop and its source: the runnable limit of
// pressure.yaml, or the machine's thread count when that limit is unset or
// higher, then halved in half mode as the runnable limit is. The
// ten-second runnable mean can fall into the gaps between the bursts of a
// multi-process task; LA1 still holds such a load.
func la1Limit(l pressure.Limits, load pressure.Load) (float64, string) {
	threads := float64(load.Threads)
	limit, source := threads, "machine threads"
	if l.Runnable > 0 && (threads <= 0 || l.Runnable <= threads) {
		limit, source = l.Runnable, "pressure.yaml runnable"
	}
	if limit <= 0 {
		return 0, source
	}
	if !load.HalfUntil.IsZero() {
		source += ", halved in half mode"
	}
	return pressure.Limits{Runnable: limit}.RunnableLimit(load), source
}

func (m *machine) cpuWait(v pressure.Verdict) busyness {
	key := "pressure:cpu:la1_over"
	_, source := la1Limit(m.limits, v.Load)
	text := fmt.Sprintf("load average 1m %.2f is at or above %g (%s)", v.Value, v.Limit, source)
	if m.runnableKnown && m.runnable >= m.runnableLimit && m.runnableLimit > 0 {
		key = "pressure:cpu:runnable_over"
		text = fmt.Sprintf("runnable %g is at or above %g (pressure.yaml runnable)", m.runnable, v.Limit)
		if !v.Load.HalfUntil.IsZero() {
			key += ":half"
			text += fmt.Sprintf(" (half until %s)", v.Load.HalfUntil.Format(time.RFC3339))
			if note := strings.Trim(strings.Join([]string{v.Load.HalfBy, v.Load.HalfWhy}, ": "), ": "); note != "" {
				text += " (" + note + ")"
			}
		}
	}
	return busyness{why: WhyLoad, key: key, text: text}
}

// Both the samples and the admission timestamp are scoped to one boot.
type bootStamp struct {
	BootID string        `json:"boot_id"`
	At     time.Duration `json:"boottime_ns"`
	// asleep is how long the machine has been suspended since the boot: the
	// boot clock counts that, the kernel's run and wait time does not.
	asleep time.Duration
}

// lastAdmission is load.lock.last: the boot time of the last admission and
// the base name of its live admission marker beside the lock. The marker
// is gone once that task released its admission or its process exited.
type lastAdmission struct {
	bootStamp
	Admitted string `json:"admitted,omitempty"`
}

func writeStamp(path string, stamp bootStamp) error {
	return writeLast(path, lastAdmission{bootStamp: stamp})
}

func writeLast(path string, last lastAdmission) error {
	data, err := json.Marshal(last)
	if err != nil {
		return fmt.Errorf("encoding admission timestamp: %w", err)
	}
	return writeAtomic(path+".last", data)
}

// Only a queue head holding load.lock repairs an unreadable timestamp.
// A placement probe never writes. A valid stamp from another boot means
// there has been no local admission this boot, even if every probe so far
// has sent the task elsewhere. The pause lets the load of the last admitted
// task show in the readings; once that task has ended, by its released or
// dead admission marker, there is no load left to show, and the pause counts
// from the youngest task that still runs. The load measures hold in any case.
func (m *machine) checkInterval(path string, b busyness) (busyness, error) {
	data, err := os.ReadFile(path + ".last")
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return b, fmt.Errorf("reading last admission %s.last: %w", path, err)
	}
	now, err := m.bootNow()
	if err != nil {
		return b, err
	}
	var last lastAdmission
	valid := json.Unmarshal(data, &last) == nil && last.BootID != "" && last.At > 0
	if m.seat == nil && valid && last.BootID != now.BootID {
		return b, nil
	}
	if !valid || last.BootID != now.BootID || last.At > now.At {
		last = lastAdmission{bootStamp: now}
		if m.seat != nil && m.seat.loadLock != nil {
			if err := writeLast(path, last); err != nil {
				return b, err
			}
		}
	}
	elapsed := now.At - last.At
	m.decision.SinceLastS = new(elapsed.Seconds())
	m.lastAdmittedAt = last.At
	m.lastEnded = lastEnded(path, last.Admitted)
	pause := m.admissionPause()
	if m.lastEnded {
		elapsed = youngestRunning(path, now, elapsed)
	}
	if elapsed < pause {
		if b.why == "" {
			b = busyness{why: WhySettle, text: fmt.Sprintf("less than %s since the last admission", pause)}
		}
		if b.why == WhySettle || b.why == WhyLoad {
			b.retryAt = m.now().Add(pause - elapsed)
		}
	}
	return b, nil
}

// calmShare is the share of the runnable limit under which the machine has
// room for a few tasks whose load has not shown yet, and calmPause the share
// of load.interval that keeps them apart then. freshSpan is how far back the
// load of the tasks just admitted is looked for: the mean over the whole
// window shows a rise too late.
//
// The shares come from a replay of 137 tasks with their CPU use second by
// second. Half of a task's load shows two seconds after its admission, in
// nine of ten within six. The whole interval all the time left the machine
// idle behind a stream of small tasks, and a short one all the time let in a
// volley whenever the queue opened. What a task is expected to cost does not
// count: one in three of those taken for cheap was not.
const (
	calmShare = 0.6
	calmPause = 0.4
	freshSpan = 3 * time.Second
)

// admissionPause is how long after an admission the next one waits, by the
// load measured now: all of load.interval unless the machine is known to be
// calm.
func (m *machine) admissionPause() time.Duration {
	if !m.runnableKnown || max(m.runnable, m.window.lately(freshSpan)) >= calmShare*m.runnableLimit {
		return m.l.Interval
	}
	return time.Duration(calmPause * float64(m.l.Interval))
}

// youngestRunning is how long ago the youngest admitted task that still runs
// was admitted: load.interval and more when there is none. A marker that
// cannot be read or has no boot time may be of a task just started, and the
// time since the last admission stands.
func youngestRunning(path string, now bootStamp, sinceLast time.Duration) time.Duration {
	files, err := lock.LiveDataRaw(filepath.Dir(path), admittedPattern(path))
	if err != nil { //nolint:silent-error-handling // The full pause since the last admission stands: the safe answer.
		return sinceLast
	}
	age := time.Duration(math.MaxInt64)
	for _, file := range files {
		var a liveAdmission
		if json.Unmarshal(file.Data, &a) != nil || a.BootID != now.BootID || a.At > now.At {
			return sinceLast
		}
		age = min(age, now.At-a.At)
	}
	return age
}

// lastEnded reports whether the marker of the last admission is known to be
// gone. A stamp without a marker, a name that is not an admission marker of
// this lock, or a failed probe keeps the interval.
func lastEnded(path, marker string) bool {
	if marker == "" || filepath.Base(marker) != marker {
		return false
	}
	if ok, err := filepath.Match(admittedPattern(path), marker); err != nil || !ok {
		return false
	}
	alive, err := lock.Alive(filepath.Join(filepath.Dir(path), marker))
	return err == nil && !alive
}

// loadAvgPeriod is the time LA1 averages the load over.
const loadAvgPeriod = time.Minute

// shortWindow is the runnable window that will do while LA1 vouches for the
// rest, and shortMargin the share of the limit both must stay under then.
const (
	shortWindow = time.Second
	shortMargin = 0.75
)

// shortWindowGrounds says why a head whose window is not full may go by
// shortWindow, "" when it may not. The full window shows bursts and the load
// of tasks just started. LA1 has seen the bursts of the last minute, so the
// short one will do when LA1 and the runnable mean are well below the limit
// and no task admitted within that minute still runs. One admitted this way
// is such a task itself: the next head fills the window, unless it ended.
// Anything unknown keeps the full window.
func (m *machine) shortWindowGrounds(path string) (string, error) {
	limit := m.runnableLimit
	if la1, _ := la1Limit(m.limits, m.lastView.Load); la1 > 0 {
		limit = min(limit, la1)
	}
	below := shortMargin * limit
	since := m.decision.SinceLastS
	if !m.avg1Known || m.avg1 >= below || m.runnable >= below || since == nil ||
		*since < loadAvgPeriod.Seconds() && !m.lastEnded {
		return "", nil
	}
	if shown, err := m.runningShown(path); err != nil || !shown {
		return "", err
	}
	return fmt.Sprintf("%s of %s: runnable %g and load average 1m %.2f are below %g (%g of the limit %g), no task admitted in the last %s still runs",
		shortWindow, m.l.Settle, m.runnable, m.avg1, below, shortMargin, limit, loadAvgPeriod), nil
}

// checkWindow holds the queue head until the runnable window is full, or
// until the kernel counters or shortWindow will do instead.
func (m *machine) checkWindow(path string) busyness {
	if m.seat == nil || !m.runnableKnown || m.window.remaining(m.l.Settle) <= 0 {
		return busyness{}
	}
	counted, wait := m.counterGrounds()
	if counted != "" && wait == 0 {
		m.decision.ShortWindow = counted
		return busyness{}
	}
	length := m.l.Settle
	grounds, err := m.shortWindowGrounds(path)
	if err != nil {
		fmt.Fprintf(m.log, "graft: %s: running tasks not read, filling the whole runnable window: %v\n", m.name, err)
	}
	if grounds != "" {
		length = min(length, shortWindow)
	}
	remaining := m.window.remaining(length)
	if remaining <= 0 {
		m.decision.ShortWindow = grounds
		return busyness{}
	}
	if counted != "" {
		remaining = min(remaining, wait)
	}
	return busyness{why: WhySettle, text: fmt.Sprintf("collecting runnable measurements for another %s", remaining.Round(time.Millisecond)), retryAt: m.now().Add(remaining)}
}

// runningShown reports whether every admitted task that still runs was
// admitted at least loadAvgPeriod ago. A marker without a boot time (an older
// graft's) or a damaged one may be a fresh one.
func (m *machine) runningShown(path string) (bool, error) {
	now, err := m.bootNow()
	if err != nil {
		return false, err
	}
	files, err := lock.LiveDataRaw(filepath.Dir(path), admittedPattern(path))
	if err != nil {
		return false, err
	}
	for _, file := range files {
		var a liveAdmission
		if json.Unmarshal(file.Data, &a) != nil || a.BootID != now.BootID || now.At-a.At < loadAvgPeriod {
			return false, nil
		}
	}
	return true, nil
}

// Live markers name the running reruns and priority admissions, and say by
// their boot time how long the admitted tasks still running have run.
type liveAdmission struct {
	bootStamp
	Admitted    time.Time `json:"admitted"`
	Task        string    `json:"task"`
	Priority    bool      `json:"priority,omitempty"`
	Rerun       bool      `json:"rerun,omitempty"`
	PastLoad    string    `json:"past_load,omitempty"`
	AdmissionID string    `json:"admission_id,omitempty"` // groups older multi-record admissions
}

func admittedPattern(path string) string { return filepath.Base(path) + ".*.admitted" }

// reserveAdmission writes the live marker of an admission at the time at.
func (m *machine) reserveAdmission(path string, at time.Time) (marker string, release func() error, err error) {
	stamp, err := m.bootNow()
	if err != nil {
		return "", nil, err
	}
	a := liveAdmission{bootStamp: stamp, Admitted: at, Task: m.name, Priority: m.admissionPriority, Rerun: m.rerun, PastLoad: m.pastLoad}
	data, err := json.Marshal(a)
	if err != nil {
		return "", nil, fmt.Errorf("encoding the live admission: %w", err)
	}
	return lock.ReserveNamed(filepath.Dir(path), admittedPattern(path), data)
}

func (m *machine) publishAdmission(path string, at time.Time) (func() error, error) {
	marker, release, err := m.reserveAdmission(path, at)
	if err != nil {
		return nil, err
	}
	stamp, err := m.bootNow()
	if err == nil {
		err = writeLast(path, lastAdmission{bootStamp: stamp, Admitted: filepath.Base(marker)})
	}
	if err != nil {
		return nil, errors.Join(err, release())
	}
	return release, nil
}

func liveAdmissions(path string) (map[string]liveAdmission, error) {
	files, err := lock.LiveDataRaw(filepath.Dir(path), admittedPattern(path))
	if err != nil {
		return nil, err
	}
	active := make(map[string]liveAdmission)
	for _, file := range files {
		var a liveAdmission
		if json.Unmarshal(file.Data, &a) != nil {
			continue
		}
		id := a.AdmissionID
		if id == "" {
			id = a.Admitted.Format(time.RFC3339Nano) + " " + a.Task
		}
		active[id] = a
	}
	return active, nil
}
