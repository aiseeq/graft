package loadgate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/akit/v2/pressure"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

// linesFrom are the lines of log that begin with prefix.
func linesFrom(log, prefix string) []string {
	var lines []string
	for line := range strings.Lines(log) {
		if strings.HasPrefix(line, prefix) {
			lines = append(lines, line)
		}
	}
	return lines
}

const (
	queueLine = "graft: waiting in the load.lock queue"
	stillLine = "graft: still waiting for the write lock load.lock ("
)

func joinLoadQueue(t *testing.T, path, holder string, priority bool) *lock.Ticket {
	t.Helper()
	ticket, err := lock.JoinFIFO(t.Context(), path, holder, priority)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ticket.Leave() })
	return ticket
}

func leaveQueue(t *testing.T, ticket *lock.Ticket) {
	t.Helper()
	if err := ticket.Leave(); err != nil {
		t.Fatal(err)
	}
}

// TestLongQueueWaitSaysTheQueueOnceAndItsLength: a task behind five others says
// once who is the first of them, nothing as they leave, and how many are left
// every half an hour.
func TestLongQueueWaitSaysTheQueueOnceAndItsLength(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	noDiskSource(t)
	setRunnable(1)
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "load.lock")
		var ahead []*lock.Ticket
		for i := range 5 {
			ahead = append(ahead, joinLoadQueue(t, path, fmt.Sprintf("other %d", i), false))
		}
		log := &testutil.SyncBuffer{}
		started := time.Now()
		done := startWait(t.Context(), "own", nil, path, "", log)
		for _, ticket := range ahead[:3] {
			notAdmitted(t, done, 5*time.Minute, "the task behind the others")
			leaveQueue(t, ticket)
		}
		notAdmitted(t, done, time.Until(started.Add(29*time.Minute)), "the task behind two others")
		lines := linesFrom(log.String(), queueLine)
		if len(lines) != 1 || log.String() != lines[0] {
			t.Fatalf("a task behind a queue that moved three times said\n%swant one line about the queue", log.String())
		}
		for _, want := range []string{queueLine + " behind other 0, pid ", " (5 ahead)", "own has not started", "graft queue shows"} {
			if !strings.Contains(lines[0], want) {
				t.Errorf("the line has no %q: %s", want, lines[0])
			}
		}
		if strings.Contains(lines[0], "other 1") {
			t.Errorf("the line names more than the first: %s", lines[0])
		}
		notAdmitted(t, done, 2*time.Minute, "the task behind two others")
		still := linesFrom(log.String(), stillLine)
		if len(still) != 1 || !strings.HasPrefix(still[0], stillLine+"2 ahead in the queue; ") || strings.Contains(still[0], "other") {
			t.Errorf("after 31m the task said %q, want one line with the number of those ahead", still)
		}
		notAdmitted(t, done, 30*time.Minute, "the task behind two others")
		if still = linesFrom(log.String(), stillLine); len(still) != 2 {
			t.Errorf("after 61m the task said %q, want a second line", still)
		}
		for _, ticket := range ahead[3:] {
			leaveQueue(t, ticket)
		}
		out := receiveOutcome(t, done, time.Minute, "the task at the head")
		if out.err != nil {
			t.Fatal(out.err)
		}
		releaseOutcome(t, out)
		if lines = linesFrom(log.String(), queueLine); len(lines) != 1 {
			t.Errorf("lines about the queue = %q, want one", lines)
		}
	})
}

