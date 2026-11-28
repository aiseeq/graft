package loadgate

import (
	"context"
	"github.com/aiseeq/graft/v2/internal/lock"
	"io"
	"path/filepath"
	"testing"
	"time"
)

func TestSeatResumptionWithoutQueueWaitKeepsExitHatchSeries(t *testing.T) {
	for _, tc := range []struct {
		name             string
		rejoin, priority bool
	}{{"pause", false, false}, {"rejoin", true, false}, {"budget-pause", false, true}, {"budget-rejoin", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "load.lock")
			ticket, err := lock.JoinFIFO(context.Background(), path, "candidate", tc.priority)
			if err != nil {
				t.Fatal(err)
			}
			m := newMachine(testLoad, io.Discard, "candidate", "probe")
			m.seat = &seat{holder: "candidate", loadPath: path, loadTicket: ticket, log: io.Discard, priority: tc.priority}
			t.Cleanup(func() { _ = m.seat.close() })
			var res resumed
			if err = m.seat.takeLoad(context.Background(), &res); err != nil {
				t.Fatal(err)
			}
			if tc.rejoin {
				err = m.seat.leaveLoad()
			} else {
				err = m.seat.yield()
			}
			if err != nil {
				t.Fatal(err)
			}
			since := time.Now().Add(-time.Minute)
			m.exitHatchSince = since
			m.exitHatchLast = time.Now()
			mark := time.Now()
			var p *Priority
			if tc.priority {
				p = &Priority{For: "deploy", Budget: newBudget(t, time.Minute), Fail: true}
			}
			err = m.resumeSeat(context.Background(), p, &mark, WhyReserve)
			t.Logf("err=%v rejoined=%t priority=%t retained=%t lock=%t", err, tc.rejoin, tc.priority, m.exitHatchSince.Equal(since), m.seat.loadLock != nil)
			if err != nil || !m.exitHatchSince.Equal(since) || m.seat.loadLock == nil {
				t.Fail()
			}
		})
	}
}
