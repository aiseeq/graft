package tasks

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
)

func TestExecHeavyReleasesAdmissionWhenOutputPipeIsBlocked(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	reader, writer := smallPipe(t)
	blockedOutput := fillPipe(t, writer)

	admitted := filepath.Join(t.TempDir(), "synthetic.admitted")
	if err := os.WriteFile(admitted, []byte("exec"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := m.runner(os.Stderr)
	r.Stdout = writer
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { return os.Remove(admitted) }, nil
	}
	done := make(chan error, 1)
	go func() {
		done <- r.Exec(context.Background(), t.TempDir(), []string{"sh", "-c", "printf x"}, true, false)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timedOut := false
	finished := false
	var completed <-chan error = done
	for !timedOut {
		if _, err := os.Stat(admitted); os.IsNotExist(err) {
			break
		}
		select {
		case err := <-completed:
			if err != nil {
				t.Fatalf("Exec: %v", err)
			}
			finished = true
			completed = nil
		case <-ticker.C:
		case <-ctx.Done():
			timedOut = true
		}
	}
	_, statErr := os.Stat(admitted)
	heldBeforeUnblock := statErr == nil
	if !finished {
		select {
		case err := <-completed:
			t.Fatalf("Exec returned before blocked output was consumed: %v", err)
		default:
		}
	}
	// The output relay must still deliver every byte after admission is released.
	type readResult struct {
		n   int
		err error
	}
	output := make(chan readResult, 1)
	go func() {
		data := make([]byte, len(blockedOutput)+1)
		n, err := io.ReadFull(reader, data)
		if err == nil && !bytes.Equal(data[:len(blockedOutput)], blockedOutput) {
			err = errors.New("blocked output prefix changed")
		} else if err == nil && data[len(blockedOutput)] != 'x' {
			err = errors.New("child output changed")
		}
		output <- readResult{n: n, err: err}
	}()
	if _, err := os.Stat(admitted); !os.IsNotExist(err) {
		if timedOut {
			t.Fatalf("admitted file %s is still held while output is blocked", admitted)
		}
		t.Fatalf("admitted file remains: stat err = %v", err)
	}
	if timedOut && heldBeforeUnblock {
		t.Fatalf("admitted file %s is still held while output is blocked", admitted)
	}
	if !finished {
		select {
		case err := <-completed:
			if err != nil {
				t.Fatalf("Exec after draining output pipe: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Exec did not finish after draining the output pipe")
		}
	}
	select {
	case result := <-output:
		if result.err != nil || result.n != len(blockedOutput)+1 {
			t.Fatalf("delivered output = %d bytes, err %v; want %d", result.n, result.err, len(blockedOutput)+1)
		}
	case <-time.After(time.Second):
		t.Fatal("output relay did not finish after the reader closed")
	}
}

func TestExecHeavyFallbackReleasesAdmissionWhenOutputPipeIsBlocked(t *testing.T) {
	p := newPCFirst(t)
	if err := os.WriteFile(p.broken, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	reader, writer := smallPipe(t)
	blockedOutput := fillPipe(t, writer)
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, writer, &stderr)
	released := make(chan struct{})
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		p.admitted++
		return loadgate.Admission{}, func() error { close(released); return nil }, nil
	}
	done := make(chan error, 1)
	go func() {
		done <- r.Exec(context.Background(), p.root, []string{"sh", "-c", "printf x"}, true, false)
	}()

	select {
	case <-released:
	case err := <-done:
		t.Fatalf("Exec returned before draining blocked output: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("fallback exec admission remained held while output was blocked")
	}
	select {
	case err := <-done:
		t.Fatalf("Exec returned before draining blocked output: %v", err)
	default:
	}
	if p.admitted != 1 {
		t.Fatalf("local fallback admissions = %d, want 1", p.admitted)
	}
	if !strings.Contains(stderr.String(), "hostA path broken:") {
		t.Fatalf("remote refusal did not trigger local fallback:\n%s", stderr.String())
	}
	data := make([]byte, len(blockedOutput)+1)
	if n, err := io.ReadFull(reader, data); err != nil || n != len(data) {
		t.Fatalf("drained %d output bytes, err %v; want %d", n, err, len(data))
	}
	if !bytes.Equal(data[:len(blockedOutput)], blockedOutput) || data[len(blockedOutput)] != 'x' {
		t.Fatalf("drained output = %q; want blocked prefix followed by child output", data)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Exec after draining output: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish after draining output")
	}
}

// fillPipe makes the relay block in its destination without depending on the
// capacity of the separate pipe between exec.Cmd and the relay.
func fillPipe(t *testing.T, writer *os.File) []byte {
	t.Helper()
	blocked := bytes.Repeat([]byte{'b'}, 4096)
	if n, err := writer.Write(blocked); err != nil || n != len(blocked) {
		t.Fatalf("fill output pipe: wrote %d bytes, err %v", n, err)
	}
	return blocked
}

// smallPipe returns a pipe whose buffer holds 4 KiB, so a writer of more
// blocks until the reader drains it; both ends close when the test ends.
func smallPipe(t *testing.T) (reader, writer *os.File) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	if _, err := unix.FcntlInt(writer.Fd(), unix.F_SETPIPE_SZ, 4096); err != nil {
		t.Fatal(err)
	}
	return reader, writer
}
