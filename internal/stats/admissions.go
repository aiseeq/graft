package stats

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RecentAdmissionWaits returns median and 90th percentile wait for admitted
// records in the same forecast band from the last six hours of the journal; ok
// is false when it has too few of them.
func RecentAdmissionWaits(path string, forecast float64, now time.Time) (median, p90 time.Duration, ok bool, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("opening the admissions journal: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, 0, false, fmt.Errorf("reading the size of the admissions journal: %w", err)
	}
	const maxTail = 4 << 20
	start := max(info.Size()-maxTail, 0)
	if _, err := f.Seek(start, 0); err != nil {
		return 0, 0, false, fmt.Errorf("seeking in the admissions journal: %w", err)
	}
	data, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return 0, 0, false, fmt.Errorf("reading the admissions journal: %w", err)
	}
	if start > 0 {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	type sample struct {
		Time     time.Time `json:"time"`
		Verdict  string    `json:"verdict"`
		Waited   float64   `json:"waited_s"`
		Forecast *float64  `json:"forecast_core_s"`
	}
	var waits []float64
	band := forecastBand(forecast)
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		var a sample
		if json.Unmarshal(line, &a) == nil && a.Forecast != nil && a.Verdict == "admitted" && !a.Time.Before(now.Add(-6*time.Hour)) && !a.Time.After(now) && forecastBand(*a.Forecast) == band {
			waits = append(waits, a.Waited)
		}
	}
	if len(waits) < 5 {
		return 0, 0, false, nil
	}
	sort.Float64s(waits)
	middle := waits[len(waits)/2]
	if len(waits)%2 == 0 {
		middle = (waits[len(waits)/2-1] + middle) / 2
	}
	high := waits[(len(waits)*9+9)/10-1]
	return time.Duration(middle * float64(time.Second)), time.Duration(high * float64(time.Second)), true, nil
}

func forecastBand(s float64) int {
	switch {
	case s < 10:
		return 0
	case s < 60:
		return 1
	case s < 300:
		return 2
	default:
		return 3
	}
}

// AdmissionTotals separates time behind other tickets from all wait
// reasons (including quiet). Behind is a second attribution of Queue.
type AdmissionTotals struct {
	Tickets                    int
	Queue, Wait, Quiet, Behind time.Duration
}

func (t *AdmissionTotals) add(v AdmissionTotals) {
	t.Tickets += v.Tickets
	t.Queue += v.Queue
	t.Wait += v.Wait
	t.Quiet += v.Quiet
	t.Behind += v.Behind
}

// AdmissionReport counts terminal decisions on this machine. CallerWait
// counts the union of local and host waits for each linked step.
type AdmissionReport struct {
	Latest                           *AdmissionSample
	Admitted, Withdrawn, Refused     AdmissionTotals
	Groups                           map[string]AdmissionTotals
	CallerWait                       time.Duration
	Replay                           QueueReplay
	UnknownBounds                    int
	CallerSteps, Unlinked, Malformed int
}

// AdmissionGroups lists the disjoint leaves in display order.
var AdmissionGroups = []string{"A1", "A2", "A3", "B1", "B2", "B3", "C1", "C2", "C3", "C4", "C5", "C6", "U"}

// Subtotal sums only the leaves of a placement group.
func (r AdmissionReport) Subtotal(prefix string) AdmissionTotals {
	var total AdmissionTotals
	for _, name := range AdmissionGroups {
		if strings.HasPrefix(name, prefix) {
			total.add(r.Groups[name])
		}
	}
	return total
}

// Check compares the displayed partition to the independent journal sum.
func (r AdmissionReport) Check() error {
	sum := r.Subtotal("")
	t := r.Admitted
	if sum.Tickets != t.Tickets || sum.Queue != t.Queue || sum.Wait != t.Wait || sum.Quiet != t.Quiet {
		return fmt.Errorf("admitted minus groups: tickets %+d, queue %s, wait %s, quiet %s", t.Tickets-sum.Tickets, t.Queue-sum.Queue, t.Wait-sum.Wait, t.Quiet-sum.Quiet)
	}
	return nil
}

