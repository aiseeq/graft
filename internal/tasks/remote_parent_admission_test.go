package tasks

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

func TestRemoteHeavyParentAdmitsBeforeDependenciesWhenRunningHere(t *testing.T) {
	for _, mode := range []string{"nohost-light", "nohost-heavy", "down-light", "down-heavy"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
			t.Setenv(loadgate.ProcEnv, t.TempDir())
			t.Setenv(LightParentEnv, "")
			t.Setenv(HeavyEnv, "")
			t.Setenv(HeavyByEnv, "")
			t.Setenv(HeavyOriginEnv, "")
			oldConfigure, oldHalf := configureHeavy, halfMode
			configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
				return iosched.Placement{}, nil
			}
			halfMode = func() (int64, int, time.Time, error) { return 0, 0, time.Time{}, nil }
			t.Cleanup(func() { configureHeavy, halfMode = oldConfigure, oldHalf })

			heavyDep := strings.HasSuffix(mode, "heavy")
			remote := true
			cfg := &config.Config{Tasks: map[string]*config.Task{
				"dep":    {Heavy: heavyDep, Run: []config.Step{{Shell: "echo DEP", Source: "echo DEP"}}},
				"parent": {Heavy: true, Remote: &remote, Deps: []string{"dep"}, Run: []config.Step{{Shell: "echo PARENT", Source: "echo PARENT"}}},
			}}
			if strings.HasPrefix(mode, "down") {
				cfg.RemoteHeavy = &config.RemoteHeavy{Host: "offline", Up: []string{"/bin/false"}, Run: []string{"/bin/false"}, Threads: 1, When: "always"}
			}
			var out testutil.SyncBuffer // the admission runs beside the deps
			r := NewRunner(t.TempDir(), cfg, &out, &out)
			t.Cleanup(func() { _ = r.Close() })
			var events []string
			r.admitTask = func(_ context.Context, name string) (loadgate.Admission, func() error, error) {
				events = append(events, "ADMIT "+name)
				fmt.Fprintf(&out, "ADMIT %s\n", name)
				return loadgate.Admission{}, func() error {
					events = append(events, "RELEASE "+name)
					fmt.Fprintf(&out, "RELEASE %s\n", name)
					return nil
				}, nil
			}
			if err := r.Run(context.Background(), "parent", nil); err != nil {
				t.Fatalf("Run: %v\n%s", err, out.String())
			}
			output := out.String()
			admitAt, depAt := strings.Index(output, "ADMIT parent"), strings.Index(output, "DEP")
			parentAt, releaseAt := strings.Index(output, "PARENT"), strings.Index(output, "RELEASE parent")
			if admitAt < 0 || depAt < 0 || parentAt < 0 || releaseAt < 0 || !(admitAt < depAt && depAt < parentAt && parentAt < releaseAt) {
				t.Fatalf("admission/dependency/parent order: %q", output)
			}
			want := []string{"ADMIT parent", "RELEASE parent"}
			if len(events) != len(want) || fmt.Sprint(events) != fmt.Sprint(want) {
				t.Fatalf("admission events = %v; want %v\n%s", events, want, output)
			}
		})
	}
}
