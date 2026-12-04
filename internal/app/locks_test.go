package app

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
)

func TestLocksShowsLegacyLoadHolderAsUnknown(t *testing.T) {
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
	if !strings.Contains(output.String(), "candidate is unknown") || strings.Contains(output.String(), "machine has room") {
		t.Fatalf("graft locks output = %q, want unknown candidate for legacy holder", output.String())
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
		"graft: the load queue head candidate is unknown",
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
	candidate := 2.5
	since := time.Now().Add(-time.Minute)
	if err := ticket.SetQueueState(context.Background(), lock.QueueState{Profile: "projectA:exec", Candidate: &candidate, Reason: "reserve", ReasonText: "candidate 2.5 does not fit without live reserves", ExitHatchSince: &since}); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	a := &App{Dir: root, Stdout: &output}
	if err := a.Locks(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"lock load free, queue head graft exec (starting a heavy task), pid ",
		"(1 queued)",
		"candidate 2.50 cores",
		"waits for reserve",
		"candidate 2.5 does not fit without live reserves",
		"exit hatch in 2m",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("graft locks output = %q, want %q", output.String(), want)
		}
	}
	if strings.Contains(output.String(), "no locks held") {
		t.Errorf("graft locks output = %q, says no locks held with a queued head", output.String())
	}
}

func TestLocksHeadWithoutMetadataIsUnknownAndFreshHeadKeepsSettlingText(t *testing.T) {
	if got := loadQueueStateLine(nil); !strings.Contains(got, "candidate is unknown") || strings.Contains(got, "machine has room") {
		t.Fatalf("legacy head line = %q", got)
	}
	candidate := 1.0
	if got := loadQueueStateLine(&lock.QueueState{Profile: "projectA:exec", Candidate: &candidate}); !strings.Contains(got, "starting or settling") {
		t.Fatalf("fresh head line = %q", got)
	}
}

func TestLoadQueueHeadReportsUnreadableState(t *testing.T) {
	line := loadQueueItemLine(lock.QueueItem{Holder: "head holder", StateUnreadable: "read state: is a directory"})
	if !strings.Contains(line, "state unreadable: read state: is a directory") {
		t.Fatalf("unreadable head state line = %q", line)
	}
}

func TestLoadQueueStateShowsDistinctReserveExplanations(t *testing.T) {
	candidate := 2.5
	first := loadQueueStateLine(&lock.QueueState{Profile: "projectA:exec", Candidate: &candidate, Reason: "reserve", ReasonText: "candidate 2.5 does not fit without reserves"})
	second := loadQueueStateLine(&lock.QueueState{Profile: "projectA:exec", Candidate: &candidate, Reason: "reserve", ReasonText: "runnable 10 plus 1.0 of live reserves reaches 11"})
	if !strings.Contains(first, "candidate 2.5 does not fit without reserves") || !strings.Contains(second, "runnable 10 plus 1.0 of live reserves reaches 11") || first == second {
		t.Fatalf("reserve explanations collapsed: first=%q second=%q", first, second)
	}
}

func TestLoadQueueHeadLineUsesStateFromTheNamedTicket(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	first, err := lock.JoinFIFO(ctx, path, "first", false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Leave()
	second, err := lock.JoinFIFO(ctx, path, "second", false)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Leave()
	candidate := 1.5
	if err := first.SetQueueState(ctx, lock.QueueState{Profile: "projectA:first", Candidate: &candidate, Reason: "reserve", ReasonText: "first ticket reason"}); err != nil {
		t.Fatal(err)
	}
	if err := second.SetQueueState(ctx, lock.QueueState{Profile: "projectA:second", Candidate: &candidate, Reason: "load", ReasonText: "second ticket reason"}); err != nil {
		t.Fatal(err)
	}
	items, err := lock.QueueDetails(ctx, path)
	if err != nil || len(items) != 2 {
		t.Fatalf("QueueDetails = %+v, %v", items, err)
	}
	line := loadQueueItemLine(items[0])
	if !strings.Contains(line, "first, pid ") || !strings.Contains(line, "first ticket reason") || strings.Contains(line, "second ticket reason") {
		t.Fatalf("named head state line = %q", line)
	}
}
