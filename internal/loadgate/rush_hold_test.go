package loadgate

import (
	"context"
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
)

func TestRushQueuedHoldYieldsBothLocks(t *testing.T) {
	fakeMachine(t)
	r := fakeRush(t)
	foreignDir := newProject(t, "projectB")
	dir := t.TempDir()
	load, settle := filepath.Join(dir, "load.lock"), filepath.Join(dir, "load.settle.lock")
	reading, finishReading := make(chan struct{}), make(chan struct{})
	var once sync.Once
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	factory := pressureMeterFactory
	pressureMeterFactory = func(root string) machineMeter {
		return &hookMeter{inner: factory(root), onRead: func(kind string, _ bool) {
			if kind == "projectA:foreign" {
				once.Do(func() {
					close(reading)
					select {
					case <-finishReading:
					case <-ctx.Done():
					}
				})
			}
		}}
	}
	t.Cleanup(func() { pressureMeterFactory = factory })

	held := &signalWriter{text: "waits for the end of rush projectA (proj-123)", seen: make(chan struct{})}
	var run RushRun
	foreign := startIn(ctx, foreignDir, "foreign", load, settle, "", 2, held, InRush(foreignDir, &run))
	awaitSignal(t, reading, "foreign task holding both locks at its first measurement")
	if !run.started.Load() {
		t.Error("taking the queue locks did not start the run")
	}
	before := map[string][]string{}
	for _, path := range []string{load, settle} {
		holders, err := lock.Holders(path)
		if err != nil || len(holders) != 1 {
			t.Fatalf("%s holders = %v, %v before rush", path, holders, err)
		}
		tickets, err := filepath.Glob(path + ".queue.*.lticket")
		if err != nil || len(tickets) != 1 {
			t.Fatalf("%s tickets = %v, %v before rush", path, tickets, err)
		}
		before[path] = tickets
	}
	r.on()
	close(finishReading)
	awaitSignal(t, held.seen, "foreign task held at the admission boundary")
	for _, path := range []string{load, settle} {
		holders, err := lock.Holders(path)
		if err != nil || len(holders) != 0 {
			t.Errorf("%s holders = %v, %v during hold", path, holders, err)
		}
		tickets, err := filepath.Glob(path + ".queue.*.lticket")
		if err != nil || !slices.Equal(tickets, before[path]) {
			t.Errorf("%s tickets = %v, %v during hold, want %v", path, tickets, err, before[path])
		}
	}
	cache := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft")
	marker := fmt.Sprintf("rush-held.%d", os.Getpid())
	live, err := lock.LiveData(cache, marker)
	if err != nil || len(live) != 1 {
		t.Errorf("live rush marker = %v, %v", live, err)
	}
	own := receiveOutcome(t, startIn(ctx, r.dir, "own", load, settle, "", 2, io.Discard), 3*time.Second, "projectA admitted during rush")
	if own.err != nil {
		t.Fatal(own.err)
	}
	releaseOutcome(t, own)
	for _, path := range []string{load, settle} {
		tickets, err := filepath.Glob(path + ".queue.*.lticket")
		if err != nil || !slices.Equal(tickets, before[path]) {
			t.Errorf("%s tickets = %v, %v after projectA, want %v", path, tickets, err, before[path])
		}
	}
	r.off()
	out := receiveOutcome(t, foreign, 3*time.Second, "projectB admitted after rush")
	if out.err != nil || out.adm.Waits[WhyRush] == 0 {
		t.Errorf("foreign admission error = %v, waits = %v", out.err, out.adm.Waits)
	}
	releaseOutcome(t, out)
	assertQueueEmpty(t, load)
	assertQueueEmpty(t, settle)
	if _, err := os.Stat(filepath.Join(cache, marker)); !os.IsNotExist(err) {
		t.Errorf("rush marker remains: %v", err)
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
	if strings.Contains(log.String(), "waits for the end of rush") {
		t.Fatal(log.String())
	}
	unquiet(t)
	awaitRushLog(t, log, "waits for the end of rush projectA (proj-123)")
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
