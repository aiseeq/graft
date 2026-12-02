package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type ancestorIdentity struct {
	command string
	pid     int
	start   uint64
	ns      uint64
}

type ancestorProcessIdentity struct{ start, ns uint64 }

type ancestryUnavailableError struct{ err error }

func (e ancestryUnavailableError) Error() string { return e.err.Error() }
func (e ancestryUnavailableError) Unwrap() error { return e.err }

// heldByAncestor reports a live lock holder that is an ancestor process.
// Waiting for it cannot make progress: the holder must wait for this process
// to finish first.
func heldByAncestor(path string) (string, error) {
	holder, found, err := ancestorHolder(path)
	if err != nil || !found {
		return "", err
	}
	return holder.label(), nil
}

func ancestorHolder(path string) (ancestorIdentity, bool, error) {
	holder, err := ancestorHolderWithWarning(path, os.Getpid(), processInfo, pidNamespaceInode, nil)
	return holder, holder.pid != 0, err
}

func ancestorHolderWith(path string, currentPID int, processInfo func(int) (uint64, int, error), pidNamespaceInode func(int) (uint64, error)) (ancestorIdentity, bool, error) {
	holder, err := ancestorHolderWithWarning(path, currentPID, processInfo, pidNamespaceInode, nil)
	return holder, holder.pid != 0, err
}

func ancestorHolderWithWarning(path string, currentPID int, processInfo func(int) (uint64, int, error), pidNamespaceInode func(int) (uint64, error), warn func(error)) (ancestorIdentity, error) {
	holders, err := Holders(path)
	if err != nil {
		return ancestorIdentity{}, fmt.Errorf("listing lock holders: %w", err)
	}
	parents := map[int]ancestorProcessIdentity{}
	_, pid, err := processInfo(currentPID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ancestorIdentity{}, nil
		}
		unavailable := ancestryUnavailableError{err: fmt.Errorf("reading process %d ancestry: %w", currentPID, err)}
		if warn != nil {
			warn(unavailable)
		}
		return ancestorIdentity{}, unavailable
	}
	for pid > 0 {
		start, parent, err := processInfo(pid)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				break // the process exited while its ancestry was being read
			}
			if warn != nil {
				warn(fmt.Errorf("reading process %d ancestry: %w", pid, err))
			}
			break // without stat data, ancestry is unproven: keep waiting
		}
		ns, err := pidNamespaceInode(pid)
		if err == nil {
			parents[pid] = ancestorProcessIdentity{start: start, ns: ns}
		}
		if pid == 1 || parent <= 0 || parent == pid {
			break
		}
		pid = parent
	}
	for _, holder := range holders {
		candidate, parseErr := matchingAncestorHolder(holder, parents)
		if parseErr != nil {
			if warn != nil {
				warn(fmt.Errorf("reading lock holder note: %w", parseErr))
			}
			continue
		}
		if candidate.pid != 0 {
			return candidate, nil
		}
	}
	return ancestorIdentity{}, nil
}

func matchingAncestorHolder(holder string, parents map[int]ancestorProcessIdentity) (ancestorIdentity, error) {
	beforePID, after, ok := strings.Cut(holder, ", pid ")
	if !ok {
		return ancestorIdentity{}, nil
	}
	pidText, afterPID, _ := strings.Cut(after, ",")
	holderPID, err := strconv.Atoi(pidText)
	if err != nil {
		return ancestorIdentity{}, fmt.Errorf("parsing holder PID %q: %w", pidText, err)
	}
	if !strings.HasPrefix(afterPID, " starttime ") {
		return ancestorIdentity{}, nil
	}
	startAndNS := strings.TrimPrefix(afterPID, " starttime ")
	startText, nsAndTime, ok := strings.Cut(startAndNS, ", pidns ")
	if !ok {
		return ancestorIdentity{}, nil
	}
	holderStart, err := strconv.ParseUint(startText, 10, 64)
	if err != nil {
		return ancestorIdentity{}, fmt.Errorf("parsing holder start time %q: %w", startText, err)
	}
	nsText, _, _ := strings.Cut(nsAndTime, ",")
	holderNS, nsErr := strconv.ParseUint(nsText, 10, 64)
	if nsErr != nil {
		return ancestorIdentity{}, fmt.Errorf("parsing holder PID namespace %q: %w", nsText, nsErr)
	}
	if parents[holderPID] != (ancestorProcessIdentity{start: holderStart, ns: holderNS}) {
		return ancestorIdentity{}, nil
	}
	command, _, _ := strings.Cut(beforePID, " (")
	return ancestorIdentity{command: command, pid: holderPID, start: holderStart, ns: holderNS}, nil
}

