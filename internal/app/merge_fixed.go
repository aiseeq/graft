package app

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"golang.org/x/sys/unix"
)

// fixedMergeTree tells whether merge.tree is fixed: the project's setting,
// else the user's.
func fixedMergeTree(cfg *config.Config) (bool, error) {
	if cfg.Merge.Tree != "" {
		return cfg.Merge.Tree == config.MergeTreeFixed, nil
	}
	user, _, err := userconfig.Load()
	if errors.Is(err, userconfig.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return user.Merge.Tree == config.MergeTreeFixed, nil
}

// fixedMergeRoot is the directory merge.tree: fixed makes the repository's
// merge trees in, by its real path once its parent is there: git lists
// worktrees by real paths. The name is short for the unix sockets of tests.
func fixedMergeRoot(repo *gitx.Repo) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the cache: %w", err)
	}
	parent := filepath.Join(cache, "graft", "merge-trees")
	if real, err := filepath.EvalSymlinks(parent); err == nil {
		parent = real
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("resolving the merge tree directory: %w", err)
	}
	sum := sha256.Sum256([]byte(filepath.Clean(repo.CommonDir)))
	return filepath.Join(parent, fmt.Sprintf("%x", sum[:8])), nil
}

// makeMergeRoot creates the directory of the merge tree: the repository's
// fixed one with merge.tree: fixed, a temporary one without it or when the
// fixed one cannot be used, as notFixed says or it turns out here.
func (s *mergeState) makeMergeRoot(trees []worktree, notFixed error) (string, error) {
	fixed, err := false, notFixed
	if notFixed == nil {
		fixed, err = fixedMergeTree(s.cfg)
	}
	if fixed {
		var root string
		if root, err = takeFixedMergeRoot(s.repo, trees); err == nil {
			s.fixed = true
			return root, nil
		}
	}
	if err != nil {
		s.a.warn("merge.tree: using a temporary tree: %s", strings.Join(strings.Fields(err.Error()), " "))
	}
	return os.MkdirTemp("", "graft-merge-*")
}

// takeFixedMergeRoot creates the fixed directory anew, removing what a killed
// merge left there. The caller holds the repository lock.
func takeFixedMergeRoot(repo *gitx.Repo, trees []worktree) (string, error) {
	root, err := fixedMergeRoot(repo)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		return "", fmt.Errorf("creating the merge tree directory: %w", err)
	}
	if root, err = fixedMergeRoot(repo); err != nil {
		return "", err
	}
	for _, w := range trees {
		path, err := canonicalWorktreePath(w.path)
		if err != nil {
			return "", err
		}
		// In a merge tree that lost its .git, git would work on this worktree.
		if pathWithin(path, root) {
			return "", fmt.Errorf("%s is inside the worktree %s", root, path)
		}
	}
	if err := mergeRootInUse(repo, root, trees); err != nil {
		return "", err
	}
	if err := removeMergeRoot(repo, root, trees); err != nil {
		return "", err
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		return "", fmt.Errorf("creating the merge tree directory: %w", err)
	}
	return root, nil
}

// mergeRootInUse says why the fixed directory at root cannot be removed: it is
// not one graft made for this repository, or something still uses it. The
// caller holds the repository lock.
func mergeRootInUse(repo *gitx.Repo, root string, trees []worktree) error {
	for _, w := range trees {
		// A git worktree add that was killed leaves its own lock.
		if w.locked && w.lockReason != "initializing" && pathWithin(root, w.path) {
			return fmt.Errorf("the worktree %s is locked", w.path)
		}
	}
	// Asked with no directory there too: a process left by an earlier merge
	// would reach the new tree by the old path.
	procs, err := processesUsing(root)
	if err != nil {
		return err
	}
	if len(procs) > 0 {
		return fmt.Errorf("a process works in %s (%s)", root, strings.Join(procs, "; "))
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking the merge tree directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", root)
	}
	pid, commonDir, hasOwner, err := readMergeOwner(root)
	if err != nil {
		return fmt.Errorf("%s: %w; if no merge uses it, remove it", root, err)
	}
	if !hasOwner {
		entries, err := os.ReadDir(root)
		if err != nil {
			return fmt.Errorf("checking the merge tree directory: %w", err)
		}
		if len(entries) == 0 {
			return nil // killed before it wrote the marker
		}
		return fmt.Errorf("%s has no merge owner marker; if it is not needed, remove it", root)
	}
	if filepath.Clean(commonDir) != filepath.Clean(repo.CommonDir) {
		return fmt.Errorf("%s belongs to the repository %s", root, commonDir)
	}
	if pid == os.Getpid() {
		return nil // a merge in a container, where pids repeat
	}
	alive, err := proc.Alive(pid)
	if err != nil {
		return err
	}
	if alive {
		return fmt.Errorf("the merge that made %s still runs (pid %d)", root, pid)
	}
	return nil
}

