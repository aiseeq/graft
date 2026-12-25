package proc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Children are the processes every thread of pid started
// (/proc/<pid>/task/<tid>/children).
func Children(pid int) ([]int, error) {
	tasks, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", pid))
	if err != nil {
		return nil, fmt.Errorf("process %d threads: %w", pid, err)
	}
	if len(tasks) == 0 {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d/task", pid)); err != nil {
			return nil, fmt.Errorf("process %d: %w", pid, err)
		}
		return nil, errors.New("/proc has no task/*/children: the kernel lacks CONFIG_PROC_CHILDREN")
	}
	var kids []int
	for _, task := range tasks {
		data, err := os.ReadFile(task)
		if Gone(err) {
			continue // the thread ended
		}
		if err != nil {
			return nil, fmt.Errorf("process %d children: %w", pid, err)
		}
		for f := range strings.FieldsSeq(string(data)) {
			kid, err := strconv.Atoi(f)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", task, err)
			}
			kids = append(kids, kid)
		}
	}
	return kids, nil
}

// Gone tells whether err means the process exited while it was read.
func Gone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// descendants are the processes pid started and the ones they started,
// those gone meanwhile left out.
func descendants(pid int) ([]int, error) {
	var all []int
	queue := []int{pid}
	for len(queue) > 0 {
		kids, err := Children(queue[0])
		queue = queue[1:]
		if Gone(err) {
			continue
		}
		if err != nil {
			return all, err
		}
		all = append(all, kids...)
		queue = append(queue, kids...)
	}
	return all, nil
}

// dying tells whether pid is killed or ending and not gone yet: every one of
// its threads is on its way out. A process that lost only its main thread is
// not, nor is one whose threads cannot be listed.
func dying(pid int) (bool, error) {
	tasks, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*", pid))
	if err != nil {
		return false, fmt.Errorf("process %d threads: %w", pid, err)
	}
	for _, task := range tasks {
		tid, err := strconv.Atoi(filepath.Base(task))
		if err != nil {
			return false, fmt.Errorf("process %d threads: %w", pid, err)
		}
		// The signal is read before the flags: a thread that takes it in
		// between is in its exit by the second reading.
		status, err := os.ReadFile(filepath.Join(task, "status"))
		var stat ProcessStat
		if err == nil {
			stat, err = ReadProcessStat(tid)
		}
		if Gone(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("thread %d of process %d: %w", tid, pid, err)
		}
		if !threadEnds(status, stat) {
			return false, nil
		}
	}
	return len(tasks) > 0, nil
}

// threadEnds tells whether a thread has a SIGKILL to take or is in the
// kernel's exit already.
func threadEnds(status []byte, stat ProcessStat) bool {
	const exiting = 0x4 // PF_EXITING
	return hasSignal(status, "SigPnd", syscall.SIGKILL) || hasSignal(status, "ShdPnd", syscall.SIGKILL) || stat.Flags&exiting != 0
}
