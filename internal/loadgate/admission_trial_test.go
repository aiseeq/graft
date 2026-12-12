package loadgate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/gofrs/flock"
	"go.yaml.in/yaml/v3"
)

func TestAdmissionTrialNoFirstMeasureSkipsWaitAndPreservesSeries(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "load.lock")
			admitted := time.Now().Format(time.RFC3339Nano)
			data, _ := json.Marshal(reserveData{Cores: 1, Admitted: admitted, Task: "repo:other"})
			release, err := lock.Reserve(filepath.Dir(path), admittedPattern(path), data)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			flag := enabled
			l := userconfig.MachineLoad{NoFirstMeasure: &flag, MeanCandidate: new(false), LA1Impact: new(false)}
			m := newMachine(l, os.Stderr, "trial", "repo:trial")
			now := time.Now()
			m.runnable, m.runnableLimit, m.runnableKnown = 1, 12, true
			m.avg1, m.avg1Known = 11, true
			m.candidate, m.candidateKnown = 1, true
			m.exitHatchSince, m.exitHatchLast = now.Add(-time.Minute), now
			b, err := m.reservesBusy(path)
			if err != nil {
				t.Fatal(err)
			}
			if enabled {
				if b.key == reasonFirstMeasure || m.exitHatchSince.IsZero() {
					t.Fatalf("first measure blocked/reset series: %+v since=%v", b, m.exitHatchSince)
				}
			} else if !strings.HasPrefix(b.key, reasonFirstMeasure) || !m.exitHatchSince.IsZero() {
				t.Fatalf("disabled flag did not keep the first-measure wait/reset: %+v since=%v", b, m.exitHatchSince)
			}
		})
	}
}

func TestAdmissionTrialLA1ImpactScalesByActiveDuration(t *testing.T) {
	for _, tc := range []struct {
		profile  string
		duration float64
		want     float64
	}{{"repo:short", 3, 4 * (1 - math.Exp(-3.0/60))}, {"repo:long", 600, 4}} {
		t.Run(tc.profile, func(t *testing.T) {
			setTrialLoadHistory(t, tc.profile, tc.duration, 1, 20)
			flag := true
			m := newMachine(userconfig.MachineLoad{LA1Impact: &flag}, nil, "duration", tc.profile)
			if _, err := m.setTrialCandidate(tc.profile, 0, m.l); err != nil {
				t.Fatal(err)
			}
			m.runnableLimit, m.avg1 = 12, 0
			got := m.la1Impact(4, 0)
			if math.Abs(got-tc.want) > .01 {
				t.Fatalf("LA1 impact = %v; want about %v", got, tc.want)
			}
		})
	}
}

func TestAdmissionTrialRunnableStillUsesFullCandidate(t *testing.T) {
	setTrialLoadHistory(t, "repo:runnable", 1, 1, 20)
	flag := true
	m := newMachine(userconfig.MachineLoad{LA1Impact: &flag}, nil, "runnable", "repo:runnable")
	if _, err := m.setTrialCandidate(m.kind, 0, m.l); err != nil {
		t.Fatal(err)
	}
	m.runnable, m.runnableLimit, m.runnableKnown = 10, 12, true
	m.avg1, m.avg1Known = 0, true
	b := m.exitHatchBusy(2, 0)
	if b.key != reasonCandidateDoesNotFit {
		t.Fatalf("full-core runnable forecast changed: %+v", b)
	}
}

func TestAdmissionTrialFlagsOffUsesPreviousP90CandidateAndLA1(t *testing.T) {
	setTrialLoadHistory(t, "repo:p90", 5, 0.5, 20)
	load := userconfig.MachineLoad{MeanCandidate: new(false), LA1Impact: new(false)}
	got, err := expectedReserveCoresForLoad("repo:p90", 0, load)
	old, oldErr := stats.ExpectedCores("repo:p90")
	if err != nil || oldErr != nil || got != old {
		t.Fatalf("candidate with flag off = %v, %v; previous P90 = %v, %v", got, err, old, oldErr)
	}
	m := newMachine(load, nil, "p90", "repo:p90")
	if _, err := m.setTrialCandidate("repo:p90", 0, load); err != nil {
		t.Fatal(err)
	}
	m.runnableLimit, m.avg1 = 12, 0
	if got := m.la1Impact(2.5, 0); got != 2.5 {
		t.Fatalf("LA1 with flag off = %v", got)
	}
}

