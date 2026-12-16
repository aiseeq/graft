package loadgate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// admissionRecord records the decision and the writeback sample that
// informed it, and why the disk state source gave no reading when it gave
// none. A decision taken before the first measure has no dirty fields.
type admissionRecord struct {
	stats.Placement
	QueueAt             time.Time          `json:"queue_at,omitzero"`
	WaitSpans           []stats.WaitSpan   `json:"wait_spans,omitempty"`
	Time                time.Time          `json:"time"`
	PID                 int                `json:"pid,omitempty"`
	Run                 string             `json:"run"`
	Kind                string             `json:"kind"`
	Class               string             `json:"class,omitempty"`
	Verdict             string             `json:"verdict"`
	Measure             string             `json:"measure"`
	Why                 string             `json:"why"`
	WaitedS             float64            `json:"waited_s"`
	Waits               map[string]float64 `json:"waits,omitempty"`
	Behind              string             `json:"behind,omitempty"`
	DirtyMB             *float64           `json:"dirty_mb,omitempty"`
	DirtyLimitMB        *float64           `json:"dirty_limit_mb,omitempty"`
	DiskFault           string             `json:"disk_fault,omitempty"`
	Priority            bool               `json:"priority"`
	Rerun               bool               `json:"rerun,omitempty"`
	PastLoad            string             `json:"past_load,omitempty"`
	Rush                string             `json:"rush,omitempty"`
	RushProject         string             `json:"rush_project,omitempty"`
	RushTicket          string             `json:"rush_ticket,omitempty"`
	LA1                 *float64           `json:"la1,omitempty"`
	Runnable            *float64           `json:"runnable,omitempty"`
	Blocked             *int               `json:"blocked,omitempty"`
	IOSome              *float64           `json:"io_some,omitempty"`
	IOFull              *float64           `json:"io_full,omitempty"`
	Limit               *float64           `json:"limit,omitempty"`
	Unseen              *float64           `json:"unseen,omitempty"`
	LiveReserve         *float64           `json:"live_reserve,omitempty"`
	Candidate           *float64           `json:"candidate,omitempty"`
	CandidateCapped     *float64           `json:"candidate_capped,omitempty"`
	TrialMeanCandidate  bool               `json:"trial_mean_candidate"`
	TrialNoFirstMeasure bool               `json:"trial_no_first_measure"`
	TrialLA1Impact      bool               `json:"trial_la1_impact"`
	CandidateOld        *float64           `json:"candidate_old,omitempty"`
	CandidateNew        *float64           `json:"candidate_new,omitempty"`
	LA1TermOld          *float64           `json:"la1_term_old,omitempty"`
	LA1TermNew          *float64           `json:"la1_term_new,omitempty"`
	LA1Rule             string             `json:"la1_rule"`
	LA1ImpactCalmBelow  *float64           `json:"la1_impact_calm_below,omitempty"`
	LA1TermUsed         *float64           `json:"la1_term_used,omitempty"`
	GraftCPUS           *float64           `json:"graft_cpu_s,omitempty"`
	GraftCPUSet         string             `json:"graft_cpu_set,omitempty"`
	ExitHatch           bool               `json:"exit_hatch"`
	ExitHatchAfter      bool               `json:"exit_hatch_after"`
	ExitHatchSince      *time.Time         `json:"exit_hatch_since,omitempty"`
	ExitHatchReset      string             `json:"exit_hatch_reset,omitempty"`
	ExitHatchSeriesS    *float64           `json:"exit_hatch_series_s,omitempty"`
	ExitHatchGapS       *float64           `json:"exit_hatch_gap_s,omitempty"`
}

const repeatedWaitKeyInterval = time.Minute

type waitReasonIdentity struct {
	measure string
	key     string
}

type admissionDecision struct {
	LA1, Runnable, Limit, Unseen, LiveReserve, Candidate, CandidateCapped *float64
	// LA1Term is the candidate's LA1 term a decision path computed; nil
	// when the decision ended before it.
	LA1Term *float64
}

var admissionWriteWarning atomic.Bool
var afterCandidateSnapshot = func() {}

var admissionGraftCPU = stats.NewGraftCPUSampler("")
var admissionGraftCPUWarning atomic.Bool

func writeAdmission(rec admissionRecord) error {
	path, err := stats.Path()
	if err != nil {
		return err
	}
	return stats.Append(filepath.Join(filepath.Dir(path), "admissions.jsonl"), rec, stats.MaxSize)
}

func (m *machine) appendAdmission(rec admissionRecord) {
	if err := writeAdmission(rec); err != nil && admissionWriteWarning.CompareAndSwap(false, true) {
		fmt.Fprintf(os.Stderr, "graft: admissions not recorded (the task goes on): %v\n", err)
	}
}

