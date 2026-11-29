package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

func TestLocksShowsLoadQueueQuietWait(t *testing.T) {
	cache := t.TempDir()
	state := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	quietDir := filepath.Join(state, "akit")
	if err := os.MkdirAll(quietDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quietDir, "quiet-until"), []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if out, err := exec.Command("git", "init", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	loadLockPath := filepath.Join(cache, "graft", "load.lock")
	holder, err := lock.TryAcquire(loadLockPath, "graft exec (starting a heavy task)")
	if err != nil {
		t.Fatal(err)
	}
	if holder == nil {
		t.Fatal("could not acquire synthetic load lock")
	}
	defer holder.Release()

	var output bytes.Buffer
	a := &App{Dir: root, Stdout: &output}
	if err := a.Locks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "waits: quiet mode until") {
		t.Fatalf("graft locks output = %q, want quiet queue reason", output.String())
	}
}

func TestLocksKeepsRecordedHeadWaitWhenFreshMeasureIsClear(t *testing.T) {
	at := time.Date(2026, 11, 29, 13, 2, 0, 0, time.UTC)
	wait := &loadgate.QueueWait{Time: at, Kind: "projectA:exec", Why: "runnable 12 plus 1.0 of the live reserves reaches 12", Candidate: new(0.5)}
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	since := at.Add(-time.Minute)
	writeAdmissionWait(t, cache, os.Getpid(), at, wait.Kind, wait.Why, *wait.Candidate)
	holder := fmt.Sprintf("synthetic head, pid %d, queued since %s", os.Getpid(), since.Format(time.RFC3339))
	got := loadQueueLineWith(context.Background(), "load.lock", holder, userconfig.MachineLoad{},
		func(_ context.Context, name, kind string, _ userconfig.MachineLoad, _ string, cores float64, _ io.Writer) (string, error) {
			if name != "graft locks" || kind != wait.Kind || cores != .5 {
				t.Fatalf("measurement used name %q, kind %q, cores %v", name, kind, cores)
			}
			return "", nil
		})
	if !strings.Contains(got, "reserve") || !strings.Contains(got, at.Format(time.RFC3339)) || strings.Contains(got, "starting or settling") {
		t.Fatalf("load queue line = %q; want recorded reserve reason and timestamp", got)
	}
}

func TestLocksIgnoresWaitForSamePIDBeforeTicketTime(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	since := time.Date(2026, 11, 29, 13, 2, 0, 0, time.UTC)
	writeAdmissionWait(t, cache, os.Getpid(), since.Add(-time.Second), "projectA:stale", "stale reserve reason", 6)
	holder := fmt.Sprintf("synthetic head, pid %d, queued since %s", os.Getpid(), since.Format(time.RFC3339))
	got := loadQueueLineWith(context.Background(), "load.lock", holder, userconfig.MachineLoad{},
		func(_ context.Context, name, kind string, _ userconfig.MachineLoad, _ string, _ float64, _ io.Writer) (string, error) {
			if kind != "graft locks" {
				t.Fatalf("stale wait was used as kind %q", kind)
			}
			return "", nil
		})
	if strings.Contains(got, "stale reserve reason") || !strings.Contains(got, "starting or settling") {
		t.Fatalf("load queue line = %q; stale PID record must not identify this ticket", got)
	}
}

func TestLocksNamesUnparsableHeadTicket(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	measured := false
	measure := func(context.Context, string, string, userconfig.MachineLoad, string, float64, io.Writer) (string, error) {
		measured = true
		return "", nil
	}
	for _, holder := range []string{
		"synthetic head, pid x12, queued since 2026-11-29T13:02:00Z",
		"synthetic head, pid 12, queued since yesterday",
	} {
		got := loadQueueLineWith(context.Background(), "load.lock", holder, userconfig.MachineLoad{}, measure)
		if !strings.Contains(got, "cannot read the head's admission") {
			t.Errorf("load queue line for %q = %q; an unparsable ticket must be named, not read as no record", holder, got)
		}
	}
	if measured {
		t.Error("an unparsable head ticket was measured as if it had no record")
	}
	got := loadQueueLineWith(context.Background(), "load.lock", "synthetic head without a ticket", userconfig.MachineLoad{}, measure)
	if !strings.Contains(got, "starting or settling") {
		t.Errorf("load queue line without a ticket = %q; want the room line", got)
	}
}

func TestLocksReportsLoadMeasureErrorAndContinues(t *testing.T) {
	cache := t.TempDir()
	state := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	quietDir := filepath.Join(state, "akit")
	if err := os.MkdirAll(quietDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quietDir, "quiet-until"), []byte("not a timestamp\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if out, err := exec.Command("git", "init", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	loadDir := filepath.Join(cache, "graft")
	loadHolder, err := lock.TryAcquire(filepath.Join(loadDir, "load.lock"), "load head")
	if err != nil || loadHolder == nil {
		t.Fatalf("acquire load lock: holder=%v err=%v", loadHolder, err)
	}
	defer loadHolder.Release()
	settleHolder, err := lock.TryAcquire(filepath.Join(loadDir, "load.settle.lock"), "settler")
	if err != nil || settleHolder == nil {
		t.Fatalf("acquire settle lock: holder=%v err=%v", settleHolder, err)
	}
	defer settleHolder.Release()

	var output bytes.Buffer
	a := &App{Dir: root, Stdout: &output}
	if err := a.Locks(context.Background()); err != nil {
		t.Fatalf("Locks returned an error: %v\n%s", err, output.String())
	}
	for _, want := range []string{
		"graft: the load queue: cannot measure the machine:",
		"lock load held by load head",
		"lock load.settle held by settler",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("graft locks output = %q, want %q", output.String(), want)
		}
	}
}

// TestLocksShowsAQueueHeadThatGaveTheLockUp: the load queue's head that waits
// for the machine gives load.lock up between its readings; graft locks still
// shows it and why the queue waits.
func TestLocksShowsAQueueHeadThatGaveTheLockUp(t *testing.T) {
	cache := t.TempDir()
	state := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	quietDir := filepath.Join(state, "akit")
	if err := os.MkdirAll(quietDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quietDir, "quiet-until"), []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if out, err := exec.Command("git", "init", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	ticket, err := lock.JoinFIFO(context.Background(), filepath.Join(cache, "graft", "load.lock"), "graft exec (starting a heavy task)", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Leave()

	var output bytes.Buffer
	a := &App{Dir: root, Stdout: &output}
	if err := a.Locks(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"lock load free, queue head graft exec (starting a heavy task), pid ",
		"(1 queued)",
		"waits: quiet mode until",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("graft locks output = %q, want %q", output.String(), want)
		}
	}
	if strings.Contains(output.String(), "no locks held") {
		t.Errorf("graft locks output = %q, says no locks held with a queued head", output.String())
	}
}

func writeAdmissionWait(t *testing.T, cache string, pid int, at time.Time, kind, why string, candidate float64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(cache, "graft"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := map[string]any{"pid": pid, "run": "synthetic-run", "kind": kind, "verdict": "wait", "why": why, "time": at, "candidate": candidate}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "graft", "admissions.jsonl"), append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}
