package tasks

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestEmptyOnNextStep(t *testing.T) {
	for _, prior := range []string{"queue_timeout", "control"} {
		for _, tc := range []struct {
			reason string
			code   int
		}{{"exec", 125}, {"", 125}, {"", 0}, {"exec", 0}} {
			t.Run(fmt.Sprintf("%s/%s_exit%d", prior, tc.reason, tc.code), func(t *testing.T) {
				p := newPCFirst(t)
				if err := stats.StartRun(); err != nil {
					t.Fatal(err)
				}
				dir := filepath.Dir(p.calls)
				worker := filepath.Join(dir, "worker")
				writeTestFile(t, worker, `#!/bin/sh
dir=$(dirname "$0")
status=$1; first=$2; why=$3; code=$4
shift 8
case "$*" in *one-*) k=one;; *two-*) k=two;; *three-*) k=three;; *) exit 97;; esac
echo "$k" >> "$dir/calls"
finish() {
 printf '{"stage":"queue","reason":"%s","started":%s,"queue_wait_ms":1,"exit":%s}\n' "$1" "$2" "$3" > "$status"
 cat "$status" >> "$dir/statuses"
 exit "$3"
}
case "$k" in
  one) finish "$first" false 125 ;;
  two) [ "$why" != blank ] || why=""; finish "$why" false "$code" ;;
esac
printf 'READY\n' >&3
IFS= read -r reply <&3 || exit 98
[ "$reply" = GO ] || finish cancelled false 125
"$@"
finish ok true "$?"
`)
				why := tc.reason
				if why == "" {
					why = "blank"
				}
				setPCFirstRemoteRun(t, []string{worker, "{status}", prior, why, fmt.Sprint(tc.code), "--control-fd={control}", "--tree", "{root}", "--"})
				cfg := gateWithTwoRemoteSteps()
				cfg.Gate = append(cfg.Gate, config.Step{Task: "three"})
				for _, name := range []string{"one", "two", "three"} {
					cmd := "echo " + name + "-$GRAFT_THREADS >> '" + dir + "/starts'"
					cfg.Tasks[name] = &config.Task{Heavy: true, Remote: new(true), Run: []config.Step{{Argv: []string{"sh", "-c", cmd}, Source: name}}}
				}
				var out, log bytes.Buffer
				r := p.runner(cfg, &out, &log)
				ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
				defer stop()
				err := r.Gate(ctx)
				starts, _ := os.ReadFile(filepath.Join(dir, "starts"))
				t.Logf("prior=%s why=%q code=%d gate=%v PC=%q starts=%q admitted=%d heavy=%d leave=%t\n%s%s", prior, tc.reason, tc.code, err, p.sent(t), starts, p.admitted, r.heavy, r.splitLeave != nil, readTestFile(t, filepath.Join(dir, "statuses")), log.String())
				for _, s := range stepRecords(t) {
					t.Logf("run=%s task=%s host=%q reason=%q exit=%d", s.Run, s.Task, s.Host, s.Reason, s.Exit)
				}
				if err != nil || p.sent(t) != "one\ntwo\n" || string(starts) != "one-1\ntwo-1\nthree-1\n" || !strings.Contains(log.String(), "path broken:") {
					t.Error("a confirmed non-start on two must run two and three locally, exactly once")
				}
			})
		}
	}
}
