package loadgate

import (
	"path/filepath"
	"testing"
	"time"
)

// The first-measure check reads the reserve poll clock, not wall time: an
// admission an hour ahead of wall time is still within its grace by wall
// time, so only the replaced clock can say the grace is over. No wall-time
// bound decides the verdict.
func TestFirstUnmeasuredNowReadsReservePollClock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	admitted := time.Now().Add(time.Hour)
	release := putAdmissionRecord(t, path, reserveData{Cores: 1, Admitted: admitted.Format(time.RFC3339Nano), Task: "unmeasured"})
	defer func() { _ = release() }()
	old := reservePollNow
	defer func() { reservePollNow = old }()
	grace := reserveWindow + reservePollInterval

	reservePollNow = func() time.Time { return admitted.Add(grace - time.Millisecond) }
	if task, _, pending, err := firstUnmeasuredNow(path); err != nil || !pending || task != "unmeasured" {
		t.Fatalf("inside grace by the poll clock: task=%q pending=%v err=%v; want the admission held", task, pending, err)
	}
	reservePollNow = func() time.Time { return admitted.Add(grace + time.Second) }
	if task, _, pending, err := firstUnmeasuredNow(path); err != nil || pending {
		t.Fatalf("past grace by the poll clock: task=%q pending=%v err=%v; want no hold", task, pending, err)
	}
}
