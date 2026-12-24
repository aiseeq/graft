package tasks

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/loadgate"
)

func TestR2Large(t *testing.T) {
	var out, stderr bytes.Buffer
	cmd := exec.Command("sh", "-c", "head -c 3000000 /dev/zero; head -c 3000000 /dev/zero >&2")
	cmd.Stdout, cmd.Stderr = &out, &stderr
	_, err := (&Runner{}).measureWithCapture(context.Background(), cmd, "probe", true, nil)
	if err != nil || out.Len() != 3000000 || stderr.Len() != 3000000 {
		t.Fatalf("out=%d stderr=%d err=%v", out.Len(), stderr.Len(), err)
	}
}
func TestR2RelayCleanup(t *testing.T) {
	beforeFD, _ := os.ReadDir("/proc/self/fd")
	beforeG := runtime.NumGoroutine()
	for range 20 {
		r, w, _ := os.Pipe()
		cmd := exec.Command("sh", "-c", "head -c 8192 /dev/zero")
		cmd.Stdout = w
		done := make(chan error, 1)
		go func() {
			_, e := (&Runner{}).measureWithCapture(context.Background(), cmd, "probe", true, nil)
			done <- e
		}()
		buf := make([]byte, 8192)
		if _, e := io.ReadFull(r, buf); e != nil {
			t.Fatal(e)
		}
		if e := <-done; e != nil {
			t.Fatal(e)
		}
		r.Close()
		w.Close()
	}
	time.Sleep(100 * time.Millisecond) //nolint:test-fixed-sleep-before-assert // The test allows asynchronous pipe cleanup to settle before measuring process resources.
	afterFD, _ := os.ReadDir("/proc/self/fd")
	afterG := runtime.NumGoroutine()
	t.Logf("fds %d -> %d goroutines %d -> %d", len(beforeFD), len(afterFD), beforeG, afterG)
	if len(afterFD) > len(beforeFD)+1 || afterG > beforeG+1 {
		t.Fatal("leak")
	}
}
func TestR2ExecCancellation(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	rd, wr, _ := os.Pipe()
	defer rd.Close()
	defer wr.Close()
	r := m.runner(io.Discard)
	r.Stdout = wr
	var releases atomic.Int32
	released := make(chan struct{})
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { releases.Add(1); close(released); return nil }, nil
	}
	started := make(chan struct{})
	r.stepStarted = func() { close(started) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Exec(ctx, m.cache, []string{"sh", "-c", "head -c 8192 /dev/zero; sleep 30"}, true, false)
	}()
	<-started
	select {
	case <-released:
		t.Fatal("released before cancellation")
	default:
	}
	cancel()
	select {
	case <-released:
	case <-time.After(15 * time.Second):
		t.Fatal("not released after cancel")
	}
	go io.CopyN(io.Discard, rd, 8192)
	select {
	case err := <-done:
		t.Logf("cancel err=%v releases=%d", err, releases.Load())
	case <-time.After(5 * time.Second):
		t.Fatal("not done after drain")
	}
	if releases.Load() != 1 {
		t.Fatalf("released %d times", releases.Load())
	}
}
func TestR2TailReason(t *testing.T) {
	var errbuf bytes.Buffer
	cmd := exec.Command("sh", "-c", "printf 'early\\n' >&2; sleep .05; printf 'final error reason\\n' >&2; exit 1")
	cmd.Stderr = &errbuf
	var got string
	r := &Runner{}
	r.frames = []*frame{{}}
	_, err := r.measureWithReason(context.Background(), cmd, "probe", true, true, nil, func() string { got = errbuf.String(); return "" }, nil, false)
	t.Logf("reason source observed %q err=%v", got, err)
	if !bytes.Contains([]byte(got), []byte("final error reason")) {
		t.Fatal("late output missing")
	}
}
func TestR2SharedWriterOrder(t *testing.T) {
	var b bytes.Buffer
	cmd := exec.Command("sh", "-c", "for i in $(seq 1 1000); do printf 'O%04d\\n' $i; printf 'E%04d\\n' $i >&2; done")
	cmd.Stdout = &b
	cmd.Stderr = &b
	_, err := (&Runner{}).measureWithCapture(context.Background(), cmd, "probe", true, nil)
	t.Logf("len=%d err=%v", b.Len(), err)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&want, "O%04d\nE%04d\n", i, i)
	}
	if !bytes.Equal(b.Bytes(), want.Bytes()) {
		t.Fatalf("got %d shared output bytes, want %d in command order", b.Len(), want.Len())
	}
}
