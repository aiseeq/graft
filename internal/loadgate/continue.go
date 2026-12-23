package loadgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/gofrs/flock"

	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// One check sends several steps here in a row, and each would wait out the
// whole queue. An ended step leaves a mark; the next step of the same check
// names it and passes the queue while load.continue allows. Whatever goes
// wrong with the mark, the step takes the ordinary queue.

const markSuffix = ".mark"

// passSwitches stop the passes while either is in the directory of the
// marks. A timer may set and remove the first; the second is a person's, so
// that no timer undoes it.
var passSwitches = []string{"continues.pause", "continues.off"}

// markDir is apart from the queue's own files: the queue lists the directory
// of its lock at every poll, and each remote step leaves a mark.
func markDir(lockPath string) string { return filepath.Join(filepath.Dir(lockPath), "continues") }

// stepMark is the end of a step. Work is how long the steps since the last
// ordinary admission ran, this one included.
type stepMark struct {
	bootStamp
	Work           time.Duration `json:"work_ns"`
	MemAvailableMB *float64      `json:"mem_available_mb,omitempty"`
	Runnable       *float64      `json:"runnable,omitempty"`
	LA1            *float64      `json:"la1,omitempty"`
}

// ContinueStep makes the task a step another graft sent here: id names it,
// after is the last step that graft finished here, "" for none.
func ContinueStep(id, after string) Option {
	return func(m *machine) { m.stepID, m.stepAfter = id, after }
}

// passQueue admits the step right after the one it continues, without the
// queue. An error is why the step has to queue.
func (m *machine) passQueue(ctx context.Context, p *Priority, lockPath string) (Admission, func() error, error) {
	release, err := m.tryPass(ctx, p, lockPath)
	if err != nil {
		return Admission{}, nil, err
	}
	m.rush.admitted()
	fmt.Fprintf(m.log, "graft: %s: continues the previous step of its check, past the queue\n", m.name)
	adm := m.admission()
	adm.AdmittedAt = m.now()
	return adm, release, nil
}

func (m *machine) tryPass(ctx context.Context, p *Priority, lockPath string) (func() error, error) {
	// The age counts from the step's arrival, not from the end of the
	// measurement below.
	arrived, err := m.bootNow()
	if err != nil {
		return nil, err
	}
	dir := markDir(lockPath)
	for _, name := range passSwitches {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.Join(errors.New("stopped by "+name), err)
		}
	}
	mark, err := takeMark(dir, m.stepAfter)
	if err != nil {
		return nil, err
	}
	switch c, age := m.l.Continue, arrived.At-mark.At; {
	case mark.BootID != arrived.BootID || mark.At <= 0 || age < 0 || mark.Work < 0:
		return nil, errors.New("its mark is damaged or from another boot")
	case age > c.Gap:
		return nil, fmt.Errorf("it ended %s ago, over %s (load.continue.gap)", age.Round(time.Millisecond), c.Gap)
	case mark.Work >= c.Work:
		return nil, fmt.Errorf("the steps since the last queue ran for %s, the limit is %s (load.continue.work)", mark.Work.Round(time.Millisecond), c.Work)
	}
	// Measured before the lock: a look at the swap lasts a second, and the
	// load of a task admitted within it would not show anyway.
	seen, err := m.measureForPass(ctx, lockPath)
	if err != nil {
		return nil, err
	}
	release, err := seen.publishPass(ctx, p, lockPath)
	if err != nil {
		return nil, err
	}
	m.passed, m.chainWork = true, mark.Work
	m.decision, m.lastView, m.haveView = seen.decision, seen.lastView, seen.haveView
	return release, nil
}

