package tasks

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestContainerCPURecordedStep(t *testing.T) {
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	name := fmt.Sprintf("graftprobe-record-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	var out bytes.Buffer
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, &out, io.Discard)
	f := &frame{task: "test", argv: []string{"probe"}, admitted: true}
	r.frames = []*frame{f}
	r.forecastCost(f)
	script := `sleep 1; docker run --rm --name "$1" --network none postgres:18-alpine sh -c 'timeout 2.8 sh -c "while :; do :; done"; cat /sys/fs/cgroup/cpu.stat; sleep 1'`
	cmd := exec.Command("sh", "-c", script, "sh", name)
	cmd.Stdout, cmd.Stderr = &out, io.Discard
	use, err := r.measureCommand(t.Context(), cmd, "container", false, false, nil, nil, nil, true, nil)
	if err != nil {
		t.Fatalf("step: %v: %s", err, out.String())
	}
	// The counters stand among other output, which the reader of cpu.stat refuses.
	var measured float64
	for line := range strings.SplitSeq(out.String(), "\n") {
		if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
			n, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
			measured = n / 1e6
		}
	}
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	records, _, err := stats.Load(path, time.Time{})
	if err != nil || len(records) != 1 {
		t.Fatalf("records %+v %v", records, err)
	}
	t.Logf("inside CPU %g s, observed %v", measured, use.ContainerCPU)
	if measured < 2 || records[0].ContainerCPUS == nil || *records[0].ContainerCPUS < measured*.8 {
		t.Fatalf("measured %g, record %+v, output %s", measured, records[0], out.String())
	}
	var rec stats.Record
	if err := r.recordCost(f, &rec, use); err != nil {
		t.Fatal(err)
	}
	forecast := r.forecastCost(f)
	if forecast.CoreS < measured*.8 || forecast.By != "step" {
		t.Fatalf("forecast %+v, measured %g", forecast, measured)
	}
}
