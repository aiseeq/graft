package tasks

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
const hostReportScript = hostPayloadScript + `id=$1 report=$2; shift 2
from=${report%/*}
dir=$(pwd -P) && mkdir -m 700 -- "$from" || { echo "graft: host: no directory for the test report" >&2; exit 125; }
trap 'rm -rf -- "$from"' EXIT
trap 'exit 143' HUP INT TERM
"$@"
c=$?
send_payload test-report "$report" "$dir"
exit $c`

// hostReportPath is a new name for a report on the host: in /tmp, the one
// temporary directory known to be there.
func hostReportPath() string {
	return "/tmp/graft-tests-" + rand.Text() + "/report.json"
}

// hostReportWords are the words that run t's step on the host under
// hostReportScript, and the report they bring back; nil when t has none.
func hostReportWords(t *config.Task, cmd *exec.Cmd) ([]string, *hostPayload) {
	path := lookupEnvValue(cmd.Env, config.TestReportEnv)
	if t == nil || !reportFile(t) || path == "" {
		return nil, nil
	}
	report := &hostPayload{id: rand.Text()}
	return []string{"sh", "-c", hostReportScript, "graft-test-report", report.id, path}, report
}

// hostReportRuns reads the jest report of cmd, which ran on the host, with
// the files named as here. An error keeps the report and the step's result
// from being used.
func (r *Runner) hostReportRuns(cmd *exec.Cmd, h *hostPayload) ([]stats.PackageRun, error) {
	if err := h.whole(cmd.ProcessState.ExitCode(), "jest"); err != nil {
		return nil, err
	}
	runs, err := testreport.ParseJest(h.data, h.extra)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		// The host may lack the test files; with none here too, a run here
		// costs nothing.
		return nil, errors.New("it lists no test file")
	}
	// jest names a file outside the step's directory by its path there.
	hostRoot, root := h.extra, cmd.Dir
	if rel, err := filepath.Rel(r.Root, cmd.Dir); err == nil && rel != "." {
		if top, ok := strings.CutSuffix(h.extra, "/"+filepath.ToSlash(rel)); ok {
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
// host's result does not stand, and the step runs here.
func (r *Runner) hostReportStep(ctx context.Context, cmd *exec.Cmd, source string, h *hostPayload, remoteStderr *bytes.Buffer) error {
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
