package tasks

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
)

// --heavy agrees to a heavy run, it does not name the machine: the task goes
// where one marked heavy goes, and GRAFT_HEAVY=local keeps it here.
func TestHeavyFlagGoesToTheHost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
		local  bool
		want   string
	}{{"unmarked", false, false, "REMOTE"}, {"marked", true, false, "REMOTE"}, {"asked-local", false, true, "ADMIT"}} {
		t.Run(tc.name, func(t *testing.T) {
			setReview2PlacementEnv(t)
			if tc.local {
				t.Setenv(HeavyEnv, "local")
			}
			var output bytes.Buffer
			cfg := &config.Config{
				RemoteHeavy: &config.RemoteHeavy{Host: "probe", Up: []string{"true"}, Run: []string{"sh", "-c", `echo REMOTE; exec "$@"`, "sh"}, Threads: 1, When: "always"},
				Tasks:       map[string]*config.Task{"check": {Heavy: tc.marked, Run: []config.Step{{Argv: []string{"echo", "CHECKED"}}}}},
			}
			r := NewRunner(t.TempDir(), cfg, &output, &output)
			defer r.Close()
			r.ForceHeavyTask = "check"
			r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
				output.WriteString("ADMIT\n")
				return loadgate.Admission{}, func() error { return nil }, nil
			}
			if err := r.Run(context.Background(), "check", nil); err != nil {
				t.Fatalf("%v\n%s", err, output.String())
			}
			for _, place := range []string{"REMOTE", "ADMIT"} {
				if got := strings.Contains(output.String(), place+"\n"); got != (place == tc.want) {
					t.Errorf("%s = %t, want only %s:\n%s", place, got, tc.want, output.String())
				}
			}
		})
	}
}
