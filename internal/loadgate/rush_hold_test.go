package loadgate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
	"golang.org/x/sys/unix"
)

func TestRushEntryPassesQuietWithoutRush(t *testing.T) {
	fakeMachine(t)
	fakeRush(t) // The ticket is open but rush stays off.
	setQuiet(t, time.Now().Add(time.Hour))
	dir := newProject(t, "projectB")
	var run RushRun
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	log := &testWriter{}
	if spans, err := run.Wait(ctx, dir, "commit", log, nil); err != nil || len(spans) != 0 {
		t.Fatalf("quiet alone delayed the commit entry: waits %v, error %v, log %q", spans, err, log)
	}
	if !run.started.Load() {
		t.Fatal("the commit passed the entry without starting its run")
	}
}

func TestRushHoldLineOncePerMinute(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	dir := newProject(t, "projectB")
	log := &testWriter{}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	realRead := readRush
	polls := 0
	readRush = func(dir string, now time.Time) (pressure.RushDecision, pressure.Rush, error) {
		polls++
		if polls == 4 {
			cancel()
		}
		return realRead(dir, now)
	}
	t.Cleanup(func() { readRush = realRead })
	var run RushRun
	if _, err := run.Wait(ctx, dir, "check", log, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("hold ended after %d polls with %v", polls, err)
	}
	if n := strings.Count(log.String(), "waits for the end of rush projectA"); n != 1 {
		t.Fatalf("got %d hold lines across %d polls within a minute:\n%s", n, polls, log)
	}
}

func TestRushRetainsForeignDecisionDuringReadError(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	dir := newProject(t, "projectB")
	brokenRead := make(chan struct{})
	realRead := readRush
	var once sync.Once
	readRush = func(dir string, now time.Time) (pressure.RushDecision, pressure.Rush, error) {
		decision, rush, err := realRead(dir, now)
		if err != nil {
			once.Do(func() { close(brokenRead) })
		}
		return decision, rush, err
	}
	t.Cleanup(func() { readRush = realRead })
	held := &signalWriter{text: "waits for the end of rush ", seen: make(chan struct{})}
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		var run RushRun
		_, err := run.Wait(ctx, dir, "check", held, nil)
		done <- err
	}()
	awaitSignal(t, held.seen, "an entry wait after reading active rush")
	r.broken()
	awaitSignal(t, brokenRead, "a failed read during the hold")
	select {
	case err := <-done:
		t.Fatalf("read error ended the hold: %v", err)
	case <-time.After(4 * rushHoldPoll):
	}
	r.off()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("rush-off did not end the hold")
	}
}

func TestRushQuietThenClosedTicket(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	setQuiet(t, time.Now().Add(time.Hour))
	dir := newProject(t, "projectB")
	log := &testWriter{}
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		var run RushRun
		_, err := run.Wait(ctx, dir, "check", log, nil)
		done <- err
	}()
	awaitRushLog(t, log, "quiet mode, waiting")
	assertLiveRushMarker(t)
	if strings.Contains(log.String(), "waits for the end of rush") {
		t.Fatal(log.String())
	}
	unquiet(t)
	awaitRushLog(t, log, "waits for the end of rush projectA (proj-123)")
	assertLiveRushMarker(t)
	r.ticket("готово")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("closing the ticket did not end the hold")
	}
}

func assertLiveRushMarker(t *testing.T) {
	t.Helper()
	cache := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft")
	marker := fmt.Sprintf("rush-held.%d", os.Getpid())
	live, err := lock.LiveData(cache, marker)
	if err != nil || len(live) != 1 {
		t.Fatalf("expected a locked rush marker, got %v, %v", live, err)
	}
	if !strings.Contains(string(live[0].Data), `"project":"projectA"`) ||
		!strings.Contains(string(live[0].Data), `"ticket":"proj-123"`) {
		t.Fatalf("marker contents: %s", live[0].Data)
	}
}

func awaitRushLog(t *testing.T, log *testWriter, want string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if strings.Contains(log.String(), want) {
			return
		}
	}
	t.Fatalf("want log %q, got %q", want, log)
}