// AdmissionSample contains no identifying fields. Older records may
// omit any measurement, including the interval on the first admission.
type AdmissionSample struct {
	Runnable   *float64 `json:"runnable"`
	LA1        *float64 `json:"la1"`
	SinceLastS *float64 `json:"since_last_s"`
	WaitedS    float64  `json:"waited_s"`
}

type admission struct {
	AdmissionSample
	Placement
	Time    time.Time          `json:"time"`
	Kind    string             `json:"kind"`
	Verdict string             `json:"verdict"`
	QueueAt time.Time          `json:"queue_at"`
	Waits   map[string]float64 `json:"waits"`
	Spans   []WaitSpan         `json:"wait_spans"`
}

func (a *admission) totals() AdmissionTotals {
	t := AdmissionTotals{Tickets: 1}
	for why, seconds := range a.Waits {
		d := time.Duration(math.Round(seconds * 1e9))
		t.Wait += d
		switch why {
		case "queue":
			t.Queue = d
		case "quiet":
			t.Quiet = d
		}
	}
	return t
}

// Keep only the fields needed for the join. The retained rotations also
// contain commands, paths, output and resource samples for other reports.
type placementStep struct {
	Placement
	GatePlacement Placement      `json:"gate_placement"`
	Time          time.Time      `json:"time"`
	Kind          string         `json:"kind"`
	Task          string         `json:"task"`
	Here          string         `json:"here"`
	Host          string         `json:"host"`
	Control       *WorkerControl `json:"control"`
	WorkerStatus  *WorkerStatus  `json:"worker_status"`
	HostWaitEnd   time.Time      `json:"host_wait_end"`
	pcWait        *WaitSpan
}

type placementTrace struct {
	steps         map[int]*placementStep
	retry         *placementTrace
	broken        map[int]string
	gate          bool
	ambiguous     bool
	missingBounds bool
	tickets       map[int]bool
}

type traces map[string]*placementTrace

func (ts traces) get(p Placement) *placementTrace {
	if p.StepID == "" || p.Attempt < 1 {
		return nil
	}
	if ts[p.StepID] == nil {
		ts[p.StepID] = &placementTrace{steps: make(map[int]*placementStep), broken: make(map[int]string), tickets: make(map[int]bool)}
	}
	return ts[p.StepID]
}

func (ts traces) record(s placementStep) {
	t := ts.get(s.Placement)
	if t == nil {
		return
	}
	if s.Kind == KindTask && s.Task == GateTask {
		t.gate = true
	}
	if s.Kind == KindStep {
		t.addStep(s.Attempt, &s)
		// Index the same local winner by the gate ticket for attribution.
		// Its host attempts stay under the ID sent to the worker.
		if s.Host == "" && s.Attempt > 1 && s.GatePlacement.Attempt == 1 {
			if gate := ts.get(s.GatePlacement); gate != nil && gate != t {
				gate.addStep(s.GatePlacement.Attempt, &s)
				gate.retry = t
			}
		}
	}
}

func (t *placementTrace) addStep(attempt int, s *placementStep) {
	if _, exists := t.steps[attempt]; exists {
		t.ambiguous = true
	}
	t.steps[attempt] = s
}

// Count the distinct ordinals instead of iterating up to an untrusted
// attempt number. A missing first attempt or a hole makes the step partial.
func (t *placementTrace) complete() bool {
	count, last := len(t.steps), 0
	for n := range t.steps {
		last = max(last, n)
	}
	for n := range t.tickets {
		if _, ok := t.steps[n]; !ok {
			count++
		}
		last = max(last, n)
	}
	for n := range t.broken {
		if _, ok := t.steps[n]; !ok && !t.tickets[n] {
			count++
		}
		last = max(last, n)
	}
	return count == last
}

