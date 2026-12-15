package loadgate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
)

const rerunLimit = 10 * time.Minute

// Rerun requests the existing priority ticket for an exact match of a
// recorded failure. The machine-wide limit applies only to this request.
func Rerun() Option { return func(m *machine) { m.rerun = true } }

// The nonblocking lock only decides who can ask for the existing priority
// ticket. A deploy keeps its own budget and FIFO ordering.
func (m *machine) waitRerun(ctx context.Context, path string, original *Priority, wait func(context.Context, *Priority) (Admission, func() error, error)) (Admission, func() error, error) {
	place, err := lock.TryAcquire(path+".rerun", "rerun "+m.kind)
	if err != nil {
		fmt.Fprintf(m.log, "graft: %s: cannot take rerun priority: %v, using ordinary queue\n", m.name, err)
	}
	if place == nil {
		return wait(ctx, original)
	}
	p := original
	if p == nil {
		p = &Priority{For: "graft " + m.name, Unlimited: true}
	}
	m.rerunPriority = true
	until := time.Now().Add(rerunLimit)
	limited, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	adm, done, err := wait(limited, p)
	if err == nil {
		adm.RerunPriority = true
		return adm, releaseRerun(place, until, done), nil
	}
	if releaseErr := place.Release(); releaseErr != nil {
		return adm, done, errors.Join(err, releaseErr)
	}
	if !boundedWaitEnded(ctx, err) {
		return adm, done, err
	}
	// Expired behind a deploy or non-CPU pressure. Keep the waits and
	// restore the original policy for the rest of this admission.
	m.rerunPriority = false
	return wait(ctx, original)
}

// Expiry releases only the right to priority. The live admission and CPU
// reservation follow the task until its normal release.
func releaseRerun(place *lock.Lock, until time.Time, done func() error) func() error {
	expired := make(chan error, 1)
	timer := time.AfterFunc(time.Until(until), func() { expired <- place.Release() })
	return sync.OnceValue(func() error {
		if timer.Stop() {
			return errors.Join(place.Release(), done())
		}
		return errors.Join(<-expired, done())
	})
}

// RunningReruns reads the same live admissions as the CPU forecast. They
// outlive both the short CPU reservation and the rerun priority limit.
func RunningReruns(lockPath string, now time.Time) ([]string, error) {
	files, err := lock.LiveDataRaw(filepath.Dir(lockPath), admittedPattern(lockPath))
	if err != nil {
		return nil, err
	}
	active, err := admittedEstimates(files)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, id := range slices.Sorted(maps.Keys(active)) {
		a := active[id]
		if a.rerun {
			lines = append(lines, fmt.Sprintf("rerun %s admitted %s ago", a.task, max(0, now.Sub(a.at)).Round(time.Second)))
		}
	}
	return lines, nil
}
