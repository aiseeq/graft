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
	if own, cpu, recent := heavyMeasure(low, limit); own != 2 || cpu != 1 || recent != 0 {
		t.Fatalf("four-run measure = %g, %g, %d", own, cpu, recent)
	}
	rows := make([]stats.HeavySample, 100)
	for i := range rows {
		rows[i] = stats.HeavySample{OwnS: 2, CPUS: 1}
	}
	rows[97].OwnS, rows[98].OwnS, rows[99].OwnS = 11, 12, 13
	own, _, recent := heavyMeasure(rows, limit)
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
	own, cpu, _ := heavyMeasure(rows, limit)
	if own >= 8 || cpu <= 10 {
		t.Fatalf("CPU-only measure = p90 own %g, CPU %g", own, cpu)
	}
	if heavyMarkedUnder(rows, limit) {
		t.Fatal("CPU over threshold reported under threshold")
	}
}
