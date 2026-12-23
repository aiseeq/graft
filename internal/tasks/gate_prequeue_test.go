package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/gofrs/flock"
)

func preQueueRunner(t *testing.T) *Runner {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte("schema: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q", root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	configDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(configDir, "graft"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "graft", "config.yaml"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv(HeavyEnv, "")
	t.Setenv(AdmittedEnv, "")
	oldConfigureHeavy := configureHeavy
	t.Cleanup(func() { configureHeavy = oldConfigureHeavy })
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	oldBusy := checkMachineBusy
	t.Cleanup(func() { checkMachineBusy = oldBusy })
	checkMachineBusy = func(context.Context, string, string, userconfig.MachineLoad, string, io.Writer) (bool, error) {
		return true, nil
	}
	// The machine's real load must not decide a test: a busy machine skips
	// the turn, and its notice reaches the same writer as the waiting one.
	oldPreQueueBusy := preQueueBusy
	t.Cleanup(func() { preQueueBusy = oldPreQueueBusy })
	preQueueBusy = func(context.Context, *Runner) (string, error) { return "", nil }
	r := NewRunner(root, &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		Gate:  []config.Step{{Argv: []string{"/bin/true"}, Source: "synthetic gate step"}},
	}, io.Discard, io.Discard)
	r.Stats = stats.NewRecorder(io.Discard)
	r.Load = func() (userconfig.MachineLoad, error) { return userconfig.MachineLoad{Threads: 1}, nil }
	r.gateHistory = &gateHistory{loaded: true}
	return r
}

func readGateRecord(t *testing.T) stats.Record {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var rec stats.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind == stats.KindTask && rec.Task == stats.GateTask {
			return rec
		}
	}
	t.Fatal("gate stats record missing")
	return stats.Record{}
}

func TestGatePreQueueTimeIsSeparateFromAdmissionWait(t *testing.T) {
	r := preQueueRunner(t)
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		// The gaps are wide so that sleep overshoot on a busy machine stays
		// inside the bounds while each mutant (wait counted twice, end taken
		// after admission) still lands outside them.
		time.Sleep(100 * time.Millisecond) // Before joining the queue.
		time.Sleep(400 * time.Millisecond) // A preliminary check already in wait_s.
		r.Waited("load-check", 400*time.Millisecond)
		queueAt := time.Now()
		time.Sleep(600 * time.Millisecond) // After joining the queue.
		return loadgate.Admission{QueueAt: queueAt}, func() error { return nil }, nil
	}
	if err := r.Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v", err)
	}
	gate := readGateRecord(t)
	if gate.PreQueueS == nil || *gate.PreQueueS < 0.09 || *gate.PreQueueS > 0.45 {
		t.Errorf("pre_queue_s = %v, want only the pre-queue delay (~0.1s)", gate.PreQueueS)
	}
	if gate.WaitS < 0.38 || gate.WaitS > 0.5 || gate.WaitWhy["load-check"] < 0.38 {
		t.Errorf("wait fields should contain only load-check: wait_s=%v wait_why=%v", gate.WaitS, gate.WaitWhy)
	}
}

func TestSplitGatePreQueueIsRecordedOnGateFrame(t *testing.T) {
	r := preQueueRunner(t)
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		time.Sleep(40 * time.Millisecond)
		return loadgate.Admission{QueueAt: time.Now()}, func() error { return nil }, nil
	}
	gateFrame := r.begin(context.Background(), stats.GateTask)
	stepFrame := r.begin(context.Background(), "projectA/PROJ-123")
	if err := r.enterSplit(stepFrame.ctx, stepFrame.task, "", "", false); err != nil {
		t.Fatalf("split step admission: %v", err)
	}
	if err := r.splitLeave(); err != nil {
		t.Fatal(err)
	}
	r.splitLeave = nil
	r.end(stepFrame, nil)
	r.end(gateFrame, nil)
	gate := readGateRecord(t)
	if gate.PreQueueS == nil || *gate.PreQueueS < 0.02 {
		t.Errorf("split gate pre_queue_s = %v, want a positive value", gate.PreQueueS)
	}
}

