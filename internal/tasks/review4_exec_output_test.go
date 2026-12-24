package tasks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestReview4LaterSteps(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(map[bool]string{false: "step", true: "child"}[nested], func(t *testing.T) {
			m := newHeavyMachine(t, scopeRefused)
			step := config.Step{Argv: []string{"sh", "-c", "printf workload >/dev/null"}, Source: "work"}
			cfg := &config.Config{Tasks: map[string]*config.Task{"parent": {Heavy: true, Run: []config.Step{step, step}}}}
			if nested {
				cfg.Tasks["parent"].Run = []config.Step{step, {Task: "child", Source: "child"}}
				cfg.Tasks["child"] = &config.Task{Run: []config.Step{step}}
			}
			r := NewRunner(m.cache, cfg, io.Discard, io.Discard)
			t.Cleanup(func() { _ = r.Close() })
			r.noRepoName = true
			r.Load = m.runner(io.Discard).Load
			var releases, starts, unprotected atomic.Int32
			r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
				return loadgate.Admission{}, func() error { releases.Add(1); return nil }, nil
			}
			r.stepStarted = func() {
				if starts.Add(1) == 2 && releases.Load() != 0 {
					unprotected.Store(1)
				}
			}
			err := r.Run(t.Context(), "parent", nil)
			t.Logf("starts=%d releases=%d unprotected=%d err=%v", starts.Load(), releases.Load(), unprotected.Load(), err)
			if err != nil || starts.Load() != 2 || unprotected.Load() != 0 || releases.Load() != 1 {
				t.Error("later steps must share one admission until the task ends")
			}
		})
	}
}

func TestReview4TaskLeaveError(t *testing.T) {
	p := newPCFirst(t)
	step := config.Step{Argv: []string{"sh", "-c", "printf FIRST"}, Source: "first"}
	cfg := &config.Config{Tasks: map[string]*config.Task{"two": {Heavy: true, Run: []config.Step{step}}}}
	r := p.runner(cfg, io.Discard, io.Discard)
	r.hostWroteMemory = map[string]string{r.hostWroteKey(step, cfg.Tasks["two"]): WhyHostWrote + "first.out"}
	fail := errors.New("release sentinel")
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { return fail }, nil
	}
	err := r.Run(t.Context(), "two", nil)
	t.Logf("Run error=%v", err)
	if !errors.Is(err, fail) {
		t.Error("release error lost")
	}
}

type review4SwitchWriter struct {
	blocked atomic.Bool
	entered chan struct{}
	resume  chan struct{}
}

func (w *review4SwitchWriter) Write(p []byte) (int, error) {
	if w.blocked.Load() {
		select {
		case w.entered <- struct{}{}:
		default:
		}
		<-w.resume
	}
	return len(p), nil
}

func newBlockedOutput() *review4SwitchWriter {
	w := &review4SwitchWriter{entered: make(chan struct{}, 1), resume: make(chan struct{})}
	w.blocked.Store(true)
	return w
}

func TestReview4WarningBlocksLeave(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	const cg = "/user.slice/user-1000.slice/user@1000.service/app.slice/work.scope"
	m.write(t, "cgroup"+cg+"/pids.events", "max 0\n")
	old := configureHeavy
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{Ceiling: 1 << 30, Scope: "probe.scope", Own: true}, nil
	}
	defer func() { configureHeavy = old }()
	w := &review4SwitchWriter{entered: make(chan struct{}, 1), resume: make(chan struct{})}
	r := m.runner(w)
	released := make(chan struct{})
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { close(released); return nil }, nil
	}
	marker := filepath.Join(t.TempDir(), "ended")
	r.stepStarted = func() { w.blocked.Store(true) }
	done := make(chan error, 1)
	go func() {
		done <- r.Exec(t.Context(), m.cache, []string{"sh", "-c", "printf 'max 1\\n' > \"$1\"; printf ended > \"$2\"", "sh", filepath.Join(m.procRoot, "cgroup"+cg, "pids.events"), marker}, true, false)
	}()
	select {
	case <-w.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("warning did not reach writer")
	}
	_, statErr := os.Stat(marker)
	if statErr != nil {
		t.Errorf("missing command marker: %v", statErr)
	}
	select {
	case <-released:
		t.Log("released before warning unblocked")
	default:
		t.Errorf("admission held: command marker stat=%v", statErr)
	}
	close(w.resume)
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// Echo each write back to the child so read can establish an arrival order
// across two independent pipes. Echo before dst, which may block until exit.
func hostSharedCommand(t *testing.T, dst io.Writer, script string) *exec.Cmd {
	t.Helper()
	in, echo, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); echo.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	shared := io.MultiWriter(echo, dst)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, shared, shared
	return cmd
}

