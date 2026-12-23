package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// TestRushDirOfTree: the work tree the admission asks the rush mode about is
// the task's: projectA's own tree, one of its directories, a linked work tree
// and a clean clone that stands in for it are in its rush; a clone of it,
// projectB and a directory of no repository are not.
func TestRushDirOfTree(t *testing.T) {
	base := t.TempDir()
	root, linked, clone, other, outside := filepath.Join(base, "projectA"), filepath.Join(base, "linked"), filepath.Join(base, "clone"), filepath.Join(base, "projectB"), filepath.Join(base, "outside")
	writeFile(t, filepath.Join(root, "docs/tasks/20260101-1000-HIGH-ARCH-proj-123.md"), "# PROJ-123\n\nСтатус: в работе\n## Журнал\n")
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "projectA")
	gittest.Run(t, root, "worktree", "add", "-q", linked)
	gittest.Run(t, base, "clone", "-q", root, clone)
	writeFile(t, filepath.Join(other, "x"), "")
	gittest.Run(t, other, "init", "-q")
	writeFile(t, filepath.Join(outside, "x"), "")
	for _, tc := range []struct {
		name, root, snapshotTree string
		want                     string
	}{
		{"tree", root, "", "pass"},
		{"directory", filepath.Join(root, "docs"), "", "pass"},
		{"linked work tree", linked, "", "pass"},
		{"clean clone", clone, root, "pass"},
		{"clean clone of a linked work tree", clone, linked, "pass"},
		{"clone", clone, "", ""},
		{"clean clone of another project", root, other, ""},
		{"another project", other, "", ""},
		{"outside git", outside, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newHeavyMachine(t, lateStart)
			path, err := pressure.RushPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := pressure.SetRush(path, pressure.Rush{Project: root, Ticket: "proj-123", TicketStamp: "20260101-1000", Since: time.Now()}); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			r := m.runner(&stderr)
			r.Root = tc.root
			if tc.snapshotTree != "" {
				r.snapshot = &installSnapshot{main: &gitx.Repo{Root: tc.snapshotTree}}
			}
			// Check which project gets rush priority on a later admission,
			// after the runner has already started work.
			r.startRushRun()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for _, task := range []string{ExecTask, "build"} {
				_, release, err := r.admit(ctx, task, r.Stderr)
				if err != nil {
					t.Fatalf("%s: %v\n%s", task, err, stderr.String())
				}
				if err := release(); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(filepath.Join(m.cache, "graft", "admissions.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.Split(strings.TrimSpace(string(data)), "\n")
				var rec struct {
					Verdict string `json:"verdict"`
					Rush    string `json:"rush"`
				}
				if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
					t.Fatal(err)
				}
				if rec.Verdict != "admitted" || rec.Rush != tc.want {
					t.Errorf("%s: admission = %+v; want rush %q\n%s", task, rec, tc.want, stderr.String())
				}
			}
		})
	}
}

// TestRushStateIsIsolated: the rush mode of the machine does not reach these
// tests.
func TestRushStateIsIsolated(t *testing.T) {
	state, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(state, cache+string(filepath.Separator)) {
		t.Fatalf("rush mode state %s is not under the tests' own %s", state, cache)
	}
}

