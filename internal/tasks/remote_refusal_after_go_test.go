package tasks

import (
	"bytes"
	"context"
	"fmt"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestEmptyAfterGOThenReady(t *testing.T) {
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
				t.Setenv(loadgate.EnvPriority, "")
				dir := filepath.Dir(p.calls)
				proc := os.Getenv(loadgate.ProcEnv)
				writeTestFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "akit/pressure.yaml"), "runnable: 22\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n")
				quiet := "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n"
				var stat strings.Builder
				stat.WriteString("cpu  1 1 1 1\n")
				for i := range 22 {
					stat.WriteString(fmt.Sprintf("cpu%d 1 1 1 1\n", i))
				}
				for path, data := range map[string]string{"meminfo": "MemTotal: 8388608 kB\nDirty: 1024 kB\nWriteback: 0 kB\n", "stat": stat.String() + "procs_running 2\nprocs_blocked 0\n", "loadavg": "0.00 0.00 0.00 1/100 1\n", "pressure/io": quiet, "pressure/memory": quiet, "vmstat": "nr_free_pages 1\npswpin 7\npswpout 0\n", "sys/vm/dirty_background_bytes": "67108864\n"} {
					writeTestFile(t, filepath.Join(proc, path), data)
				}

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
  two)
    if [ "$(grep -c '^two$' "$dir/calls")" = 1 ]; then
        printf 'READY\n' >&3
        IFS= read -r reply <&3 || exit 98
        echo "$reply" >> "$dir/statuses"
        [ "$reply" = GO ] || exit 95
    else
        printf "READY\n" >&3
        IFS= read -r reply <&3 || exit 98
        echo "retry received $reply" >> "$dir/statuses"
        [ "$reply" = GO ] || finish cancelled false 125
        "$@"
        finish ok true "$?"
    fi
    [ "$why" != blank ] || why=""; finish "$why" false "$code" ;;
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
				r.admitTask = nil
				path, e := loadLock()
				if e != nil {
					t.Fatal(e)
				}
				err := r.Gate(ctx)
				starts, _ := os.ReadFile(filepath.Join(dir, "starts"))
				t.Logf("prior=%s why=%q code=%d gate=%v PC=%q starts=%q heavy=%d leave=%t\n%s%s", prior, tc.reason, tc.code, err, p.sent(t), starts, r.heavy, r.splitLeave != nil, readTestFile(t, filepath.Join(dir, "statuses")), log.String())
				for _, s := range stepRecords(t) {
					t.Logf("run=%s task=%s host=%q reason=%q exit=%d", s.Run, s.Task, s.Host, s.Reason, s.Exit)
				}
				if r.heavy != 0 || r.splitLeave != nil {
					t.Error("gate state leaked")
				}
				for _, ext := range []string{".queue.*.lticket", ".*.admitted", ".*.reserve"} {
					left, e := filepath.Glob(path + ext)
					if e != nil || len(left) > 0 {
						t.Errorf("left=%v err=%v", left, e)
					}
				}
				lk, e := lock.Acquire(ctx, path, time.Second, "test reacquire", io.Discard)
				if e != nil {
					t.Errorf("load.lock reacquire: %v", e)
				} else {
					t.Log("load.lock reacquired")
					if e := lk.Release(); e != nil {
						t.Error(e)
					}
				}
				st, _ := stats.Path()
				raw, _ := os.ReadFile(filepath.Join(filepath.Dir(st), "admissions.jsonl"))
				for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
					t.Logf("admissions.jsonl %s", line)
				}
				if strings.Count(string(raw), `"verdict":"admitted"`) != 2 {
					t.Error("expected one admitted per local queue winner")
				}
				if err != nil || p.sent(t) != "one\ntwo\n" || string(starts) != "one-1\ntwo-1\nthree-1\n" || !strings.Contains(log.String(), "path broken:") {
					t.Error("a confirmed non-start on two must run two and three locally, exactly once")
				}
			})
		}
	}
}
