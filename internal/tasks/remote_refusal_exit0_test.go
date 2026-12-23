package tasks

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// A command the host did not start has not passed, whatever its client
// exits with: the task runs from its first command here.
func TestHostRefusalWithExitZeroRunsHere(t *testing.T) {
	for _, reason := range []string{"exec", ""} {
		for _, gate := range []bool{true, false} {
			name := "task"
			if gate {
				name = "gate"
			}
			t.Run(name+"/reason="+reason, func(t *testing.T) {
				p := newPCFirst(t)
				if err := stats.StartRun(); err != nil {
					t.Fatal(err)
				}
				d := filepath.Dir(p.calls)
				worker := filepath.Join(d, "worker")
				writeTestFile(t, worker, `#!/bin/sh
d=$(dirname "$0")
status=$1; why=$2; shift 5
case "$*" in
*FIRST*)
 echo one >> "$d/calls"
 printf '{"reason":"%s","stage":"queue","queue_wait_ms":1,"started":false,"exit":0}\n' "$why" > "$status"
 exit 0;;
esac
echo two >> "$d/calls"
"$@" || exit 95
echo '{"reason":"ok","stage":"run","queue_wait_ms":0,"started":true,"exit":0}' > "$status"
`)
				setPCFirstRemoteRun(t, []string{worker, "{status}", reason, "--tree", "{root}", "--"})
				var steps []config.Step
				for _, k := range []string{"FIRST", "SECOND"} {
					steps = append(steps, config.Step{Source: k, Argv: []string{"sh", "-c", "echo " + k + " >> '" + d + "/starts'"}})
				}
				cfg := &config.Config{
					GoFmt: config.GoFmt{Enabled: new(false)}, GoVet: config.GoVet{Enabled: new(false)},
					Gate:  []config.Step{{Task: "pair"}},
					Tasks: map[string]*config.Task{"pair": {Heavy: true, Remote: new(true), Run: steps}},
				}
				var out, log bytes.Buffer
				r := p.runner(cfg, &out, &log)
				run := func() error { return r.Run(t.Context(), "pair", nil) }
				if gate {
					run = func() error { return r.Gate(t.Context()) }
				}
				if err := run(); err != nil {
					t.Fatalf("%v\n%s", err, log.String())
				}
				starts, err := os.ReadFile(filepath.Join(d, "starts"))
				if err != nil || string(starts) != "FIRST\nSECOND\n" {
					t.Errorf("commands run: %q, %v; want each once, in order\n%s", starts, err, log.String())
				}
				if sent := p.sent(t); sent != "one\n" {
					t.Errorf("sent to the host: %q, want only the refused command", sent)
				}
				for _, s := range stepRecords(t) {
					if s.Host != "" && (s.Exit == 0 || s.Reason == "") {
						t.Errorf("the refusal is recorded with exit %d, reason %q", s.Exit, s.Reason)
					}
				}
			})
		}
	}
}
