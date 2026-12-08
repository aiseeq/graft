// Package gomodcache scans module roots and trims old, unused entries from a
// Go module cache.
package gomodcache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/graft/v2/internal/trimbatch"
	"golang.org/x/mod/module"
	"golang.org/x/sys/unix"
)

type Options struct {
	Apply       bool
	BatchSync   string
	SyncFS      func(string) error
	BeforeBatch func() (bool, error)
	OnBatch     func(int, int, int64, time.Time, time.Duration, time.Duration)
	// AfterRemoveStep permits tests to model a process interruption between
	// the independently safe removal steps.
	AfterRemoveStep func(string, int) error
	DuringRemove    func(string, string) error
}

const (
	batchEntries = trimbatch.MaxEntries
)

type Result struct {
	Needed, Removed, Kept, SkippedLocked, SkippedSymlink, Remaining int
	RemovedBytes, KeptBytes, RemainingBytes                         int64
	// Skipped names what the scan of the roots could not read: a
	// directory, a module file or a link, and what it kept for it.
	Skipped []string
}

type entry struct {
	module, version, dir string
	paths                []string
	cutoff               time.Time
	bytes                int64
}

func Trim(cache string, roots []string, older time.Duration, now time.Time, opts Options) (Result, error) {
	var result Result
	if len(roots) == 0 {
		return result, errors.New("at least one --root is required")
	}
	if opts.BatchSync != "fs" && opts.BatchSync != "none" {
		return result, fmt.Errorf("batch sync %q: want fs or none", opts.BatchSync)
	}
	cache, err := filepath.Abs(cache)
	if err != nil {
		return result, fmt.Errorf("resolve module cache: %w", err)
	}
	cache, err = filepath.EvalSymlinks(cache)
	if err != nil {
		return result, fmt.Errorf("resolve module cache %s: %w", cache, err)
	}
	cacheInfo, err := os.Stat(cache)
	if err != nil || !cacheInfo.IsDir() {
		if err == nil {
			err = errors.New("not a directory")
		}
		return result, fmt.Errorf("module cache %s: %w", cache, err)
	}
	resolved := make([]string, 0, len(roots))
	for _, root := range roots {
		root, err = resolveRoot(root)
		if err != nil {
			return result, err
		}
		resolved = append(resolved, root)
	}
	scan := newScanner(cache)
	if err := scan.scan(resolved); err != nil {
		return result, err
	}
	result.Skipped = scan.skipped
	needed := scan.needs
	entries, vcs, err := findEntries(cache, now.Add(-older), now.Add(-2*older))
	if err != nil {
		return result, err
	}
	result.Needed = len(needed.versions) + len(needed.modules)
	var syncBatch func() error
	if opts.BatchSync == "fs" {
		syncBatch = func() error {
			syncFS := opts.SyncFS
			if syncFS == nil {
				syncFS = syncFSPath
			}
			return syncFS(cache)
		}
	}
	if opts.Apply && removesToolchain(entries, needed) {
		// Read the processes once before the first removal: a failure that
		// does not say a process is out of reach stops the trim here.
		if _, err := runningExecutables(); err != nil {
			return result, fmt.Errorf("check running toolchains: %w", err)
		}
	}
	batch := trimbatch.New(opts.BeforeBatch, syncBatch, opts.OnBatch)
	for _, e := range entries {
		unsafe, err := entryHasSymlink(cache, e)
		if err != nil {
			return result, fmt.Errorf("inspect module cache path for %s@%s: %w", e.module, e.version, err)
		}
		if unsafe {
			result.SkippedSymlink++
			continue
		}
		if needed.keeps(e.module, e.version) {
			result.Kept++
			result.KeptBytes += e.bytes
			continue
		}
		if !opts.Apply {
			result.Removed++
			result.RemovedBytes += e.bytes
			continue
		}
		admitted, err := batch.Admit(e.bytes)
		if err != nil {
			return result, err
		}
		if !admitted {
			result.Remaining++
			result.RemainingBytes += e.bytes
			continue
		}
		if e.module == toolchainModule {
			inUse, failure := toolchainInUse(e)
			if failure != "" {
				result.Skipped = append(result.Skipped, failure)
			}
			if inUse {
				result.Kept++
				result.KeptBytes += e.bytes
				continue
			}
		}
		started := time.Now()
		locked, symlink, fresh, err := lockAndRemove(cache, e, now.Add(-older), opts.AfterRemoveStep, opts.DuringRemove)
		batch.Unlinked(time.Since(started))
		if err != nil {
			return result, fmt.Errorf("remove %s@%s: %w", e.module, e.version, err)
		}
		if symlink {
			result.SkippedSymlink++
			continue
		}
		if fresh {
			result.Kept++
			result.KeptBytes += e.bytes
			continue
		}
		if !locked {
			result.SkippedLocked++
			result.Kept++
			result.KeptBytes += e.bytes
			continue
		}
		batch.Record(e.bytes, started)
		result.Removed++
		result.RemovedBytes += e.bytes
	}
	for _, e := range vcs {
		unsafe, err := entryHasSymlink(cache, e)
		if err != nil {
			return result, fmt.Errorf("inspect VCS cache path %s: %w", e.dir, err)
		}
		if unsafe {
			result.SkippedSymlink++
			continue
		}
		if !opts.Apply {
			result.Removed++
			result.RemovedBytes += e.bytes
			continue
		}
		admitted, err := batch.Admit(e.bytes)
		if err != nil {
			return result, err
		}
		if !admitted {
			result.Remaining++
			result.RemainingBytes += e.bytes
			continue
		}
		started := time.Now()
		locked, symlink, fresh, err := removeVCS(cache, e, now.Add(-2*older), opts.AfterRemoveStep, opts.DuringRemove)
		batch.Unlinked(time.Since(started))
		if err != nil {
			return result, fmt.Errorf("remove vcs cache %s: %w", filepath.Base(e.dir), err)
		}
		if symlink {
			result.SkippedSymlink++
			continue
		}
		if fresh {
			result.Kept++
			result.KeptBytes += e.bytes
			continue
		}
		if !locked {
			result.SkippedLocked++
			result.Kept++
			result.KeptBytes += e.bytes
			continue
		}
		batch.Record(e.bytes, started)
		result.Removed++
		result.RemovedBytes += e.bytes
	}
	if err := batch.Finish(); err != nil {
		return result, err
	}
	return result, nil
}