func (h ancestorIdentity) label() string {
	return fmt.Sprintf("%s, pid %d", h.command, h.pid)
}

func (h ancestorIdentity) sameProcess(other ancestorIdentity) bool {
	return h.pid == other.pid && h.start == other.start && h.ns == other.ns
}

func sameAsCurrentProcess(h ancestorIdentity, processInfo func(int) (uint64, int, error), pidNamespaceInode func(int) (uint64, error)) (bool, error) {
	start, _, err := processInfo(os.Getpid())
	if err != nil {
		return false, fmt.Errorf("reading current process start time: %w", err)
	}
	ns, err := pidNamespaceInode(os.Getpid())
	if err != nil {
		return false, fmt.Errorf("reading current process PID namespace: %w", err)
	}
	return h.sameProcess(ancestorIdentity{pid: os.Getpid(), start: start, ns: ns}), nil
}

func holderIdentity(holder string) (ancestorIdentity, bool, error) {
	beforePID, after, ok := strings.Cut(holder, ", pid ")
	if !ok {
		return ancestorIdentity{}, false, nil
	}
	pidText, afterPID, _ := strings.Cut(after, ",")
	pid, err := strconv.Atoi(pidText)
	if err != nil || !strings.HasPrefix(afterPID, " starttime ") {
		if err != nil {
			return ancestorIdentity{}, false, fmt.Errorf("parsing lock holder PID %q: %w", pidText, err)
		}
		return ancestorIdentity{}, false, nil
	}
	startAndNS := strings.TrimPrefix(afterPID, " starttime ")
	startText, nsAndTime, ok := strings.Cut(startAndNS, ", pidns ")
	if !ok {
		return ancestorIdentity{}, false, nil
	}
	start, err := strconv.ParseUint(startText, 10, 64)
	if err != nil {
		return ancestorIdentity{}, false, fmt.Errorf("parsing lock holder start time %q: %w", startText, err)
	}
	nsText, _, _ := strings.Cut(nsAndTime, ",")
	ns, err := strconv.ParseUint(nsText, 10, 64)
	if err != nil {
		return ancestorIdentity{}, false, fmt.Errorf("parsing lock holder PID namespace %q: %w", nsText, err)
	}
	command, _, _ := strings.Cut(beforePID, " (")
	return ancestorIdentity{command: command, pid: pid, start: start, ns: ns}, true, nil
}

func heldByAncestorWith(path string, currentPID int, processInfo func(int) (uint64, int, error), pidNamespaceInode func(int) (uint64, error)) (string, error) {
	holder, found, err := ancestorHolderWith(path, currentPID, processInfo, pidNamespaceInode)
	if err != nil || !found {
		return "", err
	}
	return holder.label(), nil
}

func processInfo(pid int) (start uint64, parent int, err error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, 0, fmt.Errorf("reading /proc/%d/stat: %w", pid, err)
	}
	// comm is parenthesized and can itself contain spaces or parentheses.
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return 0, 0, fmt.Errorf("malformed process stat")
	}
	fields := strings.Fields(string(data[end+1:])) // state, ppid, ..., starttime
	if len(fields) <= 19 {
		return 0, 0, fmt.Errorf("malformed process stat")
	}
	parent, err = strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, fmt.Errorf("parsing parent PID for process %d: %w", pid, err)
	}
	start, err = strconv.ParseUint(fields[19], 10, 64)
	return start, parent, err
}

func currentProcessStartTime() (uint64, error) {
	start, _, err := processInfo(os.Getpid())
	return start, err
}

func pidNamespaceInode(pid int) (uint64, error) {
	fi, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid), "ns", "pid"))
	if err != nil {
		return 0, fmt.Errorf("statting PID namespace for process %d: %w", pid, err)
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("reading PID namespace inode")
	}
	return stat.Ino, nil
}

func currentPIDNamespaceInode() (uint64, error) { return pidNamespaceInode(os.Getpid()) }
