package tasks

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/aiseeq/graft/v2/internal/stats"
)

const (
	placementEnv = "GRAFT_PLACEMENT"
	// continuesEnv names the last step this process finished on the host, so
	// that the host can admit the step without the queue (load.continue).
	continuesEnv = "GRAFT_CONTINUES"
	// costEnv names the step's command for its cost, which the host keeps by
	// it: there every step sent is one and the same wrapper.
	costEnv = "GRAFT_COST_KEY"
)

const hostEnvScript = `host_tmpdir=${TMPDIR:-}; export GRAFT_HOST_TMPDIR="$host_tmpdir"; exec "$@"`

// lastRemoteStep is the step that ended last on the host, "" once a next
// step was sent with it. It belongs to the process: the steps of one check
// go through several Runners, and of two parallel steps one continues it.
var lastRemoteStep struct {
	sync.Mutex
	id string
}

func swapLastRemoteStep(id string) string {
	lastRemoteStep.Lock()
	defer lastRemoteStep.Unlock()
	last := lastRemoteStep.id
	lastRemoteStep.id = id
	return last
}

// continuedStep is the step the worker command being built continues. A
// repeat continues nothing: the wait it repeats already used the mark up.
func (r *Runner) continuedStep() string {
	if len(r.frames) == 0 {
		return ""
	}
	p := &r.frames[len(r.frames)-1].placement
	if p.sent == p.last.StepID {
		return ""
	}
	p.sent = p.last.StepID
	return swapLastRemoteStep("")
}

// noteRemoteStep remembers the step of cmd, which ended on the host. A
// command that never started there left no mark to continue by.
func (r *Runner) noteRemoteStep(cmd *exec.Cmd) {
	id, ok := r.remoteStepIDs[cmd]
	delete(r.remoteStepIDs, cmd)
	if result := r.remoteStatuses[cmd]; ok && (!result.valid || result.status.Started) {
		swapLastRemoteStep(id)
	}
}

// Allocate before constructing the worker command, including every repeat.
func (r *Runner) workerKey() string {
	var p stats.Placement
	if n := len(r.frames); n > 0 {
		step := &r.frames[n-1].placement
		p = step.last.Next()
		step.control, step.status = nil, nil
	} else {
		p.Next()
	}
	return placementEnv + "=" + p.StepID + ":" + strconv.Itoa(p.Attempt)
}

// workerStep is what the graft that sent a step to this host tells about it.
type workerStep struct {
	key stats.Placement
	// continues is the step before it, "" for none.
	continues string
	// cost names the command, "" from a graft that does not send it.
	cost string
	// started is the file the wrapper of a staged step makes as it runs the
	// command: a step cancelled before that has run nothing.
	started string
}

// ran reports whether the command of the step was started.
func (s *workerStep) ran() (bool, error) {
	if s.started == "" {
		return true, nil
	}
	_, err := os.Lstat(s.started)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// stagedJob is the directory of the worker job whose command argv runs, ""
// for any other command.
func stagedJob(argv []string) string {
	dir := os.Getenv("J")
	if !filepath.IsAbs(dir) || len(argv) < 3 || argv[0] != "bash" || argv[1] != "-c" || !strings.Contains(argv[2], `"$J/cmd"`) {
		return ""
	}
	return dir
}

// The PC wrapper queues before the payload's env runs. Current workers
// stage the NUL-delimited argv in $J/cmd before starting that wrapper.
// Only accept graft's leading assignments, never search the user's command.
func stagedWorkerValues(argv []string) (placement, job, continues, cost string, err error) {
	dir := stagedJob(argv)
	if dir == "" {
		return "", "", "", "", nil
	}
	f, err := os.OpenFile(filepath.Join(dir, "cmd"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", "", "", nil
	}
	if err != nil {
		return "", "", "", "", fmt.Errorf("opening worker arguments: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", "", "", "", fmt.Errorf("checking worker arguments: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", "", "", "", nil
	}
	// Room for hostEnvScript and all four values.
	data, err := io.ReadAll(io.LimitReader(f, 1024))
	if err != nil {
		return "", "", "", "", fmt.Errorf("reading worker arguments: %w", err)
	}
	args := strings.TrimPrefix(string(data), "sh\x00-c\x00"+hostEnvScript+"\x00graft-host-env\x00")
	// A sender leaves out the values it has none for. One without its end
	// was cut and is not one.
	next := func(name string) string {
		rest, ok := strings.CutPrefix(args, "env\x00"+name+"=")
		value, rest, terminated := strings.Cut(rest, "\x00")
		if !ok || !terminated {
			return ""
		}
		args = rest
		return value
	}
	if placement = next(placementEnv); placement == "" {
		return "", "", "", "", nil
	}
	return placement, next(stats.EnvWorkerJob), next(continuesEnv), next(costEnv), nil
}

// workerTicket is the step another graft sent here to run argv, nil for a
// command of this machine.
func workerTicket(argv []string) (*workerStep, error) {
	if os.Getenv(HeavyOriginEnv) == "host" {
		return nil, nil
	}
	stagedPlacement, job, continues, cost := "", "", "", ""
	if os.Getenv(stats.EnvWorkerJob) == "" || os.Getenv(placementEnv) == "" {
		var err error
		stagedPlacement, job, continues, cost, err = stagedWorkerValues(argv)
		if err != nil {
			return nil, err
		}
	}
	if job != "" && os.Getenv(stats.EnvWorkerJob) == "" {
		if err := os.Setenv(stats.EnvWorkerJob, job); err != nil {
			return nil, fmt.Errorf("setting worker job: %w", err)
		}
		stats.SetWorkerJob(job)
	}
	value := os.Getenv(placementEnv)
	if value == "" {
		value = stagedPlacement
	}
	if value == "" {
		return nil, nil
	}
	id, attempt, _ := strings.Cut(value, ":")
	n, err := strconv.Atoi(attempt)
	if err != nil {
		return nil, fmt.Errorf("invalid worker placement attempt: %w", err)
	}
	if n < 1 || !stats.ValidStepID(id) {
		return nil, errors.New("invalid worker placement key")
	}
	step := &workerStep{key: stats.Placement{StepID: id, Attempt: n}, continues: cmp.Or(os.Getenv(continuesEnv), continues), cost: cmp.Or(os.Getenv(costEnv), cost)}
	if !stats.ValidStepID(step.continues) {
		step.continues = ""
	}
	if dir := stagedJob(argv); dir != "" {
		step.started = filepath.Join(dir, "started")
	}
	return step, nil
}

// markStepEnd leaves the mark of a step sent here once its command ended, by
// failure or signal too. The check goes on after both.
func (f *frame) markStepEnd() error {
	if f.stepEnd == nil {
		return nil
	}
	if ran, err := f.worker.ran(); err != nil || !ran {
		return err
	}
	return f.stepEnd()
}
