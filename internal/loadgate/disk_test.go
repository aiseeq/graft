package loadgate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
)

// diskSource is a disk state source on its socket in XDG_RUNTIME_DIR: it
// answers every reading with the IO full time of the last 5 seconds set,
// or the error set; kinds records each request's kind field.
type diskSource struct {
	mu    sync.Mutex
	ioMS  float64
	fail  string
	kinds []string
}

var fakeDiskSeq atomic.Uint64

func setTestRuntimeDir(t *testing.T) string {
	t.Helper()
	dir := fmt.Sprintf("@graft-test-%d-%d", os.Getpid(), fakeDiskSeq.Add(1))
	t.Setenv("XDG_RUNTIME_DIR", dir)
	return dir
}

// noDiskSource takes fakeMachine's disk state source away for the tasks of a
// synctest bubble, which read the calm pressure/io file instead: the source
// answers on the real clock, and inside the bubble its socket would hold the
// virtual one.
func noDiskSource(t *testing.T) {
	t.Helper()
	setTestRuntimeDir(t)
}

func fakeDisk(t *testing.T) *diskSource {
	t.Helper()
	// Use an abstract socket so a long TMPDIR does not exceed sockaddr_un's
	// pathname limit and no socket file needs cleanup.
	dir := setTestRuntimeDir(t)
	ln, err := net.Listen("unix", filepath.Join(dir, "io-state.sock"))
	if err != nil {
		t.Fatal(err)
	}
	d := &diskSource{}
	var served sync.WaitGroup
	served.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			d.answer(t, conn)
		}
	})
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Error(err)
		}
		served.Wait()
	})
	return d
}

func (d *diskSource) set(ioMS float64, fail string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ioMS, d.fail = ioMS, fail
}

func (d *diskSource) asked() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.kinds...)
}

func (d *diskSource) answer(t *testing.T, conn net.Conn) {
	defer conn.Close()
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if errors.Is(err, io.EOF) && len(line) == 0 {
		// A look the wait's end cut short closes before it asks.
		return
	}
	if err != nil {
		t.Errorf("disk source: %v", err)
		return
	}
	var req struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		t.Errorf("disk source: %q: %v", line, err)
		return
	}
	d.mu.Lock()
	d.kinds = append(d.kinds, req.Kind)
	answer := map[string]any{"v": 1, "at": time.Now().Format(time.RFC3339Nano),
		"5s": map[string]any{"io_full_ms": d.ioMS, "capped": map[string]any{"capped": false}}, "open": map[string]any{"open": false, "ms": 0},
	}
	if d.fail != "" {
		answer = map[string]any{"v": 1, "error": d.fail}
	}
	d.mu.Unlock()
	if err := json.NewEncoder(conn).Encode(answer); err != nil {
		t.Errorf("disk source: %v", err)
	}
}

// TestDiskSourceIsAsked: the admission reads the disk state source once.
func TestDiskSourceIsAsked(t *testing.T) {
	fakeMachine(t)
	d := fakeDisk(t)
	var log strings.Builder
	adm, release, err := Wait(context.Background(), "build", "projectA:build", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), &log, "")
	if err != nil || log.Len() != 0 {
		t.Fatalf("%v:\n%s", err, log.String())
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if kinds := d.asked(); len(kinds) != 1 {
		t.Errorf("the source was asked %d times, want once", len(kinds))
	}
	if adm.Waits == nil {
		t.Errorf("admission has no waits map")
	}
}