// A host attempt must belong to the step that needed this ticket. Never
// use the enclosing task's final Here, PCSteps, run, PID or timestamps.
func (t *placementTrace) group(a *admission) string {
	if t == nil || t.ambiguous {
		return "U"
	}
	local, ok := t.steps[a.Attempt]
	if !ok || local.Host != "" {
		return "U"
	}
	if a.Attempt > 1 {
		first := t.steps[1]
		if first == nil || first.Host == "" {
			// A failed host probe or launcher has no process step.
			if t.broken[1] != "" {
				return "A3"
			}
			return "U"
		}
		status := first.WorkerStatus
		if status != nil && !status.Started && status.Reason == "queue_timeout" {
			for n, s := range t.steps {
				if n > a.Attempt && s.Host != "" {
					return "A1"
				}
			}
			for n := range t.broken {
				if n > a.Attempt {
					return "A1"
				}
			}
			return "A2"
		}
		return "A3"
	}
	if t.gate || local.Task == GateTask || strings.HasSuffix(a.Kind, ":gate") {
		return "C2"
	}
	return localGroup(local.Here, a.Kind)
}

func localGroup(here, kind string) string {
	switch {
	case here == "" || here == "here":
		return "U"
	case strings.HasPrefix(here, "this machine would not"), strings.HasPrefix(here, "cheaper here"), strings.HasPrefix(here, "price probe"):
		return "B1"
	case strings.HasPrefix(here, "GRAFT_HEAVY=local"):
		return "C1"
	case strings.Contains(here, "uses the test database"):
		return "C3"
	case strings.HasSuffix(kind, ":exec:python3") && strings.HasPrefix(here, `"python3 -c `) && (strings.Contains(here, " where it runs, and the host's files") || strings.Contains(here, " runs go ")):
		return "B2"
	case strings.HasPrefix(here, `"go test `) && strings.Contains(here, " -run ") && strings.Contains(here, " names /^"):
		return "B3"
	}
	for _, part := range []string{"outside", "home directory", "links out", "cache.files", ".env", "clean clone"} {
		if strings.Contains(here, part) {
			return "C4"
		}
	}
	for _, part := range []string{"writes", "report is a file", "install steps", "service steps", "runs docker", "runs psql"} {
		if strings.Contains(here, part) {
			return "C5"
		}
	}
	return "C6"
}

// LoadAdmissions uses terminal times only for window selection. A first
// attempt can be in any retained rotation and its step can finish after
// until. Old lines without a placement key cannot supply links.
func LoadAdmissions(path string, since, until time.Time) (AdmissionReport, error) {
	return LoadAdmissionsWithPC(path, "", since, until)
}

// LoadAdmissionsWithPC also accepts an optional copy of the PC admission
// journal for worker versions reporting only a duration.
func LoadAdmissionsWithPC(path, pcPath string, since, until time.Time) (AdmissionReport, error) {
	var report AdmissionReport
	var decisions []admission
	ts := make(traces)
	dir := filepath.Dir(path)
	err := scanJournal(filepath.Join(dir, "admissions.jsonl"), since, func(line []byte) {
		var a admission
		if json.Unmarshal(line, &a) != nil || a.Time.IsZero() {
			report.Malformed++
			return
		}
		switch a.Verdict {
		case "admitted", "withdrawn", "refused":
			if t := ts.get(a.Placement); t != nil {
				if t.tickets[a.Attempt] {
					t.ambiguous = true
				}
				t.tickets[a.Attempt] = true
			}
			if inAdmissionWindow(a.Time, since, until) {
				decisions = append(decisions, a)
			}
		}
	})
	if err != nil {
		return report, err
	}
	err = scanJournal(path, time.Time{}, func(line []byte) {
		if !bytes.Contains(line, []byte(`"step_id"`)) {
			return
		}
		var s placementStep
		if json.Unmarshal(line, &s) != nil {
			report.Malformed++
			return
		}
		ts.record(s)
	})
	if err != nil {
		return report, err
	}
	err = scanJournal(filepath.Join(dir, "remote-broken.jsonl"), time.Time{}, func(line []byte) {
		if !bytes.Contains(line, []byte(`"step_id"`)) {
			return
		}
		var failure struct {
			Placement
			Reason string `json:"reason"`
		}
		if json.Unmarshal(line, &failure) != nil {
			report.Malformed++
			return
		}
		if t := ts.get(failure.Placement); t != nil {
			t.broken[failure.Attempt] = failure.Reason
		}
	})
	if err != nil {
		return report, err
	}
	if pcPath != "" {
		if err := report.loadPC(pcPath, ts); err != nil {
			return report, err
		}
	}
	report.summarize(decisions, ts, since, until)
	return report, nil
}

