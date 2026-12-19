package loadgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/gofrs/flock"
)

type runnableSample struct {
	At            time.Duration
	Sum, Readings int
}

// Since is the start of uninterrupted sampling, including the point at
// the left edge of the window that no longer contributes to the mean.
type runnableWindow struct {
	BootID         string
	Since, Updated time.Duration
	Samples        []runnableSample
	// Counter is the kernel's count at the last sample, Base the one at the
	// last sample before the gap that Since follows.
	Counter, Base *cpuCounter `json:",omitempty"`
}

// Allow scheduling jitter, but a missed second breaks coverage. After a
// pause in observation the next head must fill the window again.
func (w runnableWindow) current(now bootStamp) bool {
	return w.BootID == now.BootID && w.Since > 0 && w.Since <= w.Updated &&
		w.Updated <= now.At && now.At-w.Updated <= 1500*time.Millisecond
}

func (w *runnableWindow) add(now bootStamp, count int, length time.Duration) {
	if !w.current(now) {
		base := w.Counter
		if w.BootID != now.BootID {
			base = nil
		}
		*w = runnableWindow{BootID: now.BootID, Since: now.At, Base: base}
	}
	w.Updated = now.At
	for len(w.Samples) > 0 && now.At-w.Samples[0].At >= length {
		// Keep exactly one left boundary. If settle is increased later,
		// discarded readings cannot count towards the longer window.
		w.Since = w.Samples[0].At
		w.Samples = w.Samples[1:]
	}
	// All heads use the same origin. Fast pressure polls within one second
	// update its mean without overweighting that second.
	step := min(time.Second, length/3)
	if n := len(w.Samples); n > 0 && step > 0 {
		last := &w.Samples[n-1]
		if last.At/step == now.At/step {
			last.Sum += count
			last.Readings++
			return
		}
	}
	w.Samples = append(w.Samples, runnableSample{At: now.At, Sum: count, Readings: 1})
}

func (w runnableWindow) remaining(length time.Duration) time.Duration {
	return max(0, length-(w.Updated-w.Since))
}

func readWindow(path string) (runnableWindow, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return runnableWindow{}, nil
	}
	if err != nil {
		return runnableWindow{}, fmt.Errorf("reading runnable window: %w", err)
	}
	var w runnableWindow
	if json.Unmarshal(data, &w) != nil || len(w.Samples) == 0 {
		return runnableWindow{}, nil
	}
	prev := w.Since
	for _, s := range w.Samples {
		if s.At < prev || s.At > w.Updated || s.Readings <= 0 || s.Sum < 0 {
			return runnableWindow{}, nil
		}
		prev = s.At
	}
	return w, nil
}

// capture runs between pressure checks too. A head that yields to a
// priority ticket does not hold load.lock during those seconds. Serialize
// just the sample update so that neither head can overwrite the other's data.
func (m *machine) capture(ctx context.Context, loadPath string, initial bool) (err error) {
	path := loadPath + ".runnable"
	guard := flock.New(path + ".lock")
	if ok, err := guard.TryLockContext(ctx, 5*time.Millisecond); err != nil {
		return fmt.Errorf("locking runnable window: %w", err)
	} else if !ok {
		return errors.New("runnable window lock unavailable")
	}
	defer func() { err = errors.Join(err, guard.Unlock()) }()
	w, err := readWindow(path)
	if err != nil {
		return err
	}
	n, known, err := m.readRunnable()
	if err != nil {
		return err
	}
	if !known {
		m.window = runnableWindow{}
		return nil
	}
	now, err := m.bootNow()
	if err != nil {
		return err
	}
	// A short window can expire inside the normal scheduling tolerance.
	// Refill it when no observation from the last poll is still usable.
	if initial && now.At-w.Updated >= m.l.Settle {
		w = runnableWindow{BootID: w.BootID, Counter: w.Counter}
	}
	w.add(now, n, m.l.Settle)
	// Without the counters the head samples the whole window, as ever.
	counter, err := m.readCounter(now)
	if err != nil && !m.counterTold {
		m.counterTold = true
		fmt.Fprintf(m.log, "graft: %s: kernel counters not read, sampling the runnable window instead: %v\n", m.name, err)
	}
	w.Counter = counter
	data, err := json.Marshal(w)
	if err != nil {
		return fmt.Errorf("encoding runnable window: %w", err)
	}
	if err := writeAtomic(path, data); err != nil {
		return err
	}
	m.window = w
	return nil
}