func TestAdmissionTrialAdmissionJournalHasShadowFieldsAndFlags(t *testing.T) {
	setTrialLoadHistory(t, "repo:shadow", 30, 1, 20)
	p90Path := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "load.cores.json")
	if err := os.WriteFile(p90Path, []byte(`{"repo:shadow":[4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mean, noFirst, impact := true, false, true
	m := newMachine(userconfig.MachineLoad{MeanCandidate: &mean, NoFirstMeasure: &noFirst, LA1Impact: &impact}, nil, "shadow", "repo:shadow")
	if _, err := m.setTrialCandidate(m.kind, 0, m.l); err != nil {
		t.Fatal(err)
	}
	rec := m.admissionRecord(false)
	if rec.CandidateOld == nil || *rec.CandidateOld != 4 || rec.CandidateNew == nil || *rec.CandidateNew != 1 || rec.LA1TermOld == nil || *rec.LA1TermOld != 4 || rec.LA1TermNew == nil || *rec.LA1TermNew >= 1 {
		t.Fatalf("shadow estimates = %+v", rec)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"candidate_old", "candidate_new", "la1_term_old", "la1_term_new", "trial_mean_candidate", "trial_no_first_measure", "trial_la1_impact"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("journal lacks %s: %s", key, data)
		}
	}
	if fields["trial_mean_candidate"] != true || fields["trial_no_first_measure"] != false || fields["trial_la1_impact"] != true {
		t.Fatalf("journal flags = %v", fields)
	}
}

func TestAdmissionTrialDefaultFlagsAreEnabledAndCanBeDisabled(t *testing.T) {
	defaultLoad := userconfig.DefaultLoad
	if !defaultLoad.MeanCandidateOn() || !defaultLoad.NoFirstMeasureOn() || !defaultLoad.LA1ImpactOn() {
		t.Fatal("trial defaults are not enabled")
	}
	text := "load:\n  mean_candidate: false\n  no_first_measure: false\n  la1_impact: false\n"
	var cfg userconfig.Config
	if err := yamlUnmarshalTrial([]byte(text), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Load.MeanCandidateOn() || cfg.Load.NoFirstMeasureOn() || cfg.Load.LA1ImpactOn() {
		t.Fatalf("false config flags decoded as enabled: %+v", cfg.Load)
	}
}

func TestAdmissionTrialShadowUsesDistinctOldAndNewCandidates(t *testing.T) {
	setTrialLoadHistory(t, "repo:delta", 30, .5, 20)
	path := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "load.cores.json")
	if err := os.WriteFile(path, []byte(`{"repo:delta":[4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newMachine(userconfig.MachineLoad{}, nil, "delta", "repo:delta")
	if _, err := m.setTrialCandidate(m.kind, 0, m.l); err != nil {
		t.Fatal(err)
	}
	rec := m.admissionRecord(false)
	if rec.CandidateOld == nil || rec.CandidateNew == nil || *rec.CandidateOld == *rec.CandidateNew {
		t.Fatalf("shadow candidate did not compare old and new estimators: %+v", rec)
	}
	if *rec.CandidateOld != 4 || *rec.CandidateNew != .5 {
		t.Fatalf("shadow candidates = %v and %v; want 4 and .5", *rec.CandidateOld, *rec.CandidateNew)
	}
	if rec.LA1TermOld == nil || rec.LA1TermNew == nil || *rec.LA1TermNew >= *rec.LA1TermOld {
		t.Fatalf("shadow LA1 terms = %+v", rec)
	}
}

func TestAdmissionTrialExplicitCoresAreShadowCandidates(t *testing.T) {
	setTrialLoadHistory(t, "repo:explicit", 30, .5, 20)
	path := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "load.cores.json")
	if err := os.WriteFile(path, []byte(`{"repo:explicit":[4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newMachine(userconfig.MachineLoad{}, nil, "explicit", "repo:explicit")
	if got, err := m.setTrialCandidate(m.kind, 2, m.l); err != nil || got != 2 {
		t.Fatalf("explicit candidate = %v, %v; want 2", got, err)
	}
	rec := m.admissionRecord(false)
	if rec.CandidateOld == nil || rec.CandidateNew == nil || *rec.CandidateOld != 2 || *rec.CandidateNew != 2 {
		t.Fatalf("explicit core shadow candidates = %+v; want both 2", rec)
	}
}

// TestAdmissionJournalUsesCandidatesFromDecisionSnapshot changes both
// histories right after the candidates are read: the decision's LA1 term and
// the journal line must keep the values read, not the changed histories.
func TestAdmissionJournalUsesCandidatesFromDecisionSnapshot(t *testing.T) {
	setTrialLoadHistory(t, "repo:snapshot", 30, 2, 20)
	graftDir := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft")
	if err := os.WriteFile(filepath.Join(graftDir, "load.cores.json"), []byte(`{"repo:snapshot":[3,3,3,3,3,3,3,3,3,3,3,3,3,3,3,3,3,3,3,3]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	flag := true
	l := userconfig.MachineLoad{MeanCandidate: &flag, LA1Impact: &flag}
	m := newMachine(l, nil, "snapshot", "repo:snapshot")
	t.Setenv(stats.EnvRun, "run-snapshot")
	mutated := false
	oldHook := afterCandidateSnapshot
	afterCandidateSnapshot = func() {
		if mutated {
			return
		}
		mutated = true
		samples := strings.Repeat(`{"cores":0.5,"active_s":600},`, 19) + `{"cores":0.5,"active_s":600}`
		changed := map[string]string{
			"load.cores.v2.json": `{"repo:snapshot":{"samples":[` + samples + `]}}`,
			"load.cores.json":    `{"repo:snapshot":[1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1]}`,
		}
		for name, data := range changed {
			if writeErr := os.WriteFile(filepath.Join(graftDir, name), []byte(data), 0o644); writeErr != nil {
				t.Errorf("change %s after the candidate snapshot: %v", name, writeErr)
			}
		}
	}
	t.Cleanup(func() { afterCandidateSnapshot = oldHook })
	candidate, err := m.setTrialCandidate("repo:snapshot", 0, l)
	if err != nil || candidate != 2 {
		t.Fatalf("decision candidate = %v, %v; want 2", candidate, err)
	}
	if !mutated {
		t.Fatal("history change hook did not run")
	}
	wantTerm := 2 * (1 - math.Exp(-30.0/60))
	m.runnableLimit, m.avg1 = 12, 0
	if got := m.la1Impact(candidate, 0); math.Abs(got-wantTerm) > 1e-9 {
		t.Fatalf("decision LA1 term = %v; want %v from active duration 30", got, wantTerm)
	}
	m.runnableLimit = 12
	m.recordAdmitted(Admission{}, false)
	lines := readAdmissionLines(t, filepath.Join(graftDir, "admissions.jsonl"))
	if len(lines) != 1 || field(lines[0].CandidateOld) != 3 || field(lines[0].CandidateNew) != 2 {
		t.Fatalf("journal candidates = %+v; want snapshot values 3, 2", lines)
	}
	if got := field(lines[0].LA1TermOld); got != 3 {
		t.Fatalf("journal previous LA1 term = %v; want 3", got)
	}
	if got := field(lines[0].LA1TermNew); math.Abs(got-wantTerm) > 1e-9 {
		t.Fatalf("journal LA1 term = %v; want %v from active duration 30", got, wantTerm)
	}
}

func TestAdmissionTrialPreviousP90CandidateDoesNotWaitForStatsLock(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	statsLock := flock.New(filepath.Join(cache, "graft", "stats.jsonl.lock"))
	if err := os.MkdirAll(filepath.Dir(statsLock.Path()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := statsLock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer statsLock.Unlock()
	loadLock := flock.New(filepath.Join(cache, "graft", "load.lock"))
	if err := loadLock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer loadLock.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := readTrialCandidates("repo:locked", 0)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("previous P90 candidate waited for stats lock while load lock was held")
	}
}

func TestAdmissionTrialCorruptHistoryFallsBackToPreviousP90Candidate(t *testing.T) {
	setTrialLoadHistory(t, "repo:corrupt", 2, .5, 1)
	path := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "load.cores.v2.json")
	if err := os.WriteFile(path, []byte(`{"truncated"`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{true, false} {
		flag := enabled
		got, err := expectedReserveCoresForLoad("repo:corrupt", 0, userconfig.MachineLoad{MeanCandidate: &flag})
		if err != nil || got != 4 {
			t.Fatalf("candidate with mean_candidate=%v on corrupt history = %v, %v; want previous P90 4", enabled, got, err)
		}
	}
}

func TestAdmissionTrialCorruptHistoryDoesNotBlockRealAdmission(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			fakeMachine(t)
			setTrialLoadHistory(t, "repo:corrupt", 2, .5, 1)
			cache := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft")
			if err := os.WriteFile(filepath.Join(cache, "load.cores.json"), []byte(`{"repo:corrupt":[4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4]}`), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cache, "load.cores.v2.json"), []byte(`{"truncated"`), 0o644); err != nil {
				t.Fatal(err)
			}
			flag := enabled
			load := userconfig.DefaultLoad
			load.MeanCandidate = &flag
			load.Settle, load.Poll = 0, 5*time.Millisecond
			admission, release, err := Wait(context.Background(), "corrupt", "repo:corrupt", nil, load, filepath.Join(t.TempDir(), "load.lock"), io.Discard, "")
			if err != nil {
				t.Fatalf("admission with corrupt history: %v", err)
			}
			if admission.ReserveCores != 4 {
				t.Fatalf("reserve with corrupt history = %v; want previous P90 4", admission.ReserveCores)
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
			rows := readAdmissionLines(t, filepath.Join(cache, "admissions.jsonl"))
			if len(rows) != 1 || rows[0].Verdict != "admitted" {
				t.Fatalf("admission did not use previous P90 candidate on bad history: %+v", rows)
			}
		})
	}
}

func TestAdmissionTrialDisabledJournalOmitsClassAndKeepsProfileKind(t *testing.T) {
	fakeMachine(t)
	cache := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "load.cores.v2.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	load := testLoad
	load.Settle, load.Poll = 0, 5*time.Millisecond
	_, release, err := Wait(context.Background(), "disabled", "repo:disabled|split", nil, load, filepath.Join(t.TempDir(), "load.lock"), io.Discard, "")
	if err != nil {
		t.Fatalf("admission: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	rows := readAdmissionLines(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl"))
	if len(rows) != 1 || rows[0].Kind != "repo:disabled" || rows[0].Class != "" {
		t.Fatalf("disabled admission record changed kind or added class: %+v", rows)
	}
}

func TestAdmissionTrialDefaultQueueAdmissionsRecordClass(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1)
	setTrialLoadHistory(t, "repo:queue", 30, .5, 20)
	p90History := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "load.cores.json")
	if err := os.WriteFile(p90History, []byte(`{"repo:queue":[4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	load := userconfig.DefaultLoad
	load.Settle, load.Poll = 0, 5*time.Millisecond
	path := filepath.Join(t.TempDir(), "load.lock")
	var releases []func() error
	for i := range 2 {
		_, release, err := Wait(context.Background(), "queue", "repo:queue", nil, load, path, io.Discard, "")
		if err != nil {
			t.Fatalf("admission %d: %v", i+1, err)
		}
		releases = append(releases, release)
	}
	for _, release := range releases {
		if err := release(); err != nil {
			t.Fatal(err)
		}
	}
	setRunnable(22)
	third := make(chan error, 1)
	go func() {
		_, release, err := Wait(context.Background(), "queue-head", "repo:queue", nil, load, path, io.Discard, "")
		if err == nil {
			err = release()
		}
		third <- err
	}()
	journal := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl")
	deadline := time.Now().Add(3 * time.Second)
	for {
		rows := readAdmissionLines(t, journal)
		waitingOnRunnable := false
		for _, row := range rows {
			if row.Verdict == "wait" && strings.Contains(row.Why, "runnable") {
				waitingOnRunnable = true
				break
			}
		}
		if waitingOnRunnable {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue head did not wait on runnable: %+v", rows)
		}
		time.Sleep(5 * time.Millisecond)
	}
	setRunnable(1)
	select {
	case err := <-third:
		if err != nil {
			t.Fatalf("third queue admission: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queue head did not proceed after runnable load cleared")
	}
	data, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte{'\n'}) {
		var row map[string]any
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if len(rows) < 4 {
		t.Fatalf("admission rows = %d; want two grants and a wait/grant", len(rows))
	}
	grants := 0
	for _, row := range rows {
		if row["verdict"] != "admitted" {
			continue
		}
		grants++
		if row["kind"] != "repo:queue" || row["class"] != "repo:queue" || row["trial_mean_candidate"] != true || row["trial_no_first_measure"] != true || row["trial_la1_impact"] != true || row["candidate_old"] != float64(4) || row["candidate_new"] != float64(.5) {
			t.Fatalf("default admission record fields = %#v", row)
		}
	}
	if grants != 3 {
		t.Fatalf("admitted rows = %d; want three", grants)
	}
}

func setTrialLoadHistory(t *testing.T, profile string, activeS, cores float64, count int) {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	path := filepath.Join(cache, "graft", "stats.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range count {
		rec := stats.Record{Kind: stats.KindTask, Run: "synthetic", Profile: profile, Task: strings.Repeat("x", i+1), WallS: activeS, UserS: cores * activeS}
		line, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	samples := make([]map[string]float64, count)
	for i := range samples {
		samples[i] = map[string]float64{"cores": cores, "active_s": activeS}
	}
	classData, err := json.Marshal(map[string]any{profile: map[string]any{"samples": samples}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "load.cores.v2.json"), classData, 0o644); err != nil {
		t.Fatal(err)
	}
}

func yamlUnmarshalTrial(data []byte, out any) error {
	return yaml.Unmarshal(data, out)
}

func TestAdmissionTrialLA1ImpactOnlyBelowCalmLoad(t *testing.T) {
	setTrialLoadHistory(t, "repo:calm", 3, 1, 20)
	flag := true
	m := newMachine(userconfig.MachineLoad{LA1Impact: &flag}, nil, "calm", "repo:calm")
	if _, err := m.setTrialCandidate(m.kind, 0, m.l); err != nil {
		t.Fatal(err)
	}
	m.runnableLimit = 12
	scaled := 4 * (1 - math.Exp(-3.0/60))
	for _, tc := range []struct {
		avg1, unseen, want float64
	}{
		{avg1: 6, unseen: 3.9, want: scaled},
		{avg1: 6, unseen: 4, want: 4},
		{avg1: 10, unseen: 0, want: 4},
		{avg1: 9.9, unseen: 0, want: scaled},
	} {
		m.avg1 = tc.avg1
		if got := m.la1Impact(4, tc.unseen); math.Abs(got-tc.want) > .01 {
			t.Errorf("LA1 term at load %v plus unseen %v = %v; want %v (scaled below %v of the limit 12)", tc.avg1, tc.unseen, got, tc.want, la1ImpactCalm)
		}
	}
}

// A load and unseen cores at the calm bound take the full term on both
// decision paths, so the unseen cores passed to la1Impact are the decision's.
func TestAdmissionTrialLA1ImpactCalmUsesTheDecisionUnseen(t *testing.T) {
	setTrialLoadHistory(t, "repo:calm-paths", 3, 1, 20)
	flag := true
	m := newMachine(userconfig.MachineLoad{LA1Impact: &flag}, nil, "calm-paths", "repo:calm-paths")
	if _, err := m.setTrialCandidate(m.kind, 0, m.l); err != nil {
		t.Fatal(err)
	}
	m.runnable, m.runnableLimit, m.runnableKnown = 0, 12, true
	m.avg1, m.avg1Known = 6, true
	if b := m.reserveForecastBusy(0, 4.1, 2); b.key != reasonLA1Forecast {
		t.Fatalf("reserve forecast at load 6 plus unseen 4.1 = %+v; want the full term to reach the limit", b)
	}
	if b := m.exitHatchBusy(2, 4.1); b.key != reasonCandidateDoesNotFit {
		t.Fatalf("exit hatch at load 6 plus unseen 4.1 = %+v; want the full term not to fit", b)
	}
}

// The journal names the LA1 rule in every record and the term a decision
// path computed, which is the candidate that path took, not a shadow.
func TestAdmissionTrialJournalRecordsRuleAndDecisionTerm(t *testing.T) {
	setTrialLoadHistory(t, "repo:calm-journal", 3, 1, 20)
	on, off := true, false
	m := newMachine(userconfig.MachineLoad{LA1Impact: &on, MeanCandidate: &off}, nil, "calm-journal", "repo:calm-journal")
	if _, err := m.setTrialCandidate(m.kind, 0, m.l); err != nil {
		t.Fatal(err)
	}
	m.runnable, m.runnableLimit, m.runnableKnown = 0, 12, true
	m.avg1, m.avg1Known = 9.8, true
	if b := m.reserveForecastBusy(1, 0.3, 4); b.key != reasonLA1Forecast {
		t.Fatalf("forecast at load 9.8 plus unseen 0.3 = %+v; want the full term to reach the limit", b)
	}
	rec := m.admissionRecord(false)
	if rec.LA1Rule != la1RuleCalm || rec.LA1ImpactCalmBelow == nil || *rec.LA1ImpactCalmBelow != 10 {
		t.Fatalf("rule %q, calm bound %v; want %q below 10 at the limit 12", rec.LA1Rule, rec.LA1ImpactCalmBelow, la1RuleCalm)
	}
	if rec.LA1TermUsed == nil || *rec.LA1TermUsed != 4 {
		t.Fatalf("used term = %v; want the full term 4 of the candidate the path took", rec.LA1TermUsed)
	}
	m.avg1 = 6
	m.decision = admissionDecision{}
	if b := m.reserveForecastBusy(0, 0, 4); b.key != "" {
		t.Fatalf("forecast at load 6 = %+v; want room", b)
	}
	if rec = m.admissionRecord(false); rec.LA1TermUsed == nil || *rec.LA1TermUsed >= 4 {
		t.Fatalf("used term below the bound = %v; want the scaled term below 4", rec.LA1TermUsed)
	}
	m.decision, m.avg1 = admissionDecision{}, 9.8
	if b := m.exitHatchBusy(4, 0.3); b.key != reasonCandidateDoesNotFit {
		t.Fatalf("exit hatch at load 9.8 plus unseen 0.3 = %+v; want the full term not to fit", b)
	}
	if rec = m.admissionRecord(false); rec.LA1TermUsed == nil || *rec.LA1TermUsed != 4 {
		t.Fatalf("exit hatch used term = %v; want the full term 4", rec.LA1TermUsed)
	}
	m.decision, m.avg1Known = admissionDecision{}, false
	if b := m.reserveForecastBusy(0, 0, 4); b.key != reasonLA1Unknown {
		t.Fatalf("forecast with an unknown load = %+v", b)
	}
	if rec = m.admissionRecord(false); rec.LA1TermUsed != nil {
		t.Fatalf("a decision that ended before the LA1 term records %v", *rec.LA1TermUsed)
	}
	m.l.LA1Impact = &off
	if rec = m.admissionRecord(false); rec.LA1Rule != la1RuleCalm {
		t.Fatalf("rule with the flag off = %q; want %q in every record", rec.LA1Rule, la1RuleCalm)
	}
}

// A poll that ends before its own LA1 term, early in the rush read or on
// the limits, records no term of an earlier poll.
func TestAdmissionTrialEarlyEndRecordsNoEarlierTerm(t *testing.T) {
	old := readRush
	readRush = func(string, time.Time) (pressure.RushDecision, pressure.Rush, error) {
		return pressure.RushEligible, pressure.Rush{}, nil
	}
	t.Cleanup(func() { readRush = old })
	off := false
	m := newMachine(userconfig.MachineLoad{LA1Impact: &off}, io.Discard, "early-end", "repo:early-end")
	m.runnable, m.runnableLimit, m.avg1, m.avg1Known = 0, 12, 9.8, true
	if b := m.reserveForecastBusy(1, 0.3, 4); b.key != reasonLA1Forecast {
		t.Fatalf("first poll = %+v", b)
	}
	m.rush = &rushWatch{dir: t.TempDir(), log: io.Discard}
	if _, err := m.measureOrReserve(context.Background(), false, filepath.Join(t.TempDir(), "[", "load.lock")); err == nil {
		t.Fatal("want the rush read to fail")
	}
	if rec := m.admissionRecord(true); rec.LA1TermUsed != nil {
		t.Fatalf("a poll that failed in the rush read records the earlier term %v", *rec.LA1TermUsed)
	}
	term := 4.0
	m.decision.LA1Term, m.limitsErr = &term, errors.New("limits unreadable")
	if _, err := m.busy(context.Background(), false); err == nil {
		t.Fatal("want the limits error")
	}
	if rec := m.admissionRecord(true); rec.LA1TermUsed != nil {
		t.Fatalf("a poll that failed on the limits records the earlier term %v", *rec.LA1TermUsed)
	}
}
