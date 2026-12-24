package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/app"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

// An awaiting task starts on a busy machine at once and holds no place in the
// queue; graft exec --heavy and a heavy task it starts wait there for
// themselves.
func TestAwaitingTaskLeavesTheQueueToNestedHeavyWork(t *testing.T) {
	for name, nested := range map[string]string{"exec": "exec --heavy -- true", "task": "work"} {
		t.Run(name, func(t *testing.T) {
			f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\ntasks:\n" +
				"  suite:\n    awaits: host-b\n    run:\n      - sh: " + yamlQuote("echo suite-started; "+graftBin+" "+nested) + "\n" +
				"  work:\n    heavy: true\n    run: [" + helperStep("ok") + "]\n"})
			state := t.TempDir()
			proc, cfg := filepath.Join(state, "proc"), filepath.Join(state, "config")
			writeUserConfig(t, cfg, "")
			f.env = append(f.env, "XDG_CACHE_HOME="+filepath.Join(state, "cache"), "XDG_CONFIG_HOME="+cfg, fakeMachine(t, proc, 30))
			cmd, log := f.start(f.work, "suite")
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			deadline := time.After(15 * time.Second)
			for !strings.Contains(log.String(), "waiting") {
				select {
				case err := <-done:
					t.Fatalf("suite ended before the nested work waited: %v\n%s", err, log.String())
				case <-deadline:
					stopTestChild(cmd)
					<-done
					t.Fatalf("the nested work did not wait:\n%s", log.String())
				case <-time.After(20 * time.Millisecond):
				}
			}
			holdWhileOuterRuns(t, done, 200*time.Millisecond, log)
			setRunnable(t, proc, 1)
			if err := <-done; err != nil {
				t.Fatalf("suite: %v\n%s", err, log.String())
			}
			out := log.String()
			started, waited := strings.Index(out, "suite-started"), strings.Index(out, "waiting")
			if started < 0 || started > waited || strings.Contains(out, "suite: heavy") || !strings.Contains(out, ": heavy, admitted after ") {
				t.Fatalf("want suite at once and the nested work admitted by the queue:\n%s", out)
			}
		})
	}
}

// The line at the end of a long run judges an awaiting task by its CPU here,
// so that the first run that works on this machine is said.
func TestOverLimitLineOfAwaitingTaskCountsCPU(t *testing.T) {
	lightLimitUserConfig(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte("schema: 1\nversion: {mode: none}\ntasks:\n  suite:\n    awaits: host-b\n    run: ['ssh host-b make']\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	warnLightCommand(&app.App{Stderr: &stderr}, []string{"suite"}, stats.Record{}, root, "suite", 1200, false)
	if stderr.Len() > 0 {
		t.Fatalf("a long wait got a line: %q", stderr.String())
	}
	warnLightCommand(&app.App{Stderr: &stderr}, []string{"suite"}, stats.Record{UserS: 8, SysS: 3}, root, "suite", 1200, false)
	want := "graft: suite awaits host-b, but took 11.0s of CPU on this machine, above 1ms (user config limits.light); its next run will be refused without --heavy; move that work off this machine, or mark it heavy: true in place of awaits\n"
	if stderr.String() != want {
		t.Fatalf("line = %q\nwant %q", stderr.String(), want)
	}
}

// An interrupted run that worked on this machine is said at its end and
// refuses the next one; one that only waited does neither, as before.
func TestInterruptedAwaitingTaskIsJudged(t *testing.T) {
	burn := testutil.BurnCPU(500*time.Millisecond) + "; " // limits.light is 200ms
	for name, tc := range map[string]struct {
		field, script string
		judged        bool
	}{
		"worked here":    {"    awaits: host-b\n", burn, true},
		"waited":         {"    awaits: host-b\n", "", false},
		"without awaits": {"", burn, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\ntasks:\n" +
				"  suite:\n" + tc.field + "    run:\n      - sh: " + yamlQuote(tc.script+`echo rea""dy; exec sleep "${NAP:-60}"`) + "\n"})
			state := t.TempDir()
			cfg := filepath.Join(state, "config")
			writeUserConfig(t, cfg, "limits:\n  light: 200ms\n")
			f.env = append(f.env, "XDG_CACHE_HOME="+filepath.Join(state, "cache"), "XDG_CONFIG_HOME="+cfg, fakeMachine(t, filepath.Join(state, "proc"), 1))
			cmd, log := f.start(f.work, "suite")
			for deadline := time.Now().Add(graftRunLimit); !strings.Contains(log.String(), "ready\n"); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					stopTestChild(cmd)
					t.Fatalf("the step did not get ready:\n%s", log.String())
				}
			}
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil { //nolint:raw-process-kill // This test sends SIGTERM to verify limit handling after an exact termination signal.
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil {
				t.Fatalf("the interrupted run passed:\n%s", log.String())
			}
			if said := strings.Contains(log.String(), "(user config limits.light)"); said != tc.judged {
				t.Fatalf("line at the end: %v, want %v:\n%s", said, tc.judged, log.String())
			}
			f.env = append(f.env, "NAP=0")
			next, log := f.start(f.work, "suite")
			err := next.Wait()
			if refused := strings.Contains(log.String(), "its last run took more than 200ms of CPU"); refused != tc.judged || (err != nil) != tc.judged {
				t.Fatalf("next run: %v, refused %v, want %v:\n%s", err, refused, tc.judged, log.String())
			}
		})
	}
}
