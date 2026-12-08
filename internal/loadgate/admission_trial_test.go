package loadgate

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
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
	mean, noFirst, impact := true, false, true
	m := newMachine(userconfig.MachineLoad{MeanCandidate: &mean, NoFirstMeasure: &noFirst, LA1Impact: &impact}, nil, "shadow", "repo:shadow")
	m.candidate, m.candidateKnown = 2.5, true
	rec := m.admissionRecord(false)
	if rec.CandidateOld == nil || *rec.CandidateOld != 2.5 || rec.CandidateNew == nil || *rec.CandidateNew != 2.5 || rec.LA1TermOld == nil || *rec.LA1TermOld != 2.5 || rec.LA1TermNew == nil || *rec.LA1TermNew >= 2.5 {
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
	m := newMachine(userconfig.MachineLoad{}, nil, "delta", "repo:delta")
	rec := m.admissionRecord(false)
	if rec.CandidateOld == nil || rec.CandidateNew == nil || *rec.CandidateOld == *rec.CandidateNew {
		t.Fatalf("shadow candidate did not compare old and new estimators: %+v", rec)
	}
	if rec.LA1TermOld == nil || rec.LA1TermNew == nil || *rec.LA1TermNew >= *rec.LA1TermOld {
		t.Fatalf("shadow LA1 terms = %+v", rec)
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
}

func yamlUnmarshalTrial(data []byte, out any) error {
	return yaml.Unmarshal(data, out)
}
