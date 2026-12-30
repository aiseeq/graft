package tasks

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/progress"
)

func TestProgressHeldDelivery(t *testing.T) {
	for _, settle := range []bool{true, false} {
		t.Run(map[bool]string{true: "discard", false: "flush"}[settle], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "progress")
			t.Setenv("GRAFT_PROGRESS_FILE", path)
			var out bytes.Buffer
			log := &stepLog{dst: &out}
			log.holdBut(func(string) error { return nil })
			const line = "graft: waiting for the write lock load.lock (other)\n"
			progress.Printf(log, "%s", line)
			if data, err := os.ReadFile(path); err == nil && len(data) != 0 {
				t.Fatalf("premature progress %q", data)
			}
			if settle {
				log.settle()
			}
			if err := log.flush(); err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(path)
			if string(data) != out.String() {
				t.Fatalf("file %q stderr %q", data, out.String())
			}
			if !settle && string(data) != line {
				t.Fatalf("missing line: %q", data)
			}
		})
	}
}

// writes keeps each write apart: another writer to the same stderr can get
// between two of them.
type writes []string

func (w *writes) Write(p []byte) (int, error) {
	*w = append(*w, string(p))
	return len(p), nil
}

func TestProgressHeldOutputIsOneWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "progress")
	t.Setenv("GRAFT_PROGRESS_FILE", path)
	var out writes
	log := &stepLog{dst: &out}
	log.hold()
	if err := log.flush(); err != nil || len(out) != 0 {
		t.Fatalf("nothing held: %q, %v", out, err)
	}
	log.hold()
	fmt.Fprintln(log, "before")
	progress.Printf(log, "graft: waiting\n")
	progress.FirstLine(log, "graft: placed\nwarning")
	if err := log.flush(); err != nil {
		t.Fatal(err)
	}
	if want := "before\ngraft: waiting\ngraft: placed\nwarning\n"; len(out) != 1 || out[0] != want {
		t.Errorf("writes %q, want one of %q", out, want)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "graft: waiting\ngraft: placed\n" {
		t.Errorf("file %q, %v", data, err)
	}
}

func TestProgressLongStepVirtualTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "progress")
	t.Setenv("GRAFT_PROGRESS_FILE", path)
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := NewRunner(t.TempDir(), &config.Config{}, io.Discard, &out)
		defer r.Close()
		r.nested = false
		r.frames = []*frame{{task: "job"}}
		stop := r.watchLongStep("command", r.notices)
		time.Sleep(31 * time.Minute)
		stop()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != out.String() || !strings.Contains(string(data), "still waiting") {
			t.Fatalf("stderr %q file %q: %v", out.String(), data, err)
		}
	})
}

func TestProgressRemoteAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "progress")
	t.Setenv("GRAFT_PROGRESS_FILE", path)
	const line = "graft: exec: heavy, admitted after 2.500s\n"
	if got := remoteAdmissionWait("result\n" + line + "graft: exec: heavy, admitted after 3.000s\n"); got != 2500*time.Millisecond {
		t.Fatal(got)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != line {
		t.Fatalf("file %q: %v", data, err)
	}
}
