//go:build linux

package iosched

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/akit/v2/proc"
)

// SliceMemory is the memory of a slice that holds heavy work together.
type SliceMemory struct {
	Name string
	// Own says that Configure puts the work of this process there.
	Own bool
	// Pinned is the part that cannot be evicted: heavy work has no swap.
	Current, Max, Pinned int64
	// Refaults is how many pages the kernel evicted and then had to read
	// again since the slice began.
	Refaults uint64
	dir      string
}

// SliceHolder is a heavy scope of the slice: Kind is what the work gave
// Configure, or the scope's name.
type SliceHolder struct {
	Kind    string
	Current int64
}

const graftSlice = "-graft.slice"

// ownSlice is the cgroup of the slice that Configure puts the work of process
// pid in cgroup cg under, "" when the work stays out of any.
func ownSlice(procRoot, cg string, pid, uid int) (string, error) {
	base := cgroupBase(procRoot, cg)
	limits, err := readLimits(base)
	if err != nil {
		return "", err
	}
	if _, ok := sessionScope(cg, uid); ok {
		if move, ok := decideSession(cg, limits, pid, 0, uid); ok {
			return path.Join(userManager(uid), "app.slice", move.slice), nil
		}
		return "", nil
	}
	if strings.HasSuffix(path.Dir(cg), graftSlice) {
		return path.Dir(cg), nil
	}
	procs, err := os.ReadFile(filepath.Join(base, "cgroup.procs"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read the processes of the scope: %w", err)
	}
	if move, ok := decide(cg, limits, soleProcess(string(procs), pid), pid, 0); ok {
		return path.Join(path.Dir(cg), move.slice), nil
	}
	return "", nil
}

func userManager(uid int) string {
	return fmt.Sprintf("/user.slice/user-%d.slice/user@%[1]d.service", uid)
}

// HeavySlices reads the heavy slices of this process's user that have a
// ceiling.
func HeavySlices(procRoot string) ([]SliceMemory, error) {
	self := "/proc/self/cgroup"
	if procRoot != "" {
		self = filepath.Join(procRoot, "self", "cgroup")
	}
	data, err := os.ReadFile(self)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read current cgroup: %w", err)
	}
	cg, uid := path.Clean("/"+proc.ParseCgroup(string(data))), os.Getuid()
	dirs, err := filepath.Glob(filepath.Join(cgroupBase(procRoot, userManager(uid)), "*.slice", "*"+graftSlice))
	if err != nil {
		return nil, fmt.Errorf("the heavy slices: %w", err)
	}
	if len(dirs) == 0 {
		return nil, nil
	}
	own, err := ownSlice(procRoot, cg, os.Getpid(), uid)
	if err != nil {
		return nil, err
	}
	found := make([]SliceMemory, 0, len(dirs))
	for _, dir := range dirs {
		s := SliceMemory{Name: filepath.Base(dir), Own: own != "" && dir == cgroupBase(procRoot, own), dir: dir}
		limited, err := s.read()
		// systemd removes a slice with its last scope.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("the memory of %s: %w", s.Name, err)
		}
		if limited {
			found = append(found, s)
		}
	}
	return found, nil
}

func (s *SliceMemory) read() (limited bool, err error) {
	limit, err := os.ReadFile(filepath.Join(s.dir, "memory.max"))
	if err != nil {
		return false, fmt.Errorf("read memory.max: %w", err)
	}
	if firstField(string(limit)) == "max" {
		return false, nil
	}
	if s.Max, err = strconv.ParseInt(strings.TrimSpace(string(limit)), 10, 64); err != nil {
		return false, fmt.Errorf("memory.max: %w", err)
	}
	if s.Current, err = memoryCurrent(s.dir); err != nil {
		return false, err
	}
	stat, err := os.ReadFile(filepath.Join(s.dir, "memory.stat"))
	if err != nil {
		return false, fmt.Errorf("read memory.stat: %w", err)
	}
	tooLargePinned := false
	if err := proc.EachKeyedUint64(stat, func(key []byte, value uint64) {
		switch string(key) {
		case "anon", "shmem":
			if value > math.MaxInt64 {
				tooLargePinned = true
				return
			}
			s.Pinned += int64(value)
		case "workingset_refault_file":
			s.Refaults = value
		}
	}); err != nil {
		return false, fmt.Errorf("memory.stat: %w", err)
	}
	if tooLargePinned {
		return false, fmt.Errorf("memory.stat: anon or shmem is too large")
	}
	return true, nil
}

func memoryCurrent(dir string) (int64, error) {
	data, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return 0, fmt.Errorf("read memory.current: %w", err)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("memory.current: %w", err)
	}
	return n, nil
}

// Holders are the scopes of the slice, the largest first.
func (s SliceMemory) Holders() ([]SliceHolder, error) {
	scopes, err := filepath.Glob(filepath.Join(s.dir, "*.scope"))
	if err != nil {
		return nil, fmt.Errorf("the scopes of %s: %w", s.Name, err)
	}
	holders := make([]SliceHolder, 0, len(scopes))
	for _, scope := range scopes {
		current, err := memoryCurrent(scope)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("the memory of %s: %w", filepath.Base(scope), err)
		}
		holders = append(holders, SliceHolder{Kind: scopeKind(filepath.Base(scope)), Current: current})
	}
	slices.SortStableFunc(holders, func(a, b SliceHolder) int { return cmp.Compare(b.Current, a.Current) })
	return holders, nil
}
