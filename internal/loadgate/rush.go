package loadgate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
)

// Tests replace them.
var (
	// rushPoll is how often a process reads the rush mode while its tasks
	// wait.
	rushPoll = time.Second
	rushNow  = time.Now
	readRush = func(tree rushTree, now time.Time) (pressure.RushDecision, pressure.Rush, error) {
		if tree.branch != "" {
			return pressure.InRushBranch(tree.dir, tree.branch, now)
		}
		return pressure.InRush(tree.dir, now)
	}
)

// WorkBranchEnv names the branch a graft command works for in a tree with a
// detached HEAD, as the one that checks a merge. A rush for named branches
// goes by it, in the grafts that command starts too.
const WorkBranchEnv = "GRAFT_WORK_BRANCH"

// WorkForBranch sets WorkBranchEnv until the returned function is called. No
// branch leaves the one of the command that started this.
func WorkForBranch(branch string) (func() error, error) {
	if branch == "" {
		return func() error { return nil }, nil
	}
	old, had := os.LookupEnv(WorkBranchEnv)
	if err := os.Setenv(WorkBranchEnv, branch); err != nil {
		return nil, fmt.Errorf("setting work branch: %w", err)
	}
	return func() error {
		if !had {
			return os.Unsetenv(WorkBranchEnv)
		}
		return os.Setenv(WorkBranchEnv, old)
	}, nil
}

// rushTree is a work tree the rush mode is read for: branch, when not empty,
// stands for the one its HEAD is on.
type rushTree struct{ dir, branch string }

func (t rushTree) covered(rush pressure.Rush) (bool, error) {
	if t.branch != "" {
		return rush.CoversBranch(t.dir, t.branch)
	}
	return rush.Covers(t.dir)
}

// errRushChanged ends one wait of a ticket whose task entered or left the
// rush mode meanwhile: the ticket changes its class and waits on.
var errRushChanged = errors.New("the rush mode changed")

// InRush gives the task what akit's rush mode gives the runs of its project:
// dir is the task's work tree. While dir's project is the one in rush, the
// task queues as a deploy's does and passes the CPU load limit.
func InRush(dir string, run *RushRun) Option {
	return func(m *machine) {
		if dir != "" {
			m.rush = &rushWatch{dir: dir, log: m.log, run: run}
		}
	}
}

// RushRun remembers whether a command has passed its entry check, taken a
// project or task lock, or gained admission. Its runners share the decision.
type RushRun struct {
	started  atomic.Bool
	process  bool
	rootOnce sync.Once
}

// Start lets later steps in this run continue during rush.
func (r *RushRun) Start() { r.started.Store(true) }

func (r *RushRun) admit(log io.Writer) {
	r.startRoot(log)
	r.Start()
}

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
	last   map[rushTree]rushReading
	good   *rushReading
	warned bool
}{last: map[rushTree]rushReading{}}

type rushReading struct {
	at    time.Time
	tree  rushTree
	state rushState
}

// rushWatch reads the rush mode for the work tree of one task; nil is a task
// without it.
type rushWatch struct {
	dir                 string
	log                 io.Writer
	run                 *RushRun
	suppressReadWarning bool
	holdQuiet           bool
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
	tree := rushTree{w.dir, os.Getenv(WorkBranchEnv)}
	if last, ok := rushReads.last[tree]; ok && !fresh {
		if age := now.Sub(last.at); age >= 0 && age < rushPoll {
			return last.state
		}
	}
	decision, rush, err := readRush(tree, now)
	reading := rushReading{at: now, tree: tree, state: rushState{decision: decision, rush: rush}}
	if err == nil {
		rushReads.good = &reading
	} else {
		reading.state = rushState{}
		action := "usual rules apply"
		if good := rushReads.good; good != nil {
			reading.state = good.forTree(tree)
			action = "keeping the last decision"
		}
		w.warnReadLocked(err, action)
	}
	rushReads.last[tree] = reading
	return reading.state
}

// warnReadLocked reports the first failed mode read in the process.
func (w *rushWatch) warnReadLocked(err error, action string) {
	if w.suppressReadWarning {
		return
	}
	if !rushReads.warned {
		rushReads.warned = true
		fmt.Fprintf(w.log, "graft: warning: rush mode: %v; %s\n", err, action)
	}
}