func findEntries(cache string, cutoff, vcsCutoff time.Time) ([]entry, []entry, error) {
	var entries, vcs []entry
	download := filepath.Join(cache, "cache", "download")
	type artifactSet struct {
		module, version string
		files           []string
	}
	sets := map[string]*artifactSet{}
	err := filepath.WalkDir(download, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(filepath.ToSlash(path), filepath.ToSlash(filepath.Join(download, "sumdb"))+"/") || filepath.Base(filepath.Dir(path)) != "@v" {
			return nil
		}
		name := filepath.Base(path)
		if !strings.HasSuffix(name, ".zip") && !strings.HasSuffix(name, ".mod") && !strings.HasSuffix(name, ".info") {
			return nil
		}
		escapedVersion := strings.TrimSuffix(name, filepath.Ext(name))
		version, e := module.UnescapeVersion(escapedVersion)
		if e != nil {
			return nil
		}
		rel, e := filepath.Rel(download, filepath.Dir(filepath.Dir(path)))
		if e != nil {
			return e
		}
		modPath, e := module.UnescapePath(filepath.ToSlash(rel))
		if e != nil {
			return nil
		}
		key := modPath + "@" + version
		set := sets[key]
		if set == nil {
			set = &artifactSet{module: modPath, version: version}
			sets[key] = set
		}
		set.files = append(set.files, path)
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	for _, set := range sets {
		escapedVersion, err := module.EscapeVersion(set.version)
		if err != nil {
			continue
		}
		escapedModule, err := module.EscapePath(set.module)
		if err != nil {
			continue
		}
		modDir := filepath.Join(cache, filepath.FromSlash(escapedModule)+"@"+escapedVersion)
		item := entry{module: set.module, version: set.version, dir: modDir, paths: []string{filepath.Join(filepath.Dir(set.files[0]), escapedVersion+".lock")}, cutoff: cutoff}
		for _, p := range set.files {
			item.paths = append(item.paths, p)
			if info, e := os.Stat(p); e == nil {
				item.bytes += info.Size()
			}
		}
		if info, e := os.Stat(modDir); e == nil && info.IsDir() {
			item.bytes += treeBytes(modDir)
		}
		old, e := versionOld(item, cutoff)
		if e != nil {
			return nil, nil, e
		}
		if old {
			entries = append(entries, item)
		}
	}
	vcsRoot := filepath.Join(cache, "cache", "vcs")
	items, err := os.ReadDir(vcsRoot)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, item := range items {
		if !item.IsDir() {
			continue
		}
		dir := filepath.Join(vcsRoot, item.Name())
		old, e := vcsOld(dir, vcsCutoff)
		if e != nil {
			return nil, nil, e
		}
		if old {
			vcs = append(vcs, entry{dir: dir, module: item.Name(), bytes: treeBytes(dir), cutoff: vcsCutoff})
		}
	}
	return entries, vcs, nil
}

func lockAndRemove(cache string, e entry, cutoff time.Time, hook func(string, int) error, during func(string, string) error) (bool, bool, bool, error) {
	lockPath := ""
	for _, p := range e.paths {
		if strings.HasSuffix(p, ".lock") {
			lockPath = p
			break
		}
	}
	if lockPath == "" {
		return true, false, false, errors.New("missing download lock path")
	}
	f, err := openCacheLock(cache, lockPath)
	if err != nil {
		if errors.Is(err, errSymlinkPath) {
			return true, true, false, nil
		}
		return false, false, false, err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return false, false, false, nil
		}
		return false, false, false, err
	}
	defer unix.Flock(int(f.Fd()), unix.LOCK_UN)
	unsafe, err := entryHasSymlink(cache, e)
	if err != nil || unsafe {
		return true, unsafe, false, err
	}
	old, err := versionOld(e, cutoff)
	if err != nil || !old {
		return true, false, !old, err
	}
	// The extracted directory goes under a <version>.partial mark, made
	// durable first and removed once the directory is gone: go's DownloadDir
	// takes a directory with a .partial file beside it for an incomplete
	// extraction, and unzip removes and extracts it again under this lock
	// (cmd/go/internal/modfetch/cache.go DownloadDir, fetch.go unzip). An
	// interruption inside the directory so leaves no copy go takes for
	// whole, even after go rehashes a .zip that is still there. Without a
	// directory there is nothing to mark: go extracts one only under the
	// lock held here.
	base := filepath.Join(filepath.Dir(lockPath), strings.TrimSuffix(filepath.Base(lockPath), ".lock"))
	partial := base + ".partial"
	_, dirErr := os.Lstat(e.dir)
	if dirErr != nil && !errors.Is(dirErr, fs.ErrNotExist) {
		return true, false, false, dirErr
	}
	steps := []struct {
		path string
		mark bool
	}{{partial, true}, {base + ".ziphash", false}, {e.dir, false}, {partial, false}, {base + ".zip", false}, {base + ".mod", false}, {base + ".info", false}}
	for i, step := range steps {
		unsafe, err := cachePathHasSymlink(cache, step.path)
		if err != nil || unsafe {
			return true, unsafe, false, err
		}
		if step.mark {
			if dirErr == nil {
				err = createCacheMark(cache, step.path)
			}
		} else {
			err = removeCachePath(cache, step.path, during)
		}
		if err != nil && !errors.Is(err, unix.ENOENT) {
			if errors.Is(err, errSymlinkPath) {
				return true, true, false, nil
			}
			return true, false, false, err
		}
		if hook != nil {
			if err := hook(step.path, i); err != nil {
				return true, false, false, err
			}
		}
	}
	return true, false, false, nil
}

