package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
)

// alongsideRepo is a repository whose gate runs the tasks one and two, the
// second alongside the first, both on the user's host; the scripts get the
// directory they meet in as $M and meet() there.
func alongsideRepo(t *testing.T, one, two, more string) (f *fixture, state string) {
	t.Helper()
	f, state = userRemoteRepo(t, "")
	meet := filepath.Join(state, "meet")
	if err := os.Mkdir(meet, 0o755); err != nil {
		t.Fatal(err)
	}
	const wait = "M=$1\nawait() { i=0; while [ ! -e \"$M/$1\" ]; do i=$((i+1)); [ $i -lt 1500 ] || { echo \"no $1\"; exit 9; }; sleep 0.01; done; }\n"
	f.write("one.sh", wait+one+"\n")
	f.write("two.sh", wait+two+"\n")
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none}\n"+
		"go_vet: {enabled: false, reason: not of this test}\ngo_fmt: {enabled: false, reason: not of this test}\n"+
		"gate:\n  - task: one\n  - {task: two, alongside: true}\n"+
		"tasks:\n"+
		"  one: {heavy: true, remote: true, run: [[sh, one.sh, "+yamlQuote(meet)+"]]}\n"+
		"  two: {heavy: true, remote: true, run: [[sh, two.sh, "+yamlQuote(meet)+"]]}\n"+more)
	return f, state
}

func statsOf(t *testing.T, state string) []statsLine {
	t.Helper()
	return readStats(t, filepath.Join(state, "cache", "graft", "stats.jsonl"))
}

// taskLines are the records of the task runs of name.
func taskLines(lines []statsLine, name string) (found []statsLine) {
	for _, l := range lines {
		if l.Kind == "task" && l.Task == name {
			found = append(found, l)
		}
	}
	return found
}

func wantInOrder(t *testing.T, out string, parts ...string) {
	t.Helper()
	rest := out
	for _, part := range parts {
		_, after, ok := strings.Cut(rest, part)
		if !ok {
			t.Fatalf("no %q in its place:\n%s", part, out)
		}
		rest = after
	}
}

// TestAlongsideOverlap: the two steps run at the same time, as each waits for
// the other to begin, and the output of the second comes as one block.
func TestAlongsideOverlap(t *testing.T) {
	t.Parallel()
	f, state := alongsideRepo(t,
		`touch "$M/one"; await two; echo one-first; await said; echo one-last`,
		`touch "$M/two"; await one; echo two-first; touch "$M/said"; echo two-last`, "")
	out := f.mustGraft("gate")
	wantInOrder(t, out, "gate 1/2: task one", "one-first", "one-last", "gate 2/2: task two", "two-first", "two-last")
	if calls := callsOf(t, state); !strings.Contains(calls, "one.sh") || !strings.Contains(calls, "two.sh") {
		t.Errorf("a step did not go to pc: %q\n%s", calls, out)
	}
}

// TestAlongsideRecords: the step of the other graft is recorded as one of the
// gate, whose own record counts both.
func TestAlongsideRecords(t *testing.T) {
	t.Parallel()
	f, state := alongsideRepo(t, `touch "$M/one"; await two`, `touch "$M/two"; await one`, "")
	out := f.mustGraft("gate")
	lines := statsOf(t, state)
	gates := taskLines(lines, "gate")
	if len(gates) != 1 {
		t.Fatalf("%d records of the gate, want 1\n%s", len(gates), out)
	}
	if g := gates[0]; g.Steps != 2 || g.PCSteps != 2 {
		t.Errorf("the gate counted %d steps, %d on pc, want 2 and 2", g.Steps, g.PCSteps)
	}
	for _, name := range []string{"one", "two"} {
		runs := taskLines(lines, name)
		if len(runs) != 1 {
			t.Fatalf("%d records of %s, want 1\n%s", len(runs), name, out)
		}
		if r := runs[0]; r.Run != gates[0].Run || r.In != "gate" || r.Top != "gate" || r.Exit != 0 {
			t.Errorf("%s: run %s, in %q, top %q, exit %d; want %s, gate, gate, 0", name, r.Run, r.In, r.Top, r.Exit, gates[0].Run)
		}
	}
	for _, l := range lines {
		if l.Kind == "command" && strings.Contains(l.Command, "gate-item") {
			t.Errorf("the graft of the second step recorded a command of its own: %+v", l)
		}
	}
}

