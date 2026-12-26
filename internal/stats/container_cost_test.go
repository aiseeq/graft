package stats

import (
	"testing"
	"time"
)

func TestContainerUsageAggregates(t *testing.T) {
	var first, second Usage
	if err := first.Watched(Sample{ContainerSeen: true, ContainerCPU: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if err := second.Watched(Sample{ContainerSeen: true, ContainerCPU: 3 * time.Second}); err != nil {
		t.Fatal(err)
	}
	use := SequentialUsage([]Usage{first, second})
	var rec Record
	use.Fill(&rec)
	if rec.ContainerCPUS == nil || *rec.ContainerCPUS != 5 || rec.ContainerUnknown {
		t.Fatalf("container usage: %+v", rec)
	}
}
