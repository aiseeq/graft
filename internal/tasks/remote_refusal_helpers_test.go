package tasks

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// refusalCase is one worker refusal of the second gate step: the reason it
// writes to the status file and its process exit code, after the first step
// was refused with prior.
type refusalCase struct {
	prior  string
	reason string
	code   int
}

// forRefusalCases runs fn for every prior refusal of the first step and every
// form of a confirmed non-start of the second one.
func forRefusalCases(t *testing.T, fn func(t *testing.T, tc refusalCase)) {
	t.Helper()
	for _, prior := range []string{"queue_timeout", "control"} {
		for _, c := range []struct {
			reason string
			code   int
		}{{"exec", 125}, {"", 125}, {"", 0}, {"exec", 0}} {
			tc := refusalCase{prior: prior, reason: c.reason, code: c.code}
			t.Run(fmt.Sprintf("%s/%s_exit%d", prior, c.reason, c.code), func(t *testing.T) { fn(t, tc) })
		}
	}
}

// refusalWorkerScript is a worker pc stand-in: step one is refused with the
// prior reason, step two runs twoBody, any other step waits for GO and runs.
func refusalWorkerScript(twoBody string) string {
	return `#!/bin/sh
dir=$(dirname "$0")
status=$1; first=$2; why=$3; code=$4
shift 8
case "$*" in *'echo one-'*) k=one;; *'echo two-'*) k=two;; *'echo three-'*) k=three;; *) exit 97;; esac
echo "$k" >> "$dir/calls"
finish() {
 printf '{"stage":"queue","reason":"%s","started":%s,"queue_wait_ms":1,"exit":%s}\n' "$1" "$2" "$3" > "$status"
 cat "$status" >> "$dir/statuses"
 exit "$3"
}
case "$k" in
  one) finish "$first" false 125 ;;
  two)` + twoBody + ` ;;
esac
printf 'READY\n' >&3
IFS= read -r reply <&3 || exit 98
[ "$reply" = GO ] || finish cancelled false 125
"$@"
finish ok true "$?"
`
}

// refusalAfterGOBody refuses step two without a start after GO on its first
// attempt and runs it on a retry.
const refusalAfterGOBody = `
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
    [ "$why" != blank ] || why=""; finish "$why" false "$code"`

// quietRefusalMachine makes the laptop admission see an idle machine.
func quietRefusalMachine(t *testing.T) {
	t.Helper()
	t.Setenv(loadgate.EnvPriority, "")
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
}

// refusalGate starts a stats run, writes the worker script with twoBody and
// returns a gate of three heavy remote steps whose commands append to
// dir/starts.
func refusalGate(t *testing.T, p *pcFirst, tc refusalCase, twoBody string) (*config.Config, string) {
	t.Helper()
	if err := stats.StartRun(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(p.calls)
	worker := filepath.Join(dir, "worker")
	writeTestFile(t, worker, refusalWorkerScript(twoBody))
	why := tc.reason
	if why == "" {
		why = "blank"
	}
	setPCFirstRemoteRun(t, []string{worker, "{status}", tc.prior, why, fmt.Sprint(tc.code), "--control-fd={control}", "--tree", "{root}", "--"})
	cfg := gateWithTwoRemoteSteps()
	cfg.Gate = append(cfg.Gate, config.Step{Task: "three"})
	for _, name := range []string{"one", "two", "three"} {
		cmd := "echo " + name + "-$GRAFT_THREADS >> '" + dir + "/starts'"
		cfg.Tasks[name] = &config.Task{Heavy: true, Remote: new(true), Run: []config.Step{{Argv: []string{"sh", "-c", cmd}, Source: name}}}
	}
	return cfg, dir
}

// logRefusalRun logs the worker statuses, the gate output and the step records.
func logRefusalRun(t *testing.T, tc refusalCase, dir string, gateErr error, sent string, starts []byte, extra string, log string) {
	t.Helper()
	t.Logf("prior=%s why=%q code=%d gate=%v PC=%q starts=%q %s\n%s%s", tc.prior, tc.reason, tc.code, gateErr, sent, starts, extra, readTestFile(t, filepath.Join(dir, "statuses")), log)
	for _, s := range stepRecords(t) {
		t.Logf("run=%s task=%s host=%q reason=%q exit=%d", s.Run, s.Task, s.Host, s.Reason, s.Exit)
	}
}

// wantTwoAndThreeHere checks that a confirmed non-start on step two ran two
// and three here, each exactly once.
func wantTwoAndThreeHere(t *testing.T, gateErr error, sent string, starts []byte, log string) {
	t.Helper()
	if gateErr != nil || sent != "one\ntwo\n" || string(starts) != "one-1\ntwo-1\nthree-1\n" || !strings.Contains(log, "path broken:") {
		t.Error("a confirmed non-start on two must run two and three locally, exactly once")
	}
}