// admissionRecord is a line for the decision now: waited_s counts from the
// start of the admission, the queue for load.lock included, for every verdict.
func (m *machine) admissionRecord(priority bool) admissionRecord {
	rec := admissionRecord{Placement: m.placement, Time: time.Now(), PID: os.Getpid(), Run: os.Getenv(stats.EnvRun), Kind: strings.TrimSuffix(m.kind, "|split"),
		WaitedS: max(0, time.Since(m.admissionStart).Seconds()), Priority: priority, Rerun: m.rerun,
		LA1: m.decision.LA1, Runnable: m.decision.Runnable, Limit: m.decision.Limit,
		Unseen: m.decision.Unseen, LiveReserve: m.decision.LiveReserve,
		Candidate: m.decision.Candidate, CandidateCapped: m.decision.CandidateCapped, ExitHatch: m.exitHatch, ExitHatchAfter: m.exitHatchAfter}
	m.addTrialFields(&rec)
	if cpu, ok, err := admissionGraftCPU.Sample(); err != nil {
		if admissionGraftCPUWarning.CompareAndSwap(false, true) {
			fmt.Fprintf(os.Stderr, "graft: admission CPU sample unavailable: %v\n", err)
		}
	} else if ok {
		seconds := cpu.Seconds
		rec.GraftCPUS = &seconds
		rec.GraftCPUSet = cpu.Set
	}
	if !m.exitHatchSince.IsZero() {
		since := m.exitHatchSince
		rec.ExitHatchSince = &since
	}
	switch {
	case m.rushPass:
		rec.Rush, rec.RushProject, rec.RushTicket = "pass", m.rushState.rush.Project, m.rushState.rush.Ticket
	case m.pastLoad != "" && !m.rushState.eligible():
		rec.PastLoad = m.pastLoad
	}
	if m.haveView {
		m.addLoadView(&rec)
	}
	return rec
}

// addTrialFields adds the trial flags and the shadow candidates and LA1 terms
// of both rules, from the snapshot the decision used, capped by its limit.
func (m *machine) addTrialFields(rec *admissionRecord) {
	rec.TrialMeanCandidate, rec.TrialNoFirstMeasure, rec.TrialLA1Impact = m.l.MeanCandidateOn(), m.l.NoFirstMeasureOn(), m.l.LA1ImpactOn()
	// The rule version goes into every record, whatever the flags and the
	// path, so a recount tells these records from the earlier ones; the
	// term is the one a decision path computed, absent when none did.
	rec.LA1Rule, rec.LA1TermUsed = la1RuleCalm, m.decision.LA1Term
	if m.runnableLimit > 0 {
		below := la1ImpactCalm * m.runnableLimit
		rec.LA1ImpactCalmBelow = &below
	}
	if rec.TrialMeanCandidate || rec.TrialNoFirstMeasure || rec.TrialLA1Impact {
		rec.Class = m.kind
	}
	if !m.trialKnown {
		return
	}
	old, next := capCandidate(m.trial.old, m.runnableLimit), capCandidate(m.trial.next, m.runnableLimit)
	oldTerm, newTerm := old, m.trial.la1Term(next)
	rec.CandidateOld, rec.CandidateNew = &old, &next
	// la1_term_new stays the scaled term of the unlimited rule, for the
	// comparison with la1_term_used.
	rec.LA1TermOld, rec.LA1TermNew = &oldTerm, &newTerm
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
// live ticket or a reservation while a worker may be running on the host.
type deferredAdmission struct {
	tickets map[string]*lock.Ticket
	waitedS float64
	waits   Waits
	spans   []stats.WaitSpan
	behind  string
	queueAt time.Time
}

func (m *machine) joinTicket(ctx context.Context, path, holder string, priority bool, log io.Writer, waits *lock.GuardWaits) (*lock.Ticket, error) {
	d := m.deferred
	if d != nil && d.tickets[path] != nil {
		previous := d.tickets[path]
		if err := previous.SetPriorityWithGuardWaits(ctx, priority, waits); err != nil {
			return nil, err
		}
		return previous.RejoinWithGuardWaits(ctx, waits)
	}
	t, err := lock.JoinFIFOWithGuardWaits(ctx, path, holder, priority, queueMessageInterval, log, waits)
	if err == nil && d != nil {
		d.tickets[path] = t
	}
	return t, err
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
	seriesChanged := !m.exitHatchSince.IsZero() && !m.exitHatchSince.Equal(m.lastLoggedExitHatchSince)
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
	immediate := seriesChanged || priorityNamesChanged || !seen
	if !immediate && (identity == m.lastLoggedWaitKey || now.Sub(m.lastLoggedWaitAt) < repeatedWaitKeyInterval) {
		return
	}
	rec := m.admissionRecord(priority)
	rec.Verdict, rec.Measure, rec.Why = "wait", b.why, b.text
	m.appendAdmission(rec)
	m.lastLoggedExitHatchSince = m.exitHatchSince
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
		fmt.Fprintf(os.Stderr, "graft: load queue state not recorded: %v\n", err)
	}
}

func (m *machine) queueState(reason string) lock.QueueState {
	state := lock.QueueState{Profile: m.kind, Reason: reason}
	if m.candidateKnown {
		candidate := m.candidate
		state.Candidate = &candidate
	}
	if reason != "" && !m.exitHatchSince.IsZero() {
		since := m.exitHatchSince
		state.ExitHatchSince = &since
	}
	return state
}

func (m *machine) recordExitHatchReset(reason string, priority bool, since time.Time, duration, gap time.Duration) {
	rec := m.admissionRecord(priority)
	rec.Verdict = "hatch_reset"
	rec.Why = reason
	rec.ExitHatchReset = reason
	rec.ExitHatchSince = &since
	seconds := max(0, duration.Seconds())
	rec.ExitHatchSeriesS = &seconds
	if reason == "gap" || reason == "handover" {
		gapSeconds := max(0, gap.Seconds())
		rec.ExitHatchGapS = &gapSeconds
	}
	m.appendAdmission(rec)
}
