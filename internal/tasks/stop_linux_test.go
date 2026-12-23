//go:build linux

package tasks

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// cancelWhen cancels ctx once path exists.
func cancelWhen(t *testing.T, path string) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		defer cancel()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(path); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("%s did not appear", path)
				return
			}
		}
	}()
	return ctx
}

func brokenJournal(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "remote-broken.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// A stop during the check of the host is no failure of the host and starts
// nothing here; a check that fails by itself is one, and the work runs here.
func TestCancelDuringHostCheck(t *testing.T) {
	for _, c := range []struct {
		name, up string
		cancel   bool
	}{
		{"cancelled", `: > "$1"; exec sleep 20`, true},
		{"refused", `: > "$1"; echo "connection refused" >&2; exit 255`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPCFirst(t)
			dir := t.TempDir()
			up, checking, ran := filepath.Join(dir, "up.sh"), filepath.Join(dir, "checking"), filepath.Join(p.root, "ran")
			writeTestFile(t, up, c.up+"\n")
			writeTestFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml"),
				"remote_heavy: {host: hostA, up: [sh, '"+up+"', '"+checking+"'], run: [sh, '"+p.run+"', --tree, '{root}', --], threads: 4, when: always}\n")
			ctx := context.Background()
			if c.cancel {
				ctx = cancelWhen(t, checking)
			}
			writeTestFile(t, filepath.Join(p.root, "ran.py"), `open("ran", "w").close()`)
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, &stderr, &stderr)
			err := r.Exec(ctx, p.root, []string{"python3", "-I", "ran.py"}, true, false)
			_, statErr := os.Stat(ran)
			broken := brokenJournal(t)
			if c.cancel {
				if err == nil || statErr == nil || broken != "" || strings.Contains(stderr.String(), "path broken") {
					t.Errorf("err %v, command ran %t, journal %q\n%s", err, statErr == nil, broken, stderr.String())
				}
			} else if err != nil || statErr != nil || !strings.Contains(broken, "connection refused") {
				t.Errorf("err %v, command ran %t, journal %q\n%s", err, statErr == nil, broken, stderr.String())
			}
		})
	}
}

// A stopped step cleans up on SIGINT, gives its admission back and is
// recorded as cancelled, on this machine and on the host, whose client then
// exits as it does when the path is broken.
func TestCancelledStep(t *testing.T) {
	for _, where := range []string{"local", "host"} {
		t.Run(where, func(t *testing.T) {
			p := newPCFirst(t)
			writeTestFile(t, filepath.Join(p.root, "step.py"), `import signal, sys, time
def stop(sig, frame):
    open("got", "a").write(signal.Signals(sig).name + "\n")
    time.sleep(0.5)
    open("got", "a").write("cleaned\n")
    sys.exit(125)
signal.signal(signal.SIGINT, stop)
signal.signal(signal.SIGTERM, stop)
open("ready", "w").close()
time.sleep(30)
`)
			writeTestFile(t, p.run, "exec python3 -I step.py\n") // the client itself stops as the step does
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, &stderr, &stderr)
			r.Stats = stats.NewRecorder(&stderr)
			t.Setenv(HeavyEnv, map[string]string{"local": "local"}[where])
			err := r.Exec(cancelWhen(t, filepath.Join(p.root, "ready")), p.root, []string{"python3", "-I", "step.py"}, true, false)
			if err == nil {
				t.Error("the cancelled step succeeded")
			}
			if got := readTestFile(t, filepath.Join(p.root, "got")); got != "SIGINT\ncleaned\n" {
				t.Errorf("the step got %q, want one SIGINT and its cleanup whole", got)
			}
			if broken := brokenJournal(t); broken != "" || strings.Contains(stderr.String(), "running here") {
				t.Errorf("the stop counts as a failure of the host: %q\n%s", broken, stderr.String())
			}
			path, err := stats.Path()
			if err != nil {
				t.Fatal(err)
			}
			records, _, err := stats.Load(path, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			steps, whole := 0, 0
			for _, rec := range records {
				switch {
				case rec.Kind == stats.KindStep:
					steps++
					if rec.Reason != "cancelled" || (rec.Host == "hostA") != (where == "host") {
						t.Errorf("step record: %+v", rec)
					}
				case rec.Kind == stats.KindTask:
					whole++
					if !rec.Interrupted {
						t.Errorf("task record: %+v", rec)
					}
				}
			}
			if steps != 1 || whole != 1 {
				t.Errorf("%d step and %d task records, want one each", steps, whole)
			}
		})
	}
}