func TestGatePreQueueKeepsFirstHeavyAdmission(t *testing.T) {
	r := preQueueRunner(t)
	calls := 0
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		calls++
		if calls == 1 {
			time.Sleep(70 * time.Millisecond)
		} else {
			time.Sleep(600 * time.Millisecond)
		}
		return loadgate.Admission{QueueAt: time.Now()}, func() error { return nil }, nil
	}
	gateFrame := r.begin(context.Background(), stats.GateTask)
	leave, err := r.enterHeavy(gateFrame.ctx, stats.GateTask, "", "")
	if err != nil {
		t.Fatalf("first admission: %v", err)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	leave, err = r.enterHeavy(gateFrame.ctx, "projectA/PROJ-123", "", "")
	if err != nil {
		t.Fatalf("second admission: %v", err)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	r.end(gateFrame, nil)
	gate := readGateRecord(t)
	if gate.PreQueueS == nil || *gate.PreQueueS < 0.04 || *gate.PreQueueS > 0.45 {
		t.Errorf("pre_queue_s = %v, want first admission (~0.07s), not second", gate.PreQueueS)
	}
}

func preQueueChangedGoRunner(t *testing.T, source string, cfg *config.Config) *Runner {
	t.Helper()
	r := preQueueRunner(t)
	for name, data := range map[string]string{
		"go.mod": "module example.com/prequeue\n\ngo 1.26\n",
		"a.go":   "package p\n\nfunc f() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(r.Root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", r.Root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
	}
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.com")
	git("add", "go.mod", "a.go")
	git("commit", "-qm", "base")
	if err := os.WriteFile(filepath.Join(r.Root, "a.go"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	r.Config = cfg
	checkMachineBusy = func(context.Context, string, string, userconfig.MachineLoad, string, io.Writer) (bool, error) {
		return false, nil
	}
	return r
}

func TestGatePreQueueGofmtChangedOnlyAndBeforeAdmission(t *testing.T) {
	good := "package p\n\nfunc f() {}\n"
	bad := "package p\n\nfunc f()  {}\n"
	t.Run("changed file refuses before admission", func(t *testing.T) {
		cfg := &config.Config{GoVet: config.GoVet{Enabled: new(false)}, Gate: []config.Step{{Argv: []string{"/bin/true"}, Source: "synthetic"}}}
		r := preQueueChangedGoRunner(t, bad, cfg)
		r.Config.GoFmt = config.GoFmt{}
		admissions := 0
		r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
			admissions++
			return loadgate.Admission{}, nil, errors.New("must not queue")
		}
		err := r.Gate(context.Background())
		if err == nil || !strings.Contains(err.Error(), "Go files need formatting: a.go") {
			t.Fatalf("gate error = %v", err)
		}
		if admissions != 0 {
			t.Fatalf("admissions = %d, want 0", admissions)
		}
		if got := readGateRecord(t); got.Exit != 1 || got.Reason != "Go files need formatting: a.go" || got.Steps != 0 {
			t.Fatalf("gate record = %+v", got)
		}
	})
	t.Run("unchanged file does not refuse", func(t *testing.T) {
		cfg := &config.Config{GoVet: config.GoVet{Enabled: new(false)}, Gate: []config.Step{{Argv: []string{"/bin/true"}, Source: "synthetic"}}}
		r := preQueueChangedGoRunner(t, good, cfg)
		// Introduce a bad Go file only in the committed baseline. The changed
		// file stays formatted and the precheck must not inspect unrelated paths.
		if err := os.WriteFile(filepath.Join(r.Root, "other.go"), []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("git", "-C", r.Root, "add", "other.go")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git add: %s: %v", out, err)
		}
		cmd = exec.Command("git", "-C", r.Root, "commit", "-qm", "unrelated bad formatting")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git commit: %s: %v", out, err)
		}
		// a.go remains changed against the new HEAD only if touched again; reset
		// it to its formatted content so this test exercises unchanged files.
		if err := os.WriteFile(filepath.Join(r.Root, "a.go"), []byte(good), 0600); err != nil {
			t.Fatal(err)
		}
		admissions := 0
		r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
			admissions++
			return loadgate.Admission{}, nil, errors.New("queue reached")
		}
		if err := r.Gate(context.Background()); err == nil || !strings.Contains(err.Error(), "queue reached") {
			t.Fatalf("gate error = %v, want admission error after precheck", err)
		}
		if admissions != 1 {
			t.Fatalf("admissions = %d, want 1", admissions)
		}
	})
}

func preQueueFakeGo(t *testing.T, mode string) (*Runner, string) {
	t.Helper()
	oldBusy := preQueueBusy
	t.Cleanup(func() { preQueueBusy = oldBusy })
	preQueueBusy = func(context.Context, *Runner) (string, error) { return "", nil }
	cfg := &config.Config{GoVet: config.GoVet{Enabled: new(false)}, GoFix: config.GoFix{Enabled: true}, GoFmt: config.GoFmt{Enabled: new(false)}}
	r := preQueueChangedGoRunner(t, "package p\n\n// changed\nfunc f() {}\n", cfg)
	lockPath, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0700); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(bin, "calls")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$GO_FIX_LOG"
