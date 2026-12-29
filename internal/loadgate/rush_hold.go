package loadgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/akit/v2/pause"
	"github.com/aiseeq/akit/v2/pressure"
	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/fsx"
	"github.com/aiseeq/graft/v2/internal/progress"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// rushHoldPollText is rushHoldPoll as text: the integration tests build a
// graft with a short one through -ldflags, which set only strings.
var rushHoldPollText = "5s"

var rushHoldPoll = mustDuration(rushHoldPollText)

func mustDuration(text string) time.Duration {
	d, err := time.ParseDuration(text)
	if err != nil {
		panic(err)
	}
	return d
}

// Wait checks rush before a command starts work and marks it started after
// the check passes. Only quiet mode during the project's own rush holds
// a command here. Other projects proceed to ordinary admission. The light
// callback can exempt a gate from a hold without marking it started.
func (r *RushRun) Wait(ctx context.Context, dir, name string, log io.Writer, light func() (bool, error)) ([]stats.WaitSpan, error) {
	if r.continues(log) {
		return nil, nil
	}
	w := rushWatch{dir: dir, log: log, run: r}
	state := w.fresh()
	if !w.waits(state) {
		if !r.continues(log) {
			r.admit(log)
		}
		return nil, nil
	}
	if light != nil {
		canSkip, err := light()
		if canSkip || err != nil {
			return nil, err
		}
	}
	spans, err := w.wait(ctx, name, state)
	if err == nil && !r.continues(log) {
		r.admit(log)
	}
	return spans, err
}

func (w *rushWatch) waits(s rushState) bool {
	return s.decision == pressure.RushQuiet && !w.run.continues(w.log)
}

func (w *rushWatch) wait(ctx context.Context, name string, state rushState) ([]stats.WaitSpan, error) {
	w.holdQuiet = true
	release := joinRushHold(w.log)
	defer release()
	from := time.Now()
	var said time.Time
	for w.waits(state) {
		now := time.Now()
		refreshRushHeld(w.log, state.rush, now)
		if now.Sub(said) >= time.Minute {
			progress.Printf(w.log, "graft: %s: quiet mode, waiting; `busy --quiet-off` ends it\n", name)
			said = now
		}
		// The jitter spreads reads when several processes are held at once.
		poll := rushHoldPoll - rushHoldPoll/5 + rand.N(rushHoldPoll*2/5)
		if err := pause.For(ctx, poll); err != nil {
			return []stats.WaitSpan{stats.NewWaitSpan(from, time.Now(), WhyQuiet)}, fmt.Errorf("waiting for the end of quiet mode: %w", err)
		}
		state = w.freshHold(state.rush)
	}
	return []stats.WaitSpan{stats.NewWaitSpan(from, time.Now(), WhyQuiet)}, nil
}

// freshHold keeps a quiet hold when rush ends, even on ticket closure.
// Moving rush to another project releases this entry to ordinary admission.
func (w *rushWatch) freshHold(previous pressure.Rush) rushState {
	state := w.fresh()
	if state.decision == pressure.RushOtherProject {
		return state
	}
	quiet, err := readHoldQuiet()
	if err != nil {
		rushReads.Lock()
		w.warnReadLocked(err, "keeping the last quiet reading")
		rushReads.Unlock()
	} else {
		w.holdQuiet = quiet
	}
	if w.holdQuiet {
		if state.decision == pressure.RushInactive {
			state.rush = previous
		}
		state.decision = pressure.RushQuiet
	}
	return state
}

func readHoldQuiet() (bool, error) {
	quiet, err := quietMode()
	if err != nil {
		return false, err
	}
	return quiet()
}

// A single PID can have more than one admission waiting. Share its marker
// until the last wait ends, including when a poll has to reacquire it.
var rushHeld = struct {
	sync.Mutex
	file        *os.File
	rushID      string
	refs        int
	lastWarning time.Time
}{}

func joinRushHold(log io.Writer) func() {
	rushHeld.Lock()
	rushHeld.refs++
	rushHeld.Unlock()
	return func() {
		rushHeld.Lock()
		defer rushHeld.Unlock()
		rushHeld.refs--
		if rushHeld.refs != 0 {
			return
		}
		rushHeld.lastWarning = time.Time{}
		if rushHeld.file != nil {
			if err := closeRushHeld(rushHeld.file); err != nil {
				fmt.Fprintf(log, "graft: warning: removing rush wait: %v\n", err)
			}
			rushHeld.file = nil
		}
	}
}

func refreshRushHeld(log io.Writer, rush pressure.Rush, now time.Time) {
	rushHeld.Lock()
	defer rushHeld.Unlock()
	if err := ensureRushHeld(rush); err != nil && (rushHeld.lastWarning.IsZero() || now.Sub(rushHeld.lastWarning) >= time.Minute) {
		fmt.Fprintf(log, "graft: warning: recording rush wait: %v\n", err)
		rushHeld.lastWarning = now
	}
}

