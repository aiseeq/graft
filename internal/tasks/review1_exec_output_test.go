package tasks

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type reviewDelayedWriter struct {
	delay time.Duration
	bytes.Buffer
}

func (w *reviewDelayedWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	return w.Buffer.Write(p)
}

func TestReviewDelayedOutput(t *testing.T) {
	w := &reviewDelayedWriter{delay: 300 * time.Millisecond}
	cmd := exec.Command("sh", "-c", "printf sentinel")
	cmd.Stdout = w
	r := &Runner{}
	start := time.Now()
	if _, err := r.measureWithCapture(context.Background(), cmd, "probe", true, nil); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < w.delay {
		t.Fatalf("measure returned after %v, before output relay completed", elapsed)
	}
	if got := w.String(); got != "sentinel" {
		t.Fatalf("output = %q, want sentinel", got)
	}
}

func TestReviewDescendant(t *testing.T) {
	var out bytes.Buffer
	cmd := exec.Command("sh", "-c", "(sleep 0.3; printf descendant) & printf parent")
	cmd.Stdout = &out
	if _, err := (&Runner{}).measureWithCapture(context.Background(), cmd, "probe", true, nil); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "parentdescendant" {
		t.Fatalf("output = %q, want parentdescendant", got)
	}
}

func TestReviewOutputChild(t *testing.T) {
	mode := os.Getenv("REVIEW_OUTPUT_CHILD")
	if mode == "" {
		return
	}
	script := "head -c 16384 /dev/zero"
	if mode == "descendant" {
		script = "(sleep 0.3; printf descendant) & printf parent"
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.Stdout = os.Stdout
	_, err := (&Runner{}).measureWithCapture(context.Background(), cmd, "probe", true, nil)
	if err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

func TestReviewExitLosesOutput(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestReviewOutputChild$")
	cmd.Env = append(os.Environ(), "REVIEW_OUTPUT_CHILD=bytes")
	got, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 16384 {
		t.Fatalf("child output = %d bytes, want 16384", len(got))
	}
}

func TestReviewExitLosesDescendant(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestReviewOutputChild$")
	cmd.Env = append(os.Environ(), "REVIEW_OUTPUT_CHILD=descendant")
	got, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "parentdescendant" {
		t.Fatalf("child output = %q, want parentdescendant", got)
	}
}

type reviewBlockedWriter struct{}

func (reviewBlockedWriter) Write([]byte) (int, error) { select {} }

func TestReviewHostBlockedChild(t *testing.T) {
	if os.Getenv("REVIEW_HOST_BLOCKED") != "1" {
		return
	}
	cmd := exec.Command("sh", "-c", "printf x >&2")
	cmd.Stderr = reviewBlockedWriter{}
	released := make(chan struct{})
	r := &Runner{Stderr: io.Discard, hostLists: map[*exec.Cmd]*hostWrites{cmd: {}}}
	finished := make(chan error, 1)
	go func() {
		_, err := r.measureExec(context.Background(), cmd, "probe", nil, &frame{releaseAdmission: func() error {
			close(released)
			return nil
		}})
		finished <- err
	}()
	select {
	case <-released:
	case <-time.After(time.Second):
		os.Exit(4)
	}
	select {
	case <-finished:
		os.Exit(5)
	case <-time.After(100 * time.Millisecond):
		os.Exit(0)
	}
}

func TestReviewHostBlocked(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestReviewHostBlockedChild$")
	cmd.Env = append(os.Environ(), "REVIEW_HOST_BLOCKED=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("blocked host child failed: %v, output %s", err, out)
	}
}

func TestReviewTail(t *testing.T) {
	cmd := exec.Command("sh", "-c", "printf 'early\\n' >&2; sleep 0.05; printf 'final error reason\\n' >&2; exit 1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_, err := (&Runner{}).measureWithCapture(context.Background(), cmd, "probe", true, nil)
	if err == nil {
		t.Fatal("expected command failure")
	}
	if got := stderr.String(); !strings.Contains(got, "final error reason") {
		t.Fatalf("stderr tail lacks final reason: %q", got)
	}
}