case "$1" in
  list) exec "$REAL_GO" "$@" ;;
  vet) exit 0 ;;
  fix)
    case "$GO_FIX_MODE" in
      diff) printf '%s\n' 'diff a.go b.go' '--- a.go' '+++ b.go'; exit 1 ;;
      code2) printf '%s\n' 'compiler error' >&2; exit 2 ;;
      nodiff) printf '%s\n' 'failure without diff'; exit 1 ;;
      clean) exit 0 ;;
      hang) exec sleep 30 ;;
      stubborn) trap '' INT TERM; echo running >> "$GO_FIX_LOG"; while :; do sleep 0.1; done ;;
    esac ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GO", realGo)
	t.Setenv("GO_FIX_LOG", log)
	t.Setenv("GO_FIX_MODE", mode)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return r, log
}

func TestGatePreQueueGoFixFindsOnlyActualDiff(t *testing.T) {
	t.Run("diff fails before admission with one gate record", func(t *testing.T) {
		r, log := preQueueFakeGo(t, "diff")
		admissions := 0
		r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
			admissions++
			return loadgate.Admission{}, nil, errors.New("must not queue")
		}
		err := r.Gate(context.Background())
		if err == nil || !strings.Contains(err.Error(), `gate failed at "go fix -diff ./..."`) {
			calls, _ := os.ReadFile(log)
			changed, _ := r.changedGoPaths()
			t.Fatalf("precheck error = %v; calls=%q changed=%v", err, calls, changed)
		}
		if admissions != 0 {
			t.Fatalf("admissions = %d, want 0", admissions)
		}
		if rec := readGateRecord(t); rec.Exit != 1 || rec.Steps != 0 || !strings.Contains(rec.Reason, "diff a.go") || rec.PreQueueS == nil {
			t.Fatalf("gate record = %+v", rec)
		}
		calls, err := os.ReadFile(log)
		if err != nil || strings.Count(string(calls), "fix -trimpath -diff") != 1 {
			t.Fatalf("go invocations = %q, %v", calls, err)
		}
	})
	for _, mode := range []string{"code2", "nodiff"} {
		t.Run(mode+" follows ordinary gate", func(t *testing.T) {
			r, log := preQueueFakeGo(t, mode)
			var stderr bytes.Buffer
			r.Stderr = &stderr
			admissions := 0
			r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
				admissions++
				return loadgate.Admission{QueueAt: time.Now()}, func() error { return nil }, nil
			}
			_ = r.Gate(context.Background())
			if admissions == 0 {
				t.Fatal("gate did not proceed to admission")
			}
			calls, err := os.ReadFile(log)
			if err != nil || !strings.Contains(string(calls), "fix -trimpath -diff ./...") {
				t.Fatalf("go invocations = %q, %v; want ordinary gate step", calls, err)
			}
			if rec := readGateRecord(t); rec.Steps != 1 {
				t.Fatalf("gate steps = %d, want only the ordinary go fix step", rec.Steps)
			}
			if rec := readGateRecord(t); rec.PreQueueSkip != "error" {
				t.Errorf("pre_queue_skip = %q, want error", rec.PreQueueSkip)
			}
			if !strings.Contains(stderr.String(), "go fix not checked before the queue:") {
				t.Errorf("stderr = %q, want the skipped check reported", stderr.String())
			}
		})
	}
	t.Run("clean precheck adds no step record", func(t *testing.T) {
		r, log := preQueueFakeGo(t, "clean")
		r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
			return loadgate.Admission{QueueAt: time.Now()}, func() error { return nil }, nil
		}
		if err := r.Gate(context.Background()); err != nil {
			t.Fatalf("gate: %v", err)
		}
		if rec := readGateRecord(t); rec.Exit != 0 || rec.Steps != 1 {
			t.Fatalf("gate record = %+v; want only its ordinary go fix step", rec)
		}
		calls, err := os.ReadFile(log)
		if err != nil || strings.Count(string(calls), "fix -trimpath -diff -p 2") != 1 {
			t.Fatalf("go invocations = %q, %v; want one unrecorded precheck", calls, err)
		}
	})
}

// preQueueAdmissions counts the gate's admissions; the first refuses, so the
// gate ends where it would queue.
func preQueueAdmissions(r *Runner) *int {
	n := 0
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		n++
		return loadgate.Admission{}, nil, errors.New("queue reached")
	}
	return &n
}

// goFixCalls are the go fix calls the fake go logged.
func goFixCalls(t *testing.T, log string) int {
	t.Helper()
	calls, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(calls), "fix -")
}

