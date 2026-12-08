// Package gomodcache scans module roots and trims old, unused entries from a
// Go module cache.
package gomodcache

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/graft/v2/internal/trimbatch"
	"golang.org/x/mod/modfile"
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
}

type entry struct {
	module, version, dir string
	paths                []string
	modTime              time.Time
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
	needed := map[string]bool{}
	seenRepo := map[string]bool{}
	for _, root := range roots {
		root, err = resolveRoot(root)
		if err != nil {
			return result, err
		}
		if err := scanRoot(root, cache, needed, seenRepo); err != nil {
			return result, err
		}
	}
	entries, vcs, err := findEntries(cache, now.Add(-older), now.Add(-2*older))
	if err != nil {
		return result, err
	}
	result.Needed = len(needed)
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
		key := e.module + "@" + e.version
		if needed[key] {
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
		if strings.HasPrefix(e.module, "golang.org/toolchain") {
			running, err := toolchainRunning(e.dir)
			if err != nil {
				return result, fmt.Errorf("check running toolchain %s: %w", e.dir, err)
			}
			if running {
				result.Kept++
				result.KeptBytes += e.bytes
				continue
			}
		}
		started := time.Now()
		locked, symlink, fresh, err := lockAndRemove(cache, e, now.Add(-older), opts.AfterRemoveStep, opts.DuringRemove)
		unlinkTime := time.Since(started)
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
		batch.Record(e.bytes, started, unlinkTime)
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
		unlinkTime := time.Since(started)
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
		batch.Record(e.bytes, started, unlinkTime)
		result.Removed++
		result.RemovedBytes += e.bytes
	}
	if err := batch.Finish(); err != nil {
		return result, err
	}
	return result, nil
}