// Extra pressure.Meter checks would shorten the swap and IO windows.
func (m *machine) readRunnable() (int, bool, error) {
	data, err := os.ReadFile(filepath.Join(m.proc, "stat"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("sampling runnable: %w", err)
	}
	n, _, err := pressure.ParseStat(string(data))
	if err != nil {
		return 0, false, fmt.Errorf("sampling runnable: %w", err)
	}
	return n, true, nil
}

func (m *machine) sampleForAdmission(ctx context.Context) error {
	if err := m.capture(ctx, m.seat.loadPath, true); err != nil {
		return err
	}
	// Subsecond windows fit in an initial measurement. Longer windows
	// fill during the normal queue pauses, with both queue locks released.
	if d := m.window.remaining(m.l.Settle); d > 0 && m.l.Settle < time.Second && len(m.window.Samples) > 0 {
		for _, delay := range []time.Duration{d / 2, d - d/2} {
			if err := m.sampleSleep(ctx, delay); err != nil {
				return err
			}
			if err := m.capture(ctx, m.seat.loadPath, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// A placement probe cannot admit work or update the shared window. Use
// the shared readings when present and a short local probe otherwise.
func (m *machine) probeRunnable(ctx context.Context) error {
	m.window = runnableWindow{}
	if m.ignoreCPUPressure {
		return nil
	}
	if m.probePath != "" {
		w, err := readWindow(m.probePath + ".runnable")
		if err != nil {
			return err
		}
		now, err := m.bootNow()
		if err != nil {
			return err
		}
		if w.current(now) && w.remaining(m.l.Settle) == 0 {
			m.window = w
			return nil
		}
	}
	step := min(time.Second, m.l.Settle/3, m.l.Poll/4, m.limits.SwapWindow)
	if step <= 0 {
		return nil
	}
	for range 2 {
		n, known, err := m.readRunnable()
		if err != nil || !known {
			return err
		}
		now, err := m.bootNow()
		if err != nil {
			return err
		}
		m.window.add(now, n, m.l.Settle)
		if err := m.sampleSleep(ctx, step); err != nil {
			return err
		}
	}
	return nil
}

func (m *machine) pauseAndSample(ctx context.Context, d time.Duration) error {
	if m.seat == nil || m.l.Settle < time.Second || len(m.window.Samples) == 0 {
		return m.pause(ctx, d)
	}
	now, err := m.bootNow()
	if err != nil {
		return err
	}
	// Keep multiple readings even when the whole window is one second.
	step := min(time.Second, m.l.Settle/3)
	next := max(0, step-(now.At-m.window.Updated))
	for next < d {
		if next > 0 {
			if err := m.pause(ctx, next); err != nil {
				return err
			}
		}
		if err := m.capture(ctx, m.seat.loadPath, false); err != nil {
			return err
		}
		d -= next
		next = step
	}
	return m.pause(ctx, d)
}

// lastEndedPoll is how often a pause for the interval looks whether the last
// admitted task has ended.
const lastEndedPoll = 200 * time.Millisecond

// pauseForLast pauses for d, sampling. A pause for the interval alone, after
// the admission of marker, ends as that task ends: the next reading then
// finds no interval. It lasts the swap window at least, as swapping and,
// without the disk state source, the IO pressure are measured since the last
// reading. Only the marker is probed meanwhile.
func (m *machine) pauseForLast(ctx context.Context, d time.Duration, marker string) error {
	if marker != "" && m.seat != nil {
		for step := max(m.limits.SwapWindow, lastEndedPoll); step < d; step = lastEndedPoll {
			if err := m.pauseAndSample(ctx, step); err != nil {
				return err
			}
			if lastEnded(m.seat.loadPath, marker) {
				return nil
			}
			d -= step
		}
	}
	return m.pauseAndSample(ctx, d)
}