func TestGatePreQueueGoFixLeavesToTheGate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, r *Runner)
	}{
		{"a busy measure", func(*testing.T, *Runner) {
			preQueueBusy = func(context.Context, *Runner) (string, error) { return loadgate.WhyQuiet, nil }
		}},
		{"an unknown machine", func(*testing.T, *Runner) {
			preQueueBusy = func(context.Context, *Runner) (string, error) { return "", errors.New("no measure") }
		}},
		{"a gate inside an admitted task", func(t *testing.T, _ *Runner) { t.Setenv(AdmittedEnv, "projectA") }},
		{"no changed Go file", func(t *testing.T, r *Runner) {
			if err := os.WriteFile(filepath.Join(r.Root, "a.go"), []byte("package p\n\nfunc f() {}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, log := preQueueFakeGo(t, "diff")
			admissions := preQueueAdmissions(r)
			var stderr bytes.Buffer
			r.Stderr = &stderr
			tc.setup(t, r)
			if err := r.Gate(context.Background()); err == nil || !strings.Contains(err.Error(), "queue reached") && os.Getenv(AdmittedEnv) == "" {
				t.Fatalf("gate error = %v, want it to reach the queue", err)
			}
			if os.Getenv(AdmittedEnv) == "" && (*admissions != 1 || goFixCalls(t, log) != 0) {
				t.Errorf("admissions = %d, go fix calls = %d; want 1 and none", *admissions, goFixCalls(t, log))
			}
			if tc.name == "an unknown machine" {
				if got := readGateRecord(t).PreQueueSkip; got != "error" {
					t.Errorf("pre_queue_skip = %q, want error", got)
				}
				if !strings.Contains(stderr.String(), "go fix not checked before the queue: no measure") {
					t.Errorf("stderr = %q, want busy measure error", stderr.String())
				}
			}
			// The ordinary step of the admitted gate alone calls it, whole.
			if calls, _ := os.ReadFile(log); os.Getenv(AdmittedEnv) != "" && strings.Contains(string(calls), "-p 2") {
				t.Errorf("a nested gate checked before its admission: %s", calls)
			}
		})
	}
}

func TestGatePreQueueWaitsForGoFixTurn(t *testing.T) {
	r, log := preQueueFakeGo(t, "diff")
	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	turn := flock.New(path + ".prequeue.lock")
	if locked, err := turn.TryLock(); err != nil || !locked {
		t.Fatalf("lock: locked=%v err=%v", locked, err)
	}
	t.Cleanup(func() { _ = turn.Unlock() })
	go func() {
		time.Sleep(time.Second)
		_ = turn.Unlock()
	}()
	admissions := preQueueAdmissions(r)
	var stderr bytes.Buffer
	r.Stderr = &stderr
	err = r.Gate(context.Background())
	if err == nil || !strings.Contains(err.Error(), `gate failed at "go fix -diff ./..."`) {
		t.Fatalf("gate error = %v, want pre-queue go fix finding", err)
	}
	if *admissions != 0 || goFixCalls(t, log) != 1 {
		t.Fatalf("admissions = %d, go fix calls = %d; want refusal before queue", *admissions, goFixCalls(t, log))
	}
	if strings.Contains(stderr.String(), "go fix not checked") {
		t.Errorf("stderr says go fix was skipped: %s", stderr.String())
	}
	if rec := readGateRecord(t); rec.Exit != 1 || rec.Steps != 0 || !strings.Contains(rec.Reason, "diff a.go") {
		t.Errorf("gate record = %+v", rec)
	}
}

func TestGatePreQueueBusyReasonClasses(t *testing.T) {
	testPreQueueSkipReasons(t)
}

func testPreQueueSkipReasons(t *testing.T) {
	for _, why := range []string{loadgate.WhyIO, loadgate.WhyWriteback, loadgate.WhySwap, loadgate.WhyQuiet} {
		t.Run(why, func(t *testing.T) {
			r, _ := preQueueFakeGo(t, "clean")
			preQueueBusy = func(context.Context, *Runner) (string, error) { return why, nil }
			var stderr bytes.Buffer
			r.Stderr = &stderr
			r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
				return loadgate.Admission{QueueAt: time.Now()}, func() error { return nil }, nil
			}
			if err := r.Gate(context.Background()); err != nil {
				t.Fatalf("gate: %v", err)
			}
			wantLine := "graft: gate: go fix not checked before the queue: machine busy (" + why + ")"
			if !strings.Contains(stderr.String(), wantLine) {
				t.Errorf("stderr = %q, want %q", stderr.String(), wantLine)
			}
			if rec := readGateRecord(t); rec.PreQueueSkip != "busy: "+why {
				t.Errorf("pre_queue_skip = %q, want busy: %s", rec.PreQueueSkip, why)
			}
		})
	}
}