// TestQueueIsSaidOncePerAdmission: whatever makes a task wait in the queue anew,
// it does not name again who is ahead. Each case keeps it behind another ticket
// before and after.
func TestQueueIsSaidOncePerAdmission(t *testing.T) {
	const long = 2 * time.Minute
	admitted := func(t *testing.T, done <-chan waitOutcome) {
		t.Helper()
		out := receiveOutcome(t, done, time.Minute, "the task at the head")
		if out.err != nil {
			t.Fatal(out.err)
		}
		releaseOutcome(t, out)
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, path string, log *testutil.SyncBuffer, setRunnable func(int))
	}{
		{"a priority ticket goes ahead of the head during its pause", func(t *testing.T, path string, log *testutil.SyncBuffer, setRunnable func(int)) {
			setRunnable(40)
			first := joinLoadQueue(t, path, "first", false)
			done := startWait(t.Context(), "own", nil, path, "", log)
			notAdmitted(t, done, long, "the task behind the first")
			leaveQueue(t, first)
			notAdmitted(t, done, 5*time.Second, "the head on a busy machine")
			if !strings.Contains(log.String(), ", waiting\n") {
				t.Fatalf("the task did not become the head:\n%s", log)
			}
			priority := joinLoadQueue(t, path, "priority", true)
			setRunnable(1)
			notAdmitted(t, done, long, "the task behind the priority ticket")
			leaveQueue(t, priority)
			admitted(t, done)
		}},
		{"the rush mode begins", func(t *testing.T, path string, log *testutil.SyncBuffer, setRunnable func(int)) {
			resetRush(t, time.Second)
			var rush pressure.RushDecision // guarded by rushReads
			oldRead := readRush
			readRush = func(rushTree, time.Time) (pressure.RushDecision, pressure.Rush, error) {
				return rush, pressure.Rush{}, nil
			}
			defer func() { readRush = oldRead }()
			first := joinLoadQueue(t, path, "first", true)
			done := startIn(t.Context(), t.TempDir(), "own", path, "", log)
			notAdmitted(t, done, long, "the task behind the first")
			rushReads.Lock()
			rush = pressure.RushEligible
			rushReads.Unlock()
			notAdmitted(t, done, long, "the task in rush")
			awaitPriorityTickets(t, path, 2)
			leaveQueue(t, first)
			admitted(t, done)
		}},
		{"the budget of the deploy runs out", func(t *testing.T, path string, log *testutil.SyncBuffer, setRunnable func(int)) {
			first := joinLoadQueue(t, path, "first", true)
			p := &Priority{For: "projectA deploy", Budget: newBudget(t, long)}
			done := startWait(t.Context(), "own", p, path, "", log)
			notAdmitted(t, done, 2*long, "the task behind the first")
			if !strings.Contains(log.String(), spentNote) {
				t.Fatalf("the budget is not spent:\n%s", log)
			}
			leaveQueue(t, first)
			admitted(t, done)
		}},
		{"the place of the rerun expires", func(t *testing.T, path string, log *testutil.SyncBuffer, setRunnable func(int)) {
			first := joinLoadQueue(t, path, "first", true)
			place, err := TryRerun(path, "projectA:own")
			if err != nil {
				t.Fatal(err)
			}
			done := startIn(t.Context(), "", "own", path, "", log, Rerun(place))
			awaitPriorityTickets(t, path, 2)
			notAdmitted(t, done, rerunLimit+long, "the task behind the first")
			awaitPriorityTickets(t, path, 1)
			leaveQueue(t, first)
			admitted(t, done)
		}},
		{"the step waits a second time", func(t *testing.T, path string, log *testutil.SyncBuffer, setRunnable func(int)) {
			first := joinLoadQueue(t, path, "first", false)
			deferred := DeferVerdict()
			ctx, cancel := context.WithTimeout(t.Context(), long)
			defer cancel()
			out := <-startIn(ctx, "", "own", path, "", log, deferred)
			if !errors.Is(out.err, context.DeadlineExceeded) {
				t.Fatalf("the first wait ended with %v", out.err)
			}
			done := startIn(t.Context(), "", "own", path, "", log, deferred)
			notAdmitted(t, done, long, "the task behind the first")
			leaveQueue(t, first)
			admitted(t, done)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRunnable, _, _ := fakeMachine(t)
			noDiskSource(t)
			setRunnable(1)
			synctest.Test(t, func(t *testing.T) {
				log := &testutil.SyncBuffer{}
				tc.run(t, filepath.Join(t.TempDir(), "load.lock"), log, setRunnable)
				if lines := linesFrom(log.String(), queueLine); len(lines) != 1 || !strings.Contains(lines[0], " behind first, pid ") {
					t.Errorf("lines about the queue = %q, want one that names the first ticket", lines)
				}
			})
		})
	}
}