// TestAlongsideGateWait: a step that waits for the host while the other works
// does not make the gate wait; the time both wait counts once.
func TestAlongsideGateWait(t *testing.T) {
	t.Parallel()
	const waits = "sleep 0.6; echo 'graft: x: heavy, admitted after 0.600s' >&2"
	for _, tc := range []struct {
		name, waiting    string
		gate, one, other float64
	}{
		{"one", "*two.sh*", 0, 0, 0.6},
		{"both", "*", 0.6, 0.6, 0.6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, state := alongsideRepo(t, `sleep 0.9`, `sleep 0.1`, "")
			writeFile(t, filepath.Join(state, "run.sh"), "case \"$*\" in "+tc.waiting+") "+waits+";; esac\nexec \"$@\"\n")
			out := f.mustGraft("gate")
			lines := statsOf(t, state)
			for name, want := range map[string]float64{"gate": tc.gate, "one": tc.one, "two": tc.other} {
				// The two begin a process start apart, hence the slack.
				if got := taskLines(lines, name); len(got) != 1 || got[0].WaitS < want-0.3 || got[0].WaitS > want+0.05 {
					t.Errorf("%s: %+v, want a wait of about %v s\n%s", name, got, want, out)
				}
			}
		})
	}
}

// TestAlongsideFirstFails: the failure of the first step stops the second.
func TestAlongsideFirstFails(t *testing.T) {
	t.Parallel()
	f, state := alongsideRepo(t, `await two; echo one-broke; exit 3`,
		`touch "$M/two"; echo two-began; await never`, "")
	start := time.Now()
	out, code := f.graft("", "gate")
	if code == 0 || time.Since(start) > 14*time.Second {
		t.Fatalf("exit %d after %s, want a failure at once\n%s", code, time.Since(start), out)
	}
	wantInOrder(t, out, "one-broke", "two-began", "stopped, a step alongside failed: ", "task two")
	if last := out[strings.LastIndex(strings.TrimSpace(out), "\n")+1:]; !strings.Contains(last, "task one") || strings.Contains(last, "task two") {
		t.Errorf("the failure %q does not name the first step alone\n%s", last, out)
	}
	if g := taskLines(statsOf(t, state), "gate"); len(g) != 1 || g[0].Exit != 3 {
		t.Errorf("the gate's record %+v, want one with exit 3", g)
	}
}

// TestAlongsideSecondFails: the failure of the second stops the first, and
// the gate's record has the reason of the second.
func TestAlongsideSecondFails(t *testing.T) {
	t.Parallel()
	f, state := alongsideRepo(t, `touch "$M/one"; echo one-began; await never`,
		`await one; echo two-broke; exit 4`, "")
	start := time.Now()
	out, code := f.graft("", "gate")
	if code == 0 || time.Since(start) > 14*time.Second {
		t.Fatalf("exit %d after %s, want a failure at once\n%s", code, time.Since(start), out)
	}
	wantInOrder(t, out, "one-began", "two-broke", "stopped, a step alongside failed: ", "task one")
	if last := out[strings.LastIndex(strings.TrimSpace(out), "\n")+1:]; !strings.Contains(last, "task two") || strings.Contains(last, "task one") {
		t.Errorf("the failure %q does not name the second step alone\n%s", last, out)
	}
	if g := taskLines(statsOf(t, state), "gate"); len(g) != 1 || g[0].Exit != 4 || strings.Contains(g[0].Reason, "cancelled") {
		t.Errorf("the gate's record %+v, want one with exit 4 and the reason of the second step", g)
	}
}

// TestAlongsideBothFail: with the first step failing too after the second
// did, the gate names the failure of the second and shows both outputs.
func TestAlongsideBothFail(t *testing.T) {
	t.Parallel()
	f, _ := alongsideRepo(t, `trap '' INT TERM; touch "$M/one"; await two; sleep 0.3; echo one-broke; exit 3`,
		`touch "$M/two"; await one; echo two-broke; exit 4`, "")
	out, code := f.graft("", "gate")
	if code == 0 {
		t.Fatalf("the gate passed\n%s", out)
	}
	wantInOrder(t, out, "one-broke", "two-broke")
	if !strings.Contains(out, `failed at "task two"`) {
		t.Errorf("the second failure is not named:\n%s", out)
	}
}

