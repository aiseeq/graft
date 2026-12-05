package loadgate

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
)

// burnCPU makes the reserve poll read a process that uses 50 cores' worth of
// CPU all along: a running reserve of a few cores ends by CPU at its first
// window. The poll reads fast.
func burnCPU(t *testing.T) {
	t.Helper()
	oldP, oldW, oldR := reservePollInterval, reserveWindow, reserveCPUReader
	t.Cleanup(func() { reservePollInterval, reserveWindow, reserveCPUReader = oldP, oldW, oldR })
	reservePollInterval, reserveWindow = 5*time.Millisecond, 20*time.Millisecond
	start := time.Now()
	reserveCPUReader = func(int) (float64, error) { return 50 * time.Since(start).Seconds(), nil }
}

// TestHeldReserveStaysWholeUntilStart: a reserve made held stays whole from
// its creation, with no moment for the poll to end it first, past its cap and
// while the process burns CPU. Its cores count in full as unseen load, its
// record is written once, and it does not hold the queue for a first CPU
// measure; start then runs the reserve, and the CPU ends it.
func TestHeldReserveStaysWholeUntilStart(t *testing.T) {
	burnCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	const cores, capped = 2.0, 100 * time.Millisecond
	res, err := startAdmission(path, "waiting-task", cores, capped, io.Discard, true, admissionIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	defer res.release()
	written := admittedRecords(t, path)
	time.Sleep(3*capped + 2*reserveWindow)
	if got := res.end(); got != "" {
		t.Fatalf("reserve ended %q while held; want it whole", got)
	}
	if sum, err := liveReserveCores(path); err != nil || sum != cores {
		t.Fatalf("live reserve while held = %v, %v; want %v", sum, err, cores)
	}
	gone := func(time.Time) float64 { return 0 }
	if unseen, err := unseenAdmittedCores(path, gone); err != nil || unseen != cores {
		t.Fatalf("unseen admitted cores while held, past any decay = %v, %v; want all %v", unseen, err, cores)
	}
	// An older graft decays the record by its age like any admission: it is
	// not written again to look fresh, which would hold that graft's queue
	// for a first measure all through the wait.
	if again := admittedRecords(t, path); len(again) != 1 || again[0] != written[0] {
		t.Fatalf("admitted records after the wait %q; want the one written at admission %q", again, written)
	}
	if task, _, pending, err := firstUnmeasuredAdmission(path, time.Now(), time.Hour); err != nil || pending {
		t.Fatalf("first-measure pause = %q, %v, %v; want none for a task that has not started", task, pending, err)
	}
	res.start()
	if admittedWaiting(t, path) {
		t.Fatal("admitted record still waiting after start")
	}
	deadline := time.Now().Add(2 * time.Second)
	for res.end() == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := res.end(); got != "cpu" {
		t.Fatalf("reserve end after start %q; want cpu", got)
	}
}

// TestHeldReserveThroughWait: an admission through Wait with HoldReserve
// keeps its reserve past load.settle while the process burns CPU, until
// ReserveStart.
func TestHeldReserveThroughWait(t *testing.T) {
	fakeMachine(t)
	setProfileHistory(t, "projectA:held", 2)
	burnCPU(t)
	l := testLoad
	l.Settle = 50 * time.Millisecond
	path := filepath.Join(t.TempDir(), "load.lock")
	adm, release, err := Wait(context.Background(), "held", "projectA:held", nil, l, path, io.Discard, "", HoldReserve())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	time.Sleep(6 * l.Settle)
	if got := adm.ReserveEnd(); got != "" {
		t.Fatalf("reserve ended %q before ReserveStart; want it held", got)
	}
	if sum, err := liveReserveCores(path); err != nil || sum != adm.ReserveCores || sum == 0 {
		t.Fatalf("live reserve = %v, %v; want %v", sum, err, adm.ReserveCores)
	}
	adm.ReserveStart()
	deadline := time.Now().Add(2 * time.Second)
	for adm.ReserveEnd() == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := adm.ReserveEnd(); got != "cpu" {
		t.Fatalf("reserve end after ReserveStart %q; want cpu", got)
	}
}

// TestHeldReserveReleasedWhileHeld: a held reserve released without a start
// leaves no record, and a later start does not block.
func TestHeldReserveReleasedWhileHeld(t *testing.T) {
	burnCPU(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	res, err := startAdmission(path, "done-task", 1, time.Hour, io.Discard, true, admissionIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	if err := res.release(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * reservePollInterval)
	done := make(chan struct{})
	go func() {
		res.start()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("start of a released reserve blocked")
	}
	files, err := lock.LiveDataRaw(filepath.Dir(path), admittedPattern(path))
	if err != nil || len(files) != 0 {
		t.Fatalf("admitted records after release = %d, %v; want none", len(files), err)
	}
	if sum, err := liveReserveCores(path); err != nil || sum != 0 {
		t.Fatalf("live reserve after release = %v, %v; want none", sum, err)
	}
}

// TestHeldReserveStartKeepsWaitingRecord: the record cannot be written again
// as the reserve starts; the one marked waiting stays and counts in full,
// more than the task may use, never less, and one line says so.
func TestHeldReserveStartKeepsWaitingRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load.lock")
	var log syncBuffer
	res, err := startAdmission(path, "stuck-task", 2, time.Hour, &log, true, admissionIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	res.start()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := res.release(); err != nil {
			t.Error(err)
		}
	}()
	waiting := admittedWaiting(t, path)
	unseen, unseenErr := unseenAdmittedCores(path, func(time.Time) float64 { return 0 })
	if !waiting || unseenErr != nil || unseen != 2 {
		t.Fatalf("after a failed rewrite: waiting %v, unseen %v, %v; want the waiting record counted in full", waiting, unseen, unseenErr)
	}
	if got := strings.Count(log.String(), "stays marked waiting and counts in full"); got != 1 {
		t.Fatalf("log %q; want one line on the record left waiting", log.String())
	}
}

// admittedRecords are the contents of the live admitted records.
func admittedRecords(t *testing.T, path string) []string {
	t.Helper()
	files, err := lock.LiveDataRaw(filepath.Dir(path), admittedPattern(path))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		out = append(out, string(f.Data))
	}
	return out
}

func admittedWaiting(t *testing.T, path string) bool {
	t.Helper()
	files, err := lock.LiveDataRaw(filepath.Dir(path), admittedPattern(path))
	if err != nil || len(files) == 0 {
		t.Fatalf("admitted records = %d, %v", len(files), err)
	}
	for _, f := range files {
		var d reserveData
		if err := json.Unmarshal(f.Data, &d); err != nil {
			t.Fatalf("%s: %v", f.Path, err)
		}
		if d.Waiting || strings.Contains(string(f.Data), `"waiting"`) {
			return true
		}
	}
	return false
}

// syncBuffer is a log the reserve poll may write while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
