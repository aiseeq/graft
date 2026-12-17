package loadgate

import (
	"context"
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

type runnableSample struct {
	at            time.Time
	sum, readings int
}

// Keep one value per second in (now-settle, now]. Average extra readings
// within a second so fast pressure polls cannot overweight it. Shorter
// windows use smaller buckets so they can still contain several values.
func (m *machine) addRunnable(at time.Time, count int) {
	step := min(time.Second, m.l.Settle/3)
	for len(m.samples) > 0 && at.Sub(m.samples[0].at) >= m.l.Settle {
		m.samples = m.samples[1:]
	}
	if n := len(m.samples); n > 0 && step > 0 {
		last := &m.samples[n-1]
		if last.at.Sub(m.admissionStart)/step == at.Sub(m.admissionStart)/step {
			last.sum += count
			last.readings++
			return
		}
	}
	m.samples = append(m.samples, runnableSample{at: at, sum: count, readings: 1})
}

// Extra pressure.Meter checks would shorten the swap and IO windows.
// Only sample procs_running between them.
func (m *machine) sampleRunnable() error {
	data, err := os.ReadFile(filepath.Join(m.proc, "stat"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("sampling runnable: %w", err)
	}
	n, _, err := pressure.ParseStat(string(data))
	if err != nil {
		return fmt.Errorf("sampling runnable: %w", err)
	}
	m.addRunnable(m.now(), n)
	return nil
}

// With no earlier observations, prime the window with two points before
// the first pressure reading. An idle machine need not wait a whole settle
// interval for its first task.
func (m *machine) primeRunnable(ctx context.Context) error {
	m.samples = nil
	// Keep cold probes short when the pressure meter is configured for
	// quick checks. Once waiting, the queue samples every second.
	step := min(time.Second, m.l.Settle/3, m.l.Poll/4, m.limits.SwapWindow)
	if m.ignoreCPUPressure || step <= 0 {
		return nil
	}
	for range 2 {
		if err := m.sampleRunnable(); err != nil {
			return err
		}
		if len(m.samples) == 0 {
			return nil
		}
		if err := m.sampleSleep(ctx, step); err != nil {
			return err
		}
	}
	return nil
}

// The queue locks are released throughout this pause. Sample all the way
// to the next pressure reading, which supplies the final point itself.
func (m *machine) pauseAndSample(ctx context.Context, d time.Duration) error {
	if m.l.Settle < time.Second || len(m.samples) == 0 {
		return m.pause(ctx, d)
	}
	next := max(0, time.Second-m.now().Sub(m.samples[len(m.samples)-1].at))
	for next < d {
		if next > 0 {
			if err := m.pause(ctx, next); err != nil {
				return err
			}
		}
		if err := m.sampleRunnable(); err != nil {
			return err
		}
		d -= next
		next = time.Second
	}
	return m.pause(ctx, d)
}

// The pressure meter compares both instantaneous CPU measures with the
// runnable limit. Use the mean for runnable and the hardware thread count
// for overload. If CPU hid a disk or swap verdict, recover it from this
// same reading, including the meter's unrounded IO counters.
func (m *machine) applyCPU(v pressure.Verdict, at time.Time) pressure.Verdict {
	m.rushPass = m.rushState.eligible()
	m.runnable = 0
	if !m.ignoreCPUPressure && !slices.Contains(v.Skipped, pressure.ErrNoRunnable) {
		m.addRunnable(at, v.Load.Runnable)
		for _, sample := range m.samples {
			m.runnable += float64(sample.sum) / float64(sample.readings)
		}
		if len(m.samples) > 1 {
			m.runnable /= float64(len(m.samples))
		}
	}
	if !m.ignoreCPUPressure && !m.passesCPU() && v.Measure != pressure.Quiet {
		limit := m.limits.RunnableLimit(v.Load)
		if limit > 0 && !slices.Contains(v.Skipped, pressure.ErrNoRunnable) && m.runnable >= limit {
			v.Measure, v.Value, v.Limit = pressure.CPU, m.runnable, limit
			return v
		}
		threads := float64(v.Load.Threads)
		if threads > 0 && !slices.Contains(v.Skipped, pressure.ErrNoLoadAvg) && v.Load.Avg1 >= threads {
			v.Measure, v.Value, v.Limit = pressure.CPU, v.Load.Avg1, threads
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

func (m *machine) cpuWait(v pressure.Verdict) busyness {
	key := "pressure:cpu:la1_over"
	text := fmt.Sprintf("load average 1m %.2f is at or above %g (machine threads)", v.Value, v.Limit)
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

// The timestamp survives task exit. Only the queue head updates it, after
// its final priority check and before handing off load.lock.
func (m *machine) checkInterval(path string, b busyness) (busyness, error) {
	data, err := os.ReadFile(path + ".last")
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return b, fmt.Errorf("reading last admission %s.last: %w", path, err)
	}
	var last time.Time
	if err := last.UnmarshalText(data); err != nil {
		return b, fmt.Errorf("reading last admission %s.last: %w", path, err)
	}
	now := m.now()
	// A wall-clock step backwards must not strand the queue.
	if last.After(now) {
		return b, nil
	}
	elapsed := now.Sub(last)
	m.decision.SinceLastS = new(elapsed.Seconds())
	if elapsed < m.l.Settle {
		if b.why == "" {
			b = busyness{why: WhySettle, text: fmt.Sprintf("less than %s since the last admission", m.l.Settle)}
		}
		if b.why == WhySettle || b.why == WhyLoad {
			b.retryAt = last.Add(m.l.Settle)
		}
	}
	return b, nil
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
	release, err := lock.Reserve(filepath.Dir(path), admittedPattern(path), data)
	if err != nil {
		return nil, err
	}
	if err := writeAtomic(path+".last", []byte(at.Format(time.RFC3339Nano))); err != nil {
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
