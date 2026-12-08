package loadgate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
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
				t.Fatalf("disabled flag did not preserve legacy wait/reset: %+v since=%v", b, m.exitHatchSince)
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
			got := m.la1Impact(4)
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
	m.runnable, m.runnableLimit, m.runnableKnown = 10, 12, true
	m.avg1, m.avg1Known = 0, true
	b := m.exitHatchBusy(2, 0)
	if b.key != reasonCandidateDoesNotFit {
		t.Fatalf("full-core runnable forecast changed: %+v", b)
	}
}

func TestAdmissionTrialFlagsOffUsesLegacyCandidateAndLA1(t *testing.T) {
	setTrialLoadHistory(t, "repo:legacy", 5, 0.5, 20)
	load := userconfig.MachineLoad{MeanCandidate: new(false), LA1Impact: new(false)}
	got, err := expectedReserveCoresForLoad("repo:legacy", 0, load)
	old, oldErr := stats.ExpectedCores("repo:legacy")
	if err != nil || oldErr != nil || got != old {
		t.Fatalf("candidate with flag off = %v, %v; legacy = %v, %v", got, err, old, oldErr)
	}
	m := newMachine(load, nil, "legacy", "repo:legacy")
	if got := m.la1Impact(2.5); got != 2.5 {
		t.Fatalf("LA1 with flag off = %v", got)
	}
}

func TestAdmissionTrialAdmissionJournalHasShadowFieldsAndFlags(t *testing.T) {
	setTrialLoadHistory(t, "repo:shadow", 30, 1, 20)
	legacyPath := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "load.cores.json")
	if err := os.WriteFile(legacyPath, []byte(`{"repo:shadow":[4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mean, noFirst, impact := true, false, true
	m := newMachine(userconfig.MachineLoad{MeanCandidate: &mean, NoFirstMeasure: &noFirst, LA1Impact: &impact}, nil, "shadow", "repo:shadow")
	m.candidate, m.candidateKnown = 2.5, true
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

func TestAdmissionTrialSeedLargeHistoryMeasurement(t *testing.T) {
	if os.Getenv("GRAFT_MEASURE_CLASS_HISTORY") != "1" {
		t.Skip("set GRAFT_MEASURE_CLASS_HISTORY=1 to run the synthetic 350 MiB seed measurement")
	}
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	path := filepath.Join(cache, "graft", "stats.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	const target = int64(350 << 20)
	row := []byte(`{"kind":"task","profile":"repo:synthetic","task":"x","wall_s":10,"user_s":1}` + "\n")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := bufio.NewWriterSize(f, 1<<20)
	var written int64
	for written < target {
		if _, err := writer.Write(row); err != nil {
			t.Fatal(err)
		}
		written += int64(len(row))
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	peak := before.HeapAlloc
	finished := make(chan struct{})
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-finished:
				return
			case <-ticker.C:
				var current runtime.MemStats
				runtime.ReadMemStats(&current)
				if current.HeapAlloc > peak {
					peak = current.HeapAlloc
				}
			}
		}
	}()
	started := time.Now()
	if _, err := expectedReserveCoresForLoad("repo:synthetic", 0, userconfig.DefaultLoad); err != nil {
		close(finished)
		<-monitorDone
		t.Fatal(err)
	}
	firstRead := time.Since(started)
	historyPath := filepath.Join(filepath.Dir(path), "load.cores.v2.json")
	deadline := time.Now().Add(5 * time.Minute)
	for {
		data, err := os.ReadFile(historyPath)
		var decoded map[string]any
		if err == nil && json.Unmarshal(data, &decoded) == nil {
			break
		}
		if time.Now().After(deadline) {
			close(finished)
			<-monitorDone
			t.Fatalf("class history seed did not finish within 5m: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(finished)
	<-monitorDone
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > peak {
		peak = after.HeapAlloc
	}
	t.Logf("synthetic stats bytes=%d first_admission_read=%s peak_heap_delta=%d bytes", written, firstRead, peak-before.HeapAlloc)
}

func TestAdmissionTrialShadowUsesDistinctOldAndNewCandidates(t *testing.T) {
	setTrialLoadHistory(t, "repo:delta", 30, .5, 20)
	path := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "load.cores.json")
	if err := os.WriteFile(path, []byte(`{"repo:delta":[4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newMachine(userconfig.MachineLoad{}, nil, "delta", "repo:delta")
	m.candidate, m.candidateKnown = .5, true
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

func TestAdmissionTrialCorruptHistoryFallsBackToLegacyCandidate(t *testing.T) {
	setTrialLoadHistory(t, "repo:corrupt", 2, .5, 1)
	path := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "load.cores.v2.json")
	if err := os.WriteFile(path, []byte(`{"truncated"`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{true, false} {
		flag := enabled
		got, err := expectedReserveCoresForLoad("repo:corrupt", 0, userconfig.MachineLoad{MeanCandidate: &flag})
		if err != nil || got != 4 {
			t.Fatalf("candidate with mean_candidate=%v on corrupt history = %v, %v; want legacy 4", enabled, got, err)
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
				t.Fatalf("reserve with corrupt history = %v; want legacy 4", admission.ReserveCores)
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
			rows := readAdmissionLines(t, filepath.Join(cache, "admissions.jsonl"))
			if len(rows) != 1 || rows[0].Verdict != "admitted" {
				t.Fatalf("admission did not use legacy candidate on bad history: %+v", rows)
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
	legacyHistory := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "load.cores.json")
	if err := os.WriteFile(legacyHistory, []byte(`{"repo:queue":[4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4,4]}`), 0o644); err != nil {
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
