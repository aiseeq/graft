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
	"sync"
	"time"

	"github.com/aiseeq/akit/pressure"
	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/fsx"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// WhyRush is the wait for the other project's rush to end.
const WhyRush = "rush"

var rushHoldPoll = 5 * time.Second

// Wait checks rush before a command starts work. A light gate can skip the
// wait by confirming its history in light, evaluated only when rush holds it.
func (r *RushRun) Wait(ctx context.Context, dir, name string, log io.Writer, light func() (bool, error)) ([]stats.WaitSpan, error) {
	spans, err := r.waitAtEntry(ctx, dir, name, log, light)
	if err == nil {
		r.Start()
	}
	return spans, err
}

func (r *RushRun) waitAtEntry(ctx context.Context, dir, name string, log io.Writer, light func() (bool, error)) ([]stats.WaitSpan, error) {
	if r.continues(log) {
		return nil, nil
	}
	w := rushWatch{dir: dir, log: log, run: r}
	state := w.freshHold()
	if !w.waits(state) {
		return nil, nil
	}
	if light != nil {
		canSkip, err := light()
		if canSkip || err != nil {
			return nil, err
		}
	}
	return w.wait(ctx, name, state, time.Now)
}

func (w *rushWatch) waits(s rushState) bool {
	return w.holds(s) || s.decision == pressure.RushQuiet && !w.run.continues(w.log)
}

func (w *rushWatch) wait(ctx context.Context, name string, state rushState, now func() time.Time) ([]stats.WaitSpan, error) {
	var spans []stats.WaitSpan
	var from, said time.Time
	var why, rushID string
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	for w.waits(state) {
		reason := WhyRush
		if state.decision == pressure.RushQuiet {
			reason = WhyQuiet
		}
		if why != reason || rushID != state.rush.ID {
			if reason != WhyRush && release != nil {
				release()
				release = nil
			}
			if reason == WhyRush && release == nil {
				release = joinRushHold(w.log)
			}
			if why != "" {
				spans = append(spans, stats.NewWaitSpan(from, now(), why))
			}
			why, rushID, from, said = reason, state.rush.ID, now(), time.Time{}
		}
		if why == WhyRush {
			refreshRushHeld(w.log, state.rush, now())
		}
		if now().Sub(said) >= time.Minute {
			if why == WhyQuiet {
				fmt.Fprintf(w.log, "graft: %s: quiet mode, waiting; `busy --quiet-off` ends it\n", name)
			} else {
				fmt.Fprintf(w.log, "graft: %s: waits for the end of rush %s (%s); `busy --rush-off` ends it\n",
					name, filepath.Base(state.rush.Root), state.rush.Ticket)
			}
			said = now()
		}
		// The jitter spreads reads when several processes are held at once.
		poll := rushHoldPoll - rushHoldPoll/5 + rand.N(rushHoldPoll*2/5)
		if err := sleep(ctx, poll); err != nil {
			return append(spans, stats.NewWaitSpan(from, now(), why)), err
		}
		state = w.freshHold()
	}
	if why != "" {
		spans = append(spans, stats.NewWaitSpan(from, now(), why))
	}
	return spans, nil
}

// freshHold reads quiet even if there is no rush. InRush checks quiet
// only while a rush ticket is active.
func (w *rushWatch) freshHold() rushState {
	state := w.fresh()
	quiet, err := readHoldQuiet()
	if err != nil {
		action := "usual quiet rules apply"
		if w.haveHoldQuiet {
			action = "keeping the last quiet reading"
		}
		rushReads.Lock()
		w.warnReadLocked(err, action)
		rushReads.Unlock()
	} else {
		w.holdQuiet, w.haveHoldQuiet = quiet, true
	}
	if w.holdQuiet {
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

func openRushHeld() (*os.File, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("locating the rush wait cache: %w", err)
	}
	dir := filepath.Join(cache, "graft")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating the rush wait directory: %w", err)
	}
	path := filepath.Join(dir, "rush-held."+strconv.Itoa(os.Getpid()))
	for range 10 {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, fmt.Errorf("opening the rush wait marker: %w", err)
		}
		if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			if closeErr := file.Close(); closeErr != nil || !errors.Is(err, unix.EWOULDBLOCK) {
				return nil, errors.Join(err, closeErr)
			}
			// A reader can be probing the file for a stale lock.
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

func writeRushHeld(file *os.File, rush pressure.Rush) error {
	row := struct {
		PID     int    `json:"pid"`
		Project string `json:"project"`
		Ticket  string `json:"ticket"`
	}{os.Getpid(), filepath.Base(rush.Root), rush.Ticket}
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
