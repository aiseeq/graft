package tasks

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
)

// onWrite gives each write to f.
type onWrite func(line string)

func (f onWrite) Write(p []byte) (int, error) {
	f(string(p))
	return len(p), nil
}

// The step ends only after the notice: without one it fails on its own count.
func TestLongStepIsToldAndGoesOn(t *testing.T) {
	old := longStepPeriod
	longStepPeriod = 10 * time.Millisecond
	t.Cleanup(func() { longStepPeriod = old })
	told := filepath.Join(t.TempDir(), "told")
	var first string
	notices := onWrite(func(line string) {
		if first == "" {
			first = line
			if err := os.WriteFile(told, nil, 0o600); err != nil {
				t.Error(err)
			}
		}
	})
	r := NewRunner(t.TempDir(), &config.Config{}, io.Discard, notices)
	defer r.Close()
	r.nested = false
	r.frames = []*frame{{task: "outer"}, {task: "inner"}}
	// A captured Stderr, as merge.after's, is not where the notice goes, nor
	// is the step's: a built-in step's rerun is decided by its output.
	var captured, own bytes.Buffer
	r.Stderr = &captured
	cmd := exec.Command("sh", "-c", `n=0; while [ ! -e "$0" ]; do n=$((n+1)); [ $n -lt 1000 ] || exit 3; sleep 0.01; done`, told)
	cmd.Stderr = &own
	if _, err := r.measureWithReason(t.Context(), cmd, "go test", true, true, nil, nil, nil, false); err != nil {
		t.Fatalf("the step failed: %v", err)
	}
	if want := "graft: outer: go test has not finished in "; !strings.HasPrefix(first, want) {
		t.Errorf("notice %q, want %q…", first, want)
	}
	if captured.Len() > 0 || own.Len() > 0 {
		t.Errorf("notice in a captured stderr: %q, the step's: %q", captured.String(), own.String())
	}
}

func TestLongStepNotices(t *testing.T) {
	const line = "graft: outer: go test has not finished in %s, still waiting for it (its waits included)\n"
	for _, c := range []struct {
		name   string
		run    time.Duration
		nested bool
		remote bool
		want   string
	}{
		{name: "short", run: 29 * time.Minute},
		{name: "repeated", run: 70 * time.Minute, want: strings.Replace(line, "%s", "30m0s", 1) + strings.Replace(line, "%s", "1h0m0s", 1)},
		{name: "nested", run: 70 * time.Minute, nested: true},
		{name: "remote", run: 31 * time.Minute, remote: true, want: strings.Replace(strings.Replace(line, "%s", "30m0s", 1), "go test", "go test on box", 1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var said bytes.Buffer
				r := NewRunner(t.TempDir(), &config.Config{}, io.Discard, &said)
				defer r.Close()
				r.nested = c.nested
				r.frames = []*frame{{task: "outer", remote: c.remote}}
				r.remoteHeavy = &config.RemoteHeavy{Host: "box"}
				stop := r.watchLongStep("go test", r.notices)
				time.Sleep(c.run)
				stop()
				time.Sleep(longStepPeriod)
				if got := said.String(); got != c.want {
					t.Errorf("said %q, want %q", got, c.want)
				}
			})
		})
	}
}

// A graft on the host of another's heavy work is nested there too.
func TestRunnerNestedOnHost(t *testing.T) {
	for origin, want := range map[string]bool{"": false, "exec": false, "host": true} {
		t.Setenv(HeavyOriginEnv, origin)
		if got := NewRunner(t.TempDir(), &config.Config{}, io.Discard, io.Discard).nested; got != want {
			t.Errorf("origin %q: nested %v, want %v", origin, got, want)
		}
	}
}
