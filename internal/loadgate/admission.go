package loadgate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// admissionRecord records the decision and the writeback sample that
// informed it, and why the disk state source gave no reading when it gave
// none. A decision taken before the first measure has no dirty fields.
type admissionRecord struct {
	stats.Placement
	QueueAt   time.Time        `json:"queue_at,omitzero"`
	WaitSpans []stats.WaitSpan `json:"wait_spans,omitempty"`
	Time      time.Time        `json:"time"`
	PID       int              `json:"pid,omitempty"`
	Run       string           `json:"run"`
	Kind      string           `json:"kind"`

	Verdict      string             `json:"verdict"`
	Measure      string             `json:"measure"`
	Why          string             `json:"why"`
	WaitedS      float64            `json:"waited_s"`
	Waits        map[string]float64 `json:"waits,omitempty"`
	Behind       string             `json:"behind,omitempty"`
	DirtyMB      *float64           `json:"dirty_mb,omitempty"`
	DirtyLimitMB *float64           `json:"dirty_limit_mb,omitempty"`
	DiskFault    string             `json:"disk_fault,omitempty"`
	Priority     bool               `json:"priority"`
	Rerun        bool               `json:"rerun,omitempty"`
	PastLoad     string             `json:"past_load,omitempty"`
	Rush         string             `json:"rush,omitempty"`
	RushProject  string             `json:"rush_project,omitempty"`
	RushTicket   string             `json:"rush_ticket,omitempty"`
	RushBranches []string           `json:"rush_branches,omitempty"` // the branches the rush is for, all when none
	// ForecastCoreS, by ForecastBy, put the ticket DelayS behind its arrival.
	ForecastCoreS float64  `json:"forecast_core_s,omitempty"`
	ForecastBy    string   `json:"forecast_by,omitempty"`
	DelayS        float64  `json:"delay_s,omitempty"`
	LA1           *float64 `json:"la1,omitempty"`
	Runnable      *float64 `json:"runnable,omitempty"`
	Blocked       *int     `json:"blocked,omitempty"`
	IOSome        *float64 `json:"io_some,omitempty"`
	IOFull        *float64 `json:"io_full,omitempty"`
	// SliceRereadMBs is given while the heavy tasks' slice is full.
	SliceRereadMBs *float64 `json:"slice_reread_mbs,omitempty"`
	Capped         *bool    `json:"capped,omitempty"`
	Open           *bool    `json:"open,omitempty"`
	OpenCapped     *bool    `json:"open_capped,omitempty"`
	Limit          *float64 `json:"limit,omitempty"`
	SinceLastS     *float64 `json:"since_last_s,omitempty"`
	ShortWindow    string   `json:"short_window,omitempty"`
	GraftCPUS      *float64 `json:"graft_cpu_s,omitempty"`
	GraftCPUSet    string   `json:"graft_cpu_set,omitempty"`
}

const repeatedWaitKeyInterval = time.Minute

type waitReasonIdentity struct {
	measure string
	key     string
}

type admissionDecision struct {
	LA1, Runnable, Limit, SinceLastS *float64
	// ShortWindow is why a window that was not full was enough.
	ShortWindow string
}

var admissionWriteWarning atomic.Bool

var admissionGraftCPU = stats.NewGraftCPUSampler("")
var admissionGraftCPUWarning atomic.Bool

func writeAdmission(rec admissionRecord) error {
	path, err := stats.Path()
	if err != nil {
		return err
	}
	return stats.Append(stats.AdmissionsPath(path), rec, stats.MaxSize)
}

// warnings is where the admission says what went wrong beside it: with the
// messages of the wait, which nobody has to read for the queue to move.
func (m *machine) warnings() io.Writer {
	if m.log == nil {
		return os.Stderr
	}
	return m.log
}

func (m *machine) appendAdmission(rec admissionRecord) {
	if err := writeAdmission(rec); err != nil && admissionWriteWarning.CompareAndSwap(false, true) {
		fmt.Fprintf(m.warnings(), "graft: admissions not recorded (the task goes on): %v\n", err)
	}
}

