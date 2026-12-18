package loadgate

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// setLoadavg sets the 1-minute load average of the machine of fakeMachine.
func setLoadavg(t *testing.T, avg1 float64) {
	t.Helper()
	dir := os.Getenv(ProcEnv)
	tmp := filepath.Join(dir, "loadavg.tmp")
	if err := os.WriteFile(tmp, fmt.Appendf(nil, "%.2f 0.00 0.00 1/100 1\n", avg1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "loadavg")); err != nil {
		t.Fatal(err)
	}
}

func admittedFilesPattern(path string) string { return path + ".*.admitted" }

// A dip shorter than the admission interval lets only the queue head start.
func TestQueueDipAdmitsOneAtATime(t *testing.T) {
	for _, c := range []struct {
		dip  float64
		want int
	}{
		{19, 1},
		{18.5, 1},
	} {
		t.Run(fmt.Sprint(c.dip), func(t *testing.T) {
			if got := dipAdmits(t, c.dip, c.want); got != c.want {
				t.Errorf("a dip of the load average to %v let %d of the queued tasks in, want %d", c.dip, got, c.want)
			}
		})
	}
}

// dipAdmits queues five heavy tasks at load average 30 and
// runnable 13, dips the load average and returns how many of them it let in.
func dipAdmits(t *testing.T, dip float64, want int) int {
	t.Helper()
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(13)
	setLoadavg(t, 30)
	l := testLoad
	l.Settle = 10 * time.Second
	l.Interval = 5 * time.Second
	path := filepath.Join(t.TempDir(), "load.lock")
	seedCalmWindow(t, path, l.Settle, 13)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logw := &lockedLog{}
	var mu sync.Mutex
	admitted := 0
	var releases []func() error
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			_, release, err := WaitWithSettle(ctx, fmt.Sprintf("task%d", i), "projectA:agent", nil, l, path, "", 0, logw, "")
			if err != nil {
				return
			}
			mu.Lock()
			admitted++
			releases = append(releases, release)
			mu.Unlock()
		})
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return admitted }
	// The head of the queue waits for the machine.
	if !waitUntil(10*time.Second, func() bool { return strings.Contains(logw.String(), "load average 1m 30.00") }) {
		t.Fatalf("no task waited for the load average 30\n%s", logw.String())
	}
	if n := count(); n != 0 {
		t.Fatalf("%d admitted at load average 30", n)
	}
	setLoadavg(t, dip)
	// Keep the original queue and dip open for a fixed second after want;
	// any delayed extra admission is counted before the queue is canceled.
	reached := waitUntil(10*time.Second, func() bool { return count() >= want })
	if !reached {
		t.Errorf("only %d of %d expected tasks entered during the dip\n%s", count(), want, logw.String())
	}
	if reached {
		time.Sleep(time.Second)
	}
	setLoadavg(t, 30)
	cancel()
	wg.Wait()
	got := count()
	for _, r := range releases {
		if err := r(); err != nil {
			t.Error(err)
		}
	}
	if t.Failed() || got == 0 {
		t.Log(logw.String())
	}
	return got
}