func TestRushEntryStartsRun(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	dir := newProject(t, "projectB")
	var run RushRun
	if _, err := run.Wait(t.Context(), dir, "first entry", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	r.on()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if spans, err := run.Wait(ctx, dir, "next step", io.Discard, nil); err != nil || len(spans) != 0 {
		t.Fatalf("entry passed earlier, then got waits %v, error %v", spans, err)
	}
}

func TestRushOffStillWaitsForQuiet(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	dir := newProject(t, "projectB")
	changed := make(chan struct{})
	log := &testWriter{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	realRead := readRush
	reads := 0
	readRush = func(dir string, now time.Time) (pressure.RushDecision, pressure.Rush, error) {
		reads++
		if reads == 2 {
			select {
			case <-changed:
			case <-ctx.Done():
			}
		}
		return realRead(dir, now)
	}
	t.Cleanup(func() { readRush = realRead })
	type outcome struct {
		reasons []string
		err     error
	}
	done := make(chan outcome, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		var run RushRun
		spans, err := run.Wait(ctx, dir, "check", log, nil)
		var reasons []string
		for _, span := range spans {
			reasons = append(reasons, span.Why)
		}
		done <- outcome{reasons, err}
	}()
	defer func() {
		cancel()
		<-joined
	}()
	awaitRushLog(t, log, "waits for the end of rush projectA (proj-123)")
	setQuiet(t, time.Now().Add(time.Hour))
	r.off()
	close(changed)
	awaitRushLog(t, log, "quiet mode, waiting")
	assertLiveRushMarker(t)
	select {
	case got := <-done:
		t.Fatalf("released while quiet was still active: %+v", got)
	default:
	}
	unquiet(t)
	select {
	case got := <-done:
		if got.err != nil || !slices.Equal(got.reasons, []string{WhyRush, WhyQuiet}) {
			t.Fatalf("finished the hold with %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("turning quiet off did not release the entry")
	}
}

func TestRushHeldMarkerRecoversOnNextPoll(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	dir := newProject(t, "projectB")
	cache := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("rush-held.%d", os.Getpid())
	path := filepath.Join(cache, marker)
	observer, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	if err := unix.Flock(int(observer.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	log := &testWriter{}
	polls := make(chan chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	realRead := readRush
	first := true
	readRush = func(dir string, now time.Time) (pressure.RushDecision, pressure.Rush, error) {
		if first {
			first = false
			return realRead(dir, now)
		}
		// A new read means the previous poll has checked the marker.
		resume := make(chan struct{})
		select {
		case polls <- resume:
			select {
			case <-resume:
			case <-ctx.Done():
			}
		case <-ctx.Done():
		}
		return realRead(dir, now)
	}
	t.Cleanup(func() { readRush = realRead })
	done := make(chan error, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		var run RushRun
		_, err := run.Wait(ctx, dir, "check", log, nil)
		done <- err
	}()
	defer func() {
		cancel()
		<-joined
	}()
	nextPoll := func() chan struct{} {
		t.Helper()
		select {
		case resume := <-polls:
			return resume
		case err := <-done:
			t.Fatalf("hold ended before rush-off: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("held run did not reach its next poll")
		}
		return nil
	}
	assertLive := func() {
		t.Helper()
		markers, err := lock.LiveData(cache, marker)
		if err != nil || len(markers) != 1 {
			t.Fatalf("after one poll the marker is not held by the run: %v, %v", markers, err)
		}
		if !strings.Contains(string(markers[0].Data), `"ticket":"proj-123"`) {
			t.Fatalf("marker contents: %s", markers[0].Data)
		}
	}

	close(nextPoll()) // Keep the observer's lock for a second failed attempt.
	resume := nextPoll()
	if n := strings.Count(log.String(), "warning: recording rush wait:"); n != 1 {
		t.Errorf("want one warning across two failed polls, got %d:\n%s", n, log)
	}
	if err := observer.Close(); err != nil {
		t.Fatal(err)
	}
	close(resume)
	resume = nextPoll()
	assertLive()

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	close(resume)
	resume = nextPoll()
	assertLive()
	r.off()
	close(resume)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("rush-off did not release the hold")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("marker remains after rush-off: %v", err)
	}
}
