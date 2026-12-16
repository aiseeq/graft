package loadgate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/gofrs/flock"
)

func TestCancelledQueueGuardWaitIsPaidOnRejoin(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(40)
	oldInterval := queueMessageInterval
	queueMessageInterval = 80 * time.Millisecond
	t.Cleanup(func() { queueMessageInterval = oldInterval })
	path := filepath.Join(t.TempDir(), "load.lock")
	p := &Priority{For: "deploy", Budget: newBudget(t, time.Minute)}
	deferred := DeferVerdict()

	busy := waitLog()
	guardWait := &signalWriter{text: "still waiting for the write lock load.lock.queue.lock", seen: make(chan struct{})}
	sharedLog := io.MultiWriter(busy, guardWait)
	run := func(signal *signalWriter) Admission {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan waitOutcome, 1)
		go func() {
			adm, release, err := Wait(ctx, "attempt", "test", p, testLoad, path, sharedLog, "", deferred)
			done <- waitOutcome{adm: adm, release: release, err: err}
		}()
		awaitSignal(t, signal.seen, "queue event")
		cancel()
		out := receiveOutcome(t, done, 5*time.Second, "wait cancellation")
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("wait error = %v, want context.Canceled", out.err)
		}
		return out.adm
	}
	first := run(busy)
	first.Resolve(true, nil)

	setRunnable(1)
	before, err := p.spend(t.Context(), time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	guard := flock.New(path + ".queue.lock")
	if err := guard.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = guard.Unlock() })

	last := run(guardWait)
	last.Resolve(true, nil)
	after, err := p.spend(t.Context(), time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if after >= before {
		t.Fatalf("budget after rejoined guard wait = %v, before = %v", after, before)
	}
}

type admissionMeter struct {
	verdicts []pressure.Verdict
	index    int
}

func (m *admissionMeter) Check(context.Context, pressure.Limits, string, bool) (pressure.Verdict, error) {
	v := m.verdicts[min(m.index, len(m.verdicts)-1)]
	m.index++
	return v, nil
}

func TestAdmissionJournalMeasureChangesThenAdmits(t *testing.T) {
	fakeMachine(t)
	t.Setenv(stats.EnvRun, "run-synthetic")

	oldFactory := pressureMeterFactory
	pressureMeterFactory = func(string) machineMeter {
		return &admissionMeter{verdicts: []pressure.Verdict{
			{Measure: pressure.Writeback, Value: 200, Limit: 64, Load: pressure.Load{Runnable: 1, Blocked: 3, IOSome: 2.4, IOFull: 1.1, Threads: 22, DirtyMB: 200, DirtyLimitMB: 64}},
			{Measure: pressure.Writeback, Value: 200, Limit: 64, Load: pressure.Load{Runnable: 1, Blocked: 3, IOSome: 2.4, IOFull: 1.1, Threads: 22, DirtyMB: 200, DirtyLimitMB: 64}},
			{Measure: pressure.IO, Value: 35, Limit: 10, Load: pressure.Load{Runnable: 1, Blocked: 8, IOSome: 7.3, IOFull: 3.6, Threads: 22, DirtyMB: 18, DirtyLimitMB: 64}},
			{Load: pressure.Load{Runnable: 1, Blocked: 4, IOSome: 2.8, IOFull: 0.4, Threads: 22, DirtyMB: 12, DirtyLimitMB: 64}},
		}}
	}
	defer func() { pressureMeterFactory = oldFactory }()

	l := testLoad
	l.Poll = time.Millisecond
	path := filepath.Join(t.TempDir(), "load.lock")
	key := stats.Placement{StepID: "queue", Attempt: 2}
	_, release, err := WaitWithSettle(context.Background(), "synthetic", "projectA:exec:go", nil, l, path, "", 0, 0, io.Discard, "", ForPlacement(key))
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	journal := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl")
	if raw, err := os.ReadFile(journal); err != nil || bytes.Contains(raw, []byte(`"profile`)) || bytes.Contains(raw, []byte(`"disk_fault"`)) {
		t.Errorf("journal of measures without a disk fault has a profile or a disk fault (%v):\n%s", err, raw)
	}
	lines := readAdmissionLines(t, journal)
	if len(lines) != 3 {
		t.Fatalf("got %d records, want 3: %+v", len(lines), lines)
	}
	if lines[0].Verdict != "wait" || lines[0].Measure != WhyWriteback || lines[1].Verdict != "wait" || lines[1].Measure != WhyIO || lines[2].Verdict != "admitted" {
		t.Fatalf("verdict sequence = %+v", lines)
	}
	if lines[2].QueueAt.IsZero() || len(lines[2].WaitSpans) < 2 {
		t.Fatalf("missing entry or waits: %+v", lines[2])
	}
	for _, rec := range lines {
		if rec.Placement != key {
			t.Errorf("decision for wrong attempt: %+v", rec)
		}
		if rec.Kind != "projectA:exec:go" || rec.Run != "run-synthetic" {
			t.Errorf("record identity = %+v", rec)
		}
	}
	if mb(lines[0].DirtyMB) != 200 || mb(lines[0].DirtyLimitMB) != 64 || mb(lines[1].DirtyMB) != 18 || mb(lines[1].DirtyLimitMB) != 64 {
		t.Fatalf("dirty sample values = %+v", lines)
	}
	for i, want := range []struct {
		blocked int
		ioSome  float64
		ioFull  float64
	}{{3, 2.4, 1.1}, {8, 7.3, 3.6}, {4, 2.8, 0.4}} {
		rec := lines[i]
		if rec.Blocked == nil || *rec.Blocked != want.blocked {
			t.Errorf("record %d blocked = %v, want %d", i, rec.Blocked, want.blocked)
		}
		if rec.IOSome == nil || *rec.IOSome != want.ioSome {
			t.Errorf("record %d io_some = %v, want %g", i, rec.IOSome, want.ioSome)
		}
		if rec.IOFull == nil || *rec.IOFull != want.ioFull || rec.IOFull != nil && *rec.IOFull == want.ioSome {
			t.Errorf("record %d io_full = %v, want %g distinct from io_some %g", i, rec.IOFull, want.ioFull, want.ioSome)
		}
	}
	if w := lines[2].Waits; w[WhyWriteback] <= 0 || w[WhyIO] <= 0 {
		t.Errorf("admitted line waits = %v, want writeback and io", w)
	}
}