func (r rushReading) forTree(tree rushTree) rushState {
	state := r.state
	if tree == r.tree || state.decision == pressure.RushInactive {
		return state
	}
	// A cached quiet decision belongs only to the trees the rush is for. A
	// reading for another tree did not check quiet at all.
	if covered, err := tree.covered(state.rush); err != nil || !covered {
		state.decision = pressure.RushOtherProject
	} else if state.decision == pressure.RushOtherProject {
		quiet, err := readHoldQuiet()
		if err != nil { //nolint:silent-error-handling // Missing rush state keeps ordinary admission, the safe default.
			// Neither mode can be read. Keep ordinary admission.
			return state
		}
		state.decision = pressure.RushEligible
		if quiet {
			state.decision = pressure.RushQuiet
		}
	}
	return state
}

func (s rushState) eligible() bool { return s.decision == pressure.RushEligible }

// RushQueueFirst reads the same decision as local admission just before
// dispatch. The host gets only the reason to queue first.
func RushQueueFirst(dir string, log io.Writer) string {
	w := rushWatch{dir: dir, log: log}
	if state := w.fresh(); state.eligible() {
		return queueFirstOf(state.rush.Ticket)
	}
	return ""
}

// rushMark opens the reason of a rush step in GRAFT_QUEUE_FIRST; a deploy's
// reason opens with its command.
const rushMark = "rush "

func queueFirstOf(ticket string) string { return rushMark + ticket }

// rushTicketOf returns the ticket of a rush step's reason, "" for any other.
func rushTicketOf(reason string) string {
	ticket, ok := strings.CutPrefix(reason, rushMark)
	if !ok {
		return ""
	}
	return strings.TrimSpace(ticket)
}

// admitted starts the run when the queue grants admission. The queue can
// take and release the load lock earlier to measure resources.
func (w *rushWatch) admitted() {
	if w != nil && w.run != nil {
		w.run.admit(w.log)
	}
}

// logTo has the watch say what it says to log, nothing without a watch.
func (w *rushWatch) logTo(log io.Writer) {
	if w != nil {
		w.log = log
	}
}

// first reports whether the seat's tickets queue among the priority ones now.
func (s *seat) first() bool {
	if s.rush == nil {
		return s.priority
	}
	return s.priority || s.rush.now().eligible()
}

// reclass moves the seat's tickets, and extra, one it does not keep yet, to
// the class the rush mode gives the task now, and returns that class. A
// ticket that cannot move stays in its class, told once.
func (s *seat) reclass(ctx context.Context, extra *lock.Ticket) bool {
	if s.rush == nil {
		return s.priority
	}
	first := s.first()
	for _, ticket := range []*lock.Ticket{s.loadTicket, s.loadPlace, extra} {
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
// deploy, an authorized CPU override, a rerun or a project in rush.
func (m *machine) inPriority(p *Priority) bool {
	return p != nil || m.rerunPriority || m.rushState.eligible()
}

// passesCPU reports whether the CPU load limit does not hold the task: by its
// --past-load, failed-test priority or rush mode.
func (m *machine) passesCPU() bool {
	if m.hostRushTicket != "" || m.rushState.eligible() {
		return m.rushPass
	}
	return m.pastLoad != "" || m.rerunPriority
}

// readRushState reads what the rush mode gives the task for the reading of
// the machine that follows.
func (m *machine) readRushState(ctx context.Context) {
	m.rushPass = false
	m.rushState = m.rush.now()
	if m.seat != nil {
		m.seat.reclass(ctx, nil)
	}
}

// movedFrom tells whether the admission was judged under another mode.
func (s rushState) movedFrom(was rushState) bool {
	return s.decision != was.decision || s.rush.ID != was.rush.ID
}

// note names the rush the task passed the CPU load limit by.
func (s rushState) note() string {
	return fmt.Sprintf("%s, ticket %s", filepath.Base(s.rush.Root), s.rush.Ticket)
}

// rushNote names the rush of the task; a host knows only its ticket.
func (m *machine) rushNote() string {
	if m.hostRushTicket != "" {
		return "ticket " + m.hostRushTicket
	}
	return m.rushState.note()
}
