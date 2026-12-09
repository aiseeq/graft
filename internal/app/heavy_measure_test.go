package app

import (
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestHeavyMeasureThresholds(t *testing.T) {
	limit := 10 * time.Second
	low := make([]stats.HeavySample, 4)
	for i := range low {
		low[i] = stats.HeavySample{OwnS: 2, CPUS: 1}
	}
	if own, cpu, recent, runs := heavyMeasure(low, limit); own != 2 || cpu != 1 || recent != 0 || runs != 4 {
		t.Fatalf("four-run measure = %g, %g, %d, %d runs", own, cpu, recent, runs)
	}
	rows := make([]stats.HeavySample, 100)
	for i := range rows {
		rows[i] = stats.HeavySample{OwnS: 2, CPUS: 1}
	}
	rows[97].OwnS, rows[98].OwnS, rows[99].OwnS = 11, 12, 13
	own, _, recent, _ := heavyMeasure(rows, limit)
	if own >= limit.Seconds() || recent != 3 {
		t.Fatalf("three recent over-limit runs measure = p90 %g, recent %d", own, recent)
	}
	if heavyMarkedUnder(rows, limit) {
		t.Fatal("marked task with three recent over-limit runs reported under threshold")
	}
	if heavyMarkedUnder(low, limit) {
		t.Fatal("four-run history reported under threshold")
	}
	fiveLow := append(append([]stats.HeavySample(nil), low...), low[0])
	if !heavyMarkedUnder(fiveLow, limit) {
		t.Fatal("five local low runs did not report under threshold")
	}
	rows = rows[:97]
	for i := range rows {
		rows[i] = stats.HeavySample{OwnS: 2, CPUS: 11}
	}
	own, cpu, _, _ := heavyMeasure(rows, limit)
	if own >= 8 || cpu <= 10 {
		t.Fatalf("CPU-only measure = p90 own %g, CPU %g", own, cpu)
	}
	if heavyMarkedUnder(rows, limit) {
		t.Fatal("CPU over threshold reported under threshold")
	}
}

// A marked task turns light only below 0.8 of the limit: inside the band
// between 8 and 10 s it stays as marked.
func TestHeavyMarkedUnderNeedsBelowEightTenthsOfTheLimit(t *testing.T) {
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
		if got := heavyMarkedUnder(rows, limit); got != tc.want {
			t.Errorf("own %gs, CPU %gs: marked under = %v, want %v", tc.own, tc.cpu, got, tc.want)
		}
	}
}

// Runs on the remote_heavy host take no part in the measure: their short own
// time and missing CPU would pull a task toward light.
func TestHeavyMeasureCountsOnlyRunsOnThisMachine(t *testing.T) {
	limit := 10 * time.Second
	var inBand []stats.HeavySample
	for range 5 {
		inBand = append(inBand, stats.HeavySample{OwnS: 9, CPUS: 3})
	}
	for range 50 {
		inBand = append(inBand, stats.HeavySample{OwnS: 2, Host: true})
	}
	own, cpu, recent, runs := heavyMeasure(inBand, limit)
	if own != 9 || cpu != 3 || recent != 0 || runs != 5 {
		t.Fatalf("measure with host runs = p90 own %g, CPU %g, recent %d, %d runs; want 9, 3, 0, 5", own, cpu, recent, runs)
	}
	if heavyMarkedUnder(inBand, limit) {
		t.Fatal("host runs turned a marked task in the band light")
	}
	var fewLocal []stats.HeavySample
	for range 4 {
		fewLocal = append(fewLocal, stats.HeavySample{OwnS: 2, CPUS: 1})
	}
	for range 10 {
		fewLocal = append(fewLocal, stats.HeavySample{OwnS: 2, Host: true})
	}
	if heavyMarkedUnder(fewLocal, limit) {
		t.Fatal("four runs on this machine and host runs turned a marked task light")
	}
	var slowHere []stats.HeavySample
	for range 5 {
		slowHere = append(slowHere, stats.HeavySample{OwnS: 20, CPUS: 15})
	}
	for range 50 {
		slowHere = append(slowHere, stats.HeavySample{OwnS: 2, Host: true})
	}
	if own, _, recent, runs := heavyMeasure(slowHere, limit); own != 20 || recent != 5 || runs != 5 {
		t.Fatalf("slow local runs among host runs = p90 own %g, recent %d, %d runs; want 20, 5, 5", own, recent, runs)
	}
}

// p90 is the nearest rank: the 9th of 10 values and the 18th of 20, not the
// 8th or the 16th.
func TestPercentile90IsTheNearestRank(t *testing.T) {
	for n, want := range map[int]float64{1: 1, 5: 5, 10: 9, 20: 18, 100: 90} {
		values := make([]float64, n)
		for i := range values {
			values[n-1-i] = float64(i + 1)
		}
		if got := percentile90(values); got != want {
			t.Errorf("p90 of 1..%d = %g, want %g", n, got, want)
		}
	}
}

// With 10 runs p90 and p80 fall on either side of the limit: two slow runs
// long ago make the task over the limit, by p90 alone.
func TestHeavyMeasureP90SeparatesFromP80(t *testing.T) {
	limit := 10 * time.Second
	rows := []stats.HeavySample{{OwnS: 11, CPUS: 1}, {OwnS: 12, CPUS: 1}}
	for range 8 {
		rows = append(rows, stats.HeavySample{OwnS: 2, CPUS: 1})
	}
	own, _, recent, runs := heavyMeasure(rows, limit)
	if own != 11 || recent != 0 || runs != 10 {
		t.Fatalf("measure = p90 own %g, recent %d, %d runs; want 11, 0, 10", own, recent, runs)
	}
}

// Only the last five runs count toward 3 of 5: an outlier sixth from the end
// does not.
func TestHeavyMeasureRecentIsTheLastFiveRuns(t *testing.T) {
	limit := 10 * time.Second
	rows := make([]stats.HeavySample, 30)
	for i := range rows {
		rows[i] = stats.HeavySample{OwnS: 2, CPUS: 1}
	}
	for _, back := range []int{6, 4, 2} {
		rows[len(rows)-back].OwnS = 12
	}
	if own, _, recent, _ := heavyMeasure(rows, limit); own != 2 || recent != 2 {
		t.Fatalf("outliers 6th, 4th and 2nd from the end = p90 own %g, recent %d; want 2, 2", own, recent)
	}
	if !heavyMarkedUnder(rows, limit) {
		t.Fatal("two recent outliers kept a marked task from turning light")
	}
}