// processesUsing are the processes that work in dir, hold a file there open or
// have a path there as an argument, as git worktree add has, or in their
// environment, as a program started there with another working directory has.
func processesUsing(dir string) ([]string, error) {
	paths, err := processPaths()
	if err != nil {
		return nil, err
	}
	procs := busyIn(paths, dir)
	dirs, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		return nil, fmt.Errorf("list the processes: %w", err)
	}
	for _, process := range dirs {
		id := ", pid " + filepath.Base(process)
		if slices.ContainsFunc(procs, func(p string) bool { return strings.HasSuffix(strings.TrimSuffix(p, openFileMark), id) }) {
			continue
		}
		args, err := processStrings(process, "cmdline")
		if err != nil {
			return nil, err
		}
		env, err := processStrings(process, "environ")
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, dir+"/") }) ||
			slices.ContainsFunc(env, func(v string) bool {
				// OLDPWD is where a shell was, not what it uses.
				return strings.Contains(v, dir+"/") && !strings.HasPrefix(v, "OLDPWD=")
			}) {
			procs = append(procs, filepath.Base(args[0])+id)
		}
	}
	return procs, nil
}

// processStrings are the NUL-separated strings of a file of the process at
// dir, one empty when it is gone or another user's.
func processStrings(dir, name string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil && !gone(err) {
		return nil, fmt.Errorf("a process's %s: %w", name, err)
	}
	return strings.Split(string(data), "\x00"), nil
}

// removeMergeRoot removes the fixed directory at root and what git has
// registered there, read-only directories included.
func removeMergeRoot(repo *gitx.Repo, root string, trees []worktree) error {
	if err := os.RemoveAll(root); err != nil {
		walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			return os.Chmod(path, 0o700)
		})
		if err := os.RemoveAll(root); err != nil {
			return errors.Join(fmt.Errorf("removing the tree of an earlier merge: %w", err), walkErr)
		}
	}
	registered, err := worktreesInMergeRoot(root, trees)
	if err != nil {
		return err
	}
	for _, wt := range registered {
		// Twice, for the lock a killed git worktree add leaves.
		if _, err := repo.Git("worktree", "remove", "--force", "--force", wt); err != nil {
			return err
		}
	}
	return nil
}

// cleanFixedMergeTree cleans up the fixed directory a killed merge left and
// returns the other worktrees.
func (c *cleaner) cleanFixedMergeTree(trees []worktree) ([]worktree, error) {
	root, err := fixedMergeRoot(c.repo)
	if err != nil {
		return trees, err
	}
	rest := slices.DeleteFunc(slices.Clone(trees), func(w worktree) bool { return pathWithin(root, w.path) })
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) && len(rest) == len(trees) {
		return trees, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return trees, fmt.Errorf("checking the merge tree directory: %w", err)
	}
	what := root + " (merge.tree: fixed)"
	lk, err := lock.TryAcquire(repoLock(c.repo), "graft worktree clean")
	if err != nil {
		return trees, err
	}
	if lk == nil {
		c.line("in work", what, "the repository lock is held: a merge may use it")
		return rest, nil
	}
	defer func() {
		if err := lk.Release(); err != nil {
			c.app.warn("releasing the repository lock: %v", err)
		}
	}()
	why := "left by a graft merge that is gone"
	switch err := mergeRootInUse(c.repo, root, trees); {
	case err != nil:
		c.line("check", what, "not removed: "+err.Error())
	case info != nil && c.now.Sub(info.ModTime()) < c.opts.MinAge:
		c.line("in work", what, "used less than "+c.opts.MinAge.String()+" ago")
	case !c.opts.Apply:
		c.line("would remove", what, why)
	default:
		if err := removeMergeRoot(c.repo, root, trees); err != nil {
			c.line("check", what, "not removed: "+strings.Join(strings.Fields(err.Error()), " "))
		} else {
			c.line("removed", what, why)
		}
	}
	return rest, nil
}

