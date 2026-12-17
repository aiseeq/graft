package tasks

import (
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

const placementEnv = "GRAFT_PLACEMENT"

const hostEnvScript = `host_tmpdir=${TMPDIR:-}; export GRAFT_HOST_TMPDIR="$host_tmpdir"; exec "$@"`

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

// The PC wrapper queues before the payload's env runs. Current workers
// stage the NUL-delimited argv in $J/cmd before starting that wrapper.
// Only accept graft's leading assignments, never search the user's command.
func stagedWorkerValues(argv []string) (placement, job string, err error) {
	dir := os.Getenv("J")
	if !filepath.IsAbs(dir) || len(argv) < 3 || argv[0] != "bash" || argv[1] != "-c" || !strings.Contains(argv[2], `"$J/cmd"`) {
		return "", "", nil
	}
	f, err := os.OpenFile(filepath.Join(dir, "cmd"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("opening worker arguments: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", "", fmt.Errorf("checking worker arguments: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", "", nil
	}
	data, err := io.ReadAll(io.LimitReader(f, 256))
	if err != nil {
		return "", "", fmt.Errorf("reading worker arguments: %w", err)
	}
	args := strings.TrimPrefix(string(data), "sh\x00-c\x00"+hostEnvScript+"\x00graft-host-env\x00")
	var ok bool
	args, ok = strings.CutPrefix(args, "env\x00"+placementEnv+"=")
	if !ok {
		return "", "", nil
	}
	var terminated bool
	placement, args, terminated = strings.Cut(args, "\x00")
	if !terminated {
		return "", "", nil
	}
	jobArg, ok := strings.CutPrefix(args, "env\x00"+stats.EnvWorkerJob+"=")
	if !ok {
		return placement, "", nil
	}
	job, _, terminated = strings.Cut(jobArg, "\x00")
	if !terminated {
		return placement, "", nil
	}
	return placement, job, nil
}

func workerTicket(argv []string) (stats.Placement, error) {
	if os.Getenv(HeavyOriginEnv) == "host" {
		return stats.Placement{}, nil
	}
	stagedPlacement, job := "", ""
	if os.Getenv(stats.EnvWorkerJob) == "" || os.Getenv(placementEnv) == "" {
		var err error
		stagedPlacement, job, err = stagedWorkerValues(argv)
		if err != nil {
			return stats.Placement{}, err
		}
	}
	if os.Getenv(stats.EnvWorkerJob) == "" && job != "" {
		if err := os.Setenv(stats.EnvWorkerJob, job); err != nil {
			return stats.Placement{}, fmt.Errorf("setting worker job: %w", err)
		}
		stats.SetWorkerJob(job)
	}
	value := os.Getenv(placementEnv)
	if value == "" {
		value = stagedPlacement
		if value == "" {
			return stats.Placement{}, nil
		}
	}
	id, ordinal, _ := strings.Cut(value, ":")
	n, err := strconv.Atoi(ordinal)
	if err != nil {
		return stats.Placement{}, errors.New("invalid worker placement attempt")
	}
	if n < 1 || len(id) == 0 || len(id) > 64 {
		return stats.Placement{}, errors.New("invalid worker placement key")
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return stats.Placement{}, errors.New("invalid worker placement ID")
		}
	}
	return stats.Placement{StepID: id, Attempt: n}, nil
}