// TestPollTwoSecondsKeepsFiveSecondIOWithoutDiskSource: without the disk
// state source akit measures IO pressure since the previous look, so a poll
// under the IO window floor waits the floor; with the source, or a poll above
// the floor, the poll stays as it is. The floor is scaled down here; it is
// five seconds outside the tests.
func TestPollTwoSecondsKeepsFiveSecondIOWithoutDiskSource(t *testing.T) {
	floor := 400 * time.Millisecond
	setFloor := func(t *testing.T) {
		old := ioWindowFloor
		ioWindowFloor = floor
		t.Cleanup(func() { ioWindowFloor = old })
	}
	busyMachine := func(t *testing.T, poll time.Duration, diskFails bool) (*machine, busyness, string) {
		t.Helper()
		setRunnable, _, _ := fakeMachine(t)
		setRunnable(22)
		if diskFails {
			fakeDisk(t).set(0, "synthetic failure")
		}
		l := testLoad
		l.Poll = poll
		m := newMachine(l, io.Discard, "poll-floor", "projectA:poll-floor")
		lockPath := filepath.Join(t.TempDir(), "load.lock")
		b, err := m.measure(context.Background(), true, lockPath)
		if err != nil || b.why == "" {
			t.Fatalf("initial measure = %+v, %v; want busy", b, err)
		}
		return m, b, lockPath
	}

	t.Run("source unavailable", func(t *testing.T) {
		setFloor(t)
		m, b, lockPath := busyMachine(t, floor/3, true)
		pause := m.waitPause(context.Background(), b)
		if pause != floor {
			t.Errorf("pause = %s; want the floor %s", pause, floor)
		}
		if err := m.pause(context.Background(), pause); err != nil {
			t.Fatal(err)
		}
		if _, err := m.measure(context.Background(), false, lockPath); err != nil {
			t.Fatal(err)
		}
		if got := m.lastView.Load.IOWindow; got < floor {
			t.Errorf("IOWindow = %s; want at least %s", got, floor)
		}
	})

	t.Run("source unavailable, poll above the floor", func(t *testing.T) {
		setFloor(t)
		m, b, _ := busyMachine(t, 2*floor, true)
		pause := m.waitPause(context.Background(), b)
		if pause != 2*floor {
			t.Errorf("pause = %s; want the poll %s", pause, 2*floor)
		}
	})

	t.Run("source available", func(t *testing.T) {
		setFloor(t)
		m, b, _ := busyMachine(t, floor/3, false)
		pause := m.waitPause(context.Background(), b)
		if pause != floor/3 {
			t.Errorf("pause = %s; want the poll %s", pause, floor/3)
		}
	})

	t.Run("disk busy checker", func(t *testing.T) {
		setFloor(t)
		fakeMachine(t)
		fakeDisk(t).set(0, "synthetic failure")
		l := testLoad
		l.Poll = floor / 3
		c := NewDiskBusyChecker("gocache trim", "projectA:trim", l, io.Discard)
		if _, err := c.Why(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := c.Poll(); got != floor {
			t.Errorf("Poll = %s; want the floor %s", got, floor)
		}
	})
}

// TestNoDiskSourceUsesPSI: without the disk state source, or with one that
// fails, the admission says so once and measures the disk by the IO
// pressure's total.
func TestNoDiskSourceUsesPSI(t *testing.T) {
	for _, c := range []struct {
		name, want string
		source     func(t *testing.T)
	}{
		{"none", "graft: build: " + pressure.ErrNoIOSource.Error() + ", PSI total used\n",
			func(t *testing.T) { setTestRuntimeDir(t) }},
		{"failing", "graft: build: " + pressure.ErrIOSourceFailed.Error() + ": no data yet, PSI total used\n",
			func(t *testing.T) { fakeDisk(t).set(0, "no data yet") }},
		{"no PSI either", "graft: build: " + pressure.ErrNoIOSource.Error() + ", and no IO pressure either: the disk is not checked\n",
			func(t *testing.T) {
				setTestRuntimeDir(t)
				if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "pressure", "io")); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			setRunnable, _, _ := fakeMachine(t)
			c.source(t)
			setRunnable(30)
			go func() {
				time.Sleep(100 * time.Millisecond)
				setRunnable(1)
			}()
			var log strings.Builder
			_, release, err := Wait(context.Background(), "build", "projectA:build", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), &log, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
			// Told once over the readings of a wait.
			if got := strings.Count(log.String(), c.want); got != 1 {
				t.Errorf("log, want %q once:\n%s", c.want, log.String())
			}
		})
	}
}

// TestBusyNowAsksTheSource: BusyNow reads the disk state source as Wait does.
func TestBusyNowAsksTheSource(t *testing.T) {
	fakeMachine(t)
	d := fakeDisk(t)
	d.set(2000, "") // 40% of 5 s
	var log strings.Builder
	busy, err := BusyNow(context.Background(), "test", "projectA:test", testLoad, "", &log)
	if err != nil || !busy {
		t.Fatalf("busy %v, %v:\n%s", busy, err, log.String())
	}
	if kinds := d.asked(); len(kinds) != 1 {
		t.Errorf("the source was asked %d times, want once", len(kinds))
	}
}