func TestRushSecondAdmissionContinues(t *testing.T) {
	m := newHeavyMachine(t, lateStart)
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	t.Setenv(loadgate.RootEnv, "")
	t.Setenv(AdmittedEnv, "")
	base := t.TempDir()
	projectA, projectB := filepath.Join(base, "projectA"), filepath.Join(base, "projectB")
	writeFile(t, filepath.Join(projectA, "docs/tasks/20260101-1000-HIGH-ARCH-proj-123.md"), "# PROJ-123\n\nСтатус: в работе\n## Журнал\n")
	gittest.Run(t, projectA, "init", "-q")
	if err := os.Mkdir(projectB, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, projectB, "init", "-q")
	path, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	r := m.runner(&stderr)
	r.Root = projectB
	firstCtx, firstCancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer firstCancel()
	leave, err := r.enterHeavy(firstCtx, ExecTask, "", "")
	if err != nil {
		t.Fatalf("first admission: %v\n%s", err, &stderr)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	if err := pressure.SetRush(path, pressure.Rush{Project: projectA, Ticket: "proj-123", TicketStamp: "20260101-1000", Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	leave, err = r.enterHeavy(ctx, ExecTask, "", "")
	if err != nil {
		t.Fatalf("second admission: %v\n%s", err, &stderr)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "rush") {
		t.Fatal(stderr.String())
	}
}

func TestRushGateRechecksAfterLightEntry(t *testing.T) {
	for _, entry := range []string{"during rush", "before rush", "with a lock"} {
		t.Run(entry, func(t *testing.T) {
			r, enableRush := newRushTaskRunner(t, "projectA")
			if entry != "before rush" {
				enableRush()
				enableQuiet(t)
			}
			history := make([]stats.Record, stats.LightGateRuns)
			for i := range history {
				memory := 30.0
				history[i] = stats.Record{Project: r.Root, Kind: stats.KindTask, Task: stats.GateTask,
					Time: time.Now().Add(time.Duration(i+1) * time.Second), Steps: 1, TreeMemMB: &memory}
			}
			oldHistory := loadGateHistory
			loadGateHistory = func(_, _ string, _ time.Time) ([]stats.Record, error) { return history, nil }
			t.Cleanup(func() { loadGateHistory = oldHistory })
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if waited, err := r.WaitGateRush(ctx); err != nil || waited {
				t.Fatalf("light gate entry: waited %t, error %v", waited, err)
			}
			if entry == "before rush" {
				enableRush()
				enableQuiet(t)
			}
			// Module changes can invalidate the light history between the two
			// gate plans. Model a plan with no matching historical records.
			history = nil
			admission := errors.New("reached heavy admission")
			r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
				return loadgate.Admission{}, nil, admission
			}
			if entry == "with a lock" {
				unlock, err := r.Hold(ctx, "gate", &config.TaskLock{Name: "projectB", Mode: "write"})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := unlock(); err != nil {
						t.Error(err)
					}
				})
			}
			held := false
			r.Stderr = gateLineObserver{observe: func(line string) {
				if strings.Contains(line, "quiet mode, waiting") {
					held = true
					cancel()
				}
			}}
			err := r.Gate(ctx)
			if entry == "with a lock" {
				if held || !errors.Is(err, admission) {
					t.Fatalf("gate under a lock: reached quiet hold %t, error %v", held, err)
				}
			} else if !held || !errors.Is(err, context.Canceled) {
				t.Fatalf("replanned heavy gate: reached quiet hold %t, error %v", held, err)
			}
		})
	}
}

// TestRushForeignExecRunsDuringRush: projectA's rush does not hold a heavy
// exec of projectB; it runs through the usual admission, with no wait.
func TestRushForeignExecRunsDuringRush(t *testing.T) {
	r, enableRush := newRushTaskRunner(t, "projectB")
	// The fake systemd leaves a scope's start job queued; run in place.
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	enableRush()
	var stderr bytes.Buffer
	r.Stderr = &stderr
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	parent := &frame{}
	r.frames = append(r.frames, parent)
	if err := r.Exec(ctx, r.Root, []string{"touch", "ran"}, true, false); err != nil {
		t.Fatalf("projectB's heavy exec during projectA's rush: %v\n%s", err, &stderr)
	}
	if _, err := os.Stat(filepath.Join(r.Root, "ran")); err != nil {
		t.Fatalf("the exec did not run: %v\n%s", err, &stderr)
	}
	if len(parent.use.WaitWhy) != 0 || strings.Contains(stderr.String(), "rush") {
		t.Fatalf("projectB waited during projectA's rush: waits %v\n%s", parent.use.WaitWhy, &stderr)
	}
}

