package stats

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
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

// systemCgroupRoot is where the kernel shows the cgroups.
const systemCgroupRoot = "/sys/fs/cgroup"

// NewGraftCPUSampler creates a sampler. cgroupRoot is empty in production
// (/sys/fs/cgroup); a test passes a directory standing in for it.
func NewGraftCPUSampler(cgroupRoot string) *GraftCPUSampler {
	if cgroupRoot == "" {
		cgroupRoot = systemCgroupRoot
	}
	return &GraftCPUSampler{root: cgroupRoot, uid: os.Getuid()}
}

// Sample walks the slices of the user manager user@<uid>.service, where
// iosched puts heavy scopes, and sums every *-graft.slice. Only slice
// directories are entered, so the walk is a few directories however many
// scopes run. It returns false when there is no user manager or no graft
// slice: a graft outside a user manager has nothing to report.
func (s *GraftCPUSampler) Sample() (GraftCPU, bool, error) {
	manager := akitproc.UserManagerCgroup(s.root, s.uid)
	dirs, err := akitproc.SlicesBelow(manager, "-graft.slice")
	if err != nil {
		return GraftCPU{}, false, fmt.Errorf("read the heavy work slices below %s: %w", manager, err)
	}
	type slice struct {
		dir string
		id  uint64
	}
	var found []slice
	var total time.Duration
	for _, dir := range dirs {
		if slices.ContainsFunc(found, func(outer slice) bool { return strings.HasPrefix(dir, outer.dir+"/") }) {
			continue // the counters of the outer slice include its own
		}
		info, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue // the slice ended during the walk
		}
		if err != nil {
			return GraftCPU{}, false, fmt.Errorf("read a heavy work slice: %w", err)
		}
		cpu, err := cgroupCPU(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return GraftCPU{}, false, fmt.Errorf("read a heavy work slice: %w", err)
		}
		var id uint64
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			id = st.Ino
		}
		found = append(found, slice{dir: dir, id: id})
		total += cpu
	}
	if len(found) == 0 {
		return GraftCPU{}, false, nil
	}
	h := fnv.New64a()
	for _, f := range found {
		fmt.Fprintf(h, "%s:%d\n", f.dir, f.id)
	}
	return GraftCPU{Seconds: total.Seconds(), Set: fmt.Sprintf("%016x", h.Sum64())}, true, nil
}