// The check only reads: cancelled, it gives the machine's turn back within
// seconds even when go fix ignores the request, not after a step's grace.
func TestGatePreQueueCancelFreesTheTurn(t *testing.T) {
	r, log := preQueueFakeGo(t, "stubborn")
	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Gate(ctx) }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "running") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("go fix did not start")
		}
	}
	other := flock.New(path + ".prequeue.lock")
	if locked, err := other.TryLock(); err != nil || locked {
		t.Fatalf("the running check does not hold the turn: %v, %v", locked, err)
	}
	cancel()
	waitCtx, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	if locked, err := other.TryLockContext(waitCtx, 20*time.Millisecond); err != nil || !locked {
		t.Errorf("the cancelled check still holds the turn: %v", err)
	}
	_ = other.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("gate = %v, want context.Canceled", err)
	}
}

func TestGatePreQueueHungHolder(t *testing.T) {
	r, _ := preQueueFakeGo(t, "diff")
	oldTimeout := preQueueGoFixTimeout
	t.Cleanup(func() { preQueueGoFixTimeout = oldTimeout })
	preQueueGoFixTimeout = 150 * time.Millisecond
	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	lockPath := path + ".prequeue.lock"
	cmd := exec.Command("flock", "-x", "-o", lockPath, "sleep", "5")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = akitproc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
		_ = cmd.Wait()
	})
	probe := flock.New(lockPath)
	acquired := false
	for range 100 {
		locked, err := probe.TryLock()
		if err != nil {
			t.Fatal(err)
		}
		if !locked {
			acquired = true
			break
		}
		_ = probe.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if !acquired {
		t.Fatal("holder process did not acquire the machine lock")
	}
	admissions := preQueueAdmissions(r)
	var stderr bytes.Buffer
	r.Stderr = &stderr
	start := time.Now()
	_ = r.Gate(context.Background())
	elapsed := time.Since(start)
	if elapsed < 2*preQueueGoFixTimeout || elapsed > 3*preQueueGoFixTimeout {
		t.Errorf("elapsed = %s, want approximately twice timeout (%s)", elapsed, 2*preQueueGoFixTimeout)
	}
	if *admissions != 1 {
		t.Errorf("admissions = %d, want queue reached after turn deadline", *admissions)
	}
	if strings.Contains(stderr.String(), "go fix not checked before the queue") == false {
		t.Errorf("stderr = %q, want turn skip message", stderr.String())
	}
	if rec := readGateRecord(t); rec.PreQueueSkip != "turn" {
		t.Errorf("pre_queue_skip = %q, want turn", rec.PreQueueSkip)
	}
}

func TestGatePreQueueWaitNoticeAndStats(t *testing.T) {
	r, _ := preQueueFakeGo(t, "clean")
	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	turn := flock.New(path + ".prequeue.lock")
	if locked, err := turn.TryLock(); err != nil || !locked {
		t.Fatalf("lock: locked=%v err=%v", locked, err)
	}
	oldDelay := preQueueWaitNoticeDelay
	preQueueWaitNoticeDelay = 75 * time.Millisecond
	t.Cleanup(func() { preQueueWaitNoticeDelay = oldDelay; _ = turn.Unlock() })
	// The notice frees the turn, so the gate waits for the delay at least,
	// however late it comes to the lock.
	var stderr bytes.Buffer
	r.Stderr = io.MultiWriter(&stderr, onWrite(func(line string) {
		if strings.Contains(line, "waiting for another go fix check") {
			_ = turn.Unlock()
		}
	}))
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{QueueAt: time.Now()}, func() error { return nil }, nil
	}
	if err := r.Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v", err)
	}
	if got := strings.Count(stderr.String(), "graft: gate: waiting for another go fix check before the queue"); got != 1 {
		t.Errorf("waiting notice count = %d, stderr %q", got, stderr.String())
	}
	rec := readGateRecord(t)
	if rec.WaitWhy["prequeue turn"] < 0.07 || rec.WaitS < 0.07 {
		t.Errorf("lock wait missing from stats: wait_s=%g wait_why=%v", rec.WaitS, rec.WaitWhy)
	}
}

func TestGatePreQueueWaitNoticeDelay(t *testing.T) {
	r := preQueueRunner(t)
	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	turn := flock.New(path + ".prequeue.lock")
	if locked, err := turn.TryLock(); err != nil || !locked {
		t.Fatalf("lock: locked=%v err=%v", locked, err)
	}
	t.Cleanup(func() { _ = turn.Unlock() })
	oldDelay := preQueueWaitNoticeDelay
	preQueueWaitNoticeDelay = 30 * time.Second
	t.Cleanup(func() { preQueueWaitNoticeDelay = oldDelay })
	oldBusy := preQueueBusy
	preQueueBusy = func(context.Context, *Runner) (string, error) { return "", nil }
	t.Cleanup(func() { preQueueBusy = oldBusy })
	var stderr bytes.Buffer
	r.Stderr = &stderr
	go func() { time.Sleep(30 * time.Millisecond); _ = turn.Unlock() }()
	unlock, err := r.preQueueTurn(context.Background())
	if err != nil {
		t.Fatalf("preQueueTurn: %v", err)
	}
	if unlock == nil {
		t.Fatal("preQueueTurn did not acquire the released lock")
	}
	if err := unlock(); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if strings.Contains(stderr.String(), "waiting for another go fix check") {
		t.Errorf("short lock wait printed a notice: %q", stderr.String())
	}
}