// ensureRushHeld runs under rushHeld's mutex. Its open file owns the flock;
// the path can still have been removed or replaced between polls.
func ensureRushHeld(rush pressure.Rush) error {
	if file := rushHeld.file; file != nil {
		current, err := currentRushHeld(file)
		if err != nil {
			return err
		}
		if current && rushHeld.rushID == rush.ID {
			return nil
		}
		if !current {
			rushHeld.file = nil
			if err := file.Close(); err != nil {
				return fmt.Errorf("closing a displaced rush wait marker: %w", err)
			}
		}
	}
	if rushHeld.file == nil {
		file, err := openRushHeld()
		if err != nil {
			return err
		}
		rushHeld.file = file
	}
	if err := writeRushHeld(rushHeld.file, rush); err != nil {
		closeErr := closeRushHeld(rushHeld.file)
		rushHeld.file = nil
		return errors.Join(err, closeErr)
	}
	rushHeld.rushID = rush.ID
	return nil
}

// rushHeldPrefix and the pid of the process that waits name its marker.
const rushHeldPrefix = "rush-held."

func rushHeldDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the rush wait cache: %w", err)
	}
	return filepath.Join(cache, "graft"), nil
}

func openRushHeld() (*os.File, error) {
	dir, err := rushHeldDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating the rush wait directory: %w", err)
	}
	path := filepath.Join(dir, rushHeldPrefix+strconv.Itoa(os.Getpid()))
	for range 10 {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, fmt.Errorf("opening the rush wait marker: %w", err)
		}
		if err := filelock.TryLockFile(file, filelock.Exclusive); err != nil {
			if closeErr := file.Close(); closeErr != nil || !errors.Is(err, filelock.ErrBusy) {
				return nil, errors.Join(err, closeErr)
			}
			// A reader can be probing the file for a stale lock.
			time.Sleep(time.Millisecond)
			continue
		}
		current, err := currentRushHeld(file)
		if current {
			return file, nil
		}
		if err := errors.Join(err, file.Close()); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("could not keep a live file at %s", path)
}

func currentRushHeld(file *os.File) (bool, error) {
	held, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("checking the locked rush wait marker: %w", err)
	}
	named, err := os.Lstat(file.Name())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking the rush wait marker's path: %w", err)
	}
	return os.SameFile(held, named), nil
}

// RushHold is a process that waits for rush, as its marker tells it.
type RushHold struct {
	PID     int    `json:"pid"`
	Project string `json:"project"`
	Ticket  string `json:"ticket"`
	// Alive tells whether the process still holds the marker.
	Alive bool `json:"-"`
}

// RushHolds returns the markers of the processes that wait for rush, those a
// dead process left too, and removes none.
func RushHolds() ([]RushHold, error) {
	dir, err := rushHeldDir()
	if err != nil {
		return nil, err
	}
	names, err := filepath.Glob(filepath.Join(dir, rushHeldPrefix+"*"))
	if err != nil {
		return nil, fmt.Errorf("listing the rush waits: %w", err)
	}
	var holds []RushHold
	for _, name := range names {
		pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(name), rushHeldPrefix))
		if err != nil || pid <= 0 {
			continue // not a marker
		}
		hold, err := readRushHeld(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		hold.PID = pid
		holds = append(holds, hold)
	}
	return holds, nil
}

func readRushHeld(name string) (hold RushHold, retErr error) {
	file, err := os.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return hold, fmt.Errorf("opening a rush wait marker: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	// Shared, so that two readers do not take each other for the owner.
	err = filelock.TryLockFile(file, filelock.Shared)
	if err != nil && !errors.Is(err, filelock.ErrBusy) {
		return hold, fmt.Errorf("probing %s: %w", filepath.Base(name), err)
	}
	alive := err != nil
	data, err := io.ReadAll(file)
	if err != nil {
		return hold, fmt.Errorf("reading %s: %w", filepath.Base(name), err)
	}
	// Its owner may be writing it right now: the pid in the name and the lock
	// are true all the same.
	if json.Unmarshal(data, &hold) != nil {
		hold = RushHold{}
	}
	hold.Alive = alive
	return hold, nil
}

func writeRushHeld(file *os.File, rush pressure.Rush) error {
	row := RushHold{PID: os.Getpid(), Project: filepath.Base(rush.Root), Ticket: rush.Ticket}
	data, err := json.Marshal(row)
	if err != nil {
		return fmt.Errorf("encoding the rush wait marker: %w", err)
	}
	data = append(data, '\n')
	if _, err := file.WriteAt(data, 0); err != nil {
		return fmt.Errorf("writing the rush wait marker: %w", err)
	}
	return file.Truncate(int64(len(data)))
}

func closeRushHeld(file *os.File) error {
	current, err := currentRushHeld(file)
	if current {
		err = fsx.Remove(file.Name())
	}
	return errors.Join(err, file.Close())
}
