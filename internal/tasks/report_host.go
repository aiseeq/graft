package tasks

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testreport"
)

// hostReportMarker and the id of the run are the line before the report in
// the step's stderr, hostReportEndMarker starts the one after it.
const (
	hostReportMarker    = "\x1egraft-test-report:"
	hostReportEndMarker = "\x1egraft-test-report-end:"
)

// hostReportScript runs a step whose test runner writes its report to the
// file $2 on the host, and sends the file back after it: with the run's id
// $1, its SHA-256, the step's exit and its directory there. The
// file's directory is made here: one that exists is of another run.
const hostReportScript = `id=$1 report=$2; shift 2
from=${report%/*}
dir=$(pwd -P) && mkdir -m 700 -- "$from" || { echo "graft: host: no directory for the test report" >&2; exit 125; }
trap 'rm -rf -- "$from"' EXIT
trap 'exit 143' HUP INT TERM
"$@"
c=$?
sum=none
if [ -f "$report" ]; then
  sum=$(sha256sum <"$report")
  { printf '\036graft-test-report:%s\n' "$id"; cat -- "$report"; echo; } >&2
fi
printf '\036graft-test-report-end:%s %s %s %s\n' "$id" "${sum%% *}" "$c" "$dir" >&2
exit $c`

// hostReportPath is a new name for a report on the host: in /tmp, the one
// temporary directory known to be there.
func hostReportPath() string {
	return "/tmp/graft-tests-" + rand.Text() + "/report.json"
}

// hostReportWords are the words that run t's step on the host under
// hostReportScript, and the report they bring back; nil when t has none.
func hostReportWords(t *config.Task, cmd *exec.Cmd) ([]string, *hostReport) {
	path := lookupEnvValue(cmd.Env, config.TestReportEnv)
	if t == nil || !reportFile(t) || path == "" {
		return nil, nil
	}
	report := &hostReport{id: rand.Text()}
	return []string{"sh", "-c", hostReportScript, "graft-test-report", report.id, path}, report
}

// hostReport is the report a step on the host sent back.
type hostReport struct {
	id   string // of this run, random
	data []byte
	// open: the stream is the report's until its end.
	open, ended, foreign bool
	sum, exit, dir       string
}

// begin takes the id after hostReportMarker.
func (h *hostReport) begin(id string) {
	h.data, h.open = nil, true
	h.foreign = h.foreign || id != h.id
}

// end takes the rest of hostReportEndMarker's line.
func (h *hostReport) end(line string) {
	h.open, h.ended = false, true
	h.data = bytes.TrimSuffix(h.data, []byte("\n"))
	fields := append(strings.SplitN(line, " ", 4), "", "", "")
	h.foreign = h.foreign || fields[0] != h.id
	h.sum, h.exit, h.dir = fields[1], fields[2], fields[3]
}

// whole is nil when data is all that the step of this run, which ended with
// exit, wrote.
func (h *hostReport) whole(exit int) error {
	sum := sha256.Sum256(h.data)
	switch {
	case h.foreign:
		return errors.New("it is of another run")
	case !h.ended && !h.open:
		return errors.New("the host did not tell it")
	case h.sum == "none":
		return errors.New("the step wrote none")
	case h.sum != hex.EncodeToString(sum[:]):
		return errors.New("it is cut short or changed on the way")
	case h.exit != strconv.Itoa(exit):
		return fmt.Errorf("jest exited %s there, run exited %d", h.exit, exit)
	}
	return nil
}

// hostReportRuns reads the jest report of cmd, which ran on the host, with
// the files named as here. An error keeps the report and the step's result
// from being used.
func (r *Runner) hostReportRuns(cmd *exec.Cmd, h *hostReport) ([]stats.PackageRun, error) {
	if err := h.whole(cmd.ProcessState.ExitCode()); err != nil {
		return nil, err
	}
	runs, err := testreport.ParseJest(h.data, h.dir)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		// The host may lack the test files; with none here too, a run here
		// costs nothing.
		return nil, errors.New("it lists no test file")
	}
	// jest names a file outside the step's directory by its path there.
	hostRoot, root := h.dir, cmd.Dir
	if rel, err := filepath.Rel(r.Root, cmd.Dir); err == nil && rel != "." {
		if top, ok := strings.CutSuffix(h.dir, "/"+filepath.ToSlash(rel)); ok {
			hostRoot, root = top, r.Root
		}
	}
	for i := range runs {
		file := &runs[i].Package
		if rest, ok := strings.CutPrefix(*file, hostRoot+"/"); ok {
			*file = filepath.ToSlash(root) + "/" + rest
		}
		path := filepath.FromSlash(*file)
		if !filepath.IsAbs(path) {
			path = filepath.Join(cmd.Dir, path)
		}
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("%s is not a file here", *file)
		}
	}
	return runs, nil
}

// hostReportStep is reportFileStep for a step sent to the host: its report
// comes back in the step's stderr. Without a whole one of this run the
// host's result does not stand, and the step runs here, as one that wrote
// files there does.
func (r *Runner) hostReportStep(ctx context.Context, cmd *exec.Cmd, source string, h *hostReport, remoteStderr *bytes.Buffer) error {
	tree := r.treeID()
	var runs []stats.PackageRun
	var rerr error
	use, err := r.measureWithReason(ctx, cmd, source, true, true, remoteStderr, func() string {
		runs, rerr = r.hostReportRuns(cmd, h)
		return testreport.FailureReason(runs)
	}, nil, true)
	if cmd.ProcessState == nil {
		return err // it did not start
	}
	r.noteBrokenRemote(ctx, cmd, err, remoteStderr.String())
	if rerr == nil {
		r.recordTests(runs, runs, tree, config.TestsJest, use)
		return err
	}
	status, told := r.remoteStatuses[cmd]
	if ctx.Err() != nil || r.remoteBrokenReason != "" || told && status.valid && !status.status.Started {
		return errors.Join(err, ctx.Err()) // the step did not run, or was stopped
	}
	why := "its jest report is not used: " + rerr.Error()
	if r.remoteStatusBlocksFallback || !r.userRemote && r.remoteHeavy.BrokenExit == 0 {
		// What became of the step is unknown, or the project's host runs no
		// step twice: it fails.
		r.observeStepReport(cmd, stepReport{readErr: rerr})
		fmt.Fprintf(r.Stderr, "graft: %s: %s: %s\n", currentTask(r), r.remoteHeavy.Host, why)
		return errors.Join(err, errors.New(why))
	}
	r.hostWrote = hostWrote{why: why, code: cmd.ProcessState.ExitCode()}
	return errors.Join(err, errHostWrote)
}