func TestAdmissionRecordGraftCPU(t *testing.T) {
	for _, tc := range []struct {
		name      string
		withSlice bool
	}{
		{name: "sum of slices", withSlice: true},
		{name: "no slices", withSlice: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			root := t.TempDir()
			uid := strconv.Itoa(os.Getuid())
			manager := filepath.Join(root, "user.slice", "user-"+uid+".slice", "user@"+uid+".service")
			if err := os.MkdirAll(filepath.Join(manager, "app.slice", "graft-heavy-42.scope"), 0700); err != nil {
				t.Fatal(err)
			}
			if tc.withSlice {
				for _, slice := range []struct {
					path string
					usec string
				}{{filepath.Join("agents.slice", "agents-graft.slice"), "1250000"}, {filepath.Join("app.slice", "app-graft.slice"), "2500000"}} {
					dir := filepath.Join(manager, slice.path)
					if err := os.MkdirAll(dir, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec "+slice.usec+"\nuser_usec 0\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}

			oldSampler := admissionGraftCPU
			admissionGraftCPU = stats.NewGraftCPUSampler(root)
			t.Cleanup(func() { admissionGraftCPU = oldSampler })
			m := &machine{}
			m.recordAdmitted(Admission{}, false)

			journal := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl")
			raw, err := os.ReadFile(journal)
			if err != nil {
				t.Fatal(err)
			}
			lines := readAdmissionLines(t, journal)
			if len(lines) != 1 || lines[0].Verdict != "admitted" {
				t.Fatalf("decision changed: %+v", lines)
			}
			if tc.withSlice {
				if lines[0].GraftCPUS == nil || *lines[0].GraftCPUS != 3.75 || lines[0].GraftCPUSet == "" || !bytes.Contains(raw, []byte(`"graft_cpu_s":3.75`)) {
					t.Fatalf("journal = %s; want graft_cpu_s 3.75 and graft_cpu_set", raw)
				}
			} else if bytes.Contains(raw, []byte(`"graft_cpu_s"`)) || bytes.Contains(raw, []byte(`"graft_cpu_set"`)) {
				t.Fatalf("journal = %s; graft_cpu_s and graft_cpu_set should be omitted without slices", raw)
			}
		})
	}
}

func TestAdmissionJournalRecordsPriorityNameChanges(t *testing.T) {
	fakeMachine(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	m.recordWait(context.Background(), busyness{why: WhyReserve, text: "waiting; priority admissions running: projectA:gate"}, false)
	m.recordWait(context.Background(), busyness{why: WhyReserve, text: "waiting; priority admissions running: projectA:exec:build"}, false)
	m.recordWait(context.Background(), busyness{why: WhyReserve, text: "waiting; priority admissions running: projectA:exec:build"}, false)
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	if len(lines) != 2 {
		t.Fatalf("wait records = %+v; want two rows for the change in named priority admissions", lines)
	}
	if lines[0].Verdict != "wait" || lines[0].Why != "waiting; priority admissions running: projectA:gate" ||
		lines[1].Verdict != "wait" || lines[1].Why != "waiting; priority admissions running: projectA:exec:build" {
		t.Fatalf("wait records = %+v; want the two priority admission sets", lines)
	}
}

func TestAdmissionJournalRecordsWaitTextChangesWithinMeasure(t *testing.T) {
	fakeMachine(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	m.recordWait(context.Background(), busyness{why: WhyReserve, text: "waiting for the first CPU measure of task", key: reasonFirstMeasure + ":task"}, false)
	m.recordWait(context.Background(), busyness{why: WhyReserve, text: "load average 1m is unknown", key: reasonLA1Unknown}, false)
	m.recordWait(context.Background(), busyness{why: WhyReserve, text: "load average 1m is unknown", key: reasonLA1Unknown}, false)
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	if len(lines) != 2 {
		t.Fatalf("wait records = %+v; want rows only for the changed reason", lines)
	}
	if lines[0].Verdict != "wait" || lines[0].Measure != WhyReserve || lines[0].Why != "waiting for the first CPU measure of task" ||
		lines[1].Verdict != "wait" || lines[1].Measure != WhyReserve || lines[1].Why != "load average 1m is unknown" {
		t.Fatalf("wait records = %+v; want the two reasons for one measure", lines)
	}
}

func TestAdmissionJournalDoesNotRepeatNumericPressureWait(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(30)
	path := filepath.Join(t.TempDir(), "load.lock")
	log := &lockedLog{}
	type result struct {
		release func() error
		err     error
	}
	done := make(chan result, 1)
	go func() {
		_, release, err := Wait(context.Background(), "synthetic", "projectA:synthetic", nil, testLoad, path, log, "")
		done <- result{release: release, err: err}
	}()
	deadline := time.Now().Add(500 * time.Millisecond)
	for i := 0; time.Now().Before(deadline); i++ {
		setRunnable(23 + i%5)
		time.Sleep(10 * time.Millisecond)
	}
	setRunnable(1)
	var out result
	select {
	case out = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("admission did not finish after runnable fell below the limit")
	}
	if out.err != nil {
		t.Fatal(out.err)
	}
	if out.release != nil {
		defer func() {
			if err := out.release(); err != nil {
				t.Errorf("release: %v", err)
			}
		}()
	}
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	waits := 0
	for _, line := range lines {
		if line.Verdict == "wait" {
			waits++
		}
	}
	if waits != 1 {
		t.Fatalf("wait rows = %d; want one across changing runnable values: %+v", waits, lines)
	}
}

func TestAdmissionJournalSeparatesCPUPressureReasons(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setLoadavg(t, 30)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	for _, runnable := range []int{1, 1, 30, 31, 1} {
		setRunnable(runnable)
		b, err := m.busy(context.Background(), true)
		if err != nil || b.why == "" {
			t.Fatalf("busy at runnable %d = %+v, %v; want a pressure wait", runnable, b, err)
		}
		m.recordWait(context.Background(), b, false)
	}
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	var waits []admissionRecord
	for _, line := range lines {
		if line.Verdict == "wait" {
			waits = append(waits, line)
		}
	}
	if len(waits) != 2 || !strings.HasPrefix(waits[0].Why, "load average 1m ") ||
		!strings.HasPrefix(waits[1].Why, "runnable ") {
		t.Fatalf("wait rows = %+v; want LA1 and runnable, with repeated keys throttled", waits)
	}
}

func TestAdmissionJournalThrottlesRepeatedCPUReasonKeys(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setLoadavg(t, 30)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	now := time.Now()
	m.now = func() time.Time { return now }
	for i := range 96 {
		runnable := 5
		if i%2 == 1 {
			runnable = 25
		}
		setRunnable(runnable)
		b, err := m.busy(context.Background(), true)
		if err != nil || b.why == "" {
			t.Fatalf("busy at runnable %d = %+v, %v; want a pressure wait", runnable, b, err)
		}
		m.recordWait(context.Background(), b, false)
	}
	assertWaitRows := func(want int) {
		t.Helper()
		lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
		var waits []admissionRecord
		for _, line := range lines {
			if line.Verdict == "wait" {
				waits = append(waits, line)
			}
		}
		if len(waits) != want {
			t.Fatalf("wait rows = %d; want %d: %+v", len(waits), want, waits)
		}
	}
	assertWaitRows(2)

	// The last poll was the LA1 reason, already seen in this wait. A repeat
	// becomes eligible one minute after the last recorded wait line.
	now = now.Add(repeatedWaitKeyInterval)
	setRunnable(5)
	b, err := m.busy(context.Background(), true)
	if err != nil || b.why == "" {
		t.Fatalf("busy after interval = %+v, %v; want a pressure wait", b, err)
	}
	m.recordWait(context.Background(), b, false)
	assertWaitRows(3)
}

func TestAdmissionJournalThrottlesRepeatedMeasures(t *testing.T) {
	fakeMachine(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	now := time.Now()
	m.now = func() time.Time { return now }
	load := busyness{why: WhyLoad, text: "runnable 21 is at or above 12", key: "pressure:cpu:runnable_over"}
	reserve := busyness{why: WhyReserve, text: "candidate 3.0 does not fit", key: reasonCandidateDoesNotFit}
	for i := range 20 {
		b := load
		if i%2 == 1 {
			b = reserve
		}
		m.recordWait(context.Background(), b, false)
		now = now.Add(2 * time.Second)
	}
	journal := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl")
	waitRows := func() []admissionRecord {
		t.Helper()
		var waits []admissionRecord
		for _, rec := range readAdmissionLines(t, journal) {
			if rec.Verdict == "wait" {
				waits = append(waits, rec)
			}
		}
		return waits
	}
	if waits := waitRows(); len(waits) != 2 {
		t.Fatalf("wait rows after 20 measure flaps = %d; want 2: %+v", len(waits), waits)
	}
	// Both pairs have been logged. Returning to load is eligible after a
	// minute from the last wait row, because reserve was the last pair logged.
	now = now.Add(repeatedWaitKeyInterval)
	m.recordWait(context.Background(), load, false)
	if waits := waitRows(); len(waits) != 3 || waits[2].Measure != WhyLoad {
		t.Fatalf("wait rows after minute return = %+v; want one additional load row", waits)
	}
}

func TestAdmissionJournalRecordsNewExitHatchSeriesImmediately(t *testing.T) {
	fakeMachine(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	now := time.Now()
	m.now = func() time.Time { return now }
	b := busyness{why: WhyReserve, text: "waiting for reserve", key: reasonCandidateDoesNotFit}
	m.recordWait(context.Background(), b, false)
	m.exitHatchSince = now.Add(-time.Second)
	now = now.Add(time.Second)
	m.recordWait(context.Background(), b, false)
	var waits []admissionRecord
	for _, rec := range readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl")) {
		if rec.Verdict == "wait" {
			waits = append(waits, rec)
		}
	}
	if len(waits) != 2 {
		t.Fatalf("wait rows after a new exit-hatch series = %+v; want 2", waits)
	}
}

func TestAdmissionJournalSteadyReasonWritesOneRowAcrossMinutes(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	now := time.Now()
	m.now = func() time.Time { return now }
	// Ten minutes of polls every five seconds on one reason whose numbers
	// change: the reason last written is never written again.
	for i := range 120 {
		setRunnable(30 + i%3)
		b, err := m.busy(context.Background(), true)
		if err != nil || b.why == "" {
			t.Fatalf("busy at poll %d = %+v, %v; want a pressure wait", i, b, err)
		}
		m.recordWait(context.Background(), b, false)
		now = now.Add(5 * time.Second)
	}
	var waits []admissionRecord
	for _, line := range readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl")) {
		if line.Verdict == "wait" {
			waits = append(waits, line)
		}
	}
	if len(waits) != 1 {
		t.Fatalf("wait rows = %d; want 1: %+v", len(waits), waits)
	}
}

func TestAdmissionJournalSeparatesExitHatchAndForecastReasons(t *testing.T) {
	fakeMachine(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	m.runnableKnown, m.runnable, m.avg1Known, m.avg1, m.runnableLimit = true, 1, true, 21, 22
	for _, tc := range []struct {
		name string
		b    busyness
	}{
		{"exit hatch", m.exitHatchBusy(1, 1)},
		{"exit hatch with changed values", m.exitHatchBusy(2, 2)},
		{"live reserve forecast", m.reserveForecastBusy(1, 1, 1)},
		{"forecast with changed values", m.reserveForecastBusy(2, 2, 2)},
	} {
		if tc.b.why == "" {
			t.Fatalf("%s unexpectedly fits", tc.name)
		}
		m.recordWait(context.Background(), tc.b, false)
	}
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	if len(lines) != 2 || !strings.Contains(lines[0].Why, "is at or above") || !strings.Contains(lines[1].Why, "plus") {
		t.Fatalf("wait rows = %+v; want one exit-hatch row and one live-reserve forecast row", lines)
	}
}

func TestExitHatchUnknownLoadAverageHasItsOwnReasonKey(t *testing.T) {
	fakeMachine(t)
	m := newMachine(testLoad, io.Discard, "candidate", "ordinary:exec:candidate")
	m.runnableKnown, m.runnable, m.avg1Known, m.runnableLimit = true, 1, false, 22
	b := m.exitHatchBusy(1, 0)
	if b.key != reasonLA1Unknown {
		t.Fatalf("unknown-load exit hatch key = %q; want %q", b.key, reasonLA1Unknown)
	}
}

func TestPressureReasonKeysSeparateDiskFreezeAndIOPressure(t *testing.T) {
	freeze := pressure.Verdict{Measure: pressure.IO, Load: pressure.Load{Disk: &pressure.DiskNow{Open: true, OpenMs: 1200}}}
	repeatedFreeze := pressure.Verdict{Measure: pressure.IO, Load: pressure.Load{Disk: &pressure.DiskNow{Open: true, OpenMs: 2400}}}
	psi := pressure.Verdict{Measure: pressure.IO, Load: pressure.Load{Disk: &pressure.DiskNow{Open: true, OpenCapped: true}}}
	freezeKey, repeatedKey, psiKey := pressureReasonKey(freeze), pressureReasonKey(repeatedFreeze), pressureReasonKey(psi)
	if freezeKey != repeatedKey || freezeKey == psiKey {
		t.Fatalf("IO reason keys freeze=%q repeated=%q PSI=%q; want changing freeze values grouped, PSI separate", freezeKey, repeatedKey, psiKey)
	}
}

func TestPressureReasonKeyTracksHalfMode(t *testing.T) {
	ordinary := pressure.Verdict{Measure: pressure.CPU, Limit: 22, Load: pressure.Load{Runnable: 1}}
	half := ordinary
	half.Load.HalfUntil = time.Now().Add(time.Minute)
	if pressureReasonKey(ordinary) == pressureReasonKey(half) {
		t.Fatalf("CPU reason key %q did not change in half mode", pressureReasonKey(half))
	}
}

func TestAdmissionRecordUsesIndependentAvailabilityForBlockedAndIO(t *testing.T) {
	for _, tc := range []struct {
		name    string
		skipped []error
		disk    *pressure.DiskNow
		blocked bool
		ioSome  bool
		ioFull  bool
	}{
		{name: "only stat skipped", skipped: []error{pressure.ErrNoRunnable}, ioSome: true, ioFull: true},
		{name: "only PSI skipped", skipped: []error{pressure.ErrNoIOPressure}, blocked: true},
		{name: "disk source without PSI", skipped: []error{pressure.ErrNoIOPressure}, disk: &pressure.DiskNow{}, blocked: true, ioFull: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &machine{haveView: true, lastView: pressure.Verdict{
				Load: pressure.Load{Blocked: 6, IOSome: 3.25, IOFull: 1.25, Disk: tc.disk}, Skipped: tc.skipped,
			}}
			rec := m.admissionRecord(false)
			if (rec.Blocked != nil) != tc.blocked {
				t.Errorf("blocked = %v, want present %t", rec.Blocked, tc.blocked)
			}
			if (rec.IOSome != nil) != tc.ioSome {
				t.Errorf("io_some = %v, want present %t", rec.IOSome, tc.ioSome)
			}
			if (rec.IOFull != nil) != tc.ioFull {
				t.Errorf("io_full = %v, want present %t", rec.IOFull, tc.ioFull)
			}
			if rec.Blocked != nil && *rec.Blocked != 6 {
				t.Errorf("blocked = %d, want 6", *rec.Blocked)
			}
			if rec.IOSome != nil && *rec.IOSome != 3.25 {
				t.Errorf("io_some = %g, want 3.25", *rec.IOSome)
			}
			if rec.IOFull != nil && *rec.IOFull != 1.25 {
				t.Errorf("io_full = %g, want 1.25", *rec.IOFull)
			}
			line, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []struct {
				name    string
				present bool
			}{{`"blocked"`, tc.blocked}, {`"io_some"`, tc.ioSome}, {`"io_full"`, tc.ioFull}} {
				if got := bytes.Contains(line, []byte(field.name)); got != field.present {
					t.Errorf("JSON field %s present = %t, want %t: %s", field.name, got, field.present, line)
				}
			}
		})
	}
}

// refusingMeter fails the test if the machine is measured at all.
type refusingMeter struct{ t *testing.T }

func (m refusingMeter) Check(context.Context, pressure.Limits, string, bool) (pressure.Verdict, error) {
	m.t.Error("measured after the queue refused")
	return pressure.Verdict{}, nil
}

// mb reads a dirty field, -1 when the line has none.
func mb(v *float64) float64 {
	if v == nil {
		return -1
	}
	return *v
}

func TestAdmissionJournalRefusedBeforeMeasure(t *testing.T) {
	fakeMachine(t)
	oldFactory := pressureMeterFactory
	pressureMeterFactory = func(string) machineMeter { return refusingMeter{t} }
	defer func() { pressureMeterFactory = oldFactory }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := WaitWithSettle(ctx, "synthetic", "projectA:exec:go", nil, testLoad, filepath.Join(t.TempDir(), "load.lock"), "", 0, 0, io.Discard, ""); err == nil {
		t.Fatal("a cancelled wait was admitted")
	}
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	last := lines[len(lines)-1]
	if last.Verdict != "refused" || last.DirtyMB != nil || last.DirtyLimitMB != nil {
		t.Fatalf("refusal before any measure = %+v", last)
	}
}

func TestAdmissionJournalRefusesAtDeadline(t *testing.T) {
	fakeMachine(t)
	// The context ends on the meter's third check rather than on a clock, so
	// a slow machine (race detector, a busy host) cannot end it while the
	// queue lock is still being taken, before any wait was journaled.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldFactory := pressureMeterFactory
	pressureMeterFactory = func(string) machineMeter {
		return &cancelingMeter{admissionMeter: admissionMeter{verdicts: []pressure.Verdict{{
			Measure: pressure.Writeback, Value: 200, Limit: 64,
			Load: pressure.Load{Runnable: 1, Threads: 22, DirtyMB: 200, DirtyLimitMB: 64},
		}}}, cancel: cancel, after: 3}
	}
	defer func() { pressureMeterFactory = oldFactory }()
	l := testLoad
	l.Poll = time.Millisecond
	_, _, err := WaitWithSettle(ctx, "synthetic", "projectA:exec:go", nil, l, filepath.Join(t.TempDir(), "load.lock"), "", 0, 0, io.Discard, "")
	if err == nil {
		t.Fatal("wait passed its context deadline")
	}
	lines := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	if len(lines) < 2 || lines[len(lines)-1].Verdict != "refused" || lines[len(lines)-1].Why == "" {
		t.Fatalf("deadline refusal missing: %+v", lines)
	}
}

func TestAdmissionRecordNamesFailingDiskSource(t *testing.T) {
	fault := fmt.Errorf("%w: connect: refused", pressure.ErrIOSourceFailed)
	for _, c := range []struct {
		fault error
		want  string
	}{
		{fault, `"disk_fault":"disk state source failed: connect: refused"`},
		{pressure.ErrNoIOSource, `"disk_fault":` + strconv.Quote(pressure.ErrNoIOSource.Error())},
	} {
		m := &machine{haveView: true, lastView: pressure.Verdict{Load: pressure.Load{DiskFault: c.fault}}}
		line, err := json.Marshal(m.admissionRecord(false))
		if err != nil || !bytes.Contains(line, []byte(c.want)) {
			t.Errorf("journal line %s (%v), want %s", line, err, c.want)
		}
	}
	ok := &machine{haveView: true, lastView: pressure.Verdict{Load: pressure.Load{Disk: &pressure.DiskNow{}}}}
	if line, _ := json.Marshal(ok.admissionRecord(false)); bytes.Contains(line, []byte("disk_fault")) {
		t.Errorf("journal line with a disk reading names a fault: %s", line)
	}
}

func TestAdmissionRecordOmitsUnavailableDirtyMeasures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limits  pressure.Limits
		skipped []error
		present bool
		dirty   bool
		limit   float64
	}{
		{name: "no meminfo", skipped: []error{pressure.ErrNoMemInfo}},
		{name: "no machine dirty limit", skipped: []error{pressure.ErrNoDirtyLimit}, dirty: true, limit: 64},
		{name: "custom limit without measured machine limit", limits: pressure.Limits{MaxDirtyMB: 32}, skipped: []error{pressure.ErrNoDirtyLimit}, dirty: true, limit: 64},
		{name: "custom limit but no measured value", limits: pressure.Limits{MaxDirtyMB: 32}, dirty: true},
		{name: "measured limit", present: true, dirty: true, limit: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &machine{limits: tc.limits, haveView: true, lastView: pressure.Verdict{
				Load: pressure.Load{DirtyMB: 99, DirtyLimitMB: tc.limit}, Skipped: tc.skipped,
			}}
			line, err := json.Marshal(m.admissionRecord(false))
			if err != nil {
				t.Fatal(err)
			}
			gotLimit := bytes.Contains(line, []byte(`"dirty_limit_mb"`))
			if gotLimit != tc.present {
				t.Fatalf("dirty_limit_mb present = %t, want %t: %s", gotLimit, tc.present, line)
			}
			gotDirty := bytes.Contains(line, []byte(`"dirty_mb"`))
			if gotDirty != tc.dirty {
				t.Fatalf("dirty_mb present = %t, want %t: %s", gotDirty, tc.dirty, line)
			}
			if tc.present && (m.admissionRecord(false).DirtyLimitMB == nil || *m.admissionRecord(false).DirtyLimitMB != tc.limit) {
				t.Fatalf("measured dirty limit = %v, want %g", m.admissionRecord(false).DirtyLimitMB, tc.limit)
			}
		})
	}
}

