package tasks

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestReview7SharedReason(t *testing.T) {
	for _, mode := range []string{"step", "exec"} {
		for name, out := range map[string]string{"short": "ordinary stdout\n", "large": strings.Repeat("x", 70000)} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				var dst bytes.Buffer
				var records []heldRecord
				f := &frame{}
				r := &Runner{Stderr: io.Discard, frames: []*frame{f}, heldRecords: &records}
				cmd := exec.Command("sh", "-c", `printf 'important stderr\n' >&2; sleep .1; cat; exit 1`)
				cmd.Stdin = strings.NewReader(out)
				cmd.Stdout, cmd.Stderr = &dst, &dst
				var err error
				if mode == "exec" {
					_, err = r.measureExec(t.Context(), cmd, "probe", nil, f)
				} else {
					_, err = r.measureWithCapture(t.Context(), cmd, "probe", true, nil)
				}
				if err == nil || len(records) != 1 || records[0].code != 1 || dst.String() != "important stderr\n"+out {
					t.Fatalf("exit=%v records=%d visible bytes=%d", err, len(records), dst.Len())
				}
				t.Logf("reason=%.80q", records[0].reason)
				if records[0].reason != "important stderr" {
					t.Error("shared stdout changed the stderr reason")
				}
			})
		}
	}
}

func TestReview7Queue125(t *testing.T) {
	released := false
	f := &frame{remote: true, releaseAdmission: func() error { released = true; return nil }}
	r := &Runner{frames: []*frame{f}, remoteHeavy: &config.RemoteHeavy{}, Stderr: io.Discard}
	cmd := exec.Command("sh", "-c", `sleep .2; echo 'worker: очередь PC дольше 500ms' >&2; exit 125`)
	cmd.Stderr = io.Discard
	var transcript bytes.Buffer
	use, err := r.measureExec(t.Context(), cmd, "probe", &transcript, f)
	t.Logf("exit=%v wall=%s host wait=%s transcript=%q", err, use.Wall, use.WaitWhy[WhyHost], transcript.String())
	var exit *exec.ExitError
	if !released || !errors.As(err, &exit) || exit.ExitCode() != 125 || use.Wall <= 0 || use.Wait != use.Wall || use.WaitWhy[WhyHost] != use.Wall {
		t.Error("expected the entire attempt to count as host wait")
	}
}

func TestReview7HostFlushError(t *testing.T) {
	var log bytes.Buffer
	cmd := exec.Command("sh", "-c", `printf '\036graft-ho' >&2`)
	cmd.Stderr = r2FailWriter{}
	r := &Runner{Stderr: &log, hostLists: map[*exec.Cmd]*hostWrites{cmd: {}}}
	_, err := r.measureExec(t.Context(), cmd, "probe", nil, &frame{})
	t.Logf("exit=%v log=%q", err, log.String())
	if err != nil || log.String() != "graft: writing the step's stderr: synthetic destination failure\n" {
		t.Error("final flush failure should only be reported")
	}
}

func TestReview7ExitAndWriteError(t *testing.T) {
	cmd := exec.Command("sh", "-c", "printf x; exit 9")
	cmd.Stdout = r2FailWriter{}
	_, err := (&Runner{}).measureExec(t.Context(), cmd, "probe", nil, &frame{})
	t.Logf("exit=%q", err)
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 9 {
		t.Error("write failure changed command error")
	}
}

func TestReview7DescendantWall(t *testing.T) {
	// The first load reading would arrive only during the descendant's
	// sleep. It must not be attributed to the command either.
	f := &frame{remote: true}
	load := &config.RemoteHeavy{Load: []string{"sh", "-c", "sleep 2; echo '42.00 2.00 1.00 1/100 123'"}}
	r := &Runner{frames: []*frame{f}, Stderr: io.Discard, remoteHeavy: load}
	cmd := exec.Command("sh", "-c", `(sleep 4; printf late) & printf early`)
	var dst bytes.Buffer
	cmd.Stdout = &dst
	use, err := r.measureExec(t.Context(), cmd, "probe", nil, f)
	t.Logf("wall=%s output=%q load known=%t exit=%v", use.Wall, dst.String(), use.LoadKnown, err)
	if use.LoadKnown {
		t.Errorf("load sampled after command exit: %v", use.LoadMax)
	}
	if err != nil || dst.String() != "earlylate" || use.Wall <= 0 || use.Wall >= backgroundPipeWait {
		t.Error("exec should deliver late output without charging it to the command")
	}
}

func TestReview7StatsAfterExit(t *testing.T) {
	w := newBlockedOutput()
	released := make(chan struct{})
	f := &frame{releaseAdmission: func() error { close(released); return nil }}
	r := &Runner{frames: []*frame{f}, Stderr: io.Discard}
	cmd := exec.Command("sh", "-c", "printf x")
	cmd.Stdout = w
	go func() {
		select {
		case <-released:
		case <-time.After(5 * time.Second):
			close(w.resume)
			return
		}
		time.Sleep(300 * time.Millisecond)
		close(w.resume)
	}()
	start := time.Now()
	use, err := r.measureExec(t.Context(), cmd, "probe", nil, f)
	elapsed := time.Since(start)
	t.Logf("wall=%s elapsed=%s exit=%v", use.Wall, elapsed, err)
	if err != nil || use.Wall <= 0 || elapsed-use.Wall < 250*time.Millisecond {
		t.Error("blocked output counted towards command time")
	}
}