const hostSharedPairs = `for i in $(seq 1 1000); do
	printf 'O%04d\n' "$i"; read -r out
	printf 'E%04d\n' "$i" >&2; read -r err
done`

func TestReview4HostShared(t *testing.T) {
	var b bytes.Buffer
	cmd := hostSharedCommand(t, &b, hostSharedPairs)
	r := &Runner{Stderr: io.Discard, hostLists: map[*exec.Cmd]*hostWrites{cmd: {}}}
	_, err := r.measureWithCapture(t.Context(), cmd, "probe", true, nil)
	var want bytes.Buffer
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&want, "O%04d\nE%04d\n", i, i)
	}
	t.Logf("got=%d want=%d err=%v", b.Len(), want.Len(), err)
	if err != nil || !bytes.Equal(b.Bytes(), want.Bytes()) {
		t.Error("shared output differs")
	}
}

func TestReview4NoReserveStats(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	r := m.runner(io.Discard)
	f := &frame{task: "synthetic", start: time.Now()}
	r.frames = []*frame{f}
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	leave, err := r.enterHeavy(t.Context(), "synthetic", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = leave(); err != nil {
		t.Fatal(err)
	}
	r.Stats = stats.NewRecorder(io.Discard)
	r.end(f, nil)
	rec, ok := r.Stats.LastTask(f.task)
	if !ok || rec.ReserveCores != 0 || rec.ReserveS != 0 || rec.ReserveEnd != "" {
		t.Errorf("task without a reserve: %+v, recorded %t", rec, ok)
	}
}

// Exercise exec's own pipe with all three consumers of the filtered stream.
func TestReviewHostSharedExec(t *testing.T) {
	var visible, remote bytes.Buffer
	var records []heldRecord
	cmd := hostSharedCommand(t, &visible, hostSharedPairs+`
 printf '\036graft-host-wrote:/remote/a\nlast error\n' >&2; exit 1`)
	f := &frame{remote: true}
	host := &hostWrites{}
	r := &Runner{Stderr: io.Discard, frames: []*frame{f}, remoteHeavy: &config.RemoteHeavy{Host: "probe"}, heldRecords: &records, hostLists: map[*exec.Cmd]*hostWrites{cmd: host}}
	_, err := r.measureExec(t.Context(), cmd, "probe", &remote, f)
	var want, wantRemote bytes.Buffer
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&want, "O%04d\nE%04d\n", i, i)
		fmt.Fprintf(&wantRemote, "E%04d\n", i)
	}
	want.WriteString("last error\n")
	wantRemote.WriteString("last error\n")
	if err == nil || !bytes.Equal(visible.Bytes(), want.Bytes()) || !bytes.Equal(remote.Bytes(), wantRemote.Bytes()) {
		t.Fatalf("visible=%d want=%d remote=%d want=%d err=%v", visible.Len(), want.Len(), remote.Len(), wantRemote.Len(), err)
	}
	if len(host.files) != 1 || host.files[0] != "/remote/a" || len(records) != 1 || !strings.Contains(records[0].reason, "last error") || strings.Contains(records[0].reason, "graft-host-wrote") {
		t.Fatalf("markers %q records %+v", host.files, records)
	}
}

func TestReviewExecLeaveError(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%t", fallback), func(t *testing.T) {
			m := newHeavyMachine(t, scopeRefused)
			r := m.runner(io.Discard)
			if fallback {
				p := newPCFirst(t)
				writeTestFile(t, p.broken, "")
				r = p.runner(&config.Config{}, io.Discard, io.Discard)
			}
			fail := errors.New("release sentinel")
			releases := 0
			r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
				return loadgate.Admission{}, func() error { releases++; return fail }, nil
			}
			err := r.Exec(t.Context(), r.Root, []string{"sh", "-c", "exit 7"}, true, false)
			var exit *exec.ExitError
			if !errors.Is(err, fail) || strings.Count(err.Error(), fail.Error()) != 1 || !errors.As(err, &exit) || exit.ExitCode() != 7 || releases != 1 {
				t.Fatalf("releases %d err %v", releases, err)
			}
		})
	}
}
