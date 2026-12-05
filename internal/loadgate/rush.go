package loadgate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
)

// Tests replace them.
var (
	// rushPoll is how often a process reads the rush mode while its tasks
	// wait.
	rushPoll = time.Second
	rushNow  = time.Now
	readRush = pressure.InRush
)

// errRushChanged ends one wait of a ticket whose task entered or left the
// rush mode meanwhile: the ticket changes its class and waits on.
var errRushChanged = errors.New("the rush mode changed")

// InRush gives the task what akit's rush mode gives the runs of its project:
// dir is the task's work tree. While dir's project is the one in rush, the
// task queues as a deploy's does and passes the CPU load limit, within the
// machine's threads.
func InRush(dir string, run *RushRun) Option {
	return func(m *machine) {
		if dir != "" {
			m.rush = &rushWatch{dir: dir, log: m.log, run: run}
		}
	}
}

// RushRun remembers whether a command has passed its entry check, taken a
// lock or gained admission. The command shares it with its runners.
type RushRun struct{ started atomic.Bool }

// Start lets later steps in this run continue during rush.
func (r *RushRun) Start() { r.started.Store(true) }

func (r *RushRun) continues(log io.Writer) bool {
	return r != nil && r.started.Load() || inheritedRootIsLive(log)
}

// rushState is what the rush mode gives a work tree now.
type rushState struct {
	decision pressure.RushDecision
	rush     pressure.Rush
}

// rushReads holds the last reading of each work tree, for the tasks of this
// process that wait at once, and whether a failed one was told.
var rushReads = struct {
	sync.Mutex
	last   map[string]rushReading
	good   *rushReading
	warned bool
}{last: map[string]rushReading{}}

type rushReading struct {
	at    time.Time
	dir   string
	state rushState
}

// rushWatch reads the rush mode for the work tree of one task; nil is a task
// without it.
type rushWatch struct {
	dir string
	log io.Writer
	run *RushRun
	// The first queue lock starts the command, while the admission that
	// took it can still yield at its boundary and keep its tickets.
	tookQueueLock bool
	checkBoundary bool
	holdQuiet     bool
	haveHoldQuiet bool
	// moveWarned keeps the warning of a ticket that could not change its
	// class to once per task.
	moveWarned bool
}

// now is the last reading, read again when it is rushPoll old.
func (w *rushWatch) now() rushState { return w.read(false) }

// fresh reads the mode again, as the task enters and as it is admitted.
func (w *rushWatch) fresh() rushState { return w.read(true) }

// read keeps the most recent successful mode across read failures.
func (w *rushWatch) read(fresh bool) rushState {
	if w == nil {
		return rushState{}
	}
	rushReads.Lock()
	defer rushReads.Unlock()
	now := rushNow()
	if last, ok := rushReads.last[w.dir]; ok && !fresh {
		if age := now.Sub(last.at); age >= 0 && age < rushPoll {
			return last.state
		}
	}
	decision, rush, err := readRush(w.dir, now)
	reading := rushReading{at: now, dir: w.dir, state: rushState{decision: decision, rush: rush}}
	if err == nil {
		rushReads.good = &reading
	} else {
		reading.state = rushState{}
		action := "usual rules apply"
		if good := rushReads.good; good != nil {
			reading.state = good.forDir(w.dir)
			action = "keeping the last decision"
		}
		w.warnReadLocked(err, action)
	}
	rushReads.last[w.dir] = reading
	return reading.state
}

// warnReadLocked reports the first failed mode read in the process.
func (w *rushWatch) warnReadLocked(err error, action string) {
	if !rushReads.warned {
		rushReads.warned = true
		fmt.Fprintf(w.log, "graft: warning: rush mode: %v; %s\n", err, action)
	}
}

func (r rushReading) forDir(dir string) rushState {
	state := r.state
	if dir != r.dir && (state.eligible() || state.decision == pressure.RushOtherProject) {
		state.decision = pressure.RushOtherProject
		if common, err := pressure.RushCommonDir(dir); err == nil && common == state.rush.Project {
			state.decision = pressure.RushEligible
		}
	}
	return state
}

func (s rushState) eligible() bool { return s.decision == pressure.RushEligible }