func scanRoot(root, cache string, needed map[string]bool, seenRepo map[string]bool) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	cache, _ = filepath.Abs(cache)
	var dirs []string
	var workRoots []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path != root {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (d.Name() == ".git" || d.Name() == "vendor" || d.Name() == "node_modules" || samePath(path, cache)) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "go.mod" || d.Name() == "go.sum" || d.Name() == "go.work" || d.Name() == "go.work.sum" {
			dirs = append(dirs, filepath.Dir(path))
			if d.Name() == "go.mod" {
				if repo, e := gitTop(filepath.Dir(path)); e == nil && !seenRepo[repo] {
					seenRepo[repo] = true
					for _, wt := range gitWorktrees(repo) {
						if dirExists(wt) {
							workRoots = append(workRoots, wt)
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("scan root %s: %w", root, err)
	}
	for _, workRoot := range workRoots {
		walkErr := filepath.WalkDir(workRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if path != workRoot && (d.Name() == ".git" || d.Name() == "vendor" || d.Name() == "node_modules" || samePath(path, cache)) {
					return filepath.SkipDir
				}
				return nil
			}
			switch d.Name() {
			case "go.mod", "go.sum", "go.work", "go.work.sum":
				dirs = append(dirs, filepath.Dir(path))
			}
			return nil
		})
		if walkErr != nil {
			return fmt.Errorf("scan worktree %s: %w", workRoot, walkErr)
		}
	}
	seen := map[string]bool{}
	for i := 0; i < len(dirs); i++ {
		dir := dirs[i]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		for _, name := range []string{"go.mod", "go.work"} {
			path := filepath.Join(dir, name)
			data, e := os.ReadFile(path)
			if errors.Is(e, fs.ErrNotExist) {
				continue
			}
			if e != nil {
				return e
			}
			if name == "go.mod" {
				f, e := modfile.Parse(path, data, nil)
				if e != nil {
					return fmt.Errorf("parse %s: %w", path, e)
				}
				for _, req := range f.Require {
					needed[req.Mod.Path+"@"+req.Mod.Version] = true
				}
				for _, replace := range f.Replace {
					if replace.New.Version != "" {
						needed[replace.New.Path+"@"+replace.New.Version] = true
					}
				}
			} else {
				f, e := modfile.ParseWork(path, data, nil)
				if e != nil {
					return fmt.Errorf("parse %s: %w", path, e)
				}
				for _, use := range f.Use {
					moduleDir := use.Path
					if !filepath.IsAbs(moduleDir) {
						moduleDir = filepath.Join(dir, moduleDir)
					}
					dirs = append(dirs, filepath.Clean(moduleDir))
				}
				for _, replace := range f.Replace {
					if replace.New.Version != "" {
						needed[replace.New.Path+"@"+replace.New.Version] = true
					}
				}
			}
		}
		for _, name := range []string{"go.sum", "go.work.sum"} {
			path := filepath.Join(dir, name)
			file, e := os.Open(path)
			if errors.Is(e, fs.ErrNotExist) {
				continue
			}
			if e != nil {
				return e
			}
			s := bufio.NewScanner(file)
			s.Buffer(make([]byte, 4096), 4<<20)
			for s.Scan() {
				fields := strings.Fields(s.Text())
				if len(fields) < 2 {
					continue
				}
				version := strings.TrimSuffix(fields[1], "/go.mod")
				needed[fields[0]+"@"+version] = true
			}
			e = errors.Join(s.Err(), file.Close())
			if e != nil {
				return fmt.Errorf("read %s: %w", path, e)
			}
		}
	}
	return nil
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
		item := entry{module: set.module, version: set.version, dir: modDir, paths: []string{filepath.Join(filepath.Dir(set.files[0]), escapedVersion+".lock")}, modTime: time.Now(), cutoff: cutoff}
		old := true
		for _, p := range set.files {
			item.paths = append(item.paths, p)
			if !candidateOldFile(p, cutoff) {
				old = false
			}
			if info, e := os.Stat(p); e == nil {
				item.bytes += info.Size()
				if info.ModTime().Before(item.modTime) {
					item.modTime = info.ModTime()
				}
			}
		}
		if info, e := os.Stat(modDir); e == nil {
			item.bytes += treeBytes(modDir)
			if !info.ModTime().Before(cutoff) {
				old = false
			}
			if info.ModTime().Before(item.modTime) {
				item.modTime = info.ModTime()
			}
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
		marker := filepath.Join(dir, "FETCH_HEAD")
		info, e := os.Stat(marker)
		if e != nil {
			info, e = item.Info()
		}
		if e == nil && info.ModTime().Before(vcsCutoff) {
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
	old, err := entryStillOld(e, cutoff)
	if err != nil || !old {
		return true, false, !old, err
	}
	base := filepath.Join(filepath.Dir(lockPath), strings.TrimSuffix(filepath.Base(lockPath), ".lock"))
	steps := []string{base + ".ziphash", e.dir, base + ".zip", base + ".mod", base + ".info"}
	for i, path := range steps {
		unsafe, err := cachePathHasSymlink(cache, path)
		if err != nil || unsafe {
			return true, unsafe, false, err
		}
		if err := removeCachePath(cache, path, during); err != nil && !errors.Is(err, unix.ENOENT) {
			if errors.Is(err, errSymlinkPath) {
				return true, true, false, nil
			}
			return true, false, false, err
		}
		if hook != nil {
			if err := hook(path, i); err != nil {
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
	old, err := entryStillOld(e, cutoff)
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

func entryStillOld(e entry, cutoff time.Time) (bool, error) {
	paths := append([]string(nil), e.paths...)
	paths = append(paths, e.dir)
	found := false
	for _, path := range paths {
		if strings.HasSuffix(path, ".lock") {
			continue
		}
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return false, err
		}
		found = true
		if !info.ModTime().Before(cutoff) {
			return false, nil
		}
	}
	return found, nil
}

func candidateOldFile(path string, cutoff time.Time) bool {
	info, err := os.Stat(path)
	return err == nil && info.ModTime().Before(cutoff)
}
func toolchainRunning(dir string) (bool, error) {
	goBin := filepath.Join(dir, "bin", "go")
	processes, err := os.ReadDir("/proc")
	if err != nil {
		return false, fmt.Errorf("read /proc: %w", err)
	}
	for _, process := range processes {
		if !process.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(process.Name()); err != nil {
			continue
		}
		exe, err := os.Readlink(filepath.Join("/proc", process.Name(), "exe"))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read executable link for pid %s: %w", process.Name(), err)
		}
		if strings.TrimSuffix(exe, " (deleted)") == goBin {
			return true, nil
		}
	}
	return false, nil
}
func samePath(a, b string) bool {
	aa, _ := filepath.EvalSymlinks(a)
	bb, _ := filepath.EvalSymlinks(b)
	if aa == "" {
		aa = filepath.Clean(a)
	}
	if bb == "" {
		bb = filepath.Clean(b)
	}
	return aa == bb
}
func dirExists(path string) bool { info, err := os.Stat(path); return err == nil && info.IsDir() }
func gitTop(dir string) (string, error) {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	return strings.TrimSpace(string(out)), err
}
func gitWorktrees(repo string) []string {
	out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").Output()
	if err != nil {
		return nil
	}
	var result []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if after, ok := strings.CutPrefix(line, "worktree "); ok {
			result = append(result, after)
		}
	}
	return result
}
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