// TestRushExecRecordsCanceledWait: quiet mode during rush holds the entry,
// and the canceled wait is recorded as quiet.
func TestRushExecRecordsCanceledWait(t *testing.T) {
	r, enableRush := newRushTaskRunner(t, "projectA")
	enableRush()
	enableQuiet(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r.Stderr = gateLineObserver{observe: func(line string) {
		if strings.Contains(line, "quiet mode, waiting") {
			cancel()
		}
	}}
	parent := &frame{}
	r.frames = append(r.frames, parent)
	if err := r.Exec(ctx, r.Root, []string{"touch", "ran"}, true, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("exec: %v", err)
	}
	if parent.use.WaitWhy[loadgate.WhyQuiet] <= 0 {
		t.Fatalf("parent did not record the canceled quiet wait: %+v", parent.use)
	}
}

func TestRushChildEnvRefreshesRootAfterEntry(t *testing.T) {
	r, _ := newRushTaskRunner(t, "projectA")
	r.Rush = loadgate.NewProcessRushRun(r.Root, false, true, r.Stderr)
	task := &config.Task{}
	before, _, err := r.env(task, nil)
	if err != nil {
		t.Fatal(err)
	}
	if root, ok := lookupEnv(before, loadgate.RootEnv); ok {
		t.Fatalf("light step inherited root %q", root)
	}
	if _, err := r.waitRush(t.Context(), r.Root, "build", nil); err != nil {
		t.Fatal(err)
	}
	after, _, err := r.env(task, nil)
	if err != nil {
		t.Fatal(err)
	}
	if root, ok := lookupEnv(after, loadgate.RootEnv); !ok || !strings.HasPrefix(root, fmt.Sprintf("%d:", os.Getpid())) {
		t.Fatalf("admitted step inherited root %q, want PID %d", root, os.Getpid())
	}
}

func TestRushRemotePlacementContinuesAfterRootExits(t *testing.T) {
	r, enableRush := newRushTaskRunner(t, "projectA")
	enableRush()
	root := exec.Command("cat")
	input, err := root.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if root.ProcessState == nil {
			if err := errors.Join(input.Close(), root.Wait()); err != nil {
				t.Error(err)
			}
		}
	}()
	pid := root.Process.Pid
	stat, err := proc.ReadProcessStat(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(loadgate.RootEnv, fmt.Sprintf("%d:%d", pid, stat.StartTime))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	remote, _, err := r.chooseHeavyPlacement(ctx, "build", "", "", func() (bool, string, error) { return true, "", nil })
	if err != nil || !remote {
		t.Fatalf("dispatch under the inherited root: remote %t, error %v", remote, err)
	}
	if err := errors.Join(input.Close(), root.Wait()); err != nil {
		t.Fatal(err)
	}
	spans, err := r.waitRush(ctx, r.Root, "next step", nil)
	if err != nil || len(spans) != 0 {
		t.Fatalf("after remote dispatch and root exit: waits %v, error %v", spans, err)
	}
}

// enableQuiet turns on akit's quiet mode for an hour in the test's state.
func enableQuiet(t *testing.T) {
	t.Helper()
	path, err := pressure.QuietPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := pressure.SetQuiet(path, pressure.QuietNote{Until: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
}

func newRushTaskRunner(t *testing.T, project string) (*Runner, func()) {
	t.Helper()
	m := newHeavyMachine(t, lateStart)
	t.Setenv(loadgate.RootEnv, "")
	base := t.TempDir()
	projectA, root := filepath.Join(base, "projectA"), filepath.Join(base, project)
	writeFile(t, filepath.Join(projectA, "docs/tasks/20260101-1000-HIGH-ARCH-proj-123.md"), "# PROJ-123\n\nСтатус: в работе\n## Журнал\n")
	writeFile(t, filepath.Join(root, ".graft.yaml"), "schema: 1\n")
	gittest.Run(t, projectA, "init", "-q")
	if root != projectA {
		gittest.Run(t, root, "init", "-q")
	}
	r := NewRunner(root, &config.Config{Gate: []config.Step{{Argv: []string{"touch", "ran"}}}}, io.Discard, io.Discard)
	r.LockDir = filepath.Join(m.cache, "locks")
	r.Load = m.runner(io.Discard).Load
	return r, func() {
		t.Helper()
		path, err := pressure.RushPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := pressure.SetRush(path, pressure.Rush{Project: projectA, Ticket: "proj-123", TicketStamp: "20260101-1000", Since: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestQueueFirstExecChildEnv(t *testing.T) {
	r, _ := newRushTaskRunner(t, "projectA")
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	t.Setenv(loadgate.EnvQueueFirst, "rush PROJ-123")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := r.Exec(ctx, r.Root, []string{"sh", "-c", `test -z "${GRAFT_QUEUE_FIRST+x}"`}, true, false); err != nil {
		t.Fatalf("checking child environment: %v", err)
	}
}