func (w *rushWatch) queueLockTaken() {
	if w == nil || w.run == nil || w.tookQueueLock {
		return
	}
	w.tookQueueLock = true
	w.checkBoundary = !w.run.started.Swap(true) && !inheritedRootIsLive(w.log)
}

func (w *rushWatch) continues() bool {
	return !w.checkBoundary && w.run.continues(w.log)
}

func (w *rushWatch) holds(s rushState) bool {
	return w != nil && s.decision == pressure.RushOtherProject && !w.continues()
}

// first reports whether the seat's tickets queue among the priority ones now.
func (s *seat) first() bool {
	if s.rush == nil {
		return s.priority
	}
	state := s.rush.now()
	return state.eligible() || s.priority && !s.rush.holds(state)
}

// reclass moves the seat's tickets, and extra, one it does not keep yet, to
// the class the rush mode gives the task now, and returns that class. A
// ticket that cannot move stays in its class, told once.
func (s *seat) reclass(ctx context.Context, extra *lock.Ticket) bool {
	if s.rush == nil {
		return s.priority
	}
	first := s.first()
	for _, ticket := range []*lock.Ticket{s.settleTicket, s.loadTicket, s.loadPlace, extra} {
		if ticket == nil {
			continue
		}
		err := ticket.SetPriority(ctx, first)
		if err != nil && ctx.Err() == nil && !s.rush.moveWarned {
			s.rush.moveWarned = true
			fmt.Fprintf(s.log, "graft: warning: rush mode: %v; the task keeps its turn\n", err)
		}
	}
	return first
}

// acquire is acquireQueued for a ticket of the seat whose class follows the
// rush mode while it waits.
func (s *seat) acquire(ctx context.Context, ticket *lock.Ticket, quiet func() (bool, error)) (*lock.Lock, lock.FIFOWait, error) {
	if s.rush == nil {
		return acquireQueued(ctx, ticket, s.log, quiet)
	}
	var waited lock.FIFOWait
	for {
		first := s.reclass(ctx, ticket)
		lk, w, err := acquireQueued(ctx, ticket, s.log, func() (bool, error) {
			if s.first() != first {
				return false, errRushChanged
			}
			if quiet == nil {
				return false, nil
			}
			return quiet()
		})
		if waited.Behind == "" {
			waited.Behind = w.Behind
		}
		waited.Quiet += w.Quiet
		if !errors.Is(err, errRushChanged) {
			return lk, waited, err
		}
	}
}

// inPriority reports whether the task queues among the priority ones: a
// deploy's, or one of the project in rush.
func (m *machine) inPriority(p *Priority) bool { return p != nil || m.rushState.eligible() }

// passesCPU reports whether the CPU load limit does not hold the task: by its
// --past-load, or by the rush mode, whose cap --past-load does not lift.
func (m *machine) passesCPU() bool {
	if m.rushState.eligible() {
		return m.rushPass
	}
	return m.pastLoad != ""
}

// readRushState reads what the rush mode gives the task for the reading of
// the machine that follows, and what runs beside it.
func (m *machine) readRushState(ctx context.Context, lockPath string) error {
	m.rushPass = false
	m.rushState = m.rush.now()
	if m.seat != nil {
		m.seat.reclass(ctx, nil)
	}
	if !m.rushState.eligible() {
		return nil
	}
	var err error
	m.rushRecords, m.rushCores, err = expectedAdmittedCores(lockPath)
	return err
}

// rushFits reports whether the task's expected cores fit the machine's
// threads beside those of every admitted task still running, whoever's; a
// task alone fits.
func (m *machine) rushFits(threads int) bool {
	if threads <= 0 {
		threads = runtime.NumCPU()
	}
	return m.rushRecords == 0 || m.rushCores+m.candidate <= float64(threads)
}

// rushBeforeAdmission refreshes the decision at the boundary. A task
// already waiting for resources can use the reading from its last measure.
func (m *machine) rushBeforeAdmission(b busyness) rushState {
	if b.why == "" {
		return m.rush.fresh()
	}
	return m.rushState
}

// movedFrom tells whether the admission was judged under another mode.
func (s rushState) movedFrom(was rushState) bool {
	return s.decision != was.decision || s.rush.ID != was.rush.ID
}

// note names the rush the task passed the CPU load limit by.
func (s rushState) note() string {
	return fmt.Sprintf("%s, ticket %s", filepath.Base(s.rush.Root), s.rush.Ticket)
}