type preQueueBlockingWriter struct {
	started chan struct{}
	resume  chan struct{}
}

func (w preQueueBlockingWriter) Write(p []byte) (int, error) {
	close(w.started)
	<-w.resume
	return len(p), nil
}

func TestGatePreQueueWaitNoticeFinishesBeforeReturn(t *testing.T) {
	r := preQueueRunner(t)
	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	turn := flock.New(path + ".prequeue.lock")
	if locked, err := turn.TryLock(); err != nil || !locked {
		t.Fatalf("lock: locked=%v err=%v", locked, err)
	}
	t.Cleanup(func() { _ = turn.Unlock() })
	oldDelay := preQueueWaitNoticeDelay
	preQueueWaitNoticeDelay = time.Millisecond
	t.Cleanup(func() { preQueueWaitNoticeDelay = oldDelay })
	writer := preQueueBlockingWriter{started: make(chan struct{}), resume: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-writer.resume:
		default:
			close(writer.resume)
		}
	})
	r.Stderr = writer
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { _, err := r.preQueueTurn(ctx); result <- err }()
	select {
	case <-writer.started:
	case <-time.After(30 * time.Second):
		t.Fatal("waiting notice never started")
	}
	cancel()
	select {
	case err := <-result:
		t.Fatalf("preQueueTurn returned before the waiting notice completed: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(writer.resume)
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("preQueueTurn error = %v, want context canceled", err)
	}
}

func TestGatePreQueueSkipKeepsFirstReason(t *testing.T) {
	r := preQueueRunner(t)
	f := &frame{task: stats.GateTask}
	r.frames = append(r.frames, f)
	r.recordGatePreQueueSkip("turn")
	r.recordGatePreQueueSkip("error")
	if f.preQueueSkip != "turn" {
		t.Errorf("pre_queue_skip = %q, want first reason turn", f.preQueueSkip)
	}
}

// TestGatePreQueueGoFixIgnoresABusyCPU: the queue is long when the CPU is
// busy, so a busy CPU must not skip the check.
func TestGatePreQueueGoFixIgnoresABusyCPU(t *testing.T) {
	r, log := preQueueFakeGo(t, "diff")
	checkMachineBusy = func(context.Context, string, string, userconfig.MachineLoad, string, io.Writer) (bool, error) {
		return true, nil
	}
	admissions := preQueueAdmissions(r)
	if err := r.Gate(context.Background()); err == nil || !strings.Contains(err.Error(), "go fix -diff") {
		t.Fatalf("gate error = %v, want the go fix finding", err)
	}
	if *admissions != 0 || goFixCalls(t, log) != 1 {
		t.Errorf("admissions = %d, go fix calls = %d; want none and 1", *admissions, goFixCalls(t, log))
	}
}

func TestGatePreQueueGoFixTimeout(t *testing.T) {
	r, log := preQueueFakeGo(t, "hang")
	oldTimeout := preQueueGoFixTimeout
	t.Cleanup(func() { preQueueGoFixTimeout = oldTimeout })
	preQueueGoFixTimeout = 2 * time.Second
	admissions := preQueueAdmissions(r)
	var stderr bytes.Buffer
	r.Stderr = &stderr
	if err := r.Gate(context.Background()); err == nil || !strings.Contains(err.Error(), "queue reached") {
		t.Fatalf("gate error = %v, want it to reach the queue", err)
	}
	if !strings.Contains(stderr.String(), "go fix before the queue took over 2s, left to the gate") {
		t.Errorf("stderr = %q, want the time limit named", stderr.String())
	}
	if rec := readGateRecord(t); rec.PreQueueSkip != "timeout" {
		t.Errorf("pre_queue_skip = %q, want timeout", rec.PreQueueSkip)
	}
	if *admissions != 1 || goFixCalls(t, log) != 1 {
		t.Errorf("admissions = %d, go fix calls = %d; want 1 and the one stopped", *admissions, goFixCalls(t, log))
	}
}

