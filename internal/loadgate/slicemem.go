package loadgate

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/pressure"

	"github.com/aiseeq/graft/v2/internal/iosched"
)

// A slice of heavy tasks is short of memory when it is full of what cannot be
// evicted, or when it is full, sliceWorking of it cannot be evicted, and the
// rest is evicted and read again at sliceReread bytes a second: more than one
// thread that does nothing but wait for such reads. Reading a large file over
// and over fills the slice and reads as fast, but leaves a new task its room.
// The kernel's memory pressure does not tell: it was seen near 1% with
// 160 MiB/s read again.
const (
	sliceFull    = 0.95
	sliceWorking = 0.5
	sliceReread  = 64 << 20
	// sliceLook is the least time between two looks that give a speed.
	sliceLook    = time.Second
	holdersShown = 3
)

type slicesLook struct {
	at     time.Time
	slices []iosched.SliceMemory
}

// lookAtSlices reads the heavy slices when no look of an earlier poll is kept.
func (m *machine) lookAtSlices() {
	if m.slices == nil && !m.ignoreCPUPressure {
		m.slices = m.readSlicesNow()
	}
}

// readSlicesNow is nil when the slices cannot be read, which it tells once.
func (m *machine) readSlicesNow() *slicesLook {
	found, err := m.readSlices()
	if err != nil {
		m.skipSlices(err)
		return nil
	}
	return &slicesLook{at: m.now(), slices: found}
}

func full(s iosched.SliceMemory) bool { return float64(s.Current) >= sliceFull*float64(s.Max) }

// shortSlices is the wait for the memory of the slice the task goes to, and
// for that of another one, whose tasks can only keep the disk busy.
func (m *machine) shortSlices(ctx context.Context) (own, other busyness, err error) {
	m.sliceReread = nil
	last := m.slices
	if last == nil {
		return own, other, nil
	}
	look := last
	for _, s := range last.slices {
		// The samples of the runnable count go on meanwhile.
		if left := sliceLook - m.now().Sub(last.at); full(s) && left > 0 {
			if err := m.pauseAndSample(ctx, left); err != nil {
				return own, other, err
			}
		}
	}
	if m.now().After(last.at) {
		look = m.readSlicesNow()
	}
	m.slices = look
	if look == nil {
		return own, other, nil
	}
	for _, s := range look.slices {
		b := m.sliceShort(s, last, look.at)
		if s.Own {
			own = b
		} else if other.why == "" {
			other = b
		}
	}
	return own, other, nil
}

// sliceWait is the wait for a short slice that goes before v, if any. Tasks
// short of memory read the disk without end: they, and not the disk, are the
// cause then, whatever slice they are in.
func sliceWait(v pressure.Verdict, own, other busyness) busyness {
	if pressureReasonKey(v) == "pressure:"+pressure.IO+":psi" {
		if own.why == "" {
			return other
		}
		return own
	}
	if v.Busy() {
		return busyness{}
	}
	return own
}

func (m *machine) sliceShort(s iosched.SliceMemory, last *slicesLook, at time.Time) busyness {
	if !full(s) {
		return busyness{}
	}
	var what string
	if float64(s.Pinned) >= sliceFull*float64(s.Max) {
		what = "with nothing to evict"
	} else {
		var speed float64
		for _, before := range last.slices {
			if span := at.Sub(last.at); before.Name == s.Name && s.Refaults > before.Refaults && span > 0 {
				speed = float64(s.Refaults-before.Refaults) * float64(os.Getpagesize()) / span.Seconds()
			}
		}
		if s.Own || m.sliceReread == nil {
			m.sliceReread = new(speed / (1 << 20))
		}
		if speed < sliceReread || float64(s.Pinned) < sliceWorking*float64(s.Max) {
			return busyness{}
		}
		what = fmt.Sprintf("and its tasks read evicted pages again at %.0f MiB/s, at or above %d", speed/(1<<20), sliceReread>>20)
	}
	holders, err := s.Holders()
	if err != nil {
		m.skipSlices(err)
		return busyness{}
	}
	if len(holders) == 0 {
		return busyness{}
	}
	return busyness{why: WhyMemory, key: "slice_memory", text: fmt.Sprintf("the memory of %s is full, %s of %s, %s; held by %s",
		s.Name, iosched.Bytes(s.Current), iosched.Bytes(s.Max), what, holderNames(holders, s.Current))}
}

func holderNames(holders []iosched.SliceHolder, rest int64) string {
	names := make([]string, 0, holdersShown+1)
	for _, h := range holders[:min(len(holders), holdersShown)] {
		names = append(names, h.Kind+" "+iosched.Bytes(h.Current))
		rest -= h.Current
	}
	// Smaller tasks, and the file cache that ended ones left.
	if rest >= 1<<20 {
		names = append(names, "others "+iosched.Bytes(rest))
	}
	return strings.Join(names, ", ")
}

func (m *machine) skipSlices(err error) {
	if m.sliceFaultTold {
		return
	}
	m.sliceFaultTold = true
	fmt.Fprintf(m.log, "graft: %s: the memory of the heavy tasks is not checked: %v\n", m.name, err)
}
