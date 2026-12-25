package loadgate

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/iosched"
)

// The heavy tasks' slice is short of memory when it is full and the pages it
// evicted come back: sliceRereads of its ceiling each second, so that all of
// it would be read again within 100 s. A slice full of file cache that nobody
// reads again is not short, and the kernel's memory pressure does not tell the
// two apart: it was seen near 1% with 160 MB/s read again.
const (
	sliceFull    = 0.95
	sliceRereads = 0.01
	// sliceLookMin and sliceLookMax bound the time between two looks.
	sliceLookMin = time.Second
	sliceLookMax = 30 * time.Second
	holdersShown = 3
)

type sliceLook struct {
	at       time.Time
	name     string
	refaults uint64
}

// sliceWait is the wait for the heavy tasks that hold the slice's memory. It
// ends when they need less of it, or when none is left.
func (m *machine) sliceWait(ctx context.Context) (busyness, error) {
	m.sliceReread = nil
	if m.ignoreCPUPressure || m.readSlice == nil {
		return busyness{}, nil
	}
	last := m.lastSlice
	m.lastSlice = nil
	for {
		s, ok, err := m.readSlice()
		if err != nil {
			m.skipSlice(err)
			return busyness{}, nil //nolint:empty-struct-return // skipSlice says that this measure is left out, as the ones the system lacks.
		}
		if !ok || float64(s.Current) < sliceFull*float64(s.Max) {
			return busyness{}, nil
		}
		now := m.now()
		look := &sliceLook{at: now, name: s.Name, refaults: s.Refaults}
		if last != nil && last.name == s.Name && s.Refaults >= last.refaults {
			if span := now.Sub(last.at); span >= sliceLookMin && span <= sliceLookMax {
				m.lastSlice = look
				rate := float64(s.Refaults-last.refaults) * float64(os.Getpagesize()) / span.Seconds()
				return m.sliceShort(s, rate), nil
			}
		}
		last = look
		if err := m.sleep(ctx, sliceLookMin); err != nil {
			return busyness{}, err
		}
	}
}

// sliceShort judges a full slice by how fast it reads evicted pages again.
func (m *machine) sliceShort(s iosched.SliceMemory, rate float64) busyness {
	m.sliceReread = new(rate / (1 << 20))
	limit := sliceRereads * float64(s.Max)
	if rate < limit {
		return busyness{}
	}
	holders, err := s.Holders()
	if err != nil {
		m.skipSlice(err)
		return busyness{}
	}
	if len(holders) == 0 {
		return busyness{}
	}
	names := make([]string, 0, holdersShown)
	for _, h := range holders[:min(len(holders), holdersShown)] {
		names = append(names, h.Kind+" "+iosched.Bytes(h.Current))
	}
	if more := len(holders) - len(names); more > 0 {
		names = append(names, fmt.Sprintf("%d more", more))
	}
	return busyness{why: WhyMemory, key: "slice_memory", text: fmt.Sprintf(
		"the memory of %s is full, %s of %s, and its tasks read evicted pages again at %.0f MiB/s, at or above %.0f; held by %s",
		s.Name, iosched.Bytes(s.Current), iosched.Bytes(s.Max), rate/(1<<20), limit/(1<<20), strings.Join(names, ", "))}
}

func (m *machine) skipSlice(err error) {
	if m.sliceFaultTold {
		return
	}
	m.sliceFaultTold = true
	fmt.Fprintf(m.log, "graft: %s: the memory of the heavy tasks' slice is not checked: %v\n", m.name, err)
}
