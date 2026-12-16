package tasks

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// Stage the coordinator's exact payload, then run the outer heavy exec
// against the synthetic load queue, as worker pc does before bwrap.
func TestWorkerPlacementPrivate(t *testing.T) {
	p := newPCFirst(t)
	m := newHeavyMachine(t, lateStart)
	// Use the machine's quiet pressure samples without a systemd scope.
	if err := os.Remove(filepath.Join(m.procRoot, "self", "cgroup")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("J", t.TempDir())
	t.Setenv(placementEnv, "")
	coordinator := p.runner(&config.Config{}, io.Discard, io.Discard)
	coordinator.remoteHeavy = &config.RemoteHeavy{Run: []string{"worker", "pc", "--"}}
	f := &frame{remote: true}
	coordinator.frames = []*frame{f}
	check := `test -f go.mod && test -z "${GRAFT_PLACEMENT+x}" && sh -c 'test -z "${GRAFT_PLACEMENT+x}"'`
	cmd := coordinator.remoteCmd(t.Context(), exec.Command("sh", "-c", check), nil, nil, "")
	payload := cmd.Args[len(coordinator.remoteHeavy.Run):]
	writeTestFile(t, filepath.Join(os.Getenv("J"), "cmd"), strings.Join(payload, "\x00")+"\x00")

	t.Setenv(HeavyEnv, "local")
	t.Setenv(HeavyOriginEnv, "exec")
	var log bytes.Buffer
	pc := p.runner(&config.Config{}, io.Discard, &log)
	pc.admitTask = nil
	pc.Load = m.runner(&log).Load
	argv := []string{"bash", "-c", `mapfile -d '' -t cmd <"$J/cmd"; exec "${cmd[@]}"`}
	if err := pc.Exec(t.Context(), p.root, argv, true, false); err != nil {
		t.Fatalf("worker payload: %v, %s", err, log.String())
	}
	data := readTestFile(t, filepath.Join(m.cache, "graft", "admissions.jsonl"))
	var a struct {
		stats.Placement
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal([]byte(data), &a); err != nil || a.Verdict != "admitted" || a.StepID == "" || a.Placement != f.placement.last {
		t.Fatalf("PC admission %+v, expected %+v, error %v", a, f.placement.last, err)
	}
}