func scanJournal(path string, since time.Time, visit func([]byte)) error {
	paths, err := Files(path, since)
	if err != nil {
		return err
	}
	files, err := openGateFiles(paths)
	if err != nil {
		return err
	}
	defer closeGateFiles(files)
	return scanGateFiles(files, visit)
}

func inAdmissionWindow(t, since, until time.Time) bool {
	return !t.Before(since) && (until.IsZero() || t.Before(until))
}

func (r *AdmissionReport) summarize(decisions []admission, ts traces, since, until time.Time) {
	r.Groups = make(map[string]AdmissionTotals)
	for _, t := range ts {
		if !t.complete() {
			t.ambiguous = true
		}
	}
	callers := make(map[*placementTrace][]WaitSpan)
	sort.SliceStable(decisions, func(i, j int) bool { return decisions[i].Time.Before(decisions[j].Time) })
	var queue []queueEvent
	var previous time.Time
	var heads []queueHead
	for i := range decisions {
		a := &decisions[i]
		t := ts.get(a.Placement)
		if t != nil && t.retry != nil && t.retry.ambiguous {
			t.ambiguous = true
		}
		v := a.totals()
		switch a.Verdict {
		case "admitted":
			r.Admitted.add(v)
			sample := a.AdmissionSample
			r.Latest = &sample
			group := t.group(a)
			total := r.Groups[group]
			total.add(v)
			r.Groups[group] = total
			queue = addQueueEvents(queue, a.Spans, previous, group)
			previous = a.Time
		case "withdrawn":
			r.Withdrawn.add(v)
		case "refused":
			r.Refused.add(v)
		}
		if a.Verdict != "withdrawn" {
			heads = append(heads, a.head())
		}
		if !t.linked(a) {
			r.Unlinked++
			continue
		}
		// The gate and the retry paid for one step. Union both waits on
		// the worker's trace, selected by the gate's decision time.
		if t.retry != nil {
			t = t.retry
		}
		if v.Wait > 0 && len(a.Spans) == 0 {
			t.missingBounds = true
			r.Unlinked++
		}
		callers[t] = append(callers[t], a.Spans...)
	}
	r.attributeFollowers(queue)
	r.Replay = replayQueue(heads, time.Time{})
	for _, t := range ts {
		spans, selected := callers[t]
		if !selected && !t.withoutTicket(since, until) {
			continue
		}
		wait, known := t.callerWait(spans)
		if !known {
			r.UnknownBounds++
			continue
		}
		r.CallerSteps++
		r.CallerWait += wait
	}
}

func (t *placementTrace) linked(a *admission) bool {
	if t == nil || t.ambiguous {
		return false
	}
	if a.Verdict == "admitted" {
		s, ok := t.steps[a.Attempt]
		return ok && s.Host == ""
	}
	if a.Verdict == "withdrawn" {
		for n, s := range t.steps {
			if n > a.Attempt && hostWinner(s) {
				return true
			}
		}
		return false
	}
	return true
}

func hostWinner(s *placementStep) bool {
	return s.Host != "" && s.WorkerStatus != nil && s.WorkerStatus.Started &&
		(s.Control == nil || s.Control.Ready && s.Control.Answer == "GO" && !s.Control.WriteFailed)
}

func (t *placementTrace) withoutTicket(since, until time.Time) bool {
	if t.ambiguous || len(t.tickets) != 0 {
		return false
	}
	var n int
	for attempt := range t.steps {
		n = max(n, attempt)
	}
	last := t.steps[n]
	if last == nil || last.GatePlacement.StepID != "" {
		return false
	}
	// An already admitted gate can finish a later host step here. This
	// step paid a host wait but took no second local ticket.
	previous := t.steps[n-1]
	fallback := last.Host == "" && previous != nil && previous.Host != ""
	return (hostWinner(last) || fallback) && inAdmissionWindow(last.Time, since, until)
}
