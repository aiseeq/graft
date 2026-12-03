package loadgate

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// admissionRecord records the decision and the writeback sample that
// informed it, and why the disk state source gave no reading when it gave
// none. A decision taken before the first measure has no dirty fields.
type admissionRecord struct {
	Time             time.Time          `json:"time"`
	PID              int                `json:"pid,omitempty"`
	Run              string             `json:"run"`
	Kind             string             `json:"kind"`
	Verdict          string             `json:"verdict"`
	Measure          string             `json:"measure"`
	Why              string             `json:"why"`
	WaitedS          float64            `json:"waited_s"`
	Waits            map[string]float64 `json:"waits,omitempty"`
	Behind           string             `json:"behind,omitempty"`
	DirtyMB          *float64           `json:"dirty_mb,omitempty"`
	DirtyLimitMB     *float64           `json:"dirty_limit_mb,omitempty"`
	DiskFault        string             `json:"disk_fault,omitempty"`
	Priority         bool               `json:"priority"`
	PastLoad         string             `json:"past_load,omitempty"`
	Rush             string             `json:"rush,omitempty"`
	RushProject      string             `json:"rush_project,omitempty"`
	RushTicket       string             `json:"rush_ticket,omitempty"`
	LA1              *float64           `json:"la1,omitempty"`
	Runnable         *float64           `json:"runnable,omitempty"`
	Blocked          *int               `json:"blocked,omitempty"`
	IOSome           *float64           `json:"io_some,omitempty"`
	IOFull           *float64           `json:"io_full,omitempty"`
	Limit            *float64           `json:"limit,omitempty"`
	Unseen           *float64           `json:"unseen,omitempty"`
	LiveReserve      *float64           `json:"live_reserve,omitempty"`
	Candidate        *float64           `json:"candidate,omitempty"`
	CandidateCapped  *float64           `json:"candidate_capped,omitempty"`
	ExitHatch        bool               `json:"exit_hatch"`
	ExitHatchAfter   bool               `json:"exit_hatch_after"`
	ExitHatchSince   *time.Time         `json:"exit_hatch_since,omitempty"`
	ExitHatchReset   string             `json:"exit_hatch_reset,omitempty"`
	ExitHatchSeriesS *float64           `json:"exit_hatch_series_s,omitempty"`
	ExitHatchGapS    *float64           `json:"exit_hatch_gap_s,omitempty"`
}

// QueueWait is the latest wait decision written by a queued process.
type QueueWait struct {
	Time      time.Time
	Kind      string
	Why       string
	Candidate *float64
}

// LastQueueWait returns the latest wait record for pid at or after since.
// The PID ties the journal entry to the live queue ticket, whose text carries
// the same PID and queue time.
func LastQueueWait(pid int, since time.Time) (QueueWait, bool, error) {
	path, err := stats.Path()
	if err != nil {
		return QueueWait{}, false, err
	}
	f, err := os.Open(filepath.Join(filepath.Dir(path), "admissions.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return QueueWait{}, false, nil
	}
	if err != nil {
		return QueueWait{}, false, fmt.Errorf("open admission journal: %w", err)
	}
	defer f.Close()
	var latest QueueWait
	found := false
	needle := fmt.Appendf(nil, `"pid":%d,`, pid)
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 4096), 4<<20)
	for s.Scan() {
		line := s.Bytes()
		if !bytes.Contains(line, needle) {
			continue
		}
		var rec admissionRecord
		if json.Unmarshal(line, &rec) != nil || rec.PID != pid || rec.Verdict != "wait" || rec.Time.Before(since) {
			continue
		}
		latest = QueueWait{Time: rec.Time, Kind: rec.Kind, Why: rec.Why, Candidate: rec.Candidate}
		found = true
	}
	if err := s.Err(); err != nil {
		return QueueWait{}, false, fmt.Errorf("read admission journal: %w", err)
	}
	return latest, found, nil
}

type admissionDecision struct {
	LA1, Runnable, Limit, Unseen, LiveReserve, Candidate, CandidateCapped *float64
}

var admissionWriteWarning atomic.Bool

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
	rec := admissionRecord{Time: time.Now(), PID: os.Getpid(), Run: os.Getenv(stats.EnvRun), Kind: m.kind,
		WaitedS: max(0, time.Since(m.admissionStart).Seconds()), Priority: priority,
		LA1: m.decision.LA1, Runnable: m.decision.Runnable, Limit: m.decision.Limit,
		Unseen: m.decision.Unseen, LiveReserve: m.decision.LiveReserve,
		Candidate: m.decision.Candidate, CandidateCapped: m.decision.CandidateCapped, ExitHatch: m.exitHatch, ExitHatchAfter: m.exitHatchAfter}
	if !m.exitHatchSince.IsZero() {
		since := m.exitHatchSince
		rec.ExitHatchSince = &since
	}
	switch {
	case m.rushPass:
		rec.Rush, rec.RushProject, rec.RushTicket = "pass", m.rushState.rush.Project, m.rushState.rush.Ticket
	case m.pastLoad != "" && !m.rushState.eligible:
		rec.PastLoad = m.pastLoad
	}
	if !m.haveView {
		return rec
	}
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
	return rec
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
	return rec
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

func (m *machine) recordWait(b busyness, priority bool) {
	seriesChanged := !m.exitHatchSince.IsZero() && !m.exitHatchSince.Equal(m.lastLoggedExitHatchSince)
	if b.why == "" || (b.why == m.lastLoggedMeasure && !seriesChanged) {
		return
	}
	rec := m.admissionRecord(priority)
	rec.Verdict, rec.Measure, rec.Why = "wait", b.why, b.text
	m.appendAdmission(rec)
	m.lastLoggedMeasure = b.why
	m.lastLoggedExitHatchSince = m.exitHatchSince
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