func removeVCS(cache string, e entry, cutoff time.Time, hook func(string, int) error, during func(string, string) error) (bool, bool, bool, error) {
	lockPath := e.dir + ".lock"
	f, err := openCacheLock(cache, lockPath)
	if err != nil {
		if errors.Is(err, errSymlinkPath) {
			return true, true, false, nil
		}
		return false, false, false, err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return false, false, false, nil
		}
		return false, false, false, err
	}
	defer unix.Flock(int(f.Fd()), unix.LOCK_UN)
	unsafe, err := entryHasSymlink(cache, e)
	if err != nil || unsafe {
		return true, unsafe, false, err
	}
	old, err := vcsOld(e.dir, cutoff)
	if err != nil || !old {
		return true, false, !old, err
	}
	info := e.dir + ".info"
	if unsafe, err := cachePathHasSymlink(cache, info); err != nil || unsafe {
		return true, unsafe, false, err
	}
	if err := removeCachePath(cache, info, during); err != nil && !errors.Is(err, unix.ENOENT) {
		if errors.Is(err, errSymlinkPath) {
			return true, true, false, nil
		}
		return true, false, false, err
	}
	if hook != nil {
		if err := hook(info, 0); err != nil {
			return true, false, false, err
		}
	}
	if unsafe, err := cachePathHasSymlink(cache, e.dir); err != nil || unsafe {
		return true, unsafe, false, err
	}
	if err := removeCachePath(cache, e.dir, during); err != nil && !errors.Is(err, unix.ENOENT) {
		if errors.Is(err, errSymlinkPath) {
			return true, true, false, nil
		}
		return true, false, false, err
	}
	if hook != nil {
		if err := hook(e.dir, 1); err != nil {
			return true, false, false, err
		}
	}
	return true, false, false, nil
}

