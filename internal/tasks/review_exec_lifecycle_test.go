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
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
)

func TestR2ActualRecordedTail(t *testing.T) {
	var records []heldRecord
	dest := reviewDelayedWriter{delay: 100 * time.Millisecond}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "printf 'early\\n' >&2; sleep .05; printf 'final error reason\\n' >&2; exit 1")
	cmd.Stderr = &dest
	r := &Runner{frames: []*frame{{}}, heldRecords: &records}
	_, err := r.measureExec(t.Context(), cmd, "probe", nil, r.frames[0])
	t.Logf("err=%v records=%+v", err, records)
	if err == nil || len(records) != 1 || !bytes.Contains([]byte(records[0].reason), []byte("final error reason")) {
		t.Fatal("recorded reason lacks the late tail")
	}
}

func TestR2ExecWaitsForCommand(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	r := m.runner(io.Discard)
	r.Stdout = io.Discard
	var count atomic.Int32
	released := make(chan struct{})
	started := make(chan struct{})
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { count.Add(1); close(released); return nil }, nil
	}
	r.stepStarted = func() { close(started) }
	done := make(chan error, 1)
	go func() {
		done <- r.Exec(t.Context(), m.cache, []string{"sh", "-c", "sleep .3; printf done"}, true, false)
	}()
	<-started
	select {
	case <-released:
		t.Fatal("released during command")
	case <-time.After(100 * time.Millisecond):
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if count.Load() != 1 {
		t.Fatalf("release count %d", count.Load())
	}
	t.Logf("release count=%d", count.Load())
}

func TestR2ExecWaitsForProcessGroup(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	r := m.runner(io.Discard)
	r.Stdout = io.Discard
	released := make(chan struct{})
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { close(released); return nil }, nil
	}
	d := t.TempDir()
	parent := d + "/parent"
	child := d + "/child"
	done := make(chan error, 1)
	go func() {
		const script = `
(trap 'sleep .3; printf child > "$1"; exit' TERM
 printf ready > "$3"
 while :; do sleep .05; done) &
while [ ! -f "$3" ]; do sleep .01; done
printf parent > "$2"`
		done <- r.Exec(t.Context(), m.cache, []string{"sh", "-c", script, "sh", child, parent, d + "/ready"}, true, false)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(parent); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("parent did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-released:
		t.Fatal("released before descendant exited")
	case <-time.After(100 * time.Millisecond):
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(child); err != nil {
		t.Fatalf("child had not finished: %v", err)
	}
	select {
	case <-released:
	default:
		t.Fatal("admission not released")
	}
	t.Log("released after descendant finished")
}

func TestR2ExecCommandSignal(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	rd, wr, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	defer rd.Close()
	defer wr.Close()
	r := m.runner(io.Discard)
	r.Stdout = wr
	var count atomic.Int32
	released := make(chan struct{})
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { count.Add(1); close(released); return nil }, nil
	}
	done := make(chan error, 1)
	go func() {
		done <- r.Exec(t.Context(), m.cache, []string{"sh", "-c", "head -c 8192 /dev/zero; kill -TERM $$"}, true, false)
	}()
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("admission held after SIGTERM")
	}
	if _, err := io.CopyN(io.Discard, rd, 8192); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Logf("err=%v release count=%d", err, count.Load())
		if err == nil {
			t.Fatal("signal lost")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("exec did not finish")
	}
	if count.Load() != 1 {
		t.Fatalf("release count=%d", count.Load())
	}
}

func TestReviewNestedSynthetic(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	permit := make(chan struct{}, 1)
	permit <- struct{}{}
	admit := func(ctx context.Context, _ string) (loadgate.Admission, func() error, error) {
		select {
		case <-ctx.Done():
			return loadgate.Admission{}, nil, ctx.Err()
		case <-permit:
			return loadgate.Admission{}, func() error { permit <- struct{}{}; return nil }, nil
		}
	}
	rd, wr, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	defer rd.Close()
	defer wr.Close()
	outer := m.runner(io.Discard)
	outer.Stdin = rd
	outer.Stdout = io.Discard
	outer.admitTask = admit
	started := make(chan struct{})
	outer.stepStarted = func() { close(started) }
	done := make(chan error, 1)
	go func() { done <- outer.Exec(t.Context(), m.cache, []string{"sh", "-c", "read x"}, true, false) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("outer failed: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("outer did not start")
	}
	inner := m.runner(io.Discard)
	inner.Stdout = io.Discard
	inner.admitTask = admit
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	err := inner.Exec(ctx, m.cache, []string{"sh", "-c", "printf inner"}, true, false)
	wr.Close()
	<-done
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("inner exec while busy: %v", err)
	}
}