// admissionRecord is a line for the decision now: waited_s counts from the
// start of the admission, the queue for load.lock included, for every verdict.
func (m *machine) admissionRecord(priority bool) admissionRecord {
	now := time.Now()
	if m.now != nil {
		now = m.now()
	}
	rec := admissionRecord{Placement: m.placement, Time: now, PID: os.Getpid(), Run: os.Getenv(stats.EnvRun), Kind: m.kind,
		WaitedS: max(0, now.Sub(m.admissionStart).Seconds()), Priority: priority, Rerun: m.rerun,
		LA1: m.decision.LA1, Runnable: m.decision.Runnable, Limit: m.decision.Limit,
		SinceLastS: m.decision.SinceLastS, ShortWindow: m.decision.ShortWindow}
	if cpu, ok, err := admissionGraftCPU.Sample(); err != nil {
		if admissionGraftCPUWarning.CompareAndSwap(false, true) {
			fmt.Fprintf(m.warnings(), "graft: admission CPU sample unavailable: %v\n", err)
		}
	} else if ok {
		seconds := cpu.Seconds
		rec.GraftCPUS = &seconds
		rec.GraftCPUSet = cpu.Set
	}
	switch {
	case m.rushPass:
		rec.Rush = "pass"
		if m.hostRushTicket != "" {
			rec.RushTicket = m.hostRushTicket
		} else {
			rec.RushProject, rec.RushTicket = m.rushState.rush.Project, m.rushState.rush.Ticket
			rec.RushBranches = m.rushState.rush.Branches
		}
	case m.pastLoad != "" && !m.rushState.eligible():
		rec.PastLoad = m.pastLoad
	}
	rec.ForecastCoreS, rec.ForecastBy = m.forecast.CoreS, m.forecast.By
	if !priority {
		rec.DelayS = m.delay.Seconds()
	}
	if m.haveView {
		m.addLoadView(&rec)
	}
	return rec
}

// addLoadView adds what the last pressure view measured; a reading it skipped
// stays out of the record.
func (m *machine) addLoadView(rec *admissionRecord) {
	load := m.lastView.Load
	if !slices.Contains(m.lastView.Skipped, pressure.ErrNoMemInfo) {
		rec.DirtyMB = &load.DirtyMB
	}
	if load.DirtyLimitMB > 0 &&
		!slices.Contains(m.lastView.Skipped, pressure.ErrNoMemInfo) &&
		!slices.Contains(m.lastView.Skipped, pressure.ErrNoDirtyLimit) {
		rec.DirtyLimitMB = &load.DirtyLimitMB
	}
	if !slices.Contains(m.lastView.Skipped, pressure.ErrNoRunnable) {
		rec.Blocked = &load.Blocked
	}
	if !slices.Contains(m.lastView.Skipped, pressure.ErrNoIOPressure) {
		rec.IOSome = &load.IOSome
		rec.IOFull = &load.IOFull
	} else if load.Disk != nil {
		rec.IOFull = &load.IOFull
	}
	rec.SliceRereadMBs = m.sliceReread
	if load.Disk != nil {
		if load.Disk.Five.Capped != nil {
			capped := load.Disk.Five.Capped.Capped
			rec.Capped = &capped
		}
		if load.Disk.Open {
			open, openCapped := true, load.Disk.OpenCapped
			rec.Open, rec.OpenCapped = &open, &openCapped
		}
	}
	if load.DiskFault != nil {
		rec.DiskFault = load.DiskFault.Error()
	}
}

// withWaits adds what the whole admission waited for, by why, and the holder
// it queued behind.
func withWaits(rec admissionRecord, adm Admission) admissionRecord {
	for why, d := range adm.Waits {
		if d > 0 {
			if rec.Waits == nil {
				rec.Waits = map[string]float64{}
			}
			rec.Waits[why] = d.Seconds()
		}
	}
	rec.Behind = adm.WaitedBehind
	rec.QueueAt, rec.WaitSpans = adm.QueueAt, adm.WaitSpans
	return rec
}

// Keep the original sequence numbers for both queues, without holding a
// live ticket or an admission while a worker may be running on the host.
type deferredAdmission struct {
	tickets map[string]*lock.Ticket
	waitedS float64
	waits   Waits
	spans   []stats.WaitSpan
	behind  string
	queueAt time.Time
}

func (m *machine) joinTicket(ctx context.Context, path, holder string, priority bool, delay time.Duration, log io.Writer, waits *lock.GuardWaits, queueMessage *lock.QueueMessage) (*lock.Ticket, error) {
	d := m.deferred
	if d != nil && d.tickets[path] != nil {
		previous := d.tickets[path]
		if err := previous.SetPriorityWithGuardWaits(ctx, priority, waits); err != nil {
			return nil, err
		}
		return previous.RejoinWithGuardWaits(ctx, waits)
	}
	t, err := lock.JoinFIFOLaterWithQueueMessage(ctx, path, holder, priority, delay, queueMessageInterval, log, waits, queueMessage)
	if err != nil {
		return nil, err
	}
	// The lock is held for a reading of the machine and given up with the
	// admission. A task may run steps meanwhile, and none of them holds it up.
	t.HoldsBriefly()
	if d != nil {
		d.tickets[path] = t
	}
	return t, nil
}

