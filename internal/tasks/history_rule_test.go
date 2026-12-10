package tasks

import (
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestTaskHistoryThresholds(t *testing.T) {
	limit := 10 * time.Second
	low := make([]stats.HeavySample, 4)
	for i := range low {
		low[i] = stats.HeavySample{OwnS: 2, CPUS: 1}
	}
	if h := MeasureTaskHistory(low, limit); h.Own != 2 || h.CPU != 1 || h.Recent != 0 || h.Count != 4 || h.Light(limit) || h.Heavy(limit) {
		t.Fatalf("four-run history = %+v: under five runs it is neither light nor heavy", h)
	}
	rows := make([]stats.HeavySample, 100)
	for i := range rows {
		rows[i] = stats.HeavySample{OwnS: 2, CPUS: 1}
	}
	rows[97].OwnS, rows[98].OwnS, rows[99].OwnS = 11, 12, 13
	if h := MeasureTaskHistory(rows, limit); h.Own >= limit.Seconds() || h.Recent != 3 || !h.Heavy(limit) || h.Light(limit) {
		t.Fatalf("three recent over-limit runs = %+v: want heavy by 3 of 5, not light", h)
	}
	fiveLow := append(append([]stats.HeavySample(nil), low...), low[0])
	if !MeasureTaskHistory(fiveLow, limit).Light(limit) {
		t.Fatal("five local low runs are not light")
	}
	rows = rows[:97]
	for i := range rows {
		rows[i] = stats.HeavySample{OwnS: 2, CPUS: 11}
	}
	if h := MeasureTaskHistory(rows, limit); h.Own >= 8 || h.CPU <= 10 || !h.Heavy(limit) || h.Light(limit) {
		t.Fatalf("CPU-only history = %+v: want heavy by CPU, not light", h)
	}
}

// A marked task turns light only below 0.8 of the limit: inside the band
// between 8 and 10 s it stays as marked.
func TestTaskHistoryLightNeedsBelowEightTenthsOfTheLimit(t *testing.T) {
	limit := 10 * time.Second
	for _, tc := range []struct {
		own, cpu float64
		want     bool
	}{
		{7.9, 1, true},
		{8.5, 1, false},
		{9.9, 1, false},
		{2, 8.5, false},
		{2, 7.9, true},
	} {
		rows := make([]stats.HeavySample, 5)
		for i := range rows {
			rows[i] = stats.HeavySample{OwnS: tc.own, CPUS: tc.cpu}
		}
		if got := MeasureTaskHistory(rows, limit).Light(limit); got != tc.want {
			t.Errorf("own %gs, CPU %gs: light = %v, want %v", tc.own, tc.cpu, got, tc.want)
		}
	}
}

// Runs on the remote_heavy host count toward heavy by their time, and toward
// light not at all: their short own time and missing CPU would pull a task
// toward light.
func TestTaskHistoryHostRuns(t *testing.T) {
	limit := 10 * time.Second
	series := func(local stats.HeavySample, nLocal int, host stats.HeavySample, nHost int) []stats.HeavySample {
		var rows []stats.HeavySample
		for range nLocal {
			rows = append(rows, local)
		}
		host.Host = true
		for range nHost {
			rows = append(rows, host)
		}
		return rows
	}
	inBand := MeasureTaskHistory(series(stats.HeavySample{OwnS: 9, CPUS: 3}, 5, stats.HeavySample{OwnS: 2}, 50), limit)
	if inBand.LocalOwn != 9 || inBand.LocalCPU != 3 || inBand.LocalCount != 5 || inBand.Light(limit) {
		t.Fatalf("band history with host runs = %+v: host runs turned it light", inBand)
	}
	if MeasureTaskHistory(series(stats.HeavySample{OwnS: 2, CPUS: 1}, 4, stats.HeavySample{OwnS: 2}, 10), limit).Light(limit) {
		t.Fatal("four runs on this machine and host runs turned a marked task light")
	}
	slowHere := MeasureTaskHistory(series(stats.HeavySample{OwnS: 20, CPUS: 15}, 5, stats.HeavySample{OwnS: 2}, 50), limit)
	if slowHere.Own != 2 || slowHere.Recent != 0 || slowHere.Count != 55 || slowHere.LocalOwn != 20 || slowHere.Heavy(limit) {
		t.Fatalf("slow local runs among many quick host runs = %+v: want not heavy by all runs", slowHere)
	}
	slowHost := MeasureTaskHistory(series(stats.HeavySample{OwnS: 1, CPUS: 1}, 5, stats.HeavySample{OwnS: 12}, 3), limit)
	if slowHost.Recent != 3 || !slowHost.Heavy(limit) || slowHost.Light(limit) {
		t.Fatalf("three latest slow host runs = %+v: want heavy and not light", slowHost)
	}
}

// p90 is the nearest rank: the 9th of 10 values and the 18th of 20, not the
// 8th or the 16th.
func TestTaskHistoryP90IsTheNearestRank(t *testing.T) {
	for n, want := range map[int]float64{1: 1, 5: 5, 10: 9, 20: 18, 100: 90} {
		rows := make([]stats.HeavySample, n)
		for i := range rows {
			rows[n-1-i] = stats.HeavySample{OwnS: float64(i + 1)}
		}
		if got := MeasureTaskHistory(rows, time.Hour).Own; got != want {
			t.Errorf("p90 of 1..%d = %g, want %g", n, got, want)
		}
	}
}

// With 10 runs p90 and p80 fall on either side of the limit: two slow runs
// long ago make the task over the limit, by p90 alone.
func TestTaskHistoryP90SeparatesFromP80(t *testing.T) {
	limit := 10 * time.Second
	rows := []stats.HeavySample{{OwnS: 11, CPUS: 1}, {OwnS: 12, CPUS: 1}}
	for range 8 {
		rows = append(rows, stats.HeavySample{OwnS: 2, CPUS: 1})
	}
	if h := MeasureTaskHistory(rows, limit); h.Own != 11 || h.Recent != 0 || h.Count != 10 || !h.Heavy(limit) {
		t.Fatalf("history = %+v; want p90 own 11, recent 0, 10 runs, heavy", h)
	}
}

// Only the last five runs count toward 3 of 5: an outlier sixth from the end
// does not.
func TestTaskHistoryRecentIsTheLastFiveRuns(t *testing.T) {
	limit := 10 * time.Second
	rows := make([]stats.HeavySample, 30)
	for i := range rows {
		rows[i] = stats.HeavySample{OwnS: 2, CPUS: 1}
	}
	for _, back := range []int{6, 4, 2} {
		rows[len(rows)-back].OwnS = 12
	}
	if h := MeasureTaskHistory(rows, limit); h.Own != 2 || h.Recent != 2 || !h.Light(limit) {
		t.Fatalf("outliers 6th, 4th and 2nd from the end = %+v; want p90 own 2, recent 2, light", h)
	}
}
