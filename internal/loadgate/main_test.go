package loadgate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
)

// defaultIOWindowFloor is ioWindowFloor as the package sets it, before
// TestMain turns it off.
var defaultIOWindowFloor = ioWindowFloor

// TestMain turns the IO window floor off: tests of other rules would sleep
// it out between looks. TestPollTwoSecondsKeepsFiveSecondIOWithoutDiskSource
// sets it.
func TestMain(m *testing.M) {
	ioWindowFloor = 0
	os.Exit(runTests(m))
}

// runTests runs the tests with a state directory of their own: a test that sets
// none, as fakeMachine does, would read and write the user's modes. A helper
// process keeps the directory of the test that started it.
func runTests(m *testing.M) int {
	if inTempDir(os.Getenv("XDG_STATE_HOME")) {
		return m.Run()
	}
	dir, err := os.MkdirTemp("", "graft-loadgate-state-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	if err := os.Setenv("XDG_STATE_HOME", dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// TestModesAreNotTheUsers: the state of a test that sets no directory of its
// own is not the user's.
func TestModesAreNotTheUsers(t *testing.T) {
	path, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	if !inTempDir(path) {
		t.Errorf("the rush mode is %s", path)
	}
}

// inTempDir knows both directories a test writes to: os.MkdirTemp takes
// TMPDIR, t.TempDir takes GOTMPDIR when the user sets it.
func inTempDir(path string) bool {
	for _, dir := range []string{os.TempDir(), os.Getenv("GOTMPDIR")} {
		if dir != "" && strings.HasPrefix(path, filepath.Clean(dir)+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func TestInTempDirUsesGoTempDir(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("GOTMPDIR", root+"/")
	if !inTempDir(filepath.Join(root, "test", "state")) {
		t.Error("a test directory under GOTMPDIR was rejected")
	}
	if inTempDir(root + "-other/state") {
		t.Error("a directory beside GOTMPDIR was accepted")
	}
}

// TestIOWindowFloorIsFiveSeconds: the floor matches aguard's fixed disk
// window.
func TestIOWindowFloorIsFiveSeconds(t *testing.T) {
	if defaultIOWindowFloor != 5*time.Second {
		t.Errorf("ioWindowFloor = %s; want 5s", defaultIOWindowFloor)
	}
}

// TestAddWaitExtendsAContiguousSpan: polls of one wait make one span, a gap
// or another reason starts a new one, and the sums stay per reason.
func TestAddWaitExtendsAContiguousSpan(t *testing.T) {
	m := &machine{waits: Waits{}}
	t0 := time.Unix(1_000_000, 0)
	m.addWait(WhyQueue, t0, t0.Add(2*time.Second))
	m.addWait(WhyQueue, t0.Add(2*time.Second), t0.Add(4*time.Second))
	m.addWait(WhyQueue, t0.Add(4*time.Second), t0.Add(6*time.Second))
	m.addWait("load", t0.Add(6*time.Second), t0.Add(7*time.Second))
	m.addWait("load", t0.Add(9*time.Second), t0.Add(10*time.Second))
	if len(m.waitSpans) != 3 {
		t.Fatalf("spans = %v; want 3: one queue, two load around a gap", m.waitSpans)
	}
	if got := m.waitSpans[0].End.Sub(m.waitSpans[0].Start); got != 6*time.Second {
		t.Errorf("queue span = %s; want 6s", got)
	}
	if m.waits[WhyQueue] != 6*time.Second || m.waits["load"] != 2*time.Second {
		t.Errorf("waits = %v; want queue 6s, load 2s", m.waits)
	}
}