func (d *deferredAdmission) finish(m *machine, adm *Admission, priority bool, waitErr error) {
	if d.queueAt.IsZero() {
		d.queueAt = adm.QueueAt
	}
	if d.behind == "" {
		d.behind = adm.WaitedBehind
	}
	if d.waits == nil {
		d.waits = make(Waits)
	}
	for why, duration := range adm.Waits {
		d.waits[why] += duration
	}
	d.spans = append(d.spans, adm.WaitSpans...)
	adm.QueueAt, adm.WaitedBehind, adm.Waits, adm.WaitSpans = d.queueAt, d.behind, d.waits, d.spans
	rec := withWaits(m.admissionRecord(priority), *adm)
	d.waitedS += rec.WaitedS
	rec.WaitedS = d.waitedS
	adm.Resolve = func(remote bool, failure error) {
		switch {
		case failure != nil:
			rec.Verdict, rec.Why = "refused", failure.Error()
		case waitErr != nil && !(remote && errors.Is(waitErr, context.Canceled)):
			rec.Verdict, rec.Why = "refused", waitErr.Error()
		case remote:
			rec.Verdict, rec.Why = "withdrawn", "remote placement"
		default:
			rec.Verdict = "admitted"
		}
		m.appendAdmission(rec)
	}
}

func (m *machine) recordAdmitted(adm Admission, priority bool) {
	rec := withWaits(m.admissionRecord(priority), adm)
	rec.Verdict = "admitted"
	m.appendAdmission(rec)
}

func (m *machine) recordRefused(why string, adm Admission, priority bool) {
	rec := withWaits(m.admissionRecord(priority), adm)
	rec.Verdict, rec.Why = "refused", why
	if m.haveView && m.lastView.Busy() {
		rec.Measure = m.lastView.Measure
	}
	m.appendAdmission(rec)
}

// recordBudgetSpent records a priority task's note that its deploy's budget
// for waiting is spent, why; the task waits on for its admission.
func (m *machine) recordBudgetSpent(why string) {
	rec := withWaits(m.admissionRecord(true), m.admission())
	rec.Verdict, rec.Why = "budget_spent", why
	if m.haveView && m.lastView.Busy() {
		rec.Measure = m.lastView.Measure
	}
	m.appendAdmission(rec)
}

func (m *machine) recordWait(ctx context.Context, b busyness, priority bool) {
	m.recordQueueWait(ctx, b)
	priorityNames := priorityWaitNames(b.text)
	priorityNamesChanged := priorityNames != m.lastLoggedPriorityNames
	key := b.key
	if key == "" {
		key = b.why
	}
	if b.why == "" {
		return
	}
	identity := waitReasonIdentity{measure: b.why, key: key}
	_, seen := m.loggedWaitKeys[identity]
	now := m.now()
	immediate := priorityNamesChanged || !seen
	if !immediate && (identity == m.lastLoggedWaitKey || now.Sub(m.lastLoggedWaitAt) < repeatedWaitKeyInterval) {
		return
	}
	rec := m.admissionRecord(priority)
	rec.Verdict, rec.Measure, rec.Why = "wait", b.why, b.text
	m.appendAdmission(rec)
	m.lastLoggedPriorityNames = priorityNames
	if m.loggedWaitKeys == nil {
		m.loggedWaitKeys = make(map[waitReasonIdentity]struct{})
	}
	m.loggedWaitKeys[identity] = struct{}{}
	m.lastLoggedWaitAt = now
	m.lastLoggedWaitKey = identity
}

func priorityWaitNames(text string) string {
	const marker = "; priority admissions running: "
	if _, names, ok := strings.Cut(text, marker); ok {
		return names
	}
	return ""
}

var queueStateWriteWarning atomic.Bool

func (m *machine) recordQueueWait(ctx context.Context, b busyness) {
	if m.seat == nil || m.seat.loadTicket == nil {
		return
	}
	state := m.queueState(b.why)
	state.ReasonText = b.text
	if err := m.seat.loadTicket.SetQueueState(ctx, state); err != nil && queueStateWriteWarning.CompareAndSwap(false, true) {
		fmt.Fprintf(m.warnings(), "graft: load queue state not recorded: %v\n", err)
	}
}

// costCoreS is the forecast of load.order: cost for the ticket, nil without it.
func (m *machine) costCoreS() *float64 {
	if m.forecast.By == "" {
		return nil
	}
	return &m.forecast.CoreS
}

// recordCost writes the expected cost beside a ticket that has just joined, so
// that another machine can tell how much work the queue holds.
func (m *machine) recordCost(ctx context.Context, ticket *lock.Ticket) {
	if m.forecast.By == "" {
		return
	}
	if err := ticket.SetQueueState(ctx, lock.QueueState{Profile: m.kind, CostCoreS: m.costCoreS()}); err != nil && queueStateWriteWarning.CompareAndSwap(false, true) {
		fmt.Fprintf(m.warnings(), "graft: load queue state not recorded: %v\n", err)
	}
}

func (m *machine) queueState(reason string) lock.QueueState {
	return lock.QueueState{CostCoreS: m.costCoreS(), Profile: m.kind, Reason: reason, Runnable: m.decision.Runnable, LA1: m.decision.LA1, SinceLastS: m.decision.SinceLastS, WaitedS: max(0, m.now().Sub(m.admissionStart).Seconds())}
}
