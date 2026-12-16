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

// RerunPlace holds the right to request the existing priority ticket on
// this machine. Its deadline includes the time spent preparing admission.
type RerunPlace struct {
	until   time.Time
	timer   *time.Timer
	release func()
	err     error
}

// TryRerun decides placement before any remote dispatch. A nil place means
// ordinary placement, even if the place opens up while choosing a host.
func TryRerun(path, kind string) (*RerunPlace, error) {
	placePath := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".rerun")
	place, err := lock.TryAcquire(placePath, "rerun "+kind)
	if place == nil {
		return nil, err
	}
	p := &RerunPlace{until: time.Now().Add(rerunLimit)}
	p.release = sync.OnceFunc(func() { p.err = place.Release() })
	p.timer = time.AfterFunc(time.Until(p.until), p.release)
	return p, nil
}

// Release also returns any error from an earlier expiry.
func (p *RerunPlace) Release() error {
	p.timer.Stop()
	p.release()
	return p.err
}

// Rerun marks the admission even if it received no priority place.
func Rerun(place *RerunPlace) Option {
	return func(m *machine) { m.rerun, m.rerunPlace = true, place }
}

func (m *machine) waitRerun(ctx context.Context, original *Priority, wait func(context.Context, *Priority) (Admission, func() error, error)) (Admission, func() error, error) {
	place := m.rerunPlace
	if place == nil {
		return wait(ctx, original)
	}
	// The queue must withdraw the priority ticket before handing the place
	// to the next arrival. Let the wait context own expiry while queued.
	if !place.timer.Stop() || !time.Now().Before(place.until) {
		if err := place.Release(); err != nil {
			return Admission{}, nil, err
		}
		return wait(ctx, original)
	}
	p := original
	if p == nil {
		p = &Priority{For: "graft " + m.name, Unlimited: true}
	}
	m.rerunPriority = true
	limited, cancel := context.WithDeadline(ctx, place.until)
	defer cancel()
	adm, done, err := wait(limited, p)
	if err == nil {
		adm.RerunPriority = true
		place.timer.Reset(time.Until(place.until))
		return adm, sync.OnceValue(func() error { return errors.Join(place.Release(), done()) }), nil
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