func resolveRoot(root string) (string, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root %s: %w", root, err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("root %s: %w", root, err)
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New("not a directory")
		}
		return "", fmt.Errorf("root %s: %w", root, err)
	}
	return resolved, nil
}

func entryHasSymlink(cache string, e entry) (bool, error) {
	paths := append([]string(nil), e.paths...)
	paths = append(paths, e.dir)
	for _, path := range paths {
		unsafe, err := cachePathHasSymlink(cache, path)
		if err != nil || unsafe {
			return unsafe, err
		}
	}
	if info, err := os.Lstat(e.dir); err == nil && info.IsDir() {
		err = filepath.WalkDir(e.dir, func(_ string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.Type()&os.ModeSymlink != 0 {
				return errSymlinkPath
			}
			return nil
		})
		if errors.Is(err, errSymlinkPath) {
			return true, nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// versionOld reports whether a module version is still older than cutoff by
// what selected it: its .zip, .mod and .info files and its extracted
// directory, read again rather than taken from the scan.
func versionOld(e entry, cutoff time.Time) (bool, error) {
	base := ""
	for _, p := range e.paths {
		if before, ok := strings.CutSuffix(p, ".lock"); ok {
			base = before
			break
		}
	}
	if base == "" {
		return false, errors.New("missing download lock path")
	}
	found := false
	for _, path := range []string{base + ".zip", base + ".mod", base + ".info", e.dir} {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("stat %s: %w", path, err)
		}
		found = true
		if !info.ModTime().Before(cutoff) {
			return false, nil
		}
	}
	return found, nil
}

// vcsOld reports whether a VCS clone is older than cutoff: its FETCH_HEAD,
// the file git rewrites on each fetch, or the clone directory without one.
// Selection and the recheck under the lock both use it.
func vcsOld(dir string, cutoff time.Time) (bool, error) {
	info, err := os.Lstat(filepath.Join(dir, "FETCH_HEAD"))
	if errors.Is(err, fs.ErrNotExist) {
		info, err = os.Lstat(dir)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat VCS clone %s: %w", dir, err)
	}
	return info.ModTime().Before(cutoff), nil
}

const toolchainModule = "golang.org/toolchain"

// procRoot and readProcLink are where runningExecutables lists processes and
// how it reads their executables.
var (
	procRoot     = "/proc"
	readProcLink = os.Readlink
)

// removesToolchain reports whether an applied trim may remove a toolchain
// version, and so must look at the running processes.
func removesToolchain(entries []entry, needed needs) bool {
	for _, e := range entries {
		if e.module == toolchainModule && !needed.keeps(e.module, e.version) {
			return true
		}
	}
	return false
}

// toolchainInUse reports whether a running process executes the bin/go of
// toolchain version e. It reads the processes again right before the
// removal, which may come hours after the check before the first one: a
// failure now keeps the version, named in the returned skipped line, and the
// trim goes on.
func toolchainInUse(e entry) (bool, string) {
	exes, err := runningExecutables()
	if err != nil {
		return true, fmt.Sprintf("%s@%s kept: %v", e.module, e.version, err)
	}
	return exes[filepath.Join(e.dir, "bin", "go")], ""
}

// runningExecutables returns the executables of the running processes. A
// process that exited meanwhile is skipped, and so is one whose executable
// link the kernel refuses to show (EACCES, EPERM): the ptrace read check
// fails only for a process of other credentials or a non-dumpable one
// (setuid, file capabilities, prctl), and neither runs a go toolchain from
// this user's module cache, whose bin/go is a plain file go never makes
// non-dumpable. On this machine such processes are ordinary: other users'
// daemons, and this user's systemd, ssh-agent and kwin. Any other error
// is returned.
func runningExecutables() (map[string]bool, error) {
	processes, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", procRoot, err)
	}
	exes := map[string]bool{}
	for _, process := range processes {
		if !process.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(process.Name()); err != nil {
			continue
		}
		exe, err := readProcLink(filepath.Join(procRoot, process.Name(), "exe"))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, fs.ErrPermission) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read executable link for pid %s: %w", process.Name(), err)
		}
		exes[strings.TrimSuffix(exe, " (deleted)")] = true
	}
	return exes, nil
}

func dirExists(path string) bool { info, err := os.Stat(path); return err == nil && info.IsDir() }
func treeBytes(path string) int64 {
	var size int64
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			if i, e := d.Info(); e == nil {
				size += i.Size()
			}
		}
		return nil
	})
	return size
}
func makeWritable(path string) error {
	return filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm() | 0o200
		if d.IsDir() {
			mode |= 0o100
		}
		return os.Chmod(p, mode)
	})
}
func syncFSPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Syncfs(int(f.Fd()))
}
