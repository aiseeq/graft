package loadgate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
)

// The pressure meter compares both instantaneous CPU measures with the
// runnable limit. Use the mean for runnable and la1Limit for LA1. If CPU hid
// a disk or swap verdict, recover it from this same reading, including the
// meter's unrounded IO counters.
func (m *machine) applyCPU(v pressure.Verdict) pressure.Verdict {
	m.rushPass = m.rushState.eligible()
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
		skipped := v.Skipped
		v = pressure.Rule(v.Load, m.limits, append(slices.Clone(skipped), pressure.ErrNoRunnable, pressure.ErrNoLoadAvg))
		v.Skipped = skipped
	}
	return v
}

// la1Limit is the LA1 stop and its source: the runnable limit of
// pressure.yaml, not lowered by half mode, or the machine's thread count
// when that limit is unset or higher. The ten-second runnable mean can fall
// into the gaps between the bursts of a multi-process task; LA1 still holds
// such a load.
func la1Limit(l pressure.Limits, load pressure.Load) (float64, string) {
	threads := float64(load.Threads)
	if l.Runnable > 0 && (threads <= 0 || l.Runnable <= threads) {
		return l.Runnable, "pressure.yaml runnable"
	}
	return threads, "machine threads"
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
// has sent the task elsewhere. The interval lets the load of the last
// admitted task show in the readings; once that task has ended, by its
// released or dead admission marker, there is no load left to show and the
// interval does not hold the next one. The load measures still do.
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
	if elapsed < m.l.Interval && !lastEnded(path, last.Admitted) {
		if b.why == "" {
			b = busyness{why: WhySettle, text: fmt.Sprintf("less than %s since the last admission", m.l.Interval)}
		}
		if b.why == WhySettle || b.why == WhyLoad {
			b.retryAt = m.now().Add(m.l.Interval - elapsed)
		}
	}
	return b, nil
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

// Live markers serve diagnostics (running reruns and priority names) only.
type liveAdmission struct {
	Admitted    time.Time `json:"admitted"`
	Task        string    `json:"task"`
	Priority    bool      `json:"priority,omitempty"`
	Rerun       bool      `json:"rerun,omitempty"`
	PastLoad    string    `json:"past_load,omitempty"`
	AdmissionID string    `json:"admission_id,omitempty"` // groups older multi-record admissions
}

func admittedPattern(path string) string { return filepath.Base(path) + ".*.admitted" }

func (m *machine) publishAdmission(path string, at time.Time) (func() error, error) {
	a := liveAdmission{Admitted: at, Task: m.name, Priority: m.admissionPriority, Rerun: m.rerun, PastLoad: m.pastLoad}
	data, err := json.Marshal(a)
	if err != nil {
		return nil, fmt.Errorf("encoding the live admission: %w", err)
	}
	marker, release, err := lock.ReserveNamed(filepath.Dir(path), admittedPattern(path), data)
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
