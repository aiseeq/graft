package tasks

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/aiseeq/graft/v2/internal/stats"
)

const (
	placementEnv = "GRAFT_PLACEMENT"
	// continuesEnv is what a graft up to v2.176 still sends; nothing reads it.
	continuesEnv = "GRAFT_CONTINUES"
	// costEnv names the step's command for its cost, which the host keeps by
	// it: there every step sent is one and the same wrapper.
	costEnv = "GRAFT_COST_KEY"
)

const hostEnvScript = `host_tmpdir=${TMPDIR:-}; export ` + hostTmpdirEnv + `="$host_tmpdir"; exec "$@"`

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
	// cost names the command, "" from a graft that does not send it.
	cost string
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
func stagedWorkerValues(argv []string) (placement, job, cost string, err error) {
	dir := stagedJob(argv)
	if dir == "" {
		return "", "", "", nil
	}
	f, err := os.OpenFile(filepath.Join(dir, "cmd"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", "", nil
	}
	if err != nil {
		return "", "", "", fmt.Errorf("opening worker arguments: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", "", "", fmt.Errorf("checking worker arguments: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", "", "", nil
	}
	// Room for hostEnvScript and the placement, job and cost values.
	data, err := io.ReadAll(io.LimitReader(f, 1024))
	if err != nil {
		return "", "", "", fmt.Errorf("reading worker arguments: %w", err)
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
		return "", "", "", nil
	}
	job = next(stats.EnvWorkerJob)
	next(continuesEnv)
	return placement, job, next(costEnv), nil
}

// workerTicket is the step another graft sent here to run argv, nil for a
// command of this machine.
func workerTicket(argv []string) (*workerStep, error) {
	if os.Getenv(HeavyOriginEnv) == "host" {
		return nil, nil
	}
	stagedPlacement, job, cost := "", "", ""
	if os.Getenv(stats.EnvWorkerJob) == "" || os.Getenv(placementEnv) == "" {
		var err error
		stagedPlacement, job, cost, err = stagedWorkerValues(argv)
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
	return &workerStep{key: stats.Placement{StepID: id, Attempt: n}, cost: cmp.Or(os.Getenv(costEnv), cost)}, nil
}