// waitUntil polls cond until it holds or the timeout passes and reports
// whether it held.
func waitUntil(timeout time.Duration, cond func() bool) bool {
	for deadline := time.Now().Add(timeout); ; time.Sleep(5 * time.Millisecond) {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// An unknown load average cannot establish that the machine is calm, even when
// runnable alone is below the limit: a deploy's task waits past its budget
// until the load average is known.
func TestNoLoadAverageDoesNotAdmitCandidate(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "load.lock")
	p := &Priority{For: "deploy", Budget: newBudget(t, 30*time.Millisecond)}
	log := newNoteLog()
	done := startPriorityWait("unknown-la1", p, log, testLoad, path, "")
	note := log.awaitNote(t)
	assertSpentNote(t, note, "unknown-la1", "load average 1m is unknown", "now: load average 1m unknown")
	if strings.Contains(note, "not checked") || strings.Contains(note, "now: load average 1m 0.00") {
		t.Errorf("unknown load average was described as unchecked or numeric: %s", note)
	}
	if !strings.Contains(log.String(), "; admission waits for this measure") {
		t.Errorf("missing load-average note does not describe the actual admission wait: %s", log.String())
	}
	notAdmitted(t, done, 50*time.Millisecond, "the candidate with no load average")
	setLoadavg(t, 0)
	out := receiveOutcome(t, done, 5*time.Second, "the candidate with a load average")
	defer releaseOutcome(t, out)
	if out.err != nil {
		t.Fatalf("admission past the budget: %v", out.err)
	}
}

func TestBusyNowUnknownLoadAverageUsesAdmissionWaitMessage(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	busy, err := BusyNow(context.Background(), "synthetic", "projectA:synthetic", testLoad,
		filepath.Join(t.TempDir(), "load.lock"), &log)
	if err != nil || !busy {
		t.Fatalf("busy now = %v, %v; want unknown LA1 to hold the candidate", busy, err)
	}
	if got := log.String(); !strings.Contains(got, "; admission waits for this measure") {
		t.Fatalf("BusyNow missing-measure message = %q; want the actual admission wait", got)
	}
}

func TestBusyNowUnknownLoadAverageEmptyLockPathHasNeutralMessage(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	busy, err := BusyNow(context.Background(), "synthetic", "projectA:synthetic", testLoad,
		"", &log)
	if err != nil || busy {
		t.Fatalf("BusyNow without a lock path = %v, %v; want a neutral early return", busy, err)
	}
	if got := log.String(); !strings.Contains(got, "load average unavailable") || strings.Contains(got, "admission waits for this measure") {
		t.Fatalf("BusyNow missing-measure message = %q; want a neutral note", got)
	}
}

func TestNoLoadAveragePastLoadMessageIsNeutral(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	_, release, err := Wait(context.Background(), "synthetic", "projectA:synthetic", nil, testLoad,
		filepath.Join(t.TempDir(), "load.lock"), &log, "synthetic past-load reason")
	if err != nil {
		t.Fatal(err)
	}
	if release != nil {
		defer func() {
			if err := release(); err != nil {
				t.Errorf("release: %v", err)
			}
		}()
	}
	got := log.String()
	if !strings.Contains(got, "load average unavailable") || strings.Contains(got, "admission waits for this measure") ||
		!strings.Contains(got, "passed CPU load limit by --past-load") {
		t.Fatalf("past-load message = %q; want neutral missing-measure note and pass", got)
	}
}

func TestNoLoadAverageDiskCheckerMessageIsNeutral(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "loadavg")); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	checker := NewDiskBusyChecker("synthetic disk checker", "projectA:disk-check", testLoad, &log)
	if why, err := checker.Why(context.Background()); err != nil || why != "" {
		t.Fatalf("disk checker why = %q, %v; want no blocking reason", why, err)
	}
	got := log.String()
	if !strings.Contains(got, "load average unavailable") || strings.Contains(got, "admission waits for this measure") {
		t.Fatalf("disk checker message = %q; want neutral missing-measure note", got)
	}
}

type lockedLog struct {
	mu sync.Mutex
	b  []byte
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b = append(l.b, []byte(time.Now().Format("05.000")+" ")...)
	l.b = append(l.b, p...)
	return len(p), nil
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.b)
}

// TestNoStatAdmits: without /proc/stat (Windows, macOS) the machine's threads
// are not known, nor, unless pressure.yaml sets runnable, a runnable limit:
// CPU checks are unavailable. The queue still admits.
func TestNoStatAdmits(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	if err := os.Remove(filepath.Join(os.Getenv(ProcEnv), "stat")); err != nil {
		t.Fatal(err)
	}
	limits := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "akit", "pressure.yaml")
	if err := os.WriteFile(limits, []byte("max_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "load.lock")
	for _, name := range []string{"first", "next"} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		adm, release, err := WaitWithSettle(ctx, name, "projectA:"+name, nil, testLoad, path, "", 0, io.Discard, "")
		cancel()
		if err != nil {
			t.Fatalf("%s task with no /proc/stat: %+v, %v", name, adm, err)
		}
		defer release()
	}
}
