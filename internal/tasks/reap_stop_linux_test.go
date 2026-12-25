//go:build linux

package tasks

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// TestTaskConfirmChecksNoNewPrivs tests the default refusal with a synthetic
// setuid file. It never executes sudo and runs no_new_privs in a child only.
func TestTaskConfirmChecksNoNewPrivs(t *testing.T) {
	const child = "GRAFT_TEST_TASK_CONFIRM_NNP"
	if os.Getenv(child) == "1" {
		r := NewRunner(t.TempDir(), &config.Config{Tasks: map[string]*config.Task{
			"projectA": {Confirm: "sudo", Run: []config.Step{{Argv: []string{"/bin/true"}}}},
		}}, io.Discard, io.Discard)
		defer r.Close()
		r.ConfirmTask = func(context.Context, string, io.Writer) error {
			t.Fatal("confirmation was called under no_new_privs")
			return nil
		}
		err := r.Run(context.Background(), "projectA", nil)
		if err == nil || !strings.Contains(err.Error(), "no_new_privs") || !strings.Contains(err.Error(), "outside the sandbox") {
			t.Fatalf("refusal: %v", err)
		}
		return
	}
	if os.Geteuid() == 0 {
		t.Skip("root needs no sudo")
	}
	setpriv, err := exec.LookPath("setpriv")
	if err != nil {
		t.Skipf("setpriv unavailable: %v", err)
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "sudo")
	if err := os.WriteFile(fake, []byte("synthetic executable; never run"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fake, os.ModeSetuid|0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(setpriv, "--no-new-privs", os.Args[0], "-test.run=^TestTaskConfirmChecksNoNewPrivs$", "-test.count=1")
	cmd.Env = append(os.Environ(), child+"=1", "PATH="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sandboxed child: %v\n%s", err, out)
	}
}

// A local step that succeeded is not failed by a daemon it started that
// left its session holding the step's output pipe: Wait gives up on the
// pipe after the wait, and the step counts as passed.
func TestDaemonHoldingPipeDoesNotFailStep(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the wait for the output pipe")
	}
	oldGrace := localStopGrace
	localStopGrace = 80 * time.Millisecond
	defer func() { localStopGrace = oldGrace }()
	dir := t.TempDir()
	cmd := exec.CommandContext(context.Background(), "sh", "-c", `setsid sleep 30 & echo $! > "$1/daemon"`, "sh", dir)
	r := &Runner{}
	r.stopLocalCommand(cmd, true)
	_, err := r.measureWithReason(context.Background(), cmd, "step", true, true, nil, nil, nil, true)
	data, rerr := os.ReadFile(filepath.Join(dir, "daemon"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	daemon, perr := strconv.Atoi(strings.TrimSpace(string(data)))
	if perr != nil {
		t.Fatal(perr)
	}
	if argv, cerr := proc.Cmdline(daemon); cerr == nil && strings.Join(argv, " ") == "sleep 30" {
		if kerr := akitproc.SignalDescendant(daemon, syscall.SIGKILL); kerr != nil && !errors.Is(kerr, os.ErrProcessDone) {
			t.Error(kerr)
		}
	}
	if err != nil {
		t.Fatalf("the step that exited 0 failed: %v", err)
	}
}

// burnEnv makes the test binary a command that takes burnCPU of CPU time and
// leaves files in /dev/shm behind.
const burnEnv = "GRAFT_TEST_BURN"

const burnCPU = time.Second

// In init: TestMain writes to directories a sandbox has read-only.
func init() {
	if os.Getenv(burnEnv) == "" {
		return
	}
	// A sandbox's pid 1 frees them as it ends, which keeps it from ending at once.
	if err := os.WriteFile("/dev/shm/held", make([]byte, 64<<20), 0o600); err != nil {
		panic(err)
	}
	for {
		user, system, err := stats.ProcessCPU()
		if err != nil {
			panic(err)
		}
		if user+system >= burnCPU.Seconds() {
			os.Exit(0)
		}
	}
}

// What a command took in a sandbox is in its record once: bwrap ends without
// waiting for the sandbox's pid 1, which holds it.
func TestStepRecordsCPUOfSandbox(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skipf("no bwrap: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	box := []string{bwrap, "--unshare-all", "--unshare-user", "--die-with-parent", "--new-session",
		"--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--"}
	if out, err := exec.Command(box[0], append(box[1:], "true")...).CombinedOutput(); err != nil {
		// Its own words, and no command's: a container or a policy forbids it
		// the namespaces.
		if strings.HasPrefix(string(out), "bwrap: ") {
			t.Skipf("no sandbox can be made here: %s", out)
		}
		t.Fatalf("starting a sandbox: %v: %s", err, out)
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	r := &Runner{
		Root: t.TempDir(), Stats: stats.NewRecorder(io.Discard), Stdout: io.Discard, Stderr: os.Stderr,
		frames: []*frame{{task: stats.GateTask}}, noRepoName: true,
	}
	cmd := exec.CommandContext(t.Context(), box[0], append(box[1:], exe)...)
	cmd.Env = append(os.Environ(), burnEnv+"=1")
	r.stopLocalCommand(cmd, true)
	if _, err := r.measureWithReason(t.Context(), cmd, "sandbox", true, true, nil, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	records, _, err := stats.Load(path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %+v, want one step", records)
	}
	if got := records[0].UserS + records[0].SysS; got < .8*burnCPU.Seconds() || got > 1.8*burnCPU.Seconds() {
		t.Fatalf("recorded CPU = %.3fs, want about %v", got, burnCPU)
	}
}
