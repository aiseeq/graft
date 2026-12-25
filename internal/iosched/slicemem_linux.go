//go:build linux

package iosched

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// SliceMemory is the memory of the slice that holds the heavy work of this
// process's user together.
type SliceMemory struct {
	Name         string
	Current, Max int64
	// Refaults is how many pages the kernel evicted and then had to read
	// again, of files and of swap, since the slice began.
	Refaults uint64
	dir      string
}

// SliceHolder is a heavy scope of the slice: Kind is what the work gave
// Configure, or the scope's name.
type SliceHolder struct {
	Kind    string
	Current int64
}

// heavySlice is the cgroup that Configure would put work of cgroup cg under,
// "" when it would not move it.
func heavySlice(cg string, uid int) string {
	for dir := path.Clean("/" + cg); dir != "/"; dir = path.Dir(dir) {
		if strings.HasSuffix(dir, "-graft.slice") {
			return dir
		}
	}
	if _, ok := sessionScope(cg, uid); ok {
		return fmt.Sprintf("/user.slice/user-%d.slice/user@%[1]d.service/app.slice/app-graft.slice", uid)
	}
	if _, parent, ok := userScope(cg); ok {
		return path.Join(path.Dir(path.Clean("/"+cg)), strings.TrimSuffix(parent, ".slice")+"-graft.slice")
	}
	return ""
}

// ReadSliceMemory reads the heavy slice of this process; not ok means that
// there is none, or none with a ceiling.
func ReadSliceMemory(procRoot string) (s SliceMemory, ok bool, err error) {
	self := "/proc/self/cgroup"
	if procRoot != "" {
		self = filepath.Join(procRoot, "self", "cgroup")
	}
	data, err := os.ReadFile(self)
	if errors.Is(err, os.ErrNotExist) {
		return SliceMemory{}, false, nil
	}
	if err != nil {
		return SliceMemory{}, false, fmt.Errorf("read current cgroup: %w", err)
	}
	slice := heavySlice(unifiedCgroup(string(data)), os.Getuid())
	if slice == "" {
		return SliceMemory{}, false, nil
	}
	s = SliceMemory{Name: path.Base(slice), dir: cgroupBase(procRoot, slice)}
	limit, err := os.ReadFile(filepath.Join(s.dir, "memory.max"))
	if errors.Is(err, os.ErrNotExist) || err == nil && firstField(string(limit)) == "max" {
		return SliceMemory{}, false, nil
	}
	if err == nil {
		s.Max, err = strconv.ParseInt(strings.TrimSpace(string(limit)), 10, 64)
	}
	if err == nil {
		s.Current, err = memoryCurrent(s.dir)
	}
	var stat []byte
	if err == nil {
		stat, err = os.ReadFile(filepath.Join(s.dir, "memory.stat"))
	}
	// systemd removes a slice with its last scope.
	if errors.Is(err, os.ErrNotExist) {
		return SliceMemory{}, false, nil
	}
	if err != nil {
		return SliceMemory{}, false, fmt.Errorf("read the memory of %s: %w", s.Name, err)
	}
	for line := range strings.SplitSeq(string(stat), "\n") {
		key, value, _ := strings.Cut(line, " ")
		if key != "workingset_refault_file" && key != "workingset_refault_anon" {
			continue
		}
		n, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return SliceMemory{}, false, fmt.Errorf("memory.stat of %s: %q: %w", s.Name, line, err)
		}
		s.Refaults += n
	}
	return s, true, nil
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
