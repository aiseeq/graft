package tasks

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

type remoteWorkerStatus = stats.WorkerStatus

// refusalReason is the status's reason with the worker's text after it. The
// reasons of the queue are compared as they are and get no text.
func refusalReason(s remoteWorkerStatus) string {
	reason := s.Reason
	switch reason {
	case "queue_timeout", "cancelled", "control":
		return reason
	case "":
		reason = "worker refused without a reason"
	}
	if text := strings.Join(strings.Fields(s.Error), " "); text != "" {
		reason += " (" + text + ")"
	}
	return reason
}

type remoteWorkerStatusResult struct {
	waitEnd time.Time
	status  remoteWorkerStatus
	valid   bool
	readErr error
}

func newRemoteStatusPath(command []string) (string, string, error) {
	if !config.CommandNamesStatus(command) {
		return "", "", nil
	}
	dir, err := os.MkdirTemp("", "graft-remote-status-")
	if err != nil {
		return "", "", fmt.Errorf("creating remote status directory: %w", err)
	}
	path := filepath.Join(dir, "status.json")
	return path, dir, nil
}

func (r *Runner) readRemoteStatus(cmd *exec.Cmd) (remoteWorkerStatusResult, bool) {
	path, ok := r.remoteStatusPaths[cmd]
	if !ok {
		return remoteWorkerStatusResult{}, false
	}
	delete(r.remoteStatusPaths, cmd)
	if path != "" {
		defer os.RemoveAll(filepath.Dir(path))
	}
	status, err := readRemoteWorkerStatus(path)
	// A status that cannot be read keeps its error for the step's reason.
	result := remoteWorkerStatusResult{status: status, valid: err == nil, readErr: err}
	r.cacheRemoteStatus(cmd, result)
	return result, true
}

// readRemoteWorkerStatus reads the status worker pc wrote; a missing field,
// a null or a value out of range is an error, so the outcome stays unknown.
func readRemoteWorkerStatus(path string) (remoteWorkerStatus, error) {
	var status remoteWorkerStatus
	data, err := os.ReadFile(path)
	if err != nil {
		return status, fmt.Errorf("reading worker status: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return status, fmt.Errorf("parsing worker status: %w", err)
	}
	for _, key := range []string{"reason", "stage", "queue_wait_ms", "started", "exit"} {
		if value, ok := fields[key]; !ok || string(value) == "null" {
			return status, fmt.Errorf("missing worker status field %q", key)
		}
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return status, fmt.Errorf("parsing worker status: %w", err)
	}
	if !validRemoteWorkerStatus(status) {
		return status, fmt.Errorf("invalid worker status fields")
	}
	return status, nil
}

func (r *Runner) cacheRemoteStatus(cmd *exec.Cmd, result remoteWorkerStatusResult) {
	if r.remoteStatuses == nil {
		r.remoteStatuses = make(map[*exec.Cmd]remoteWorkerStatusResult)
	}
	r.remoteStatuses[cmd] = result
}

func (r *Runner) setRemoteStatusPath(cmd *exec.Cmd, path string) {
	if r.remoteStatusPaths == nil {
		r.remoteStatusPaths = make(map[*exec.Cmd]string)
	}
	r.remoteStatusPaths[cmd] = path
}

func (r *Runner) discardRemoteStatusPath(cmd *exec.Cmd) bool {
	path, ok := r.remoteStatusPaths[cmd]
	if !ok {
		return false
	}
	delete(r.remoteStatusPaths, cmd)
	if path != "" {
		_ = os.RemoveAll(filepath.Dir(path)) //nolint:ignored-error // Removing an expired remote status cache is best-effort.
	}
	return true
}

func validRemoteWorkerStatus(s remoteWorkerStatus) bool {
	if s.QueueWaitMS < 0 || s.Exit < 0 || s.Exit > 255 {
		return false
	}
	return true
}

func (r *Runner) remoteStatus(cmd *exec.Cmd) (remoteWorkerStatusResult, bool) {
	if result, ok := r.remoteStatuses[cmd]; ok {
		return result, true
	}
	return r.readRemoteStatus(cmd)
}

// Observe the local receipt before processing output. Completion of a
// started payload is not evidence of when its queue wait ended.
func (r *Runner) observeWorkerReply(cmd *exec.Cmd, control *workerControl, returned time.Time) {
	result, present := r.remoteStatus(cmd)
	if !present {
		return
	}
	if result.valid && !result.status.Started {
		result.waitEnd = returned
	}
	if control != nil {
		if ready := control.readyAt.Load(); ready != nil {
			result.waitEnd = *ready
		}
	}
	r.cacheRemoteStatus(cmd, result)
}

func (r *Runner) applyRemoteWorkerStatus(cmd *exec.Cmd, use *stats.Usage, stepStart time.Time, code *int, reason *string, errp *error) {
	result, present := r.remoteStatus(cmd)
	if !present {
		return
	}
	if !result.valid {
		if len(r.frames) > 0 {
			r.frames[len(r.frames)-1].remoteStarted = true
		}
		r.remoteStatusBlocksFallback = true
		*reason = "исход на PC неизвестен"
		if *code == 0 {
			*code = 1
		}
		if *errp == nil {
			*errp = fmt.Errorf("исход на PC неизвестен")
		} else {
			*errp = fmt.Errorf("исход на PC неизвестен: %w", *errp)
		}
		return
	}
	s := result.status
	if span, known := s.QueueInterval(result.waitEnd); known {
		// Replace the stderr estimate for this worker, preserving child waits.
		use.WaitSpans = slices.DeleteFunc(use.WaitSpans, func(w stats.WaitSpan) bool {
			return w.Why == WhyHost && w.Start.Equal(stepStart)
		})
		use.WaitSpans = append(use.WaitSpans, span)
		use.UnionWaits()
	} else if s.QueueWaitMS > 0 {
		// Use the reported queue duration when the host status lacks an interval.
		d := time.Duration(s.QueueWaitMS) * time.Millisecond
		use.Wait += d
		if use.WaitWhy == nil {
			use.WaitWhy = make(map[string]time.Duration)
		}
		use.WaitWhy[WhyHost] += d
		use.WaitSpans = append(use.WaitSpans, stats.NewWaitSpan(stepStart, stepStart.Add(d), WhyHost))
		// The host's admission line may report the same queue wait: count it once.
		use.UnionWaits()
	}
	if !s.Started {
		*reason = refusalReason(s)
		// A command that did not start has not passed, whatever its client
		// exits with.
		if *code == 0 {
			*code = 1
		}
		if len(r.frames) > 0 && r.frames[len(r.frames)-1].remoteStarted {
			failure := "PC отказал после начатых шагов: " + *reason
			if *errp == nil {
				*errp = fmt.Errorf("%s", failure)
			} else {
				*errp = fmt.Errorf("%s: %w", failure, *errp)
			}
		} else if *errp == nil {
			*errp = fmt.Errorf("the host did not start the command: %s", *reason)
		}
		r.remoteBrokenReason = *reason
		return
	}
	if len(r.frames) > 0 {
		r.frames[len(r.frames)-1].remoteStarted = true
	}
	if s.Reason == "ok" {
		return
	}
	r.remoteStatusBlocksFallback = true
	*reason = "исход на PC: " + s.Reason
	if *code == 0 {
		*code = 1
	}
	if *errp == nil {
		*errp = fmt.Errorf("%s", *reason)
	} else {
		*errp = fmt.Errorf("%s: %w", *reason, *errp)
	}
}
