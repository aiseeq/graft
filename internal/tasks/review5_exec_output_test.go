package tasks

import (
	"bytes"
	"io"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"
)

func TestReview5StdoutMarker(t *testing.T) {
	var visible bytes.Buffer
	cmd := exec.Command("sh", "-c", `printf '\036graft-host-wrote:/legitimate-stdout\n'`)
	cmd.Stdout, cmd.Stderr = &visible, &visible
	host := &hostWrites{}
	r := &Runner{Stderr: io.Discard, hostLists: map[*exec.Cmd]*hostWrites{cmd: host}}
	_, err := r.measureExec(t.Context(), cmd, "probe", nil, &frame{})
	want := "\036graft-host-wrote:/legitimate-stdout\n"
	if err != nil || visible.String() != want || len(host.files) != 0 {
		t.Fatalf("stdout=%q host.files=%q err=%v", visible.String(), host.files, err)
	}
}

func TestReview5HostSharedBlocked(t *testing.T) {
	w := newBlockedOutput()
	var visible bytes.Buffer
	dst := io.MultiWriter(w, &visible)
	cmd := hostSharedCommand(t, dst, `printf '\036graft-host-git:ordinary\n'; read -r out; printf '\036graft-host-git:status\ndiagnostic\n' >&2`)
	host := &hostWrites{detectGit: true}
	r := &Runner{Stderr: io.Discard, hostLists: map[*exec.Cmd]*hostWrites{cmd: host}}
	released := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := r.measureExec(t.Context(), cmd, "probe", nil, &frame{releaseAdmission: func() error { close(released); return nil }})
		done <- err
	}()
	select {
	case <-w.entered:
	case <-time.After(5 * time.Second):
		close(w.resume)
		t.Fatal("output missing")
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		close(w.resume)
		t.Fatal("admission held")
	}
	close(w.resume)
	if err := <-done; err != nil || visible.String() != hostGitMarker+"ordinary\ndiagnostic\n" || len(host.git) != 1 || host.git[0] != "status" {
		t.Fatalf("output=%q git=%q err=%v", visible.String(), host.git, err)
	}
}

func TestReview5HostSharedPartialLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var visible bytes.Buffer
		cmd := &exec.Cmd{Stdout: &visible, Stderr: &visible}
		var output stepOutput
		if err := output.prepare(cmd, true, true, &hostWrites{}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := cmd.Stdout.Write([]byte("prompt")); err != nil {
			t.Fatal(err)
		}
		if visible.String() != "prompt" {
			t.Fatalf("output immediately after Write = %q", visible.String())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if visible.String() != "prompt" {
			t.Fatalf("output while stderr is quiet = %q", visible.String())
		}
	})
}
