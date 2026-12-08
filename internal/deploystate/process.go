package deploystate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	"github.com/aiseeq/graft/v2/internal/proc"
)

// procID names a process so that a reused pid is not taken for it: its
// start time and PID namespace go with the pid.
type procID struct {
	PID   int    `json:"pid"`
	Start uint64 `json:"start"`
	NS    uint64 `json:"pidns"`
}

// world is what the decisions read: the directory of the slots and the
// process tree. Tests give their own tree.
type world struct {
	dir  string
	self procID
	// lineage is p and its ancestors, nearest first; nil when p is gone or
	// its pid is another process now. An ancestry it cannot read to the end
	// stops there: a holder not found in it counts as another chain's.
	lineage func(p procID) []procID
	// env is Env of this process: the older graft's deploys it runs in.
	env string
}

func realWorld() (world, error) {
	dir, err := CacheDir()
	if err != nil {
		return world{}, err
	}
	self, err := processID(os.Getpid())
	if err != nil {
		return world{}, fmt.Errorf("reading this process: %w", err)
	}
	return world{dir: dir, self: self, lineage: procLineage, env: os.Getenv(Env)}, nil
}

func processID(pid int) (procID, error) {
	stat, err := proc.ReadProcessStat(pid)
	if err != nil {
		return procID{}, err
	}
	ns, err := pidNamespace(pid)
	if err != nil {
		return procID{}, err
	}
	return procID{PID: pid, Start: stat.StartTime, NS: ns}, nil
}

func pidNamespace(pid int) (uint64, error) {
	fi, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid), "ns", "pid"))
	if err != nil {
		return 0, fmt.Errorf("reading the PID namespace of %d: %w", pid, err)
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("reading the PID namespace inode")
	}
	return stat.Ino, nil
}

func procLineage(p procID) []procID {
	var lineage []procID
	pid := p.PID
	for pid > 0 {
		stat, err := proc.ReadProcessStat(pid)
		if err != nil { //nolint:silent-error-handling // A process gone or unreadable ends the ancestry there: a holder not found in it counts as another chain's.
			break
		}
		ns, err := pidNamespace(pid)
		if err != nil { //nolint:silent-error-handling // As above: the ancestry ends where it cannot be read.
			break
		}
		id := procID{PID: pid, Start: stat.StartTime, NS: ns}
		if len(lineage) == 0 && id != p {
			return nil
		}
		lineage = append(lineage, id)
		if pid == 1 || stat.Parent <= 0 || stat.Parent == pid {
			break
		}
		pid = stat.Parent
	}
	return lineage
}

// descends tells whether p is owner or runs under it.
func (w world) descends(p, owner procID) bool {
	return owner.PID != 0 && slices.Contains(w.lineage(p), owner)
}
