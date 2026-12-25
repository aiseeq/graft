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

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestRushEntryPassesQuietWithoutRush(t *testing.T) {
	fakeMachine(t)
	fakeRush(t) // The ticket is open but rush stays off.
	setQuiet(t, time.Now().Add(time.Hour))
	dir := newProject(t, "projectB")
	var run RushRun
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	log := &testutil.SyncBuffer{}
	if spans, err := run.Wait(ctx, dir, "commit", log, nil); err != nil || len(spans) != 0 {
		t.Fatalf("quiet alone delayed the commit entry: waits %v, error %v, log %q", spans, err, log)
	}
	if !run.started.Load() {
		t.Fatal("the commit passed the entry without starting its run")
	}
}

// TestRushForeignEntryDoesNotWait: rush puts its project first and holds no
// other: projectB's entry passes at once, leaves no rush-held marker and
// starts its run, which then queues by the usual rules.
func TestRushForeignEntryDoesNotWait(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	dir := newProject(t, "projectB")
	if got := (&rushWatch{dir: dir, log: io.Discard}).fresh(); got.decision != pressure.RushOtherProject {
		t.Fatalf("projectB: decision %v, want foreign", got.decision)
	}
	var run RushRun
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	log := &testutil.SyncBuffer{}
	if spans, err := run.Wait(ctx, dir, "commit", log, nil); err != nil || len(spans) != 0 || log.String() != "" {
		t.Fatalf("rush of projectA delayed projectB's entry: waits %v, error %v, log %q", spans, err, log)
	}
	if !run.started.Load() {
		t.Fatal("projectB passed the entry without starting its run")
	}
	marker := fmt.Sprintf("rush-held.%d", os.Getpid())
	if live, err := lock.LiveData(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft"), marker); err != nil || len(live) != 0 {
		t.Fatalf("projectB left a rush-held marker: %v, %v", live, err)
	}
	path := filepath.Join(t.TempDir(), "load.lock")
	out := receiveOutcome(t, startIn(t.Context(), dir, "foreign", path, "", io.Discard, InRush(dir, &run)), 5*time.Second, "projectB's admission during rush")
	releaseOutcome(t, out)
	if out.err != nil {
		t.Fatal(out.err)
	}
	recs := admissions(t)
	if last := recs[len(recs)-1]; last.Verdict != "admitted" || last.Rush != "" || last.Priority {
		t.Errorf("projectB's admission during rush = %+v; want an ordinary one", last)
	}
}

func TestRushHoldLineOncePerMinute(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	setQuiet(t, time.Now().Add(time.Hour))
	dir := r.dir
	log := &testutil.SyncBuffer{}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	realRead := readRush
	polls := 0
	readRush = func(tree rushTree, now time.Time) (pressure.RushDecision, pressure.Rush, error) {
		polls++
		if polls == 4 {
			cancel()
		}
		return realRead(tree, now)
	}
	t.Cleanup(func() { readRush = realRead })
	var run RushRun
	if _, err := run.Wait(ctx, dir, "check", log, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("hold ended after %d polls with %v", polls, err)
	}
	if n := strings.Count(log.String(), "check: quiet mode, waiting; `busy --quiet-off` ends it"); n != 1 || strings.Contains(log.String(), "rush-off") {
		t.Fatalf("got %d hold lines across %d polls within a minute:\n%s", n, polls, log)
	}
}

// TestRushRetainsQuietDecisionDuringReadError: a quiet hold during rush keeps
// its last decision while the rush state cannot be read, even after quiet
// ends, and ends once the state reads again.
func TestRushRetainsQuietDecisionDuringReadError(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	setQuiet(t, time.Now().Add(time.Hour))
	dir := r.dir
	brokenRead := make(chan struct{})
	realRead := readRush
	var once sync.Once
	readRush = func(tree rushTree, now time.Time) (pressure.RushDecision, pressure.Rush, error) {
		decision, rush, err := realRead(tree, now)
		if err != nil {
			once.Do(func() { close(brokenRead) })
		}
		return decision, rush, err
	}
	t.Cleanup(func() { readRush = realRead })
	held := &signalWriter{text: "quiet mode, waiting", seen: make(chan struct{})}
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		var run RushRun
		_, err := run.Wait(ctx, dir, "check", held, nil)
		done <- err
	}()
	awaitSignal(t, held.seen, "an entry wait after reading quiet during rush")
	r.broken()
	awaitSignal(t, brokenRead, "a failed read during the hold")
	unquiet(t)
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
		t.Fatal("a readable state without quiet did not end the hold")
	}
}

