package tasks

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
)

func TestReview2GateNestedWait(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	parent := &Runner{Root: root, Repo: repo, Config: &config.Config{}, Stderr: io.Discard, Stdout: io.Discard, noRepoName: true, installGateRunMu: make(chan struct{}, 1)}
	parent.InstallGate = func(ctx context.Context, _ *gitx.Repo) error {
		child := NewRunner(root, &config.Config{Tasks: map[string]*config.Task{"child": {Run: []config.Step{{ServiceAction: "start"}}}}}, io.Discard, io.Discard)
		defer child.Close()
		child.Service = func(context.Context, string, string) error {
			time.Sleep(40 * time.Millisecond)
			child.Waited(WhyLock, 40*time.Millisecond)
			return nil
		}
		return child.Run(ctx, "child", nil)
	}
	f := parent.begin(context.Background(), "install")
	err = parent.runInstallGate(context.Background())
	use := parent.end(f, err)
	t.Logf("gate err=%v parent wait=%s wall=%s", err, use.Wait, use.Wall)
	if err != nil || use.Wait < 35*time.Millisecond {
		t.Fatal("nested gate wait missing")
	}
}

func TestReview2PlacementBeforeDeps(t *testing.T) {
	setReview2PlacementEnv(t)
	for _, tc := range []struct {
		name string
		up   string
		fail bool
	}{{"host-starts-in-dep", "test -f ready", false}, {"dep-fails", "true", true}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var output bytes.Buffer
			remote := true
			cfg := &config.Config{RemoteHeavy: &config.RemoteHeavy{Host: "probe", Up: []string{"sh", "-c", tc.up}, Run: []string{"sh", "-c", `echo REMOTE; exec "$@"`, "sh"}, Threads: 1, When: "always"}, Tasks: map[string]*config.Task{
				"dep":    {Run: []config.Step{{ServiceAction: "start"}}},
				"parent": {Heavy: true, Remote: &remote, Deps: []string{"dep"}, Run: []config.Step{{Shell: "echo PARENT"}}},
			}}
			r := NewRunner(root, cfg, &output, &output)
			defer r.Close()
			r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
				output.WriteString("ADMIT\n")
				return loadgate.Admission{}, func() error { output.WriteString("RELEASE\n"); return nil }, nil
			}
			r.Service = func(context.Context, string, string) error {
				output.WriteString("DEP\n")
				if tc.fail {
					return os.ErrInvalid
				}
				return os.WriteFile(filepath.Join(root, "ready"), []byte("ok"), 0600)
			}
			err := r.Run(context.Background(), "parent", nil)
			t.Logf("err=%v output=%q", err, output.String())
			if tc.fail {
				if err == nil || !strings.Contains(output.String(), "heavy, on probe") || strings.Contains(output.String(), "REMOTE") {
					t.Fatal("unexpected failure ordering")
				}
			} else if err != nil || !(strings.Index(output.String(), "ADMIT") >= 0 && strings.Index(output.String(), "DEP") > strings.Index(output.String(), "ADMIT")) || strings.Contains(output.String(), "REMOTE") {
				t.Fatal("unexpected placement")
			}
		})
	}
}

func TestReview2SudoAfterSuccessfulDeps(t *testing.T) {
	setReview2PlacementEnv(t)
	for _, tc := range []struct {
		name string
		fail bool
	}{{"generated", false}, {"failed-dep", true}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var output bytes.Buffer
			remote := true
			var order []string
			cfg := &config.Config{RemoteHeavy: &config.RemoteHeavy{Host: "probe", Up: []string{"true"}, Run: []string{"sh", "-c", `echo REMOTE; cat generated; exec "$@"`, "sh"}, Threads: 1, When: "always"}, Tasks: map[string]*config.Task{
				"dep":    {Run: []config.Step{{ServiceAction: "start"}}},
				"parent": {Heavy: true, Confirm: "sudo", Remote: &remote, Deps: []string{"dep"}, Run: []config.Step{{Shell: "echo PARENT"}}},
			}}
			r := NewRunner(root, cfg, &output, &output)
			defer r.Close()
			r.RefuseSudo = func() error { return nil }
			r.ConfirmTask = func(context.Context, string, io.Writer) error { order = append(order, "CONFIRM"); return nil }
			r.Service = func(context.Context, string, string) error {
				order = append(order, "DEP")
				if tc.fail {
					return os.ErrInvalid
				}
				return os.WriteFile(filepath.Join(root, "generated"), []byte("GENERATED\n"), 0600)
			}
			err := r.Run(context.Background(), "parent", nil)
			t.Logf("err=%v order=%v output=%q", err, order, output.String())
			if tc.fail {
				if err == nil || strings.Join(order, ",") != "DEP" || strings.Contains(output.String(), "REMOTE") {
					t.Fatal("failed dependency should stop before sudo confirmation and remote run")
				}
			} else if err != nil || strings.Join(order, ",") != "DEP,CONFIRM" || !strings.Contains(output.String(), "REMOTE\nGENERATED") {
				t.Fatal("successful dependencies must precede confirmation and host invocation")
			}
		})
	}
}

func setReview2PlacementEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	t.Setenv(HeavyEnv, "")
	t.Setenv(HeavyByEnv, "")
	t.Setenv(HeavyOriginEnv, "")
	t.Setenv(LightParentEnv, "")
	t.Setenv(AdmittedEnv, "")
	oldConfigure, oldHalf := configureHeavy, halfMode
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	halfMode = func() (int64, int, time.Time, error) { return 0, 0, time.Time{}, nil }
	t.Cleanup(func() { configureHeavy, halfMode = oldConfigure, oldHalf })
}
