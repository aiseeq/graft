package tasks

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"testing"
)

func TestReview6OrderAndRemoteTranscript(t *testing.T) {
	// Drive the writers in arrival order so scheduling two pipe readers
	// cannot swap the writes or hide a delay in the serializer.
	run := func(t *testing.T, main, filter bool) (string, string) {
		var visible, transcript bytes.Buffer
		cmd := &exec.Cmd{Stdout: &visible, Stderr: &visible}
		var host *hostWrites
		if filter {
			host = &hostWrites{}
		}
		var output stepOutput
		if main {
			cmd.Stderr = io.MultiWriter(&visible, &transcript)
			if host != nil {
				host.dst = cmd.Stderr
				cmd.Stderr = host
				output.host = host
			}
		} else if err := output.prepare(cmd, true, true, host, &transcript); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(cmd.Stderr, "first-err\n"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(cmd.Stdout, "second-out\n"); err != nil {
			t.Fatal(err)
		}
		if err := output.finish(t.Context()); err != nil {
			t.Fatal(err)
		}
		return visible.String(), transcript.String()
	}
	for name, filter := range map[string]bool{"host": true, "plain": false} {
		t.Run(name, func(t *testing.T) {
			want, wantErr := run(t, true, filter)
			got, gotErr := run(t, false, filter)
			t.Logf("main output=%q stderr=%q, branch output=%q stderr=%q", want, wantErr, got, gotErr)
			if got != want {
				t.Errorf("output = %q, want %q", got, want)
			}
			if gotErr != wantErr {
				t.Errorf("stderr transcript = %q, want %q", gotErr, wantErr)
			}
		})
	}
}

// Let both pipes run freely against an unsafe receiver as well. Only writes
// within each pipe have a defined order in this case.
func TestReview6HostSharedBurst(t *testing.T) {
	var visible, transcript bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `for i in $(seq 1 1000); do
		printf 'O%04d\n' "$i"; printf 'E%04d\n' "$i" >&2
	done`)
	cmd.Stdout, cmd.Stderr = &visible, &visible
	output := stepOutput{independent: true}
	if err := output.prepare(cmd, true, true, &hostWrites{}, &transcript); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(cmd.Run(), output.finish(t.Context())); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr, wantOut, wantErr bytes.Buffer
	for line := range bytes.Lines(visible.Bytes()) {
		if line[0] == 'O' {
			stdout.Write(line)
		} else {
			stderr.Write(line)
		}
	}
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&wantOut, "O%04d\n", i)
		fmt.Fprintf(&wantErr, "E%04d\n", i)
	}
	if !bytes.Equal(stdout.Bytes(), wantOut.Bytes()) || !bytes.Equal(stderr.Bytes(), wantErr.Bytes()) || !bytes.Equal(transcript.Bytes(), wantErr.Bytes()) {
		t.Fatalf("concurrent output corrupted: stdout=%d stderr=%d transcript=%d", stdout.Len(), stderr.Len(), transcript.Len())
	}
}