// TestAlongsideInTurn: with a step that stays here, or no host at all, the
// steps run one after the other and graft says why.
func TestAlongsideInTurn(t *testing.T) {
	t.Parallel()
	const second = `[ -e "$M/one-done" ] || { echo too early; exit 5; }; echo two-ran`
	t.Run("a step stays", func(t *testing.T) {
		t.Parallel()
		f, state := alongsideRepo(t, `sleep 0.2; touch "$M/one-done"`, second, "")
		f.write(".graft.yaml", strings.Replace(readFile(t, filepath.Join(f.work, ".graft.yaml")), "two: {heavy: true, remote: true", "two: {heavy: true, remote: false", 1))
		loaded(t, state)
		out := runUntilMachineWait(t, f, state, "gate")
		wantInOrder(t, out, "run in turn: ", "runs on this machine", "gate 1/2", "gate 2/2", "two-ran")
	})
	t.Run("local", func(t *testing.T) {
		t.Parallel()
		f, _ := alongsideRepo(t, `sleep 0.2; touch "$M/one-done"`, second, "")
		f.env = append(f.env, "GRAFT_HEAVY=local")
		out := f.mustGraft("gate")
		wantInOrder(t, out, "run in turn: ", "gate 1/2", "gate 2/2", "two-ran")
	})
}

// TestAlongsideFallback: when the host breaks under both steps, each runs
// here under an admission of its own, and the gate passes.
func TestAlongsideFallback(t *testing.T) {
	t.Parallel()
	f, state := alongsideRepo(t, `echo one-ran`, `echo two-ran`, "")
	writeFile(t, filepath.Join(state, "broken"), "")
	out := f.mustGraft("gate")
	wantInOrder(t, out, "one-ran", "gate 2/2", "two-ran")
	if g := taskLines(statsOf(t, state), "gate"); len(g) != 1 || g[0].Exit != 0 {
		t.Errorf("the gate's record %+v, want one that passed", g)
	}
}

// TestAlongsideCancel: Ctrl-C ends both steps and leaves nothing behind.
func TestAlongsideCancel(t *testing.T) {
	t.Parallel()
	f, state := alongsideRepo(t, `echo $$ > "$M/one.pid"; touch "$M/one"; await never`,
		`echo $$ > "$M/two.pid"; touch "$M/two"; await never`, "")
	cmd, out := f.start(f.work, "gate")
	meet := filepath.Join(state, "meet")
	eventually(t, "both steps began", 20*time.Second, func() bool {
		_, one := os.Stat(filepath.Join(meet, "one"))
		_, two := os.Stat(filepath.Join(meet, "two"))
		return one == nil && two == nil
	})
	if err := akitproc.SignalCmd(cmd, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Errorf("the cancelled gate passed\n%s", out.String())
	}
	waitForProcessGone(t, filepath.Join(meet, "one.pid"))
	waitForProcessGone(t, filepath.Join(meet, "two.pid"))
	if text := out.String(); strings.Contains(text, "a step alongside failed") {
		t.Errorf("a cancelled gate blames a step:\n%s", text)
	}
}

// TestAlongsideKilledGate: a gate killed at once takes the step of the other
// graft along.
func TestAlongsideKilledGate(t *testing.T) {
	t.Parallel()
	f, state := alongsideRepo(t, `touch "$M/one"; await never`,
		`echo $$ > "$M/two.pid"; touch "$M/two"; await never`, "")
	cmd, _ := f.start(f.work, "gate")
	meet := filepath.Join(state, "meet")
	eventually(t, "both steps began", 20*time.Second, func() bool {
		_, one := os.Stat(filepath.Join(meet, "one"))
		_, two := os.Stat(filepath.Join(meet, "two"))
		return one == nil && two == nil
	})
	if err := akitproc.SignalCmd(cmd, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	waitForProcessGone(t, filepath.Join(meet, "two.pid"))
}
