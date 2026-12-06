package stats

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// GraftCPU is the cumulative CPU of the graft heavy slices in the user's
// systemd manager at one moment.
type GraftCPU struct {
	// Seconds is the sum of usage_usec of every *-graft.slice, in seconds.
	Seconds float64
	// Set names the slices summed: their paths and cgroup ids. Two samples
	// with the same Set come from the same counters, so their difference is
	// the CPU graft used between them; a slice created, removed or recreated
	// in between changes Set.
	Set string
}

// GraftCPUSampler reads the graft heavy slices below the user manager.
type GraftCPUSampler struct {
	root string
	uid  int
}

// NewGraftCPUSampler creates a sampler. cgroupRoot is empty in production
// (/sys/fs/cgroup); a test passes a directory standing in for it.
func NewGraftCPUSampler(cgroupRoot string) *GraftCPUSampler {
	if cgroupRoot == "" {
		cgroupRoot = "/sys/fs/cgroup"
	}
	return &GraftCPUSampler{root: cgroupRoot, uid: os.Getuid()}
}

// Sample walks the slices of the user manager user@<uid>.service, where
// iosched puts heavy scopes, and sums every *-graft.slice. Only slice
// directories are entered, so the walk is a few directories however many
// scopes run. It returns false when there is no user manager or no graft
// slice: a graft outside a user manager has nothing to report.
func (s *GraftCPUSampler) Sample() (GraftCPU, bool, error) {
	uid := strconv.Itoa(s.uid)
	manager := filepath.Join(s.root, "user.slice", "user-"+uid+".slice", "user@"+uid+".service")
	type slice struct {
		rel string
		id  uint64
	}
	var found []slice
	var total time.Duration
	err := filepath.WalkDir(manager, func(dir string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			// The manager is absent, or a slice ended during the walk.
			return nil
		}
		if err != nil {
			return err
		}
		if dir == manager {
			return nil
		}
		if !entry.IsDir() || !strings.HasSuffix(entry.Name(), ".slice") {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), "-graft.slice") {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		cpu, err := cgroupCPU(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		var id uint64
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			id = st.Ino
		}
		rel, err := filepath.Rel(manager, dir)
		if err != nil {
			return err
		}
		found = append(found, slice{rel: filepath.ToSlash(rel), id: id})
		total += cpu
		return nil
	})
	if err != nil {
		return GraftCPU{}, false, fmt.Errorf("read the heavy work slices below %s: %w", manager, err)
	}
	if len(found) == 0 {
		return GraftCPU{}, false, nil
	}
	slices.SortFunc(found, func(a, b slice) int { return strings.Compare(a.rel, b.rel) })
	h := fnv.New64a()
	for _, f := range found {
		fmt.Fprintf(h, "%s:%d\n", f.rel, f.id)
	}
	return GraftCPU{Seconds: total.Seconds(), Set: fmt.Sprintf("%016x", h.Sum64())}, true, nil
}
