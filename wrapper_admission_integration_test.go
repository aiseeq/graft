package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// wrapperRepo is userRemoteRepo whose host takes heavy work first, busy here
// or not: the machine starts busy, so nothing is admitted until freed.
func wrapperRepo(t *testing.T, tasks string) (f *fixture, state string) {
	t.Helper()
	state = t.TempDir()
	writeFile(t, filepath.Join(state, "run.sh"), `echo "$*" >> "`+filepath.Join(state, "calls")+`"`+"\n"+
		`[ -e "`+filepath.Join(state, "broken")+`" ] && { echo connection to pc lost >&2; exit 125; }`+"\nexec \"$@\"\n")
	f = userRemoteRepoRun(t, tasks, state, "[sh, "+yamlQuote(filepath.Join(state, "run.sh"))+"], when: always")
	loaded(t, state)
	return f, state
}

func freed(t *testing.T, state string) {
	t.Helper()
	setRunnable(t, filepath.Join(state, "proc"), 0)
}

const wrapperTasks = `  sent:
    heavy: true
    remote: true
    run: [[sh, -c, 'echo sent >> out']]
  sent-too:
    heavy: true
    remote: true
    run: [[sh, -c, 'echo sent-too >> out']]
  here:
    heavy: true
    remote: false
    run: [[sh, -c, 'echo here >> out']]
`

// A heavy task that only starts others need not wait for this machine to
// send the first of them to the host.
func TestUserRemoteHeavyWrapperStartsHostStepsBeforeAdmission(t *testing.T) {
	t.Parallel()
	f, state := wrapperRepo(t, wrapperTasks+`  outer:
    heavy: true
    run: [[`+yamlQuote(graftBin)+`, sent], {task: sent-too}, {task: here}]
`)
	cmd, out := f.start(f.work, "outer")
	defer stopTestChild(cmd)
	waitFor(t, func() bool { return strings.Contains(callsOf(t, state), "sent-too") })
	if got := out.String(); strings.Contains(got, "outer: heavy, admitted") {
		t.Fatalf("a busy machine admitted outer:\n%s", got)
	}
	freed(t, state)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("outer: %v\n%s", err, out.String())
	}
	if got := f.read("out"); got != "sent\nsent-too\nhere\n" {
		t.Errorf("steps ran %q", got)
	}
	nothingQueued(t, filepath.Join(state, "cache"))
}

