package loadgate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/gofrs/flock"
)

func TestRound3Contention(t *testing.T) {
	for _, cancelHead := range []bool{false, true} {
		fakeMachine(t)
		path := filepath.Join(t.TempDir(), "load.lock")
		guard := flock.New(path + ".runnable.lock")
		if err := guard.Lock(); err != nil {
			t.Fatal(err)
		}
		defer guard.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		seedCalmWindow(t, path, 10*time.Second, 1)
		done := startWaitLoad(ctx, "first", nil, userconfig.DefaultLoad, path, "", "", io.Discard)
		if !waitUntil(3*time.Second, func() bool { h, _ := lock.Holders(path); return len(h) > 0 }) {
			t.Fatal("head didn't acquire load.lock")
		}
		notAdmitted(t, done, 120*time.Millisecond, "guard held")
		h, err := lock.Holders(path)
		if err != nil || len(h) != 1 {
			t.Fatalf("load.lock %v, %v", h, err)
		}
		t.Logf("still pending after 120ms, load.lock holder %v", h)
		if cancelHead {
			cancel()
		} else if err := guard.Unlock(); err != nil {
			t.Fatal(err)
		}
		out := receiveOutcome(t, done, 4*time.Second, "head")
		defer releaseOutcome(t, out)
		if cancelHead != errors.Is(out.err, context.Canceled) || (!cancelHead && out.err != nil) {
			t.Fatalf("cancel=%v, err=%v", cancelHead, out.err)
		}
		h, err = lock.Holders(path)
		q, e := lock.Queue(t.Context(), path)
		if err != nil || e != nil || len(h)+len(q) > 0 {
			t.Fatalf("leak: %v %v %v %v", h, err, q, e)
		}
		t.Logf("cancel=%v, returned %v; no holder or ticket left", cancelHead, out.err)
	}
}

func TestRound3Writers(t *testing.T) {
	now := time.Unix(1800000000, 0)
	if path := os.Getenv("R3_WINDOW_PATH"); path != "" {
		m := measuredMachine(t, &now, path)
		m.seat = &seat{loadPath: path}
		for range 7 {
			if err := m.capture(t.Context(), m.seat.loadPath, false); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	fakeMachine(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRound3Writers$")
			cmd.Env = append(os.Environ(), "R3_WINDOW_PATH="+path)
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%v: %s", err, b)
			}
		})
	}
	wg.Wait()
	w, err := readWindow(path + ".runnable")
	if err != nil || len(w.Samples) != 1 || w.Samples[0].Readings != 42 || w.Samples[0].Sum != 42 {
		t.Fatalf("lost update %+v %v", w, err)
	}
	t.Logf("6 processes, 7 captures each: %+v", w)
}