func TestGatePreQueueGoFixCanceledIsCanceled(t *testing.T) {
	r, log := preQueueFakeGo(t, "hang")
	admissions := preQueueAdmissions(r)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer cancel()
		for range 1000 {
			if data, err := os.ReadFile(log); err == nil && strings.Contains(string(data), "fix -") {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if err := r.Gate(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("gate error = %v, want the cancellation", err)
	}
	if *admissions != 0 {
		t.Errorf("a canceled gate queued %d times", *admissions)
	}
	rec := readGateRecord(t)
	if strings.Contains(rec.Reason, "locking ") || strings.Count(rec.Reason, "context canceled") != 1 {
		t.Errorf("cancellation reason = %q, want one plain context canceled without lock path", rec.Reason)
	}
}

func TestGatePreQueueLockWaitCancellationReason(t *testing.T) {
	r, _ := preQueueFakeGo(t, "clean")
	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	turn := flock.New(path + ".prequeue.lock")
	if locked, err := turn.TryLock(); err != nil || !locked {
		t.Fatalf("lock: locked=%v err=%v", locked, err)
	}
	t.Cleanup(func() { _ = turn.Unlock() })
	oldDelay := preQueueWaitNoticeDelay
	preQueueWaitNoticeDelay = 10 * time.Millisecond
	t.Cleanup(func() { preQueueWaitNoticeDelay = oldDelay })
	var stderr bytes.Buffer
	r.Stderr = &stderr
	ctx, cancel := context.WithCancel(context.Background())
	admissions := preQueueAdmissions(r)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	err = r.Gate(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("gate error = %v, want context canceled", err)
	}
	rec := readGateRecord(t)
	if rec.Reason != context.Canceled.Error() {
		t.Errorf("reason = %q, want exactly %q", rec.Reason, context.Canceled)
	}
	if strings.Contains(stderr.String(), path) {
		t.Errorf("stderr contains lock path: %q", stderr.String())
	}
	if *admissions != 0 {
		t.Error("canceled gate reached admission")
	}
}

// TestGatePreQueueSilentWithoutACommit: a repository without a commit has no
// HEAD to compare with: the gate reaches the queue and says nothing.
func TestGatePreQueueSilentWithoutACommit(t *testing.T) {
	r := preQueueRunner(t)
	for name, data := range map[string]string{
		"go.mod": "module example.com/prequeue\n\ngo 1.26\n",
		"a.go":   "package p\n\nfunc f()  {}\n",
	} {
		if err := os.WriteFile(filepath.Join(r.Root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	checkMachineBusy = func(context.Context, string, string, userconfig.MachineLoad, string, io.Writer) (bool, error) {
		return false, nil
	}
	r.Config = &config.Config{GoVet: config.GoVet{Enabled: new(false)}, Gate: []config.Step{{Argv: []string{"/bin/true"}, Source: "synthetic"}}}
	var stderr bytes.Buffer
	r.Stderr = &stderr
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, nil, errors.New("queue reached")
	}
	if err := r.Gate(context.Background()); err == nil || !strings.Contains(err.Error(), "queue reached") {
		t.Fatalf("gate error = %v, want admission error", err)
	}
	if strings.Contains(stderr.String(), "before the queue") {
		t.Errorf("a warning of the check before the queue:\n%s", stderr.String())
	}
}

// TestGatePreQueueWarningNamesEnabledChecks: with go fix off, a listing that
// fails names gofmt alone.
func TestGatePreQueueWarningNamesEnabledChecks(t *testing.T) {
	cfg := &config.Config{GoVet: config.GoVet{Enabled: new(false)}, Gate: []config.Step{{Argv: []string{"/bin/true"}, Source: "synthetic"}}}
	r := preQueueChangedGoRunner(t, "package p\n\nfunc f()  {}\n", cfg)
	if err := os.WriteFile(filepath.Join(r.Root, ".git", "index"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := r.repo()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("diff", "--name-status", "HEAD", "--"); err == nil {
		t.Fatal("the broken index must fail the listing")
	}
	var stderr bytes.Buffer
	r.Stderr = &stderr
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, nil, errors.New("queue reached")
	}
	steps := []gateStep{{run: func(context.Context) error { return nil }, step: config.Step{Source: GoFmtSource}}}
	if err := r.preQueueGoChecks(context.Background(), steps, &frame{}); err != nil {
		t.Fatal(err)
	}
	if got := stderr.String(); !strings.Contains(got, "graft: gate: gofmt not checked before the queue: ") {
		t.Errorf("stderr = %q", got)
	}
}

func TestGatePreQueueChangedListErrorRecorded(t *testing.T) {
	r, _ := preQueueFakeGo(t, "clean")
	if err := os.WriteFile(filepath.Join(r.Root, ".git", "index"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	r.Stderr = &stderr
	step := gateStep{builtin: true, step: config.Step{Argv: []string{"go", "fix", "-diff", "./..."}, Source: "go fix -diff ./..."}}
	if !isBuiltinGoFixDiff(step.step) {
		t.Fatalf("not a built-in go fix step: %+v", step)
	}
	f := &frame{task: stats.GateTask}
	r.frames = append(r.frames, f)
	if err := r.preQueueGoChecks(context.Background(), []gateStep{step}, f); err != nil {
		t.Fatal(err)
	}
	if f.preQueueSkip != "error" {
		t.Errorf("pre_queue_skip = %q, want error", f.preQueueSkip)
	}
	if !strings.Contains(stderr.String(), "graft: gate: go fix not checked before the queue: listing changed files:") {
		t.Errorf("stderr = %q, want changed-file listing error", stderr.String())
	}
}

// A turn freed within the limit but seen only after it, behind a slow
// waiting notice, is still taken: preQueueTurn hands it back to unlock.
func TestGatePreQueueTurnTakenAtTheLimitIsReturned(t *testing.T) {
	r := preQueueRunner(t)
	oldTimeout := preQueueGoFixTimeout
	t.Cleanup(func() { preQueueGoFixTimeout = oldTimeout })
	preQueueGoFixTimeout = 100 * time.Millisecond
	oldDelay := preQueueWaitNoticeDelay
	t.Cleanup(func() { preQueueWaitNoticeDelay = oldDelay })
	preQueueWaitNoticeDelay = time.Millisecond
	oldWait := preQueueWaitContext
	t.Cleanup(func() { preQueueWaitContext = oldWait })
	waits := make(chan context.Context, 1)
	preQueueWaitContext = func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		waitCtx, cancel := oldWait(ctx, d)
		select {
		case waits <- waitCtx:
		default:
			t.Error("the wait for the turn was bounded twice")
		}
		return waitCtx, cancel
	}
	oldBusy := preQueueBusy
	t.Cleanup(func() { preQueueBusy = oldBusy })
	preQueueBusy = func(context.Context, *Runner) (string, error) { return "", nil }
	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	other := flock.New(path + ".prequeue.lock")
	if ok, err := other.TryLock(); err != nil || !ok {
		t.Fatalf("lock: %v %v", ok, err)
	}
	w := preQueueBlockingWriter{started: make(chan struct{}), resume: make(chan struct{})}
	r.Stderr = w
	type result struct {
		unlock func() error
		err    error
	}
	done := make(chan result, 1)
	go func() { u, err := r.preQueueTurn(context.Background()); done <- result{u, err} }()
	select {
	case <-w.started:
	case <-time.After(30 * time.Second):
		t.Fatal("waiting notice never started")
	}
	if err := other.Unlock(); err != nil {
		t.Fatal(err)
	}
	// The notice ends after the wait limit; the lock was free well before.
	var waitCtx context.Context
	select {
	case waitCtx = <-waits:
	case <-time.After(30 * time.Second):
		t.Fatal("preQueueTurn never bounded its wait for the turn")
	}
	select {
	case <-waitCtx.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the wait for the turn never reached its limit")
	}
	if !errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
		t.Fatalf("the wait for the turn ended by %v, not by its limit", waitCtx.Err())
	}
	close(w.resume)
	res := <-done
	if res.err != nil || res.unlock == nil {
		t.Fatalf("preQueueTurn = unlock %v, %v; want the taken turn", res.unlock != nil, res.err)
	}
	if err := res.unlock(); err != nil {
		t.Fatal(err)
	}
	probe := flock.New(path + ".prequeue.lock")
	if ok, err := probe.TryLock(); err != nil || !ok {
		t.Fatalf("turn not free after unlock: %v %v", ok, err)
	}
	if err := probe.Unlock(); err != nil {
		t.Fatal(err)
	}
}

// A turn taken while the context ends is given back: the next gate does not
// wait for a lock nobody uses.
func TestGatePreQueueCanceledCheckGivesTurnBack(t *testing.T) {
	r := preQueueRunner(t)
	oldBusy := preQueueBusy
	t.Cleanup(func() { preQueueBusy = oldBusy })
	preQueueBusy = func(context.Context, *Runner) (string, error) { return "", nil }
	path, err := loadLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.preQueueGoFix(ctx, nil, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("preQueueGoFix = %v, want context.Canceled", err)
	}
	probe := flock.New(path + ".prequeue.lock")
	if ok, err := probe.TryLock(); err != nil || !ok {
		t.Fatalf("turn still taken after a canceled check: %v %v", ok, err)
	}
	if err := probe.Unlock(); err != nil {
		t.Fatal(err)
	}
}