// takeMark removes the mark of step id and returns it. Only one step can
// remove it, so a mark admits once.
func takeMark(dir, id string) (stepMark, error) {
	if !stats.ValidStepID(id) {
		return stepMark{}, errors.New("its name is not valid")
	}
	path := filepath.Join(dir, id+markSuffix)
	data, err := os.ReadFile(path)
	if err == nil {
		err = os.Remove(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return stepMark{}, errors.New("it left no mark, or another step took it")
	}
	if err != nil {
		return stepMark{}, fmt.Errorf("taking its mark: %w", err)
	}
	var mark stepMark
	if err := json.Unmarshal(data, &mark); err != nil {
		return stepMark{}, fmt.Errorf("reading its mark: %w", err)
	}
	return mark, nil
}

// measureForPass reads the machine as a placement probe does, on a copy: a
// step refused here queues with none of these readings. The CPU limits are
// load.continue's own, the other measures hold a pass as they hold the queue.
func (m *machine) measureForPass(ctx context.Context, lockPath string) (*machine, error) {
	seen := *m
	seen.passed, seen.probePath = true, lockPath
	b, err := seen.busy(ctx, true)
	m.unchecked = seen.unchecked
	if err != nil {
		return nil, err
	}
	if b.why != "" {
		return nil, errors.New(b.text)
	}
	c := m.l.Continue
	// Half mode halves this limit as it halves the queue's.
	limit := pressure.Limits{Runnable: c.Load}.RunnableLimit(seen.lastView.Load)
	seen.decision.Limit = &limit
	switch {
	case !seen.runnableKnown || !seen.avg1Known:
		return nil, errors.New("the runnable count or the load average is unknown")
	case seen.runnable >= limit || seen.avg1 >= limit:
		return nil, fmt.Errorf("runnable %g or load average 1m %.2f is at or above %g (load.continue.load)", seen.runnable, seen.avg1, limit)
	}
	free, err := availableMemory(m.proc)
	if err != nil {
		return nil, err
	}
	if free < int64(c.Free) {
		return nil, fmt.Errorf("%s of memory is available, below %s (load.continue.free)", iosched.Bytes(free), iosched.Bytes(int64(c.Free)))
	}
	seen.decision.MemAvailableMB = mebibytes(free)
	return &seen, nil
}

func mebibytes(n int64) *float64 { return new(float64(n) / (1 << 20)) }

// availableMemory is MemAvailable: MemFree leaves out the page cache, which
// fills the memory of any machine that builds.
func availableMemory(proc string) (int64, error) {
	data, err := os.ReadFile(filepath.Join(proc, "meminfo"))
	if err != nil {
		return 0, fmt.Errorf("reading the available memory: %w", err)
	}
	free := int64(-1)
	pressure.ScanMeminfo(data, func(r pressure.ProcRecord) {
		if string(r.Key) == "MemAvailable" && r.State == pressure.Valid {
			free = int64(r.Uint) << 10
		}
	})
	if free < 0 {
		return 0, errors.New("the available memory is unknown")
	}
	return free, nil
}

// publishPass counts the running passes and publishes this one under a lock
// of its own: load.lock can be held for as long as its holder measures.
func (m *machine) publishPass(ctx context.Context, p *Priority, lockPath string) (release func() error, err error) {
	ctx, cancel := context.WithTimeout(ctx, guardWait)
	defer cancel()
	guard := flock.New(filepath.Join(markDir(lockPath), "lock"))
	if ok, err := guard.TryLockContext(ctx, 5*time.Millisecond); err != nil || !ok {
		return nil, fmt.Errorf("the lock of the passes stays held: %w", err)
	}
	defer func() {
		// The admission stands: the lock goes with the process at the latest.
		if unlockErr := guard.Unlock(); unlockErr != nil {
			fmt.Fprintf(m.log, "graft: %s: warning: unlocking the passes: %v\n", m.name, unlockErr)
		}
	}()
	m.admissionPriority = m.inPriority(p)
	if !m.admissionPriority {
		// Such a ticket waits for a lower load than a pass does, and would
		// see the pass keep the load up.
		ahead, err := lock.Ahead(ctx, lockPath, true)
		if err != nil {
			return nil, err
		}
		if len(ahead) > 0 {
			return nil, errors.New("a priority task is queued: " + ahead[0])
		}
	}
	running, err := runningPasses(lockPath)
	if err != nil {
		return nil, err
	}
	if running >= m.l.Continue.Passes {
		return nil, fmt.Errorf("%d tasks admitted past the queue are running, the limit is %d (load.continue.passes)", running, m.l.Continue.Passes)
	}
	// load.lock.last stays as it is: a pass does not hold up the queue.
	_, release, err = m.reserveAdmission(lockPath, m.now())
	return release, err
}

// runningPasses counts a live record it cannot read as a pass.
func runningPasses(lockPath string) (int, error) {
	files, err := lock.LiveDataRaw(filepath.Dir(lockPath), admittedPattern(lockPath))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, file := range files {
		var a liveAdmission
		if json.Unmarshal(file.Data, &a) != nil || a.Continues {
			n++
		}
	}
	return n, nil
}

// stepEnd returns what leaves the mark of an admitted step as its command
// ends, nil for a task no graft sent here. An ordinary admission starts the
// work of the chain anew.
func (m *machine) stepEnd(lockPath string) func() error {
	if m.l.Continue == nil || m.stepID == "" || lockPath == "" {
		return nil
	}
	started, startErr := m.bootNow()
	return func() error {
		now, err := m.bootNow()
		if err = errors.Join(startErr, err); err != nil {
			return err
		}
		return leaveMark(markDir(lockPath), m.stepID, m.l.Continue, m.endMark(now, m.chainWork+now.At-started.At))
	}
}

// endMark adds what the machine shows as the step ends. The readings are for
// the record only: a mark lacks those the machine does not give.
func (m *machine) endMark(now bootStamp, work time.Duration) stepMark {
	mark := stepMark{bootStamp: now, Work: work}
	if free, err := availableMemory(m.proc); err == nil {
		mark.MemAvailableMB = mebibytes(free)
	}
	if n, known, err := m.readRunnable(); err == nil && known {
		mark.Runnable = new(float64(n))
	}
	if avg, err := pressure.ReadLoadAvg(m.proc); err == nil {
		mark.LA1 = &avg.Avg1
	}
	return mark
}

// leaveMark writes the mark of step id and removes the marks no step can use
// any more: most steps are the last of their check, and nobody takes theirs.
func leaveMark(dir, id string, c *userconfig.ContinueLoad, mark stepMark) error {
	if !stats.ValidStepID(id) {
		return fmt.Errorf("step name %q is not valid", id)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating the directory of the step marks: %w", err)
	}
	data, err := json.Marshal(mark)
	if err != nil {
		return fmt.Errorf("encoding the step mark: %w", err)
	}
	return errors.Join(writeAtomic(filepath.Join(dir, id+markSuffix), data), sweepMarks(dir, c.Gap))
}

// sweepMarks goes by the time of the files, which also covers a mark that
// cannot be read, one of another boot and the leftover of an unfinished write.
func sweepMarks(dir string, gap time.Duration) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("listing the step marks: %w", err)
	}
	var errs error
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), markSuffix) && !strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		info, err := entry.Info()
		if err == nil && time.Since(info.ModTime()) > gap {
			err = os.Remove(filepath.Join(dir, entry.Name()))
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = errors.Join(errs, fmt.Errorf("removing an old step mark: %w", err))
		}
	}
	return errs
}