// admissionsOf are the final verdicts of the queue in cache, in order, and how
// many processes had a ticket of their own in it.
func admissionsOf(t *testing.T, cache string) (verdicts []string, tickets int) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cache, "graft", "admissions.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	pids := map[int]bool{}
	for line := range bytes.Lines(data) {
		var rec struct {
			PID     int    `json:"pid"`
			Verdict string `json:"verdict"`
			Rush    string `json:"rush"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		pids[rec.PID] = true
		if rec.Verdict != "wait" {
			verdicts = append(verdicts, strings.TrimSpace(rec.Verdict+" "+rec.Rush))
		}
	}
	return verdicts, len(pids)
}

// oneTicket fails unless the queue in cache had one ticket, with verdict.
func oneTicket(t *testing.T, cache, verdict string) {
	t.Helper()
	if verdicts, tickets := admissionsOf(t, cache); tickets != 1 || !slices.Equal(verdicts, []string{verdict}) {
		t.Errorf("%d tickets, verdicts %q, want one %q", tickets, verdicts, verdict)
	}
}

// nothingQueued fails when cache keeps a ticket or the file of a waiting task.
func nothingQueued(t *testing.T, cache string) {
	t.Helper()
	for _, pattern := range []string{"load.lock.queue.*ticket", "outer.*.admission"} {
		if left, err := filepath.Glob(filepath.Join(cache, "graft", pattern)); err != nil || len(left) > 0 {
			t.Errorf("left in the cache: %q, %v", left, err)
		}
	}
}

const inPlaceOfOuter = "waiting for this machine in the queue place of the heavy task around it"

// A nested graft takes no ticket: its heavy step waits for the one of the task
// around it and starts as soon as that one is admitted.
func TestUserRemoteHeavyWrapperNestedGraftWaitsForItsAdmission(t *testing.T) {
	f, state := wrapperRepo(t, wrapperTasks+`  inner:
    run: [{task: sent}, {task: here}, {task: sent-too}, {task: here-too}]
  here-too:
    heavy: true
    remote: false
    run: [[sh, -c, 'echo here-too >> out']]
  outer:
    heavy: true
    run: [[`+yamlQuote(graftBin)+`, inner]]
`)
	cmd, out := f.start(f.work, "outer")
	defer stopTestChild(cmd)
	waitFor(t, func() bool { return strings.Contains(out.String(), "here: "+inPlaceOfOuter) })
	if got := f.read("out"); got != "sent\n" {
		t.Fatalf("a busy machine ran %q\n%s", got, out.String())
	}
	// The reason is on the screen while it holds, and only from who stands.
	waitFor(t, func() bool { return strings.Contains(out.String(), "outer: runnable 30") })
	if got := out.String(); strings.Index(got, "outer: runnable") < strings.Index(got, inPlaceOfOuter) {
		t.Errorf("a task at work says why it waits:\n%s", got)
	}
	freed(t, state)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("outer: %v\n%s", err, out.String())
	}
	if got := f.read("out"); got != "sent\nhere\nsent-too\nhere-too\n" {
		t.Errorf("steps ran %q", got)
	}
	if n := strings.Count(out.String(), "outer: runnable 30"); n != 1 {
		t.Errorf("the reason is said %d times:\n%s", n, out.String())
	}
	cache := filepath.Join(state, "cache")
	oneTicket(t, cache, "admitted")
	nothingQueued(t, cache)
}

// A gate under a waiting task sends its steps to the host and waits only at
// the one that stays here.
func TestUserRemoteHeavyWrapperNestedGateWaitsAtItsLocalStep(t *testing.T) {
	f, state := wrapperRepo(t, wrapperTasks+`  outer:
    heavy: true
    run: [[`+yamlQuote(graftBin)+`, gate]]
gate:
  - task: sent
  - task: here
  - task: sent-too
`)
	cmd, out := f.start(f.work, "outer")
	defer stopTestChild(cmd)
	waitFor(t, func() bool { return strings.Contains(out.String(), inPlaceOfOuter) })
	if got := f.read("out"); got != "sent\n" {
		t.Fatalf("a busy machine ran %q\n%s", got, out.String())
	}
	freed(t, state)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("outer: %v\n%s", err, out.String())
	}
	if got := f.read("out"); got != "sent\nhere\nsent-too\n" {
		t.Errorf("steps ran %q", got)
	}
	oneTicket(t, filepath.Join(state, "cache"), "admitted")
}

// graft cannot tell what a command takes, however often it was cheap: any but
// a graft alone on its line waits for the admission.
func TestUserRemoteHeavyWrapperOpaqueStepWaits(t *testing.T) {
	f, state := wrapperRepo(t, wrapperTasks+`  outer:
    heavy: true
    run: [{task: sent}, [sh, -c, 'echo opaque >> out']]
  opaque-first:
    heavy: true
    run: [sh: '`+graftBin+` sent && echo opaque >> out']
`)
	// No history makes the wrapper light.
	config := filepath.Join(strings.TrimPrefix(f.env[slices.IndexFunc(f.env, func(kv string) bool { return strings.HasPrefix(kv, "XDG_CONFIG_HOME=") })], "XDG_CONFIG_HOME="), "graft", "config.yaml") // it has the testLoadConfig of wrapperRepo
	writeFile(t, config, readFile(t, config)+"limits: {light: 1ms}\n")
	for run, task := range []string{"outer", "outer", "outer", "outer", "outer", "outer", "opaque-first"} {
		f.write("out", "")
		loaded(t, state)
		cmd, out := f.start(f.work, task)
		defer stopTestChild(cmd)
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("run %d of %s:\n%s", run+1, task, out.String())
			}
		})
		waitFor(t, func() bool { return strings.Contains(out.String(), "waiting") })
		want := "sent\n"
		if task == "opaque-first" {
			want = ""
		}
		waitFor(t, func() bool { return f.read("out") == want })
		time.Sleep(100 * time.Millisecond)
		if got := f.read("out"); got != want {
			t.Fatalf("run %d of %s on a busy machine: steps %q, want %q\n%s", run+1, task, got, want, out.String())
		}
		freed(t, state)
		if err := cmd.Wait(); err != nil {
			t.Fatalf("%s: %v\n%s", task, err, out.String())
		}
		if got := f.read("out"); got != "sent\nopaque\n" {
			t.Fatalf("run %d of %s: steps %q", run+1, task, got)
		}
	}
}

// A task that ends before its admission takes its ticket with it.
func TestUserRemoteHeavyWrapperWithdrawsItsTicket(t *testing.T) {
	t.Parallel()
	f, state := wrapperRepo(t, wrapperTasks+`  failing:
    heavy: true
    remote: true
    run: [[sh, -c, 'exit 3']]
  outer:
    heavy: true
    run: [{task: failing}, {task: here}]
`)
	out, code := f.graft("", "outer")
	if code == 0 || strings.Contains(out, "heavy, admitted") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	cache := filepath.Join(state, "cache")
	oneTicket(t, cache, "withdrawn")
	nothingQueued(t, cache)
}

// The death of the task around it leaves a nested graft without a place in
// the queue, not free to start.
func TestUserRemoteHeavyWrapperGoneNestedGraftQueues(t *testing.T) {
	f, state := wrapperRepo(t, wrapperTasks)
	cache := filepath.Join(state, "cache")
	path, die, err := lock.ReserveNamed(filepath.Join(cache, "graft"), "outer.*.admission", []byte("waiting"))
	if err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, tasks.AdmissionEnv+"="+path)
	cmd, out := f.start(f.work, "here")
	defer stopTestChild(cmd)
	waitFor(t, func() bool { return strings.Contains(out.String(), "here: "+inPlaceOfOuter) })
	if err := die(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return strings.Contains(out.String(), "runnable") })
	if _, err := os.Stat(f.path("out")); !os.IsNotExist(err) {
		t.Fatalf("a busy machine ran the step: %v\n%s", err, out.String())
	}
	freed(t, state)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("here: %v\n%s", err, out.String())
	}
	oneTicket(t, cache, "admitted")
}

// A killed wrapper leaves nothing that would run its nested work unadmitted.
func TestUserRemoteHeavyWrapperKilledOrInterrupted(t *testing.T) {
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			f, state := wrapperRepo(t, wrapperTasks+`  outer:
    heavy: true
    run: [[`+yamlQuote(graftBin)+`, here]]
`)
			cache := filepath.Join(state, "cache")
			cmd, out := f.start(f.work, "outer")
			defer stopTestChild(cmd)
			waitFor(t, func() bool { return strings.Contains(out.String(), "here: "+inPlaceOfOuter) })
			if err := cmd.Process.Signal(sig); err != nil { //nolint:raw-process-kill // The test verifies what graft does at this very signal.
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil {
				t.Fatalf("outer passed\n%s", out.String())
			}
			waitFor(t, func() bool { return len(processesWith(t, cache)) == 0 })
			if _, err := os.Stat(f.path("out")); !os.IsNotExist(err) {
				t.Errorf("nested work ran: %v\n%s", err, out.String())
			}
			if sig == syscall.SIGINT {
				nothingQueued(t, cache)
				return
			}
			// What a killed graft left does not hold the next one, which
			// removes it.
			writeFile(t, filepath.Join(cache, "graft", "outer.1.admission"), "waiting")
			freed(t, state)
			f.mustGraft("outer")
			nothingQueued(t, cache)
		})
	}
}

// processesWith are the processes that have text in their environment.
func processesWith(t *testing.T, text string) (pids []string) {
	t.Helper()
	environs, err := filepath.Glob("/proc/[0-9]*/environ")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range environs {
		if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), text) {
			pids = append(pids, path)
		}
	}
	return pids
}

// A graft that does not know of the wait takes a ticket of its own.
func TestUserRemoteHeavyWrapperOldNestedGraftQueues(t *testing.T) {
	old := filepath.Join(t.TempDir(), "graft")
	writeFile(t, old, "#!/bin/sh\nunset "+tasks.AdmissionEnv+"\nexec '"+graftBin+"' \"$@\"\n")
	if err := os.Chmod(old, 0o755); err != nil {
		t.Fatal(err)
	}
	f, state := wrapperRepo(t, wrapperTasks+`  outer:
    heavy: true
    run: [[`+yamlQuote(old)+`, here]]
`)
	cache := filepath.Join(state, "cache")
	cmd, out := f.start(f.work, "outer")
	defer stopTestChild(cmd)
	t.Cleanup(func() {
		if t.Failed() {
			journal, err := os.ReadFile(filepath.Join(cache, "graft", "admissions.jsonl"))
			t.Logf("%s\nadmissions, %v:\n%s", out.String(), err, journal)
		}
	})
	waitFor(t, func() bool { return strings.Contains(out.String(), "graft: here: heavy") })
	waitFor(t, func() bool {
		left, err := filepath.Glob(filepath.Join(cache, "graft", "load.lock.queue.*ticket"))
		return err == nil && len(left) == 2
	})
	if _, err := os.Stat(f.path("out")); !os.IsNotExist(err) {
		t.Fatalf("a busy machine ran the step: %v\n%s", err, out.String())
	}
	freed(t, state)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("outer: %v\n%s", err, out.String())
	}
	if verdicts, tickets := admissionsOf(t, cache); tickets != 2 || !slices.Contains(verdicts, "admitted") {
		t.Errorf("%d tickets, verdicts %q, want one of each graft", tickets, verdicts)
	}
}

// Grafts without the word of the wait, as under env -i, queue behind the task
// around them however often they find it holding the lock of the queue to look at
// the busy machine.
func TestUserRemoteHeavyWrapperWaitsOutLongBusyMachine(t *testing.T) {
	const nested = 12
	script := filepath.Join(t.TempDir(), "graft")
	writeFile(t, script, "#!/bin/sh\nunset "+tasks.AdmissionEnv+"\nfor i in "+strings.Repeat("x ", nested)+"; do '"+graftBin+"' \"$@\" & pids=\"$pids $!\"; done\n"+
		"for pid in $pids; do wait $pid || code=1; done\nexit ${code:-0}\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	f, state := wrapperRepo(t, wrapperTasks+`  outer:
    heavy: true
    run: [[`+yamlQuote(script)+`, here]]
`)
	cmd, out := f.start(f.work, "outer")
	defer stopTestChild(cmd)
	waitFor(t, func() bool {
		if strings.Contains(out.String(), "would wait for it forever") {
			t.Fatalf("a nested graft refused to wait:\n%s", out.String())
		}
		left, err := filepath.Glob(filepath.Join(state, "cache", "graft", "load.lock.queue.*ticket"))
		return err == nil && len(left) == nested+1
	})
	freed(t, state)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("outer: %v\n%s", err, out.String())
	}
	if got := f.read("out"); got != strings.Repeat("here\n", nested) {
		t.Errorf("steps ran %q\n%s", got, out.String())
	}
}

// The lock of a light task between the wrapper and its heavy work is free for
// others while the wrapper is in the queue.
func TestUserRemoteHeavyWrapperKeepsNoLockInTheQueue(t *testing.T) {
	f, state := wrapperRepo(t, wrapperTasks+`  mid:
    lock: {name: shared, mode: write}
    run: [[sh, -c, 'echo mid >> out'], {task: here}]
  other:
    lock: {name: shared, mode: write}
    run: [[sh, -c, 'echo other >> out']]
  outer:
    heavy: true
    run: [{task: mid}]
`)
	cmd, out := f.start(f.work, "outer")
	defer stopTestChild(cmd)
	waitFor(t, func() bool { return strings.Contains(out.String(), "waiting") })
	time.Sleep(100 * time.Millisecond) //nolint:test-fixed-sleep-before-assert // The step must not start on a busy machine: there is nothing to wait for.
	if _, err := os.Stat(f.path("out")); !os.IsNotExist(err) {
		t.Fatalf("a busy machine ran a step under the lock: %v\n%s", err, out.String())
	}
	f.mustGraft("other")
	freed(t, state)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("outer: %v\n%s", err, out.String())
	}
	if got := f.read("out"); got != "other\nmid\nhere\n" {
		t.Errorf("steps ran %q\n%s", got, out.String())
	}
}

// A step the host did not start comes back to this machine under the ticket
// the wrapper has.
func TestUserRemoteHeavyWrapperBrokenHostStepWaits(t *testing.T) {
	for name, step := range map[string]string{"task": "{task: sent}", "graft": "[" + yamlQuote(graftBin) + ", sent]"} {
		t.Run(name, func(t *testing.T) {
			f, state := wrapperRepo(t, wrapperTasks+`  outer:
    heavy: true
    run: [`+step+`]
`)
			writeFile(t, filepath.Join(state, "broken"), "")
			cmd, out := f.start(f.work, "outer")
			defer stopTestChild(cmd)
			waitFor(t, func() bool { return strings.Contains(out.String(), "running here") })
			time.Sleep(100 * time.Millisecond) //nolint:test-fixed-sleep-before-assert // The step must not start on a busy machine: there is nothing to wait for.
			if _, err := os.Stat(f.path("out")); !os.IsNotExist(err) {
				t.Fatalf("a busy machine ran the step: %v\n%s", err, out.String())
			}
			freed(t, state)
			if err := cmd.Wait(); err != nil {
				t.Fatalf("outer: %v\n%s", err, out.String())
			}
			if got := f.read("out"); got != "sent\n" {
				t.Errorf("steps ran %q", got)
			}
			oneTicket(t, filepath.Join(state, "cache"), "admitted")
		})
	}
}

// graft exec under a waiting task runs what a refusal would stop elsewhere.
func TestUserRemoteHeavyWrapperNestedExecWaits(t *testing.T) {
	f, state := wrapperRepo(t, `  sub:
    run: [[`+yamlQuote(graftBin)+`, exec, --, sh, -c, 'echo exec >> out']]
  outer:
    heavy: true
    run: [{task: sub}]
`)
	cmd, out := f.start(f.work, "outer")
	defer stopTestChild(cmd)
	waitFor(t, func() bool { return strings.Contains(out.String(), "exec: "+inPlaceOfOuter) })
	if _, err := os.Stat(f.path("out")); !os.IsNotExist(err) {
		t.Fatalf("a busy machine ran the command: %v\n%s", err, out.String())
	}
	freed(t, state)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("outer: %v\n%s", err, out.String())
	}
	oneTicket(t, filepath.Join(state, "cache"), "admitted")
}

// Rush moves the ticket the wrapper already has.
func TestUserRemoteHeavyWrapperRushMovesItsTicket(t *testing.T) {
	f, state := wrapperRepo(t, wrapperTasks+`  outer:
    heavy: true
    run: [{task: sent}, {task: here}]
`)
	rush := newRushFixture(t, f)
	cmd, out := f.start(f.work, "outer")
	defer stopTestChild(cmd)
	waitFor(t, func() bool { return strings.Contains(out.String(), "waiting") && callsOf(t, state) != "" })
	rush.on()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("outer: %v\n%s", err, out.String())
	}
	oneTicket(t, filepath.Dir(rush.cache), "admitted pass")
}

// A wrapper waits only while it stands: the time its steps worked meanwhile
// is work.
func TestUserRemoteHeavyWrapperWaitIsTheTimeItStood(t *testing.T) {
	for name, step := range map[string]string{"task": "{task: here}", "graft": "[" + yamlQuote(graftBin) + ", here]"} {
		t.Run(name, func(t *testing.T) {
			f, state := wrapperRepo(t, wrapperTasks+`  slow:
    heavy: true
    remote: true
    run: [[sh, -c, 'sleep 1.5; echo slow >> out']]
  outer:
    heavy: true
    run: [{task: slow}, `+step+`]
`)
			cmd, out := f.start(f.work, "outer")
			defer stopTestChild(cmd)
			waitFor(t, func() bool { _, err := os.Stat(f.path("out")); return err == nil })
			time.Sleep(time.Second) //nolint:test-fixed-sleep-before-assert // This second is the wait the test measures.
			freed(t, state)
			if err := cmd.Wait(); err != nil {
				t.Fatalf("outer: %v\n%s", err, out.String())
			}
			for _, l := range readStats(t, filepath.Join(state, "cache", "graft", "stats.jsonl")) {
				if l.Kind == "task" && l.Task == "outer" && (l.WaitS < 0.8 || l.WaitS > l.WallS-1.4) {
					t.Errorf("outer waited %.2fs of %.2fs, want about 1s", l.WaitS, l.WallS)
				}
			}
		})
	}
}