func r3Seed(t *testing.T, path, boot string, at time.Time, n int) {
	t.Helper()
	var w runnableWindow
	for i := 10; i >= 0; i-- {
		w.add(bootStamp{BootID: boot, At: time.Duration(at.UnixNano()) - time.Duration(i)*time.Second}, n, 10*time.Second)
	}
	data, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".runnable", data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRound3ColdOrStale(t *testing.T) {
	fakeMachine(t)
	for _, mode := range []string{"empty", "previous boot", "1501ms", "malformed"} {
		path := filepath.Join(t.TempDir(), "load.lock")
		now := time.Unix(1800000000, 0)
		switch mode {
		case "previous boot":
			r3Seed(t, path, "previous", now, 1)
		case "1501ms":
			r3Seed(t, path, "synthetic", now.Add(-1501*time.Millisecond), 1)
		case "malformed":
			if err := os.WriteFile(path+".runnable", []byte("{bad"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		m := measuredMachine(t, &now, path)
		a, done, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		d := a.AdmittedAt.Sub(m.admissionStart)
		t.Logf("%s: %v, %d bins", mode, d, len(m.window.Samples))
		if d != 10*time.Second {
			t.Errorf("%s: expected 10s", mode)
		}
	}
}

func TestRound3Probe(t *testing.T) {
	fakeMachine(t)
	path := filepath.Join(t.TempDir(), "load.lock")
	if err := writeStamp(path, bootStamp{BootID: "old", At: time.Second}); err != nil {
		t.Fatal(err)
	}
	for _, offset := range []time.Duration{0, time.Hour, 24 * time.Hour} {
		now := time.Unix(1800000000, 0).Add(offset)
		m := measuredMachine(t, &now, path)
		m.probePath = path
		b, err := m.measure(t.Context(), true, path)
		if err != nil {
			t.Fatal(err)
		}
		if b.why != "" || m.decision.SinceLastS != nil {
			t.Errorf("offset %s, previous boot affected probe: %+v, elapsed=%v", offset, b, m.decision.SinceLastS)
		}
	}
	data, err := os.ReadFile(path + ".last")
	var stamp bootStamp
	if err != nil || json.Unmarshal(data, &stamp) != nil || stamp != (bootStamp{BootID: "old", At: time.Second}) {
		t.Fatalf("probe changed .last: %s, %v", data, err)
	}
}

func TestRound3OneSecond(t *testing.T) {
	set, _, _ := fakeMachine(t)
	setRunnableLimit(t, 16)
	set(32)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1800000000, 0)
	m := measuredMachine(t, &now, path)
	m.l.Settle = time.Second
	m.l.Interval = time.Second
	stamp, _ := m.bootNow()
	if err := writeStamp(path, stamp); err != nil {
		t.Fatal(err)
	}
	advance := m.sleep
	m.sleep = func(ctx context.Context, d time.Duration) error {
		if err := advance(ctx, d); err != nil {
			return err
		}
		if now.Sub(m.admissionStart) >= time.Second {
			set(1)
		}
		return nil
	}
	a, done, err := waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", m)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if gap := a.AdmittedAt.Sub(m.admissionStart); gap <= time.Second || len(m.window.Samples) < 2 {
		t.Errorf("admission at %v, mean=%g, samples=%+v", gap, m.runnable, m.window.Samples)
	}
	// After one second idle the previous window is entirely gone, even
	// though the gap is within the usual 1.5 second scheduling tolerance.
	now = now.Add(time.Second)
	next := measuredMachine(t, &now, path)
	next.l.Settle = time.Second
	next.l.Interval = time.Second
	a, done, err = waitWithMachine(t.Context(), nil, path, "", 0, io.Discard, "", next)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if gap := a.AdmittedAt.Sub(next.admissionStart); gap != time.Second || len(next.window.Samples) < 2 {
		t.Errorf("expired one-second window: wait=%v, samples=%+v", gap, next.window.Samples)
	}
}

// Elapse 30s between taking the timestamp for the window update and
// checking .last, e.g. delayed fsync of the new window, or suspend.
func TestRound3Stall(t *testing.T) {
	set, _, _ := fakeMachine(t)
	setRunnableLimit(t, 16)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1800000000, 0)
	m := measuredMachine(t, &now, path)
	r3Seed(t, path, "synthetic", now, 1)
	before, _ := m.bootNow()
	if err := writeStamp(path, before); err != nil {
		t.Fatal(err)
	}
	clock := m.bootNow
	reads := 0
	var load, settle *lock.Ticket
	m.bootNow = func() (bootStamp, error) {
		reads++
		if reads == 1 {
			load, settle = m.seat.loadTicket, m.seat.settleTicket
		}
		if reads == 2 {
			now = now.Add(30 * time.Second)
			set(40)
			setLoadavg(t, 35)
		}
		return clock()
	}
	m.sleep = func(ctx context.Context, _ time.Duration) error {
		if m.seat.loadTicket != load || m.seat.settleTicket != settle {
			t.Fatal("stale reading replaced a queue ticket")
		}
		for _, ticket := range []*lock.Ticket{load, settle} {
			if head, err := ticket.Head(ctx); err != nil || !head {
				t.Fatalf("ticket lost its place: %v, %v", head, err)
			}
		}
		return context.Canceled
	}
	a, done, err := waitWithMachine(t.Context(), nil, path, path+".settle", time.Second, io.Discard, "", m)
	if done != nil {
		defer done()
	}
	if errors.Is(err, context.Canceled) {
		if m.runnable != 40 || m.avg1 != 35 {
			t.Fatalf("stale pressure after retry: runnable=%g LA1=%g", m.runnable, m.avg1)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Errorf("admitted at %v, window age %v, runnable=%g LA1=%g; current 40/35, limits 16/22", a.AdmittedAt.Sub(m.admissionStart), time.Duration(now.UnixNano())-m.window.Updated, m.runnable, m.avg1)
}

type guardWaitHook func()

func (f guardWaitHook) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "still waiting for the write lock load.lock.queue.lock") {
		f()
	}
	return len(p), nil
}

// Contend on the actual final guard. Advance the synthetic boot clock
// only after the task has tried to take that guard and found it busy.
func TestRound3LateGuard(t *testing.T) {
	set, _, _ := fakeMachine(t)
	setRunnableLimit(t, 16)
	path := filepath.Join(t.TempDir(), "load.lock")
	now := time.Unix(1800000000, 0)
	r3Seed(t, path, "synthetic", now, 1)
	m := measuredMachine(t, &now, path)
	guard := flock.New(path + ".queue.lock")
	defer guard.Close()
	oldInterval := queueMessageInterval
	queueMessageInterval = 20 * time.Millisecond
	t.Cleanup(func() { queueMessageInterval = oldInterval })
	// The messages are written apart from the task: the hook only tells the
	// clock, which the task reads, to advance.
	var late atomic.Bool
	log := guardWaitHook(func() {
		if !late.CompareAndSwap(false, true) {
			return
		}
		if err := guard.Unlock(); err != nil {
			t.Error(err)
		}
	})
	advance := sync.OnceFunc(func() { now = now.Add(10100 * time.Millisecond) })
	m.now = func() time.Time {
		if late.Load() {
			advance()
		}
		return now
	}
	var once sync.Once
	clock := m.bootNow
	m.bootNow = func() (bootStamp, error) {
		m.now()
		at, err := clock()
		once.Do(func() {
			if e := guard.Lock(); e != nil {
				t.Fatal(e)
			}
			set(40)
			setLoadavg(t, 35)
		})
		return at, err
	}
	m.sleep = func(context.Context, time.Duration) error { return context.Canceled }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, done, err := waitWithMachine(ctx, nil, path, "", 0, log, "", m)
	if done != nil {
		defer done()
	}
	if !errors.Is(err, context.Canceled) || now.Sub(m.admissionStart) != 10100*time.Millisecond || m.runnable != 40 || m.avg1 != 35 {
		t.Fatalf("after guard delay: admission=%+v, error=%v, runnable=%g LA1=%g", a, err, m.runnable, m.avg1)
	}
}
