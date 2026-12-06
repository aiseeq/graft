package stats

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/graft/v2/internal/cgroup"
)

// GraftCPUSampler caches the graft slices below the current user's systemd
// manager and samples their cumulative CPU counters on demand.
type GraftCPUSampler struct {
	procRoot string
	once     sync.Once
	dirs     []string
	err      error
}

// NewGraftCPUSampler creates a sampler. procRoot is empty in production; a
// test root stands in for /proc and /sys/fs/cgroup as in iosched.
func NewGraftCPUSampler(procRoot string) *GraftCPUSampler {
	return &GraftCPUSampler{procRoot: procRoot}
}

// Seconds returns the sum of usage_usec from known graft slices, in seconds.
// It returns false when no slices were found or any counter could not be read.
func (s *GraftCPUSampler) Seconds() (float64, bool, error) {
	s.once.Do(s.findSlices)
	if s.err != nil {
		return 0, false, s.err
	}
	var total time.Duration
	found := false
	for _, dir := range s.dirs {
		info, err := os.Stat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, false, fmt.Errorf("stat CPU slice directory %s: %w", dir, err)
		}
		if !info.IsDir() {
			continue
		}
		cpu, err := cgroupCPU(dir)
		if err != nil {
			return 0, false, fmt.Errorf("read CPU slice directory %s: %w", dir, err)
		}
		found = true
		total += cpu
	}
	if !found {
		return 0, false, nil
	}
	return total.Seconds(), true, nil
}

func (s *GraftCPUSampler) findSlices() {
	procCgroup := "/proc/self/cgroup"
	cgroupRoot := "/sys/fs/cgroup"
	if s.procRoot != "" {
		procCgroup = filepath.Join(s.procRoot, "self", "cgroup")
		cgroupRoot = filepath.Join(s.procRoot, "cgroup")
	}
	b, err := os.ReadFile(procCgroup)
	if err != nil {
		s.err = fmt.Errorf("read current cgroup %s: %w", procCgroup, err)
		return
	}
	cgroup := cgroup.UnifiedPath(string(b))
	if cgroup == "" {
		return
	}
	manager := "user@" + strconv.Itoa(os.Getuid()) + ".service"
	parts := strings.Split(strings.Trim(cgroup, "/"), "/")
	managerPath := ""
	for i, part := range parts {
		if part == manager {
			managerPath = filepath.Join(append([]string{cgroupRoot}, parts[:i+1]...)...)
			break
		}
	}
	if managerPath == "" {
		return
	}
	candidates := make(map[string]struct{})
	err = filepath.WalkDir(managerPath, func(dir string, entry os.DirEntry, err error) error {
		// A scope that ends during the walk is gone, not a failure.
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() && strings.HasSuffix(name, ".slice") {
			if strings.HasSuffix(name, "-graft.slice") {
				candidates[dir] = struct{}{}
			} else {
				candidates[filepath.Join(filepath.Dir(dir), strings.TrimSuffix(name, ".slice")+"-graft.slice")] = struct{}{}
			}
		}
		return nil
	})
	if err != nil {
		s.dirs = nil
		s.err = fmt.Errorf("find CPU slice directories below %s: %w", managerPath, err)
		return
	}
	for dir := range candidates {
		s.dirs = append(s.dirs, dir)
	}
}

// DBSample is what a CgroupWatch saw: the CPU time the cgroup's processes
// used while it ran and the highest memory they held, page cache and tmpfs
// files included.
type DBSample struct {
	CPU time.Duration
	Mem int64
	Err error
}

// CgroupWatch follows a cgroup v2, such as the test database's container,
// while a task runs.
type CgroupWatch struct {
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	sample   DBSample
}

// WatchCgroup starts following the cgroup in dir: its CPU counter now and
// its memory every watchInterval.
func WatchCgroup(dir string) *CgroupWatch {
	w := &CgroupWatch{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer func() {
			if p := recover(); p != nil {
				w.sample.Err = fmt.Errorf("following the cgroup panicked: %v", p)
			}
		}()
		t := time.NewTicker(watchInterval)
		defer t.Stop()
		w.sample = followCgroup(dir, w.stop, t.C)
	}()
	return w
}

// followCgroup reads the memory at once and on every tick until stop.
func followCgroup(dir string, stop <-chan struct{}, tick <-chan time.Time) DBSample {
	start, err := cgroupCPU(dir)
	if err != nil {
		return DBSample{Err: err}
	}
	var s DBSample
	for {
		mem, err := cgroupMemory(dir)
		if err != nil {
			return DBSample{Err: err}
		}
		s.Mem = max(s.Mem, mem)
		select {
		case <-stop:
			end, err := cgroupCPU(dir)
			if err != nil {
				return DBSample{Err: err}
			}
			s.CPU = end - start
			return s
		case <-tick:
		}
	}
}

// Stop ends the watch and returns what it saw.
func (w *CgroupWatch) Stop() DBSample {
	w.stopOnce.Do(func() { close(w.stop) })
	<-w.done
	return w.sample
}

// cgroupCPU is usage_usec of the cgroup's cpu.stat.
func cgroupCPU(dir string) (time.Duration, error) {
	path := filepath.Join(dir, "cpu.stat")
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("the cgroup's CPU time: %w", err)
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "usage_usec "); ok {
			usec, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("%s: usage_usec %q: %w", path, v, err)
			}
			return time.Duration(usec) * time.Microsecond, nil
		}
	}
	return 0, fmt.Errorf("%s has no usage_usec", path)
}

// cgroupMemory is the cgroup's memory.current in bytes.
func cgroupMemory(dir string) (int64, error) {
	path := filepath.Join(dir, "memory.current")
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("the cgroup's memory: %w", err)
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return v, nil
}