// TestRushQuietThenClosedTicket: quiet during rush holds projectA's entry,
// still holds it once the rush ticket closes, and releases it when quiet
// ends; rush never holds it.
func TestRushQuietThenClosedTicket(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	setQuiet(t, time.Now().Add(time.Hour))
	dir := r.dir
	log := &testutil.SyncBuffer{}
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
	r.ticket("готово")
	select {
	case err := <-done:
		t.Fatalf("closing the ticket ended a quiet hold: %v", err)
	case <-time.After(4 * rushHoldPoll):
	}
	assertLiveRushMarker(t)
	unquiet(t)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("quiet-off did not end the hold")
	}
	if strings.Contains(log.String(), "rush") {
		t.Fatalf("projectA was told to wait for rush:\n%s", log)
	}
}

func TestRushQuietForeignEntry(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	setQuiet(t, time.Now().Add(time.Hour))
	for _, dir := range []string{newProject(t, "projectB"), t.TempDir()} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		var run RushRun
		spans, err := run.Wait(ctx, dir, "exec", io.Discard, nil)
		cancel()
		if err != nil || len(spans) != 0 || !run.started.Load() {
			t.Fatalf("foreign entry in %s: waits %v, error %v, started %t", dir, spans, err, run.started.Load())
		}
	}
}

func TestRushQuietMovesToOtherProject(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	other := &rushProject{t: t, dir: newProject(t, "projectB")}
	other.ticket("в работе")
	r.on()
	setQuiet(t, time.Now().Add(time.Hour))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var run RushRun
	// Move rush after the entry check, before the first poll of the hold.
	spans, err := run.Wait(ctx, r.dir, "exec", io.Discard, func() (bool, error) {
		other.on()
		return false, nil
	})
	if err != nil || len(spans) != 1 || spans[0].Why != WhyQuiet || !run.started.Load() {
		t.Fatalf("after rush moved: waits %v, error %v, started %t", spans, err, run.started.Load())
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

func awaitRushLog(t *testing.T, log *testutil.SyncBuffer, want string) {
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
	dir := r.dir
	var run RushRun
	if _, err := run.Wait(t.Context(), dir, "first entry", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	r.on()
	setQuiet(t, time.Now().Add(time.Hour))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if spans, err := run.Wait(ctx, dir, "next step", io.Discard, nil); err != nil || len(spans) != 0 {
		t.Fatalf("entry passed earlier, then got waits %v, error %v", spans, err)
	}
}

// TestRushOffStillWaitsForQuiet: rush-off does not end a quiet hold that
// began during rush; quiet-off does, and the whole hold is one quiet wait.
func TestRushOffStillWaitsForQuiet(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	r.on()
	setQuiet(t, time.Now().Add(time.Hour))
	dir := r.dir
	log := &testutil.SyncBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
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
	awaitRushLog(t, log, "quiet mode, waiting")
	r.off()
	select {
	case got := <-done:
		t.Fatalf("released while quiet was still active: %+v", got)
	case <-time.After(4 * rushHoldPoll):
	}
	assertLiveRushMarker(t)
	unquiet(t)
	select {
	case got := <-done:
		if got.err != nil || !slices.Equal(got.reasons, []string{WhyQuiet}) {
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
	setQuiet(t, time.Now().Add(time.Hour))
	dir := r.dir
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

	log := &testutil.SyncBuffer{}
	polls := make(chan chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	realRead := readRush
	first := true
	readRush = func(tree rushTree, now time.Time) (pressure.RushDecision, pressure.Rush, error) {
		if first {
			first = false
			return realRead(tree, now)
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
		return realRead(tree, now)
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
			t.Fatalf("hold ended before quiet-off: %v", err)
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
	unquiet(t)
	close(resume)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("quiet-off did not release the hold")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("marker remains after quiet-off: %v", err)
	}
}