func TestR3LeaveOnceDoesNotReleaseNewAdmission(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	r := m.runner(io.Discard)
	var admitted, released atomic.Int32
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		admitted.Add(1)
		return loadgate.Admission{}, func() error { released.Add(1); return nil }, nil
	}
	first, e := r.enterHeavy(t.Context(), "first", "", "")
	if e != nil {
		t.Fatal(e)
	}
	if e = first(); e != nil {
		t.Fatal(e)
	}
	second, e := r.enterHeavy(t.Context(), "second", "", "")
	if e != nil {
		t.Fatal(e)
	}
	if e = first(); e != nil {
		t.Fatal(e)
	}
	t.Logf("after repeated leave: admitted=%d released=%d heavy=%d", admitted.Load(), released.Load(), r.heavy)
	if released.Load() != 1 || r.heavy != 1 {
		t.Error("repeated leave damaged new admission")
	}
	if e = second(); e != nil {
		t.Fatal(e)
	}
	if released.Load() != 2 || r.heavy != 0 {
		t.Errorf("final released=%d heavy=%d", released.Load(), r.heavy)
	}
}

func TestR3ManyHostMarkers(t *testing.T) {
	var dest bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "printf 'actual failure\\n' >&2; i=0; while [ $i -lt 15 ]; do printf '\\036graft-host-wrote:/remote/generated-file\\n' >&2; i=$((i+1)); done; exit 1")
	cmd.Stderr = &dest
	var records []heldRecord
	r := &Runner{Stderr: io.Discard, frames: []*frame{{}}, heldRecords: &records, hostLists: map[*exec.Cmd]*hostWrites{cmd: {}}}
	_, err := r.measureWithCapture(t.Context(), cmd, "probe", true, nil)
	if err == nil || len(records) != 1 {
		t.Fatalf("err=%v records=%d", err, len(records))
	}
	t.Logf("reason=%q visible=%q", records[0].reason, dest.String())
	if !strings.Contains(records[0].reason, "actual failure") || strings.Contains(records[0].reason, "graft-host-wrote") || dest.String() != "actual failure\n" || len(r.hostLists[cmd].files) != 15 {
		t.Error("reason lost or polluted")
	}
}

func TestR2BlockedRelayCloseCleanup(t *testing.T) {
	fd0, _ := os.ReadDir("/proc/self/fd")
	g0 := runtime.NumGoroutine()
	for range 10 {
		rd, wr, e := os.Pipe()
		if e != nil {
			t.Fatal(e)
		}
		if _, e = unix.FcntlInt(wr.Fd(), unix.F_SETPIPE_SZ, 4096); e != nil {
			t.Fatal(e)
		}
		cmd := exec.CommandContext(t.Context(), "sh", "-c", "head -c 8192 /dev/zero")
		cmd.Stdout = wr
		released := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, e := (&Runner{}).measureExec(t.Context(), cmd, "probe", nil, &frame{releaseAdmission: func() error { close(released); return nil }})
			done <- e
		}()
		select {
		case <-released:
		case <-time.After(3 * time.Second):
			t.Fatal("process not completed")
		}
		select {
		case <-done:
			t.Fatal("relay did not block")
		default:
		}
		rd.Close()
		select {
		case err := <-done:
			if !errors.Is(err, unix.EPIPE) {
				t.Fatalf("closed reader: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("relay did not finish after closing reader")
		}
		wr.Close()
	}
	time.Sleep(100 * time.Millisecond) //nolint:test-fixed-sleep-before-assert // The test allows asynchronous pipe cleanup to settle before measuring process resources.
	fd1, _ := os.ReadDir("/proc/self/fd")
	g1 := runtime.NumGoroutine()
	t.Logf("fds %d->%d goroutines %d->%d", len(fd0), len(fd1), g0, g1)
	if len(fd1) > len(fd0)+1 || g1 > g0+1 {
		t.Fatal("relay or fd leak")
	}
}

func TestR2FlushAfterRelease(t *testing.T) {
	w := newBlockedOutput()
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "printf '\\036g' >&2")
	cmd.Stderr = w
	released := make(chan struct{})
	done := make(chan error, 1)
	r := &Runner{Stderr: io.Discard, hostLists: map[*exec.Cmd]*hostWrites{cmd: {}}}
	go func() {
		_, e := r.measureExec(t.Context(), cmd, "probe", nil, &frame{releaseAdmission: func() error { close(released); return nil }})
		done <- e
	}()
	select {
	case <-w.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("host flush did not write")
	}
	select {
	case <-released:
	default:
		t.Error("flush blocked before release")
	}
	select {
	case <-done:
		t.Error("returned before flush finished")
	default:
	}
	close(w.resume)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
}

