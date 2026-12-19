package tasks

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
)

// heldProbe is a step that prints its name and whether this machine's
// admission is held while it runs: HELD when the admission file exists.
func heldProbe(held, name string) config.Step {
	script := "if [ -e '" + held + "' ]; then echo " + name + ":HELD; else echo " + name + ":FREE; fi"
	return config.Step{Argv: []string{"sh", "-c", script}, Source: name}
}

// splitHoldRunner is a runner of a split gate (the user's host under when:
// always) whose admission here creates the file held and whose release
// removes it, counting the admissions.
func splitHoldRunner(t *testing.T, cfg *config.Config, out, log *bytes.Buffer) (*Runner, *pcFirst, *int, string) {
	t.Helper()
	p := newPCFirst(t)
	held := filepath.Join(t.TempDir(), "held")
	r := p.runner(cfg, out, log)
	admissions := new(int)
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		*admissions++
		if err := os.WriteFile(held, nil, 0o600); err != nil {
			return loadgate.Admission{}, nil, err
		}
		return loadgate.Admission{}, func() error { return os.Remove(held) }, nil
	}
	if len(cfg.Gate) > 0 && cfg.GoFmt.Enabled == nil {
		writeTestFile(t, filepath.Join(p.root, "sample.go"), "package sample\n")
	}
	return r, p, admissions, held
}

func splitHoldTask(remote bool, step config.Step) *config.Task {
	return &config.Task{Heavy: true, Remote: &remote, Run: []config.Step{step}}
}

// TestSplitGateFreesAdmissionDuringHostSteps: a split gate whose first
// step runs here admitted and whose next two heavy steps go to the host does
// not hold this machine's admission while they run there; a later local step
// waits for this machine again.
func TestSplitGateFreesAdmissionDuringHostSteps(t *testing.T) {
	var out, log bytes.Buffer
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate:  []config.Step{{Task: "first"}, {Task: "one"}, {Task: "two"}, {Task: "last"}},
	}
	r, p, admissions, held := splitHoldRunner(t, cfg, &out, &log)
	cfg.Tasks = map[string]*config.Task{
		"first": splitHoldTask(false, heldProbe(held, "FIRST")),
		"one":   splitHoldTask(true, heldProbe(held, "ONE")),
		"two":   splitHoldTask(true, heldProbe(held, "TWO")),
		"last":  splitHoldTask(false, heldProbe(held, "LAST")),
	}
	if err := r.Gate(t.Context()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if got := out.String(); !strings.Contains(got, "FIRST:HELD\n") || !strings.Contains(got, "ONE:FREE\n") || !strings.Contains(got, "TWO:FREE\n") || !strings.Contains(got, "LAST:HELD\n") {
		t.Fatalf("host steps must run without this machine's admission, the local steps with it: output %q\n%s", got, log.String())
	}
	if sent := p.sent(t); !strings.Contains(sent, "echo ONE:") || !strings.Contains(sent, "echo TWO:") || strings.Contains(sent, "echo FIRST:") || strings.Contains(sent, "echo LAST:") {
		t.Fatalf("want ONE and TWO on the host, FIRST and LAST here; host got %q\n%s", sent, log.String())
	}
	if *admissions != 2 {
		t.Fatalf("admissions here = %d, want 2: the first step, then the local step after the host steps\n%s", *admissions, log.String())
	}
	if _, err := os.Stat(held); !os.IsNotExist(err) {
		t.Fatalf("admission still held after the gate: %v", err)
	}
}

// TestSplitGateLocalRunSharesAdmission: consecutive local steps of a split
// gate, each in its own task, share one admission that holds across them,
// and it is given back before the host step that follows.
func TestSplitGateLocalRunSharesAdmission(t *testing.T) {
	var out, log bytes.Buffer
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate:  []config.Step{{Task: "a"}, {Task: "b"}, {Task: "host"}},
	}
	r, p, admissions, held := splitHoldRunner(t, cfg, &out, &log)
	cfg.Tasks = map[string]*config.Task{
		"a":    splitHoldTask(false, heldProbe(held, "A")),
		"b":    splitHoldTask(false, heldProbe(held, "B")),
		"host": splitHoldTask(true, heldProbe(held, "HOST")),
	}
	if err := r.Gate(t.Context()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if got := out.String(); !strings.Contains(got, "A:HELD\n") || !strings.Contains(got, "B:HELD\n") || !strings.Contains(got, "HOST:FREE\n") {
		t.Fatalf("local steps must share one held admission, the host step run without it: output %q\n%s", got, log.String())
	}
	if sent := p.sent(t); !strings.Contains(sent, "echo HOST:") || strings.Contains(sent, "echo A:") || strings.Contains(sent, "echo B:") {
		t.Fatalf("want HOST alone on the host; host got %q\n%s", sent, log.String())
	}
	if *admissions != 1 {
		t.Fatalf("admissions here = %d, want 1 for the two local steps\n%s", *admissions, log.String())
	}
}

// TestSplitGateLightLocalChecksTakeNoAdmission: the built-in lex and gofmt
// run after the go vet sent to the host, both light, so without an
// admission here; lex over more codices than a light check takes waits for
// one, which gofmt after it shares.
func TestSplitGateLightLocalChecksTakeNoAdmission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		codices    int
		lex        string
		admissions int
	}{
		{"light lex and gofmt", 1, "FREE\n", 0},
		{"lex over its bound", lightLexCodices + 1, "HELD\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, log bytes.Buffer
			cfg := &config.Config{Gate: []config.Step{{Task: "host"}}}
			r, p, admissions, held := splitHoldRunner(t, cfg, &out, &log)
			cfg.Tasks = map[string]*config.Task{"host": splitHoldTask(true, heldProbe(held, "HOST"))}
			bin := t.TempDir()
			lexRan := filepath.Join(bin, "ran")
			script := "#!/bin/sh\nif [ -e '" + held + "' ]; then echo HELD; else echo FREE; fi >> '" + lexRan + "'\n"
			if err := os.WriteFile(filepath.Join(bin, "lex"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			for i := range tc.codices {
				codex := filepath.Join(bin, "codex"+string(rune('a'+i)))
				if err := os.MkdirAll(filepath.Join(codex, "manifest"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(p.root, "built"+string(rune('a'+i))+".md"), "<!-- lex: built from "+codex+"/manifest/built.yaml -->\ntext\n")
			}
			if err := r.Gate(t.Context()); err != nil {
				t.Fatalf("gate: %v\n%s", err, log.String())
			}
			if got, err := os.ReadFile(lexRan); err != nil || string(got) != strings.Repeat(tc.lex, tc.codices) {
				t.Fatalf("lex ran %q, %v; want %q a codex\n%s", got, err, tc.lex, log.String())
			}
			vet, lex, gofmt := strings.Index(out.String(), ": "+GoVetSource), strings.Index(out.String(), ": "+LexOutputsSource), strings.Index(out.String(), ": "+GoFmtSource)
			if vet < 0 || lex < vet || gofmt < lex {
				t.Fatalf("want go vet, lex, gofmt in this order: %q", out.String())
			}
			if sent := p.sent(t); !strings.Contains(sent, "vet") {
				t.Fatalf("go vet did not go to the host: %q\n%s", sent, log.String())
			}
			if *admissions != tc.admissions {
				t.Fatalf("admissions here = %d, want %d\n%s", *admissions, tc.admissions, log.String())
			}
		})
	}
}
