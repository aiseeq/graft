package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gateOnLoadedMachine runs graft gate on the loaded machine of state. A gate
// that waits for this machine is let in by calming the machine: waited says
// so, and code is graft's exit code either way.
func gateOnLoadedMachine(t *testing.T, f *fixture, state string) (out string, code int, waited bool) {
	t.Helper()
	loaded(t, state)
	g := startGraft(t, f, "gate")
	deadline := time.After(graftRunLimit)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-g.done:
			return g.out.String(), exitCodeOf(t, err), waited
		case <-deadline:
			g.kill()
			t.Fatalf("graft gate still ran after %s:\n%s", graftRunLimit, g.out.String())
		case <-tick.C:
			if !waited && strings.Contains(g.out.String(), ", waiting\n") {
				waited = true
				setRunnable(t, filepath.Join(state, "proc"), 1)
			}
		}
	}
}

func exitCodeOf(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("graft gate: %v", err)
	}
	return exit.ExitCode()
}

// stepHere is the here of the last stats record of the gate's step.
func stepHere(t *testing.T, state, step string) (string, bool) {
	t.Helper()
	here, found := "", false
	for _, rec := range readStats(t, filepath.Join(state, "cache", "graft", "stats.jsonl")) {
		if rec.Kind == "step" && rec.Step == step {
			here, found = rec.Here, true
		}
	}
	return here, found
}

// TestBusySplitGateRunsSmallGofmtWithoutWaiting: a split gate whose only
// step here is gofmt over a small tree does not wait for the busy machine;
// its stats say why.
func TestBusySplitGateRunsSmallGofmtWithoutWaiting(t *testing.T) {
	f, state := userRemoteRepo(t, "")
	out, code, waited := gateOnLoadedMachine(t, f, state)
	if code != 0 || waited {
		t.Fatalf("exit %d, waited for this machine %v, want 0 without a wait:\n%s", code, waited, out)
	}
	if calls := callsOf(t, state); !strings.Contains(calls, "go vet ./...") {
		t.Fatalf("the gate did not split, go vet did not go to pc: %q\n%s", calls, out)
	}
	if !strings.Contains(out, "not waiting for the machine") {
		t.Errorf("the gate did not say it does not wait for the machine:\n%s", out)
	}
	if here, _ := stepHere(t, state, "gofmt -l"); !strings.HasPrefix(here, "gofmt is a light local gate check: ") {
		t.Errorf("gofmt here = %q, want the light local check with its size", here)
	}
}

// TestBusySplitGateUnformattedFileFailsWithoutWaiting: the gofmt that does
// not wait still checks the whole tree, a committed file pre-queue checks of
// changes do not see with it, and fails the gate.
func TestBusySplitGateUnformattedFileFailsWithoutWaiting(t *testing.T) {
	f, state := userRemoteRepo(t, "")
	f.write("old.go", "package a\n\nfunc  Old() {}\n")
	f.git("add", "-A")
	f.git("commit", "-m", "initial")
	// The version tag is the gate's base: old.go is not a change.
	f.git("tag", "v0.1.0")
	f.write("b.go", "package a\n\nfunc B() {}\n")
	out, code, waited := gateOnLoadedMachine(t, f, state)
	if code != 1 || waited {
		t.Fatalf("exit %d, waited for this machine %v, want 1 without a wait:\n%s", code, waited, out)
	}
	if !strings.Contains(out, "Go files need formatting: old.go") || !strings.Contains(out, ": gofmt -l\n") {
		t.Errorf("the gate step gofmt did not name the unformatted file:\n%s", out)
	}
}

// TestBusySplitGateWaitsForALargeGoFile: one Go file over the bound of a
// light gofmt, here in a nested module, makes gofmt wait, as before.
func TestBusySplitGateWaitsForALargeGoFile(t *testing.T) {
	f, state := userRemoteRepo(t, "")
	f.write("sub/go.mod", "module example.com/sub\n\ngo 1.26\n")
	f.write("sub/big.go", "package sub\n\n// "+strings.Repeat("x", 1<<20)+"\n")
	out, code, waited := gateOnLoadedMachine(t, f, state)
	if code != 0 || !waited {
		t.Fatalf("exit %d, waited for this machine %v, want 0 after a wait:\n%s", code, waited, out)
	}
	if here, _ := stepHere(t, state, "gofmt -l"); here != "gofmt is a local gate check" {
		t.Errorf("gofmt here = %q, want the local check", here)
	}
}

// lexGateRepo is userRemoteRepo with Markdown outputs of the given number of
// codices and a lex in PATH that exits with exit.
func lexGateRepo(t *testing.T, codices int, exit string) (*fixture, string) {
	t.Helper()
	f, state := userRemoteRepo(t, "")
	for i := range codices {
		codex := filepath.Join(t.TempDir(), "codex")
		writeFile(t, filepath.Join(codex, "manifest", "projectA-CLAUDE.md.yaml"), "schema: 1\n")
		f.write("doc"+string(rune('a'+i))+".md", "<!-- lex: "+filepath.ToSlash(codex)+"/manifest/projectA-CLAUDE.md.yaml -->\nbody\n")
	}
	stubDir := t.TempDir()
	writeFile(t, filepath.Join(stubDir, "lex"), "#!/bin/sh\necho 'projectA-CLAUDE.md: edited by hand'\nexit "+exit+"\n")
	if err := os.Chmod(filepath.Join(stubDir, "lex"), 0o755); err != nil {
		t.Fatal(err)
	}
	setFixtureEnv(f, "PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f, state
}

const lexStep = "lex check --codex <path> --outputs-under <root>"

// TestBusySplitGateRunsLexOfOneCodexWithoutWaiting: lex of one codex is a
// light step here; its finding still fails the gate.
func TestBusySplitGateRunsLexOfOneCodexWithoutWaiting(t *testing.T) {
	for _, tc := range []struct {
		exit string
		code int
	}{{"0", 0}, {"1", 1}} {
		t.Run("lex exit "+tc.exit, func(t *testing.T) {
			f, state := lexGateRepo(t, 1, tc.exit)
			out, code, waited := gateOnLoadedMachine(t, f, state)
			if code != tc.code || waited {
				t.Fatalf("exit %d, waited for this machine %v, want %d without a wait:\n%s", code, waited, tc.code, out)
			}
			if tc.code != 0 && !strings.Contains(out, "lex absorb") {
				t.Errorf("the lex finding did not fail the gate with its hint:\n%s", out)
			}
			if here, _ := stepHere(t, state, lexStep); !strings.HasPrefix(here, "lex is a light local gate check: ") {
				t.Errorf("lex here = %q, want the light local check", here)
			}
		})
	}
}

// TestBusySplitGateWaitsForLexOfManyCodices: lex over more codices than
// the light check takes waits for this machine, as before.
func TestBusySplitGateWaitsForLexOfManyCodices(t *testing.T) {
	f, state := lexGateRepo(t, 3, "0")
	out, code, waited := gateOnLoadedMachine(t, f, state)
	if code != 0 || !waited {
		t.Fatalf("exit %d, waited for this machine %v, want 0 after a wait:\n%s", code, waited, out)
	}
	if here, _ := stepHere(t, state, lexStep); here != "lex is a local gate check" {
		t.Errorf("lex here = %q, want the local check", here)
	}
	if here, _ := stepHere(t, state, "gofmt -l"); !strings.HasPrefix(here, "gofmt is a light local gate check: ") {
		t.Errorf("gofmt here = %q, want the light local check with its size", here)
	}
}