// errFiltered is a file whose content its git hash does not tell.
var errFiltered = errors.New("a git filter may write other content for the same commit")

// stampFiles stamps the files of the merge tree at the result. With a git
// filter among them it makes the tree anew in a temporary directory.
func (s *mergeState) stampFiles() error {
	err := stampTree(s.w, false)
	if !errors.Is(err, errFiltered) {
		return err
	}
	s.cleanup()
	s.fixed = false
	return s.prepareWorktree(s.R, err)
}

// checkFilters returns errFiltered when git attributes give a tracked file of
// tree a filter, or git does not say.
func checkFilters(tree *gitx.Repo) error {
	out, err := tree.Git("ls-files", "-z", "--", ":(exclude,attr:!filter)", ":(exclude,attr:-filter)")
	if err != nil {
		return fmt.Errorf("%w: asking git for them: %w", errFiltered, err)
	}
	if out != "" {
		first, _, _ := strings.Cut(out, "\x00")
		return fmt.Errorf("%w: %q has one", errFiltered, first)
	}
	return nil
}

// stampTree gives what git tracks in the merge tree a modification time made
// from its git hash: go test takes a result from its cache only when the files
// the test read have the same path, size and time. Files and symlinks are
// stamped while the tree is a fresh checkout, so a file written later keeps a
// time of its own; dirs stamps the directories, which linking and copying into
// them changes.
func stampTree(tree *gitx.Repo, dirs bool) error {
	out, err := tree.Git("ls-tree", "-r", "-t", "-z", "--full-tree", "HEAD")
	if err != nil {
		return err
	}
	type entry struct{ path, hash string }
	var entries []entry
	// Attributes change what git writes for the same blob.
	var attributes strings.Builder
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		meta, path, _ := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return fmt.Errorf("unexpected git ls-tree line %q", line)
		}
		kind, hash := fields[1], fields[2]
		if filepath.Base(path) == ".gitattributes" {
			attributes.WriteString(path + "\x00" + hash + "\x00")
		}
		if (kind != "blob") == dirs {
			entries = append(entries, entry{path, hash})
		}
	}
	if !dirs {
		// Asked only where attributes are: it costs a pass over the index.
		_, err := os.Stat(filepath.Join(tree.CommonDir, "info", "attributes"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %w", errFiltered, err)
		}
		if err == nil || attributes.Len() > 0 {
			if err := checkFilters(tree); err != nil {
				return err
			}
		}
	}
	if dirs {
		// A listing of the root shows .git too.
		root, err := tree.Git("rev-parse", "HEAD^{tree}")
		if err != nil {
			return err
		}
		gitFile, err := os.ReadFile(filepath.Join(tree.Root, ".git"))
		if err != nil {
			return fmt.Errorf("reading the merge tree's .git: %w", err)
		}
		entries = append(entries, entry{".", strings.TrimSpace(root)}, entry{".git", string(gitFile)})
	}
	for _, e := range entries {
		sum := sha256.Sum256([]byte(attributes.String() + e.hash))
		if err := stampPath(filepath.Join(tree.Root, filepath.FromSlash(e.path)), sum); err != nil {
			return err
		}
	}
	if dirs {
		return nil
	}
	// The index has the old times: refreshed once, git status stays fast. The
	// refresh reads the files, so it also finds one a git hook changed, whose
	// time would stand for content it does not have.
	if out, err := tree.Git("update-index", "--refresh"); err != nil {
		return fmt.Errorf("the merge tree is not its commit before the checks: %s: %w", strings.TrimSpace(out), err)
	}
	return nil
}

// stampPath sets the modification time of a file, a symlink itself or a
// directory to a nanosecond of the 18 years from 2000 that sum picks: long
// past, as go test caches nothing read from a file younger than two seconds.
func stampPath(path string, sum [sha256.Size]byte) error {
	at := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(binary.BigEndian.Uint64(sum[:]) >> 5))
	mtime, err := unix.TimeToTimespec(at)
	if err != nil {
		return fmt.Errorf("the time of %s: %w", path, err)
	}
	times := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, mtime}
	err = unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil && !errors.Is(err, unix.ENOENT) { // a sparse checkout lacks some
		return fmt.Errorf("setting the time of %s: %w", path, err)
	}
	return nil
}