func readAdmissionLines(t *testing.T, path string) []admissionRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []admissionRecord
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var rec admissionRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("invalid admission record %q: %v", line, err)
		}
		lines = append(lines, rec)
	}
	return lines
}

// A graft slice that used no CPU yet still writes graft_cpu_s 0 next to its
// set: a line with a set never lacks the seconds.
func TestAdmissionRecordGraftCPUZero(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := t.TempDir()
	uid := strconv.Itoa(os.Getuid())
	dir := filepath.Join(root, "user.slice", "user-"+uid+".slice", "user@"+uid+".service", "agents.slice", "agents-graft.slice")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldSampler := admissionGraftCPU
	admissionGraftCPU = stats.NewGraftCPUSampler(root)
	t.Cleanup(func() { admissionGraftCPU = oldSampler })
	(&machine{}).recordAdmitted(Admission{}, false)
	raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"graft_cpu_s":0,`)) || !bytes.Contains(raw, []byte(`"graft_cpu_set":"`)) {
		t.Fatalf("journal = %s; want graft_cpu_s 0 with its set", raw)
	}
}

// cancelingMeter ends the wait's context on its after-th check.
type cancelingMeter struct {
	admissionMeter
	cancel context.CancelFunc
	after  int
}

func (m *cancelingMeter) Check(ctx context.Context, l pressure.Limits, kind string, priority bool) (pressure.Verdict, error) {
	if m.index+1 >= m.after {
		m.cancel()
	}
	return m.admissionMeter.Check(ctx, l, kind, priority)
}