// The same blocked writer delays a task's completion, including a dependency
// or a host step, but must not delay release of a local exec retry.
func TestReviewBlockedWriter(t *testing.T) {
	for _, mode := range []string{"dependency", "remote step", "fallback exec"} {
		t.Run(mode, func(t *testing.T) {
			w := newBlockedOutput()
			marker := filepath.Join(t.TempDir(), "ended")
			step := config.Step{Argv: []string{"sh", "-c", `printf output; printf ended > "$1"`, "sh", marker}, Source: "output"}
			parent := config.Step{Argv: []string{"sh", "-c", "printf parent >/dev/null"}, Source: "parent"}
			cfg := &config.Config{Tasks: map[string]*config.Task{
				"parent": {Heavy: true, Deps: []string{"dep"}, Run: []config.Step{parent}},
				"dep":    {Run: []config.Step{step}},
			}}
			m := newHeavyMachine(t, scopeRefused)
			r := NewRunner(m.cache, cfg, w, io.Discard)
			r.noRepoName = true
			r.Load = m.runner(io.Discard).Load
			if mode == "fallback exec" {
				p := newPCFirst(t)
				writeTestFile(t, p.broken, "")
				r = p.runner(&config.Config{}, w, io.Discard)
			}
			released := make(chan struct{})
			r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
				return loadgate.Admission{}, func() error { close(released); return nil }, nil
			}
			done := make(chan error, 1)
			go func() {
				switch mode {
				case "dependency":
					done <- r.Run(t.Context(), "parent", nil)
				case "remote step":
					f := &frame{remote: true}
					r.frames = []*frame{f}
					r.remoteHeavy = &config.RemoteHeavy{Host: "probe"}
					leave, err := r.enterHeavy(t.Context(), "remote-step", "", "")
					if err != nil {
						done <- err
						return
					}
					cmd := exec.CommandContext(t.Context(), step.Argv[0], step.Argv[1:]...)
					cmd.Stdout = w
					_, err = r.measureWithCapture(t.Context(), cmd, step.Source, true, nil)
					done <- errors.Join(err, leave())
				case "fallback exec":
					done <- r.Exec(t.Context(), r.Root, step.Argv, true, false)
				}
			}()
			select {
			case <-w.entered:
			case err := <-done:
				t.Fatalf("returned before writing: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("no output")
			}
			for range 300 {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Error(err)
			}
			if mode == "fallback exec" {
				select {
				case <-released:
				case <-time.After(4 * time.Second):
					t.Error("exec retained admission")
				}
			} else {
				select {
				case <-released:
					t.Error("task released early")
				default:
				}
			}
			close(w.resume)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			select {
			case <-released:
			default:
				t.Error("admission not released")
			}
		})
	}
}

// Use the real loadgate records in an isolated synthetic machine. The
// observer starts before Wait, so even a very short-lived command is covered.
func TestReviewBlockedExecReleasesLiveRecords(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	w := newBlockedOutput()
	r := m.runner(io.Discard)
	r.Stdout = w
	r.stepStarted = func() {
		reserves, admitted := m.records(t)
		if len(reserves) != 0 || len(admitted) != 1 {
			t.Errorf("at start: reserves %v, admissions %v; want only one live admission", reserves, admitted)
		}
	}
	done := make(chan error, 1)
	go func() { done <- r.Exec(t.Context(), m.cache, []string{"sh", "-c", "printf payload"}, true, false) }()
	select {
	case <-w.entered:
	case err := <-done:
		t.Fatalf("exec ended before writing: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("command did not write")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		reserves, admitted := m.records(t)
		if len(reserves)+len(admitted) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("held while blocked: %v %v", reserves, admitted)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("exec returned before delivery: %v", err)
	default:
	}
	close(w.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestR3OutputError(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "printf output")
	cmd.Stdout = r2FailWriter{}
	_, err := (&Runner{}).measureExec(t.Context(), cmd, "probe", nil, &frame{})
	if err == nil || !strings.Contains(err.Error(), "synthetic destination failure") {
		t.Fatalf("missing relay error: %v", err)
	}
}

func TestR2Order(t *testing.T) {
	var want bytes.Buffer
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&want, "O%04d\nE%04d\n", i, i)
	}
	for range 3 {
		var got bytes.Buffer
		cmd := exec.CommandContext(t.Context(), "sh", "-c", `i=1; while [ "$i" -le 1000 ]; do printf 'O%04d\n' "$i"; printf 'E%04d\n' "$i" >&2; i=$((i+1)); done`)
		cmd.Stdout, cmd.Stderr = &got, &got
		_, err := (&Runner{}).measureExec(t.Context(), cmd, "probe", nil, &frame{})
		if err != nil || !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("shared output out of order (%d of %d bytes): %v", got.Len(), want.Len(), err)
		}
	}
}

// WaitDelay applies to os/exec's pipes. An exec relay must outlive it.
func TestReviewExecLateDescendant(t *testing.T) {
	var got bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "(sleep .3; printf descendant) & printf parent")
	cmd.WaitDelay = 50 * time.Millisecond
	cmd.Stdout = &got
	_, err := (&Runner{}).measureExec(t.Context(), cmd, "probe", nil, &frame{})
	if err != nil || got.String() != "parentdescendant" {
		t.Fatalf("got %q, err %v", got.String(), err)
	}
}
