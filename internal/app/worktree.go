package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	goversion "go/version"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiseeq/akit/v2/gitroot"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lintcache"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/aiseeq/graft/v2/internal/version"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

// WorktreeCleanOptions are the arguments of graft worktree clean.
type WorktreeCleanOptions struct {
	// Apply removes; without it the clean only reports.
	Apply bool
	// Trunk is the ref work must be in, by default the HEAD branch of the
	// deploy remote or of the only remote.
	Trunk string
	// MinAge leaves alone a worktree or branch used more recently.
	MinAge time.Duration
	In     []string
}

// worktree is one entry of git worktree list.
type worktree struct {
	path, head, branch string
	locked, prunable   bool
	// lockReason is what git worktree lock --reason gave, if anything.
	lockReason string
}

// cleaner holds what one graft worktree clean works with.
type cleaner struct {
	ctx   context.Context
	app   *App
	repo  *gitx.Repo
	cfg   *config.Config
	opts  WorktreeCleanOptions
	trunk string
	// mainPath is the main worktree, once a copy has been compared with it.
	mainPath string
	// trees is what git worktree list said, the main worktree first.
	trees []worktree
	// versionTargets names the version values to mask when comparing trees.
	versionTargets map[string][]version.Target
	// exclude remains for worktree checks and stale-branch comparisons.
	exclude []string
	// subjects are the commit subjects of a trunk, by its revision.
	subjects map[string]map[string]bool
	// cwds maps a directory or an open file to the processes working in
	// it or holding it.
	cwds                map[string][]string
	remotes             []string
	remoteBranchChecked map[string]bool
	readOnlyRemotes     map[string]bool
	dryRunRemoteChecked map[string]bool
	now                 time.Time
	counts              map[string]int
	remoteSkipReported  bool
	// deleting is the local branch deleteBranch is at.
	deleting  string
	settings  *userconfig.WorktreeClean
	remotePRs map[string]openPRs
	patchIDs  map[string]string
	// cacheTrees are the trees a dry run would remove: they still stand, and
	// their lint caches would go with them.
	cacheTrees []string
}

type worktreeCleanResult struct {
	counts     map[string]int
	skipped    bool
	cacheTrees []string
}

// WorktreeClean removes the worktrees and branches whose work is in the trunk
// by content, and lists the others: in work, unmerged, or to check.
func (a *App) WorktreeClean(ctx context.Context, o WorktreeCleanOptions) error {
	if err := worktreeCleanContext(ctx, 0, 1); err != nil {
		return err
	}
	if err := unbindGitFromCaller(); err != nil {
		return err
	}
	if len(o.In) != 0 {
		return a.worktreeCleanIn(ctx, o)
	}
	result, err := a.worktreeCleanSingle(ctx, o)
	if err == nil {
		if cacheErr := a.cleanLintCaches(result.cacheTrees, o.Apply); cacheErr != nil {
			return cacheErr
		}
	}
	// A signal that stops the unit's whole group fails the git graft runs
	// with its own error: the cancelled context, not the error, tells.
	if err != nil && ctx.Err() != nil {
		return worktreeCleanInterrupted(0, 1, err)
	}
	return err
}

func worktreeCleanContext(ctx context.Context, done, total int) error {
	if ctx.Err() == nil {
		return nil
	}
	return worktreeCleanInterrupted(done, total, nil)
}

// worktreeCleanInterrupted is the cleanup stopped by a signal; cause is how
// the step under way ended, when the signal stopped its git too.
func worktreeCleanInterrupted(done, total int, cause error) error {
	err := fmt.Errorf("worktree clean: interrupted by a signal, done %d of %d repositories", done, total)
	if cause != nil {
		err = fmt.Errorf("%w (the step under way: %s)", err, strings.Join(strings.Fields(cause.Error()), " "))
	}
	return &ExitCodeError{Code: 1, Err: err}
}

func (a *App) worktreeCleanSingle(ctx context.Context, o WorktreeCleanOptions) (result worktreeCleanResult, retErr error) {
	repo, cfg, err := a.open()
	if err != nil {
		return result, err
	}
	lk, err := lock.TryAcquire(filepath.Join(repo.CommonDir, "graft-worktree-clean.lock"), "graft worktree clean")
	if err != nil {
		return result, err
	}
	if lk == nil {
		a.printf("skipped   %s: another graft worktree clean runs in it", repo.Root)
		return worktreeCleanResult{skipped: true}, nil
	}
	defer func() {
		if releaseErr := lk.Release(); releaseErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("releasing the worktree clean lock: %w", releaseErr))
		}
	}()
	return a.worktreeCleanLocked(ctx, repo, cfg, o)
}

func (a *App) worktreeCleanLocked(ctx context.Context, repo *gitx.Repo, cfg *config.Config, o WorktreeCleanOptions) (worktreeCleanResult, error) {
	c := &cleaner{ctx: ctx, app: a, repo: repo, cfg: cfg, opts: o, now: time.Now(), counts: map[string]int{}}
	result := worktreeCleanResult{counts: c.counts}
	var err error
	if c.remotes, err = repo.Remotes(); err != nil {
		return result, err
	}
	for _, r := range c.remotes {
		if _, err := repo.Git("fetch", "--quiet", "--prune", r); err != nil {
			return result, fmt.Errorf("git fetch %s failed, what the trunk has is unknown: %w", r, err)
		}
	}
	// The main worktree's config only finds the trunk: --trunk names it without,
	// so a file broken there does not stop the run.
	mainCfg := &config.Config{}
	if o.Trunk == "" {
		if mainCfg, err = mainWorktreeConfig(repo); err != nil {
			return result, fmt.Errorf("the main worktree's config, which finds the trunk (--trunk names it without): %w", err)
		}
	}
	if c.trunk, err = trunkRef(repo, mainCfg, o.Trunk, c.remotes); err != nil {
		return result, err
	}
	if c.cfg, err = c.readTrunkConfig(); err != nil {
		return result, err
	}
	c.setVersionTargets()
	if c.cwds, err = processPaths(); err != nil {
		return result, err
	}
	trees, err := listWorktrees(repo)
	if err != nil {
		return result, err
	}
	c.trees = trees
	held, err := c.cleanWorktrees(trees)
	if err != nil {
		return result, err
	}
	c.mergeRoots()
	if err := c.branches(held); err != nil {
		return result, err
	}
	result.cacheTrees = c.cacheTrees
	c.summary()
	return result, nil
}

func (c *cleaner) cleanWorktrees(trees []worktree) ([]string, error) {
	held := []string{c.trunkBranch()}
	for i, w := range trees {
		if w.branch != "" {
			held = append(held, w.branch)
		}
		// A rebase detaches HEAD: its branch is still the worktree's.
		if !w.prunable {
			rebasing, err := rebaseBranch(c.repo, w.path)
			if err != nil && c.ctx.Err() != nil {
				return held, c.ctx.Err()
			}
			if err != nil {
				c.line("check", worktreeWhat(w), "not removed: "+strings.Join(strings.Fields(err.Error()), " "))
				continue
			}
			if rebasing != "" {
				held = append(held, rebasing)
			}
		}
		if i == 0 {
			continue
		}
		if err := c.worktree(w); err != nil {
			// A git the signal stopped too fails with its own error.
			if c.ctx.Err() != nil {
				return held, c.ctx.Err()
			}
			reason := strings.Join(strings.Fields(err.Error()), " ")
			if strings.HasPrefix(reason, "git add -A --sparse:") {
				reason = "worktree snapshot failed: " + strings.TrimPrefix(reason, "git add -A --sparse: ")
			} else if !strings.HasPrefix(reason, "not ") {
				reason = "not removed: " + reason
			}
			c.line("check", worktreeWhat(w), reason)
		}
	}
	return held, nil
}

// mergeRoots removes the temporary directories of killed merges that no longer
// have a worktree.
func (c *cleaner) mergeRoots() {
	roots, err := mergeRoots()
	if err != nil {
		c.app.warn("%v", err)
	}
	for _, root := range roots {
		empty, err := emptyMergeRoot(c.repo, root)
		if err != nil {
			c.app.warn("checking merge temporary directory %s: %v", root, err)
		}
		if !empty || len(c.busy(root)) > 0 {
			continue
		}
		kind := "would remove"
		if c.opts.Apply {
			kind = "removed"
			if err := os.RemoveAll(root); err != nil {
				c.app.warn("removing merge temporary directory %s: %v", root, err)
				continue
			}
		}
		c.app.printf("%-9s %s: a killed graft merge left it", kind, root)
	}
}

func worktreeWhat(w worktree) string {
	if w.branch == "" {
		return w.path + " (detached)"
	}
	return w.path + " (" + w.branch + ")"
}

// readTrunkConfig is the config of the trunk's commit: what decides the fate of
// other worktrees' data is not an edit or a branch of the tree running this.
// A trunk without the file has no rules.
func (c *cleaner) readTrunkConfig() (*config.Config, error) {
	entries, err := c.repo.Git("ls-tree", c.trunk, "--", config.FileName)
	if err != nil {
		return nil, fmt.Errorf("checking %s in %s: %w", config.FileName, c.trunk, err)
	}
	if strings.TrimSpace(entries) == "" {
		return &config.Config{}, nil
	}
	data, err := c.repo.ShowFile(c.trunk, config.FileName)
	if err != nil {
		return nil, fmt.Errorf("reading %s in %s: %w", config.FileName, c.trunk, err)
	}
	trunkCfg, err := config.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s in %s: %w", config.FileName, c.trunk, err)
	}
	return trunkCfg, nil
}

func (a *App) worktreeCleanIn(ctx context.Context, o WorktreeCleanOptions) error {
	roots, err := worktreeCleanRoots(o.In)
	if err != nil {
		return err
	}
	if len(roots) == 0 {
		return fmt.Errorf("--in: no repositories found")
	}
	total := len(roots)
	done := 0
	counts := map[string]int{}
	var cacheTrees []string
	var failed []string
	for _, root := range roots {
		if err := worktreeCleanContext(ctx, done, total); err != nil {
			return err
		}
		a.printf("worktree clean: %s", root)
		result, err := a.cleanInRepository(ctx, root, o)
		if err != nil && ctx.Err() != nil {
			return worktreeCleanInterrupted(done, total, err)
		}
		done++
		for kind, count := range result.counts {
			counts[kind] += count
		}
		cacheTrees = append(cacheTrees, result.cacheTrees...)
		if result.skipped {
			continue
		}
		if err != nil {
			reason := strings.Join(strings.Fields(err.Error()), " ")
			a.printf("failed    %s: %s", root, reason)
			failed = append(failed, root+": "+reason)
		}
	}
	if err := a.cleanLintCaches(cacheTrees, o.Apply); err != nil {
		return err
	}
	if o.Apply {
		a.printf("repositories %d, removed %d, kept %d, in work %d, unmerged %d, to check %d, failed %d",
			total, counts["removed"]+counts["pruned"], counts["kept"], counts["in work"], counts["unmerged"], counts["check"], len(failed))
	} else {
		a.printf("repositories %d, would remove %d, kept %d, in work %d, unmerged %d, to check %d, failed %d",
			total, counts["would remove"]+counts["would prune"], counts["kept"], counts["in work"], counts["unmerged"], counts["check"], len(failed))
	}
	for _, item := range failed {
		a.printf("failed    %s", item)
	}
	if len(failed) > 0 {
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("%s failed", pluralRepositories(len(failed)))}
	}
	return nil
}

func (a *App) cleanLintCaches(removedTrees []string, apply bool) error {
	roots, err := lintcache.Clean(apply, removedTrees)
	for _, root := range roots {
		kind, why := "would remove", "gone"
		if apply {
			kind = "removed"
		} else if slices.Contains(removedTrees, root) {
			why = "to be removed"
		}
		a.printf("%-9s the lint cache of %s: its work tree is %s", kind, root, why)
	}
	return err
}

func worktreeCleanRoots(parents []string) ([]string, error) {
	var roots []string
	for _, parent := range parents {
		entries, err := os.ReadDir(parent)
		if err != nil {
			return nil, fmt.Errorf("--in %s: %w", parent, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			root := filepath.Join(parent, entry.Name())
			if _, err := os.Stat(filepath.Join(root, ".graft.yaml")); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, fmt.Errorf("%s/.graft.yaml: %w", root, err)
			}
			st, err := os.Stat(filepath.Join(root, ".git"))
			if err == nil && st.IsDir() {
				roots = append(roots, root)
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%s/.git: %w", root, err)
			}
		}
	}
	slices.Sort(roots)
	roots = slices.Compact(roots)
	return roots, nil
}

func (a *App) cleanInRepository(ctx context.Context, root string, o WorktreeCleanOptions) (worktreeCleanResult, error) {
	child := *a
	child.Dir, child.Stdout = root, a.Stdout
	return child.worktreeCleanSingle(ctx, o)
}

// trunkRef is the trunk, which merged work must be in and work is synced
// onto: --trunk, or without a remote a local branch (localTrunk) whatever
// deploy.remote names, since a remote-tracking ref left behind is stale; or
// the HEAD branch of the deploy remote, or of the only remote.
func trunkRef(repo *gitx.Repo, cfg *config.Config, flag string, remotes []string) (string, error) {
	if flag != "" {
		ok, err := repo.RevExists(flag)
		if err != nil {
			return "", fmt.Errorf("--trunk %s: %w", flag, err)
		}
		if !ok {
			return "", fmt.Errorf("--trunk %s: no such commit", flag)
		}
		return flag, nil
	}
	var remote string
	switch {
	case len(remotes) == 0:
		return localTrunk(repo)
	case cfg.Deploy != nil && cfg.Deploy.Remote != "":
		remote = cfg.Deploy.Remote
	case len(remotes) == 1:
		remote = remotes[0]
	default:
		return upstreamTrunk(repo, remotes)
	}
	out, err := repo.Git("symbolic-ref", "--quiet", "--short", "refs/remotes/"+remote+"/HEAD")
	if err != nil {
		return "", fmt.Errorf("%s/HEAD is not set, the trunk is unknown: git remote set-head %s --auto, or, in graft worktree, pass --trunk: %w", remote, remote, err)
	}
	return strings.TrimSpace(out), nil
}

// upstreamTrunk is the trunk of a repository with several remotes and no
// deploy.remote: the HEAD branch <remote>/<b> of the remote that the local
// branch b tracks. No such remote, or two of them, is ambiguous.
func upstreamTrunk(repo *gitx.Repo, remotes []string) (string, error) {
	var heads, tracked []string
	for _, remote := range remotes {
		head, err := repo.Git("for-each-ref", "--format=%(symref:short)", "refs/remotes/"+remote+"/HEAD")
		if err != nil {
			return "", err
		}
		head = strings.TrimSpace(head)
		branch, ok := strings.CutPrefix(head, remote+"/")
		if !ok {
			continue
		}
		heads = append(heads, head)
		upstream, err := repo.Git("for-each-ref", "--format=%(upstream:short)", "refs/heads/"+branch)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(upstream) == head {
			tracked = append(tracked, head)
		}
	}
	switch len(tracked) {
	case 1:
		return tracked[0], nil
	case 0:
		return "", fmt.Errorf("remotes %s and no deploy.remote, and no local branch tracks a remote's HEAD branch (%s): set deploy.remote, the branch's upstream, or, in graft worktree, pass --trunk <remote>/<branch>",
			strings.Join(remotes, ", "), orNone(heads))
	default:
		return "", fmt.Errorf("remotes %s and no deploy.remote, and local branches track the HEAD branches of several (%s): set deploy.remote or, in graft worktree, pass --trunk <remote>/<branch>",
			strings.Join(remotes, ", "), strings.Join(tracked, ", "))
	}
}

func orNone(list []string) string {
	if len(list) == 0 {
		return "none set"
	}
	return strings.Join(list, ", ")
}

// localTrunk is the trunk of a repository without a remote: main or master
// when only one of them is there, else the branch of the main worktree when
// it is one of them or neither is there. Both there and the main worktree on
// another branch, or on none, is ambiguous.
func localTrunk(repo *gitx.Repo) (string, error) {
	var have []string
	for _, b := range []string{"main", "master"} {
		ok, err := repo.RefExists("refs/heads/" + b)
		if err != nil {
			return "", err
		}
		if ok {
			have = append(have, b)
		}
	}
	if len(have) == 1 {
		return have[0], nil
	}
	trees, err := listWorktrees(repo)
	if err != nil {
		return "", err
	}
	var primary string
	if len(trees) > 0 {
		primary = trees[0].branch
	}
	if primary != "" && (len(have) == 0 || slices.Contains(have, primary)) {
		return primary, nil
	}
	why := "the main worktree is on no branch"
	if primary != "" {
		why = "the main worktree is on " + primary
	}
	if len(have) == 2 {
		why = "both main and master are there and " + why
	}
	return "", fmt.Errorf("no remote, and the trunk is ambiguous: %s: pass --trunk <branch>", why)
}

// trunkBranch is the trunk's branch name, its remote left out.
func (c *cleaner) trunkBranch() string {
	for _, r := range c.remotes {
		if b, ok := strings.CutPrefix(c.trunk, r+"/"); ok {
			return b
		}
	}
	return c.trunk
}

// subjectsOf are the commit subjects of a trunk, read once.
func (c *cleaner) subjectsOf(trunk string) (map[string]bool, error) {
	if subjects, ok := c.subjects[trunk]; ok {
		return subjects, nil
	}
	out, err := c.repo.Git("log", "--no-merges", "--format=%s", trunk)
	if err != nil {
		return nil, err
	}
	subjects := map[string]bool{}
	for s := range strings.SplitSeq(out, "\n") {
		subjects[s] = true
	}
	if c.subjects == nil {
		c.subjects = map[string]map[string]bool{}
	}
	c.subjects[trunk] = subjects
	return subjects, nil
}

// listWorktrees lists the worktrees of repo, the main one first.
func listWorktrees(repo *gitx.Repo) ([]worktree, error) {
	out, err := repo.Git("worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	listed, err := gitroot.ParseWorktrees(out)
	if err != nil {
		return nil, fmt.Errorf("list the worktrees: %w", err)
	}
	trees := make([]worktree, 0, len(listed))
	for _, w := range listed {
		trees = append(trees, worktree{
			path: w.Path, head: w.Head, branch: w.Branch,
			locked: w.Locked, prunable: w.Prunable, lockReason: w.LockReason,
		})
	}
	return trees, nil
}

// processPath reads link, the cwd or an open file of a process in /proc. The
// kernel does not name what is deeper than a path may be long: for a directory
// its nearest ancestor with a name stands, which is in the same work tree. A
// file that deep is an error, as it does not lead to its directory.
func processPath(link string) (string, error) {
	dir, err := os.Readlink(link)
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		return dir, err
	}
	// Nothing but a directory is opened: a pipe or a device could block.
	at, err := os.OpenFile(link, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return "", fmt.Errorf("open a directory too deep to name: %w", err)
	}
	for {
		parent, err := os.Open(fmt.Sprintf("/proc/self/fd/%d/..", at.Fd()))
		if err := errors.Join(err, at.Close()); err != nil {
			return "", fmt.Errorf("go up from a directory too deep to name: %w", err)
		}
		at = parent
		dir, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", at.Fd()))
		if !errors.Is(err, syscall.ENAMETOOLONG) {
			return dir, errors.Join(err, at.Close())
		}
	}
}

// openFileMark tells a process that holds a file open from one that works in
// the directory.
const openFileMark = " (a file open)"

// processPaths maps each directory a process works in, and each file it has
// open, to the processes, from /proc: a process may work on a worktree from
// elsewhere (git -C, go -C, an editor). It errs off Linux.
func processPaths() (map[string][]string, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("list the processes: %w", err)
	}
	paths := map[string][]string{}
	for _, e := range entries {
		if strings.ContainsFunc(e.Name(), func(r rune) bool { return r < '0' || r > '9' }) {
			continue
		}
		proc := filepath.Join("/proc", e.Name())
		dir, err := processPath(filepath.Join(proc, "cwd"))
		if gone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("a process's working directory: %w", err)
		}
		comm, err := os.ReadFile(filepath.Join(proc, "comm"))
		if gone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("a process's name: %w", err)
		}
		who := strings.TrimSpace(string(comm)) + ", pid " + e.Name()
		paths[dir] = append(paths[dir], who)
		fds, err := os.ReadDir(filepath.Join(proc, "fd"))
		if gone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("a process's open files: %w", err)
		}
		for _, fd := range fds {
			file, err := processPath(filepath.Join(proc, "fd", fd.Name()))
			switch {
			case gone(err):
				// Closed while being read.
			case err != nil:
				return nil, fmt.Errorf("a process's open file: %w", err)
			case filepath.IsAbs(file):
				// Sockets, pipes and the like are not paths.
				paths[file] = append(paths[file], who+openFileMark)
			}
		}
	}
	return paths, nil
}

// gone tells a process that ended while being read, or another user's,
// whose working directory is not this user's worktree.
func gone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.ESRCH) // it ended between the open and the read
}

// busy names the processes working in the directory or below it, or holding
// a file there open.
func (c *cleaner) busy(dir string) []string { return busyIn(c.cwds, dir) }

// busyIn are the processes of cwds, a directory or an open file with those
// working in it, that work in dir.
func busyIn(cwds map[string][]string, dir string) []string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	var procs []string
	for cwd, ps := range cwds {
		if cwd == dir || strings.HasPrefix(cwd, dir+string(filepath.Separator)) {
			procs = append(procs, ps...)
		}
	}
	slices.Sort(procs)
	return slices.Compact(procs)
}

func (c *cleaner) line(kind, what, why string) {
	c.counts[kind]++
	c.app.printf("%-9s %s: %s", kind, escapeUnprintable(what), escapeUnprintable(why))
}

// prunableWorktree prunes what is gone; git worktree prune has no way to spare a
// tree it would drop whose folder is there, so one such tree stops it.
func (c *cleaner) prunableWorktree(w worktree, what string) error {
	if present := presentPrunable(c.trees); len(present) > 0 {
		if slices.Contains(present, w.path) {
			c.line("check", what, "git would prune it, but its folder is there: it may not read the folder, or the folder's .git is gone")
		} else {
			c.line("check", what, "its directory is gone, but git worktree prune would also drop "+strings.Join(present, ", "))
		}
		return nil
	}
	if c.opts.Apply {
		if _, err := c.repo.Git("worktree", "prune"); err != nil {
			return err
		}
		c.line("pruned", what, "its directory is gone")
		return nil
	}
	c.line("would prune", what, "its directory is gone")
	return nil
}

// keptByWhatStatusHides keeps a tree for what would go with it unseen by git
// status, and says what.
func (c *cleaner) keptByWhatStatusHides(w worktree, what string, tree *gitx.Repo) (bool, error) {
	hidden, err := hiddenChanges(w.path)
	if err != nil {
		return false, err
	}
	if len(hidden) > 0 {
		c.line("check", what, "git status does not look at "+strings.Join(hidden, ", ")+": git update-index --no-assume-unchanged --no-skip-worktree to see a change")
		return true, nil
	}
	nested, err := nestedWorktrees(c.trees, w.path)
	if err != nil {
		return false, err
	}
	if len(nested) > 0 {
		c.line("check", what, "holds the worktree "+strings.Join(nested, ", "))
		return true, nil
	}
	refCommits, err := worktreeRefCommits(tree)
	if err != nil {
		return false, err
	}
	if refCommits > 0 {
		c.line("check", what, plural(refCommits, "commit")+" only its refs/worktree reach")
		return true, nil
	}
	return false, nil
}

func (c *cleaner) worktree(w worktree) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	what := worktreeWhat(w)
	switch {
	case w.prunable:
		return c.prunableWorktree(w, what)
	case w.locked:
		why := "locked"
		if w.lockReason != "" {
			why += ": " + w.lockReason
		}
		c.line("in work", what, why+" (git worktree unlock to let it go)")
		return nil
	}
	if operation, err := gitOperation(c.repo, w.path); err != nil {
		return err
	} else if operation != "" {
		c.line("in work", what, operationInProgress(operation))
		return nil
	}
	if procs := c.busy(w.path); len(procs) > 0 {
		c.line("in work", what, "a process works in it ("+strings.Join(procs, "; ")+")")
		return nil
	}
	used, err := c.lastUse(w.path)
	if err != nil {
		return err
	}
	if age := c.now.Sub(used); age < c.opts.MinAge {
		c.line("in work", what, "used less than "+c.opts.MinAge.String()+" ago")
		return nil
	}
	tree, err := gitx.Open(w.path)
	if err != nil {
		return err
	}
	if kept, err := c.keptByWhatStatusHides(w, what, tree); kept || err != nil {
		return err
	}
	changed, err := tree.ChangedFiles()
	if err != nil {
		return err
	}
	switch {
	case w.head == "" && len(changed) > 0:
		c.line("in work", what, plural(len(changed), "uncommitted change")+", HEAD at no commit")
		return nil
	case w.head == "":
		c.line("in work", what, "HEAD at no commit")
		return nil
	case len(changed) > 0:
		return c.dirtyWorktree(w, what, tree, changed)
	}
	v, err := c.verdict(w.head)
	if err != nil {
		return err
	}
	if !v.merged {
		c.line(v.kind, what, v.why)
		return nil
	}
	return c.removeWorktree(w, what, "clean, in "+c.trunk)
}

// worktreeGitDir is the git dir of the worktree at dir.
func worktreeGitDir(repo *gitx.Repo, dir string) (string, error) {
	out, err := repo.Git("-C", dir, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// rebaseBranch is the branch a rebase in the worktree at dir works on, ""
// without a rebase or when it started on a detached HEAD.
func rebaseBranch(repo *gitx.Repo, dir string) (string, error) {
	gitDir, err := worktreeGitDir(repo, dir)
	if err != nil {
		return "", err
	}
	for _, state := range []string{"rebase-merge", "rebase-apply"} {
		data, err := os.ReadFile(filepath.Join(gitDir, state, "head-name"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reading the rebase state of %s: %w", dir, err)
		}
		branch, _ := strings.CutPrefix(strings.TrimSpace(string(data)), "refs/heads/")
		if branch == "detached HEAD" {
			return "", nil
		}
		return branch, nil
	}
	return "", nil
}

func pluralRepositories(n int) string {
	if n == 1 {
		return "1 repository"
	}
	return fmt.Sprintf("%d repositories", n)
}

func gitOperation(repo *gitx.Repo, dir string) (string, error) {
	gitDir, err := worktreeGitDir(repo, dir)
	if err != nil {
		return "", err
	}
	for _, item := range []struct{ marker, name string }{
		{"rebase-merge", "rebase"}, {filepath.Join("rebase-apply", "applying"), "am"}, {"rebase-apply", "rebase"},
		{"MERGE_HEAD", "merge"}, {"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"},
		// A series of them keeps its remaining steps here between its commits.
		{"sequencer", "cherry-pick or revert series"},
		{"BISECT_LOG", "bisect"},
	} {
		if _, err := os.Stat(filepath.Join(gitDir, item.marker)); err == nil {
			return item.name, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", nil
}

// dirtyWorktree handles a worktree with uncommitted changes. It goes like a
// clean one when its work tree, changes and untracked files included, is in
// the trunk by content: work merged by other commits, the copy left behind.
// Otherwise it stays in work, with the files the trunk lacks.
func (c *cleaner) dirtyWorktree(w worktree, what string, tree *gitx.Repo, changed []string) error {
	n := plural(len(changed), "uncommitted change")
	// HEAD moving is no measure of an edit in place.
	for _, f := range changed {
		st, err := os.Stat(filepath.Join(w.path, f))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("an uncommitted change: %w", err)
		}
		if c.now.Sub(st.ModTime()) < c.opts.MinAge {
			c.line("in work", what, n+", changed less than "+c.opts.MinAge.String()+" ago")
			return nil
		}
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}
	snap, err := tree.WorkTreeTreeAll()
	if err != nil {
		return err
	}
	states, err := c.worktreeContentVerdicts(tree, w.head, changed, snap)
	if err != nil {
		return err
	}
	if !states.merged() {
		state, v := states.firstUnmerged()
		if v.tree == "" {
			// No merge to list files of: the work shares no history with the trunk.
			c.line("in work", what, n+", "+state+" not in "+c.trunk+": "+v.why)
			return nil
		}
		files, err := c.lacks(v)
		if err != nil {
			return err
		}
		c.line("in work", what, n+", "+state+" not in "+c.trunk+": "+listSome(files, 5))
		return nil
	}
	why := n + ", all in " + c.trunk
	if !c.opts.Apply {
		if decision := c.checkIgnoredData(w, why); decision.kind != "" {
			c.line(decision.kind, what, decision.why)
			return nil
		}
		c.line("would remove", what, why)
		return nil
	}
	// The work tree as it was checked, or another look.
	again, err := tree.WorkTreeTreeAll()
	if err != nil {
		return err
	}
	indexAgain, err := tree.Git("write-tree")
	if err != nil {
		return err
	}
	headAgain, err := tree.Git("rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	if again != snap || strings.TrimSpace(indexAgain) != states.indexTree || strings.TrimSpace(headAgain) != w.head {
		c.line("in work", what, n+", changed while checked")
		return nil
	}
	return c.removeWorktree(w, what, why, "--force")
}

// worktreeContentVerdicts compares HEAD, the index, and the work tree with the
// trunk. snapshot may be supplied by clean so it can verify the tree did not
// change after the verdict.
func (c *cleaner) worktreeContentVerdicts(tree *gitx.Repo, head string, changed []string, snapshot string) (contentVerdicts, error) {
	var states contentVerdicts
	var err error
	if len(changed) == 0 {
		states.head, err = c.verdict(head)
		return states, err
	}
	// A worktree with uncommitted work goes by trees only, its HEAD too.
	if states.head, err = c.snapshotVerdict(head); err != nil {
		return states, err
	}
	states.dirty = true
	indexTree, err := tree.Git("write-tree")
	if err != nil {
		return states, fmt.Errorf("writing the index tree: %w", err)
	}
	states.indexTree = strings.TrimSpace(indexTree)
	indexCommit, err := c.snapshotCommit(states.indexTree, head, "worktree clean: index")
	if err != nil {
		return states, err
	}
	if states.index, err = c.snapshotVerdict(indexCommit); err != nil {
		return states, err
	}
	if snapshot == "" {
		snapshot, err = tree.WorkTreeTreeAll()
		if err != nil {
			return states, err
		}
	}
	worktreeCommit, err := c.snapshotCommit(snapshot, head, "worktree clean: working tree")
	if err != nil {
		return states, err
	}
	states.worktree, err = c.snapshotVerdict(worktreeCommit)
	return states, err
}

func (c *cleaner) snapshotCommit(tree, head, message string) (string, error) {
	args := []string{"commit-tree", tree}
	if head != "" {
		args = append(args, "-p", head)
	}
	args = append(args, "-m", message)
	commit, err := c.repo.GitEnv(snapshotIdentity, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(commit), nil
}

// snapshotIdentity lets commit-tree write the commit of uncommitted changes
// without a configured user: the commit is only merged in memory and dropped.
var snapshotIdentity = []string{
	"GIT_AUTHOR_NAME=graft", "GIT_AUTHOR_EMAIL=graft@localhost",
	"GIT_COMMITTER_NAME=graft", "GIT_COMMITTER_EMAIL=graft@localhost",
}

// lacks lists the files where merging the work into the trunk gives other
// content than the trunk's, or conflicts, the version files aside.
func (c *cleaner) lacks(v verdict) ([]string, error) {
	files, err := c.changedFiles(c.trunk, v.tree)
	if err != nil {
		return nil, err
	}
	files = slices.DeleteFunc(files, func(file string) bool {
		return len(c.versionTargets[file]) != 0 && !slices.Contains(v.versionChanges, file)
	})
	files = append(files, v.versionChanges...)
	files = append(files, v.conflicts...)
	slices.Sort(files)
	return slices.Compact(files), nil
}

func (c *cleaner) setVersionTargets() {
	c.versionTargets = map[string][]version.Target{}
	if c.cfg == nil || c.cfg.Version.Mode != config.ModeFile {
		return
	}
	for _, target := range version.Targets(c.cfg.Version) {
		if target.Path == "" {
			continue
		}
		c.versionTargets[target.Path] = append(c.versionTargets[target.Path], target)
	}
}

// changedFiles returns changed files other than paths excluded from content
// comparisons. Configured version files are checked separately on three trees.
func (c *cleaner) changedFiles(left, right string) ([]string, error) {
	out, err := c.repo.Git("diff", "--name-only", "-z", "--no-renames", left, right, "--", ".")
	if err != nil {
		return nil, err
	}
	files := slices.DeleteFunc(strings.Split(out, "\x00"), func(f string) bool { return f == "" })
	kept := files[:0]
	for _, file := range files {
		if slices.Contains(c.exclude, ":(exclude)"+file) {
			continue
		}
		kept = append(kept, file)
	}
	return kept, nil
}

func (c *cleaner) changedVersionFiles(base, trunk, branch, tree string) ([]string, error) {
	changed, err := c.changedFiles(trunk, tree)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, file := range changed {
		if len(c.versionTargets[file]) != 0 {
			files = append(files, file)
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	revisions := []string{base, trunk, branch}
	contents, err := c.batchTreeFiles(revisions, files)
	if err != nil {
		return nil, err
	}
	var versionChanges []string
	for _, file := range files {
		targets := c.versionTargets[file]
		var stages [3][]byte
		missing := false
		for i, rev := range revisions {
			content, exists := contents[rev+"\x00"+file]
			if !exists {
				versionChanges = append(versionChanges, file)
				missing = true
				break
			}
			for _, target := range targets {
				content, err = target.MaskVersion(content)
				if err != nil {
					return nil, fmt.Errorf("masking version in %s: %w", file, err)
				}
			}
			stages[i] = content
		}
		if missing {
			continue
		}
		if bytes.Equal(stages[0], stages[1]) && bytes.Equal(stages[0], stages[2]) {
			continue
		}
		merged, err := c.mergeVersionContent(file, stages)
		if err != nil {
			code := gitx.ExitCode(err)
			if code >= 1 && code <= 127 {
				versionChanges = append(versionChanges, file)
				continue
			}
			return nil, err
		}
		if !bytes.Equal(merged, stages[1]) {
			versionChanges = append(versionChanges, file)
		}
	}
	return versionChanges, nil
}

func (c *cleaner) batchTreeFiles(revisions, files []string) (map[string][]byte, error) {
	var input strings.Builder
	for _, revision := range revisions {
		for _, file := range files {
			if strings.ContainsAny(revision+file, "\r\n") {
				return nil, fmt.Errorf("cannot batch-read version file with newline in revision or path")
			}
			input.WriteString(revision)
			input.WriteByte(':')
			input.WriteString(file)
			input.WriteByte('\n')
		}
	}
	output, err := c.repo.GitInput(strings.NewReader(input.String()), nil, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	data := []byte(output)
	result := make(map[string][]byte, len(revisions)*len(files))
	offset := 0
	for _, revision := range revisions {
		for _, file := range files {
			lineEnd := bytes.IndexByte(data[offset:], '\n')
			if lineEnd < 0 {
				return nil, fmt.Errorf("incomplete cat-file batch header for %s:%s", revision, file)
			}
			header := strings.Fields(string(data[offset : offset+lineEnd]))
			offset += lineEnd + 1
			if len(header) >= 2 && header[len(header)-1] == "missing" {
				continue
			}
			if len(header) != 3 || header[1] != "blob" {
				return nil, fmt.Errorf("unexpected cat-file batch header for %s:%s", revision, file)
			}
			size, err := strconv.Atoi(header[2])
			if err != nil || size < 0 || len(data)-offset < size+1 || data[offset+size] != '\n' {
				return nil, fmt.Errorf("invalid cat-file batch content for %s:%s", revision, file)
			}
			result[revision+"\x00"+file] = data[offset : offset+size]
			offset += size + 1
		}
	}
	if offset != len(data) {
		return nil, fmt.Errorf("unexpected trailing data from cat-file batch")
	}
	return result, nil
}

func (c *cleaner) mergeVersionContent(path string, stages [3][]byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "graft-clean-version-")
	if err != nil {
		return nil, fmt.Errorf("create version comparison temp directory: %w", err)
	}
	defer os.RemoveAll(dir)
	for i, name := range []string{"base", "trunk", "branch"} {
		if err := os.WriteFile(filepath.Join(dir, name), stages[i], 0o600); err != nil {
			return nil, fmt.Errorf("write version comparison input for %s: %w", path, err)
		}
	}
	merged, err := c.repo.Git("merge-file", "-p", "--", filepath.Join(dir, "trunk"), filepath.Join(dir, "base"), filepath.Join(dir, "branch"))
	if err != nil {
		return nil, err
	}
	return []byte(merged), nil
}

func (c *cleaner) treeFile(tree, file string) ([]byte, bool, error) {
	spec := tree + ":" + file
	if _, err := c.repo.Git("cat-file", "-e", spec); gitx.ExitCode(err) == 1 || gitx.ExitCode(err) == 128 {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	content, err := c.repo.Git("show", spec)
	if err != nil {
		return nil, false, err
	}
	return []byte(content), true, nil
}

// listSome joins the first max names and counts the rest.
func listSome(names []string, max int) string {
	if len(names) <= max {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:max], ", ") + fmt.Sprintf(" and %d more", len(names)-max)
}

// removeWorktree removes a worktree whose work is in the trunk, and its
// branch.
func (c *cleaner) removeWorktree(w worktree, what, why string, flags ...string) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if decision := c.checkIgnoredData(w, why); decision.kind != "" {
		c.line(decision.kind, what, decision.why)
		return nil
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if !c.opts.Apply {
		c.cacheTrees = append(c.cacheTrees, w.path)
		if w.branch != "" {
			if err := c.deleteBranch(w.branch); err != nil {
				return err
			}
		}
		c.line("would remove", what, why)
		return nil
	}
	args := append(append([]string{"worktree", "remove"}, flags...), w.path)
	if _, err := c.repo.Git(args...); err != nil {
		if _, statErr := os.Stat(w.path); statErr == nil {
			if trees, listErr := listWorktrees(c.repo); listErr == nil {
				registered := slices.ContainsFunc(trees, func(tree worktree) bool { return filepath.Clean(tree.path) == filepath.Clean(w.path) })
				if !registered {
					return fmt.Errorf("not fully removed, and git no longer lists it: %s: %w", w.path, err)
				}
			}
		}
		return err
	}
	if w.branch != "" {
		if err := c.deleteBranch(w.branch); err != nil {
			c.line("check", what, "removed, its branch stays: "+strings.Join(strings.Fields(err.Error()), " "))
			return nil
		}
	}
	c.line("removed", what, why)
	return nil
}

type ignoredDecision struct {
	kind string
	why  string
}

func (c *cleaner) checkIgnoredData(w worktree, why string) ignoredDecision {
	submodules, err := c.heldSubmodules(w.path)
	if err != nil {
		return ignoredDecision{kind: "check", why: "submodules not read: " + err.Error()}
	}
	if len(submodules) > 0 {
		return ignoredDecision{kind: "check", why: "holds submodule " + strings.Join(submodules, ", ") + ": look inside and remove it by hand"}
	}
	ignored, err := c.ignoredData(w.path)
	if err != nil {
		return ignoredDecision{kind: "check", why: "ignored files not read: " + err.Error()}
	}
	if ignored.count > 0 {
		if c.now.Sub(ignored.newest) < c.opts.MinAge {
			return ignoredDecision{kind: "in work", why: "ignored data changed less than " + c.opts.MinAge.String() + " ago"}
		}
		return ignoredDecision{kind: "check", why: why + ", but ignored data would go with it: " + ignored.describe() + "; move it, or name it in worktree.disposable"}
	}
	return ignoredDecision{}
}

// operationInProgress is the words for what gitOperation names.
func operationInProgress(operation string) string {
	if operation == "am" {
		return "an am in progress"
	}
	return "a " + operation + " in progress"
}

// unbindGitFromCaller frees the git this command runs from where it was called:
// a hook's GIT_DIR would answer for another tree.
func unbindGitFromCaller() error {
	drop, err := gitroot.LocalEnvVars()
	if err != nil {
		return fmt.Errorf("listing git environment variables: %w", err)
	}
	for _, name := range drop {
		if err := os.Unsetenv(name); err != nil {
			return fmt.Errorf("unsetting %s: %w", name, err)
		}
	}
	return nil
}

// presentPrunable names the worktrees git would prune whose folder is there:
// git worktree prune has no way to spare one.
func presentPrunable(trees []worktree) []string {
	var present []string
	for _, w := range trees {
		if !w.prunable {
			continue
		}
		if _, err := os.Lstat(w.path); !errors.Is(err, os.ErrNotExist) {
			present = append(present, w.path)
		}
	}
	return present
}

// nestedWorktrees names the worktrees inside root: removing root takes them too.
func nestedWorktrees(trees []worktree, root string) ([]string, error) {
	var nested []string
	for _, w := range trees {
		rel, err := filepath.Rel(root, w.path)
		if err != nil {
			return nil, fmt.Errorf("comparing %s with %s: %w", w.path, root, err)
		}
		if rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			nested = append(nested, displayName(w.path))
		}
	}
	return nested, nil
}

// perWorktreeTips are the commits of refs only this tree has.
func perWorktreeTips(tree *gitx.Repo) ([]string, error) {
	out, err := tree.Git("for-each-ref", "--format=%(objectname)", "refs/worktree/", "refs/bisect/", "refs/rewritten/")
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// commitsOnlyFrom counts the commits of tips no branch, tag or remote reaches.
func commitsOnlyFrom(tree *gitx.Repo, tips []string) (int, error) {
	if len(tips) == 0 {
		return 0, nil
	}
	args := append([]string{"rev-list", "--count"}, tips...)
	out, err := tree.Git(append(args, "--not", "--branches", "--tags", "--remotes")...)
	if err != nil {
		return 0, err
	}
	count, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("git rev-list --count said %q: %w", out, err)
	}
	return count, nil
}

func worktreeRefCommits(tree *gitx.Repo) (int, error) {
	tips, err := perWorktreeTips(tree)
	if err != nil {
		return 0, err
	}
	return commitsOnlyFrom(tree, tips)
}

// hiddenChanges names the tracked files git status does not look at, marked
// assume-unchanged or skip-worktree, that are on disk: what a sparse checkout
// leaves out is marked too, and is not.
func hiddenChanges(root string) ([]string, error) {
	out, err := gitx.InOther(root, nil, "ls-files", "-v", "-z")
	if err != nil {
		return nil, err
	}
	var found []string
	for _, name := range hiddenEntries(out) {
		_, statErr := os.Lstat(filepath.Join(root, filepath.FromSlash(name)))
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return nil, fmt.Errorf("stat %s: %w", displayName(name), statErr)
		}
		found = append(found, displayName(name))
	}
	return found, nil
}

// heldSubmodules names the submodules whose folder holds anything: git status
// and ls-files do not look inside one, initialized or not.
func (c *cleaner) heldSubmodules(root string) ([]string, error) {
	out, err := gitx.InOther(root, nil, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	var found []string
	for item := range strings.SplitSeq(out, "\x00") {
		meta, name, ok := strings.Cut(item, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) == 0 || fields[0] != gitlinkMode {
			continue
		}
		dir := filepath.Join(root, filepath.FromSlash(name))
		st, statErr := os.Lstat(dir)
		if errors.Is(statErr, os.ErrNotExist) || (statErr == nil && !st.IsDir()) {
			continue
		}
		if statErr != nil {
			return nil, fmt.Errorf("stat submodule folder: %w", statErr)
		}
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			return nil, fmt.Errorf("read submodule folder: %w", readErr)
		}
		if len(entries) > 0 {
			found = append(found, displayName(name))
		}
	}
	slices.Sort(found)
	found = slices.Compact(found)
	if len(found) > 0 {
		return found, nil
	}
	// A deinitialized submodule leaves an empty folder, and its commits in the
	// worktree's git dir: git worktree remove --force takes them along.
	gitDir, err := worktreeGitDir(c.repo, root)
	if err != nil {
		return nil, err
	}
	modules := filepath.Join(gitDir, "modules")
	entries, err := os.ReadDir(modules)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(entries) > 0 {
		found = append(found, "data in "+displayName(modules))
	}
	return found, nil
}

type ignoredRoot struct {
	name      string
	count     int
	size      int64
	directory bool
	// cut is true when the walk stopped at the limit inside this root.
	cut     bool
	omitted bool
}

// namedIgnoredRoots is how many roots a line names; the rest are only counted.
const namedIgnoredRoots = 5

type ignoredSummary struct {
	roots []ignoredRoot
	// more counts the roots after the limit that are not kept in roots.
	more   int
	count  int
	newest time.Time
}

var disposableDirectories = map[string]bool{
	"node_modules": true, "__pycache__": true, ".pytest_cache": true,
	".mypy_cache": true, ".ruff_cache": true, ".next": true,
	".nuxt": true, ".turbo": true, ".parcel-cache": true,
	".svelte-kit": true, ".gradle": true,
}

func (c *cleaner) ignoredData(root string) (ignoredSummary, error) {
	out, err := gitx.InOtherStrict(root, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return ignoredSummary{}, err
	}
	var summary ignoredSummary
	limited := false
	// The last root counted: git lists what is inside a folder right after it.
	last := ""
	var linkPaths []string
	for _, group := range c.cfg.Worktree.Link {
		linkPaths = append(linkPaths, group.Paths...)
	}
	for listed := range strings.SplitSeq(out, "\x00") {
		isDirectory := strings.HasSuffix(listed, "/")
		listed = strings.TrimSuffix(listed, "/")
		if listed == "" {
			continue
		}
		if last != "" && strings.HasPrefix(listed, last+"/") {
			continue
		}
		if limited {
			disposable, dispErr := c.cfg.Worktree.DisposablePath(listed, isDirectory)
			if dispErr != nil {
				return ignoredSummary{}, dispErr
			}
			if disposable || disposableDirectoryPath(listed) || coveredByWorktreePath(listed, linkPaths) {
				continue
			}
			last = listed
			if len(summary.roots) < namedIgnoredRoots {
				summary.roots = append(summary.roots, ignoredRoot{name: listed, directory: isDirectory, omitted: true})
			} else {
				summary.more++
			}
			continue
		}
		rootItem, err := c.walkIgnoredRoot(root, listed, isDirectory, linkPaths, &summary)
		if errors.Is(err, errIgnoredLimit) {
			rootItem.cut = true
			summary.roots = append(summary.roots, rootItem)
			limited = true
			last = listed
			continue
		}
		if err != nil {
			return ignoredSummary{}, err
		}
		if rootItem.count > 0 {
			summary.roots = append(summary.roots, rootItem)
			last = listed
		}
	}
	return summary, nil
}

func (c *cleaner) walkIgnoredRoot(root, listed string, directory bool, linkPaths []string, summary *ignoredSummary) (ignoredRoot, error) {
	rootItem := ignoredRoot{name: listed, directory: directory}
	rootPath := filepath.Join(root, filepath.FromSlash(listed))
	err := filepath.WalkDir(rootPath, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		disposable, err := c.cfg.Worktree.DisposablePath(rel, entry.IsDir())
		if err != nil {
			return err
		}
		if disposableDirectoryPath(rel) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if disposable || coveredByWorktreePath(rel, linkPaths) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		if coveredByWorktreePath(rel, c.cfg.Worktree.Copy) {
			same, err := c.sameAsCopySource(name, rel)
			if err != nil {
				return err
			}
			if same {
				return nil
			}
		}
		st, err := entry.Info()
		if err != nil {
			return err
		}
		rootItem.count++
		rootItem.size += st.Size()
		summary.count++
		if st.ModTime().After(summary.newest) {
			summary.newest = st.ModTime()
		}
		if summary.count >= 1000 {
			return errIgnoredLimit
		}
		return nil
	})
	return rootItem, err
}

var errIgnoredLimit = errors.New("ignored data limit reached")

// sameAsCopySource says whether a file under worktree.copy still is what the
// main worktree holds at that path: what a copy has since gained is the tree's
// own data, and a file the source lacks is the only copy.
func (c *cleaner) sameAsCopySource(file, rel string) (bool, error) {
	if c.mainPath == "" {
		main, err := c.repo.MainWorktreePath()
		if err != nil {
			return false, err
		}
		c.mainPath = main
	}
	source := filepath.Join(c.mainPath, filepath.FromSlash(rel))
	st, err := os.Stat(source)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat the source of %s: %w", displayName(rel), err)
	}
	if !st.Mode().IsRegular() {
		return false, nil
	}
	// A source that leads back to the file is no other copy.
	own, err := os.Stat(file)
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", displayName(rel), err)
	}
	if os.SameFile(st, own) {
		return false, nil
	}
	same, err := sameContent(file, source)
	if err != nil {
		return false, fmt.Errorf("comparing %s with its source: %w", displayName(rel), err)
	}
	return same, nil
}

// sameContent compares two regular files without holding them in memory.
func sameContent(a, b string) (same bool, err error) {
	fa, err := os.Open(a)
	if err != nil {
		return false, fmt.Errorf("opening the copy: %w", err)
	}
	defer func() { err = errors.Join(err, fa.Close()) }()
	fb, err := os.Open(b)
	if err != nil {
		return false, fmt.Errorf("opening the source: %w", err)
	}
	defer func() { err = errors.Join(err, fb.Close()) }()
	bufA, bufB := make([]byte, 64*1024), make([]byte, 64*1024)
	for {
		na, errA := io.ReadFull(fa, bufA)
		nb, errB := io.ReadFull(fb, bufB)
		if !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		endA := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)
		endB := errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		switch {
		case errA != nil && !endA:
			return false, errA
		case errB != nil && !endB:
			return false, errB
		case endA || endB:
			return endA && endB, nil
		}
	}
}

func disposableDirectoryPath(name string) bool {
	for component := range strings.SplitSeq(name, "/") {
		if disposableDirectories[component] {
			return true
		}
	}
	return false
}

func coveredByWorktreePath(name string, paths []string) bool {
	for _, p := range paths {
		p = strings.TrimSuffix(p, "/")
		if name == p || strings.HasPrefix(name, p+"/") {
			return true
		}
	}
	return false
}

func (s ignoredSummary) describe() string {
	parts := make([]string, 0, min(len(s.roots), namedIgnoredRoots)+1)
	for _, root := range s.roots[:min(len(s.roots), namedIgnoredRoots)] {
		name := root.name
		if root.directory {
			name += "/"
		}
		if root.omitted {
			parts = append(parts, displayName(name))
			continue
		}
		size := humanBytes(root.size)
		if root.cut {
			size = strings.Replace(size, " ", "+ ", 1)
		}
		parts = append(parts, fmt.Sprintf("%s (%s, %s)", displayName(name), root.countText(), size))
	}
	if rest := s.more + max(len(s.roots)-namedIgnoredRoots, 0); rest > 0 {
		parts = append(parts, fmt.Sprintf("and %d more", rest))
	}
	return strings.Join(parts, ", ")
}

// unprintable tells a string that must not reach a report line as it is: a
// line feed forges a line, a bidi mark reorders it, and so on.
func unprintable(s string) bool {
	return !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) })
}

func displayName(name string) string {
	if unprintable(name) {
		return strconv.Quote(name)
	}
	return name
}

// escapeUnprintable keeps a report line one line, whatever an error text holds.
func escapeUnprintable(s string) string {
	if !unprintable(s) {
		return s
	}
	quoted := strconv.Quote(s)
	return quoted[1 : len(quoted)-1]
}

func (r ignoredRoot) countText() string {
	if r.cut {
		return fmt.Sprintf("%d+ files", r.count)
	}
	return plural(r.count, "file")
}

func humanBytes(size int64) string {
	if size >= 1<<20 {
		return fmt.Sprintf("%.1f MiB", float64(size)/(1<<20))
	}
	if size >= 1<<10 {
		return fmt.Sprintf("%.1f KiB", float64(size)/(1<<10))
	}
	return fmt.Sprintf("%d B", size)
}

// lastUse is when the worktree's HEAD last moved: its reflog, or HEAD itself
// where reflogs are off or expired. The index is no measure, git status
// rewrites it.
func (c *cleaner) lastUse(dir string) (time.Time, error) {
	out, err := c.repo.Git("-C", dir, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return time.Time{}, err
	}
	gitDir := strings.TrimSpace(out)
	moved, err := lastReflogTime(filepath.Join(gitDir, "logs", "HEAD"))
	if err != nil || !moved.IsZero() {
		return moved, err
	}
	st, err := os.Stat(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return time.Time{}, fmt.Errorf("the worktree's last use: %w", err)
	}
	return st.ModTime(), nil
}

// lastReflogTime is the time of the last entry of the reflog at path, zero
// without one. The time of the file says nothing: git gc rewrites every reflog
// to expire its old entries.
func lastReflogTime(path string) (time.Time, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("reading the reflog: %w", err)
	}
	text := strings.TrimRight(string(data), "\n")
	if text == "" {
		return time.Time{}, nil
	}
	// OLD NEW NAME <EMAIL> SECONDS ZONE, a tab and the message.
	entry, _, _ := strings.Cut(text[strings.LastIndexByte(text, '\n')+1:], "\t")
	fields := strings.Fields(entry[strings.LastIndexByte(entry, '>')+1:])
	if len(fields) != 2 {
		return time.Time{}, fmt.Errorf("the reflog %s: no time in its last entry %q", path, entry)
	}
	seconds, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("the reflog %s: the time of its last entry: %w", path, err)
	}
	return time.Unix(seconds, 0), nil
}

// hasFileChanges reports whether a list of changed paths contains a file.
func hasFileChanges(files []string) bool {
	for _, file := range files {
		if file != "" {
			return true
		}
	}
	return false
}

// verdict is whether work is in the trunk.
type verdict struct {
	merged bool
	// kind and why describe work that is not: unmerged, or check when its
	// commits are all in the trunk by subject.
	kind, why string
	// tree is the merge of the work into the trunk, conflicts the files
	// it conflicts in.
	tree                string
	conflicts           []string
	versionChanges      []string
	versionCompareError bool
}

// contentVerdicts checks each removable state separately. A work tree snapshot
// can hide staged content or commits at HEAD, so one merged snapshot is not a
// sufficient reason to remove the worktree.
type contentVerdicts struct {
	head, index, worktree verdict
	dirty                 bool
	indexTree             string
}

func (v contentVerdicts) merged() bool {
	return v.head.merged && (!v.dirty || v.index.merged && v.worktree.merged)
}

func (v contentVerdicts) firstUnmerged() (string, verdict) {
	if !v.head.merged {
		return "HEAD", v.head
	}
	if v.dirty && !v.index.merged {
		return "index", v.index
	}
	if v.dirty && !v.worktree.merged {
		return "working tree", v.worktree
	}
	return "", verdict{}
}

// verdict tells whether merging rev into the trunk gives the trunk's tree,
// the version files aside, or, for commits that are all in the trunk by
// subject, whether each has its patch there. Ancestry is no measure: a
// rewritten commit has another hash.
func (c *cleaner) verdict(rev string) (verdict, error) {
	return c.verdictIn(c.trunk, c.trunk, rev, true)
}

// snapshotVerdict is verdict by the tree only: for a commit graft made of
// uncommitted work, whose subject is graft's and whose patch says nothing of
// what the trunk has now, and for the HEAD under it.
func (c *cleaner) snapshotVerdict(rev string) (verdict, error) {
	return c.verdictIn(c.trunk, c.trunk, rev, false)
}

// verdictIn is verdict with the trunk at a revision, called name in the lines;
// byPatch lets commits that are all in the trunk by subject pass by patch.
func (c *cleaner) verdictIn(trunk, name, rev string, byPatch bool) (verdict, error) {
	if err := c.ctx.Err(); err != nil {
		return verdict{}, err
	}
	base, err := c.repo.Git("merge-base", trunk, rev)
	if gitx.ExitCode(err) == 1 {
		return verdict{kind: "unmerged", why: "has no history in common with " + name}, nil
	} else if err != nil {
		return verdict{}, err
	}
	base = strings.TrimSpace(base)
	tree, conflicts, err := c.mergeTree(trunk, rev)
	if err != nil {
		return verdict{}, err
	}
	versionChanges, err := c.changedVersionFiles(base, trunk, rev, tree)
	if err != nil {
		return verdict{kind: "check", why: "cannot compare version file content: " + err.Error(), tree: tree, versionCompareError: true}, nil
	}
	changed, added, deleted, err := c.contentDifference(trunk, tree, versionChanges)
	if err != nil {
		return verdict{}, err
	}
	if len(conflicts) == 0 && !hasFileChanges(changed) {
		return verdict{merged: true, tree: tree, versionChanges: versionChanges}, nil
	}
	why := fmt.Sprintf("adds +%d -%d lines to %s", added, deleted, name)
	if added == 0 && deleted == 0 && len(versionChanges) > 0 {
		why = "version files differ: " + strings.Join(versionChanges, ", ")
	}
	if len(conflicts) > 0 {
		why = fmt.Sprintf("conflicts with %s in %s", name, strings.Join(conflicts, ", "))
	}
	bySubject, err := c.inTrunkBySubject(trunk, rev)
	if err != nil {
		return verdict{}, err
	}
	if bySubject {
		but := "it "
		if strings.HasPrefix(why, "version files differ:") {
			but = "its "
		}
		check := verdict{kind: "check", why: "its commits are all in " + name + " by subject, but " + but + why + ": looks merged, check", tree: tree, conflicts: conflicts, versionChanges: versionChanges}
		if !byPatch {
			return check, nil
		}
		return c.patchVerdict(trunk, rev, check)
	}
	return verdict{kind: "unmerged", why: why, tree: tree, conflicts: conflicts, versionChanges: versionChanges}, nil
}

func (c *cleaner) contentDifference(trunk, tree string, versionChanges []string) ([]string, int, int, error) {
	changed, err := c.changedFiles(trunk, tree)
	if err != nil {
		return nil, 0, 0, err
	}
	changed = slices.DeleteFunc(changed, func(file string) bool {
		return len(c.versionTargets[file]) != 0 && !slices.Contains(versionChanges, file)
	})
	statArgs := []string{"diff", "--numstat", trunk, tree, "--", "."}
	for file := range c.versionTargets {
		statArgs = append(statArgs, ":(top,exclude,literal)"+file)
	}
	stat, err := c.repo.Git(statArgs...)
	if err != nil {
		return nil, 0, 0, err
	}
	added, deleted := 0, 0
	for l := range strings.SplitSeq(strings.TrimSpace(stat), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		// A binary file counts as one line each way.
		a, errA := strconv.Atoi(f[0])
		d, errD := strconv.Atoi(f[1])
		if errA != nil || errD != nil {
			a, d = 1, 1
		}
		added, deleted = added+a, deleted+d
	}
	return changed, added, deleted, nil
}

// mergeTree returns the merge result's tree and paths in conflict. Git writes
// the tree before exiting 1 when the merge has conflicts.
func (c *cleaner) mergeTree(trunk, rev string) (string, []string, error) {
	out, err := c.repo.Git("merge-tree", "--write-tree", "--name-only", "--no-messages", trunk, rev)
	if err != nil && gitx.ExitCode(err) != 1 {
		return "", nil, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var conflicts []string
	for _, f := range lines[1:] {
		if f != "" && len(c.versionTargets[f]) == 0 && !slices.Contains(c.exclude, ":(exclude)"+f) {
			conflicts = append(conflicts, f)
		}
	}
	return lines[0], conflicts, nil
}

// inTrunkBySubject: rev has commits the trunk does not reach, and the trunk
// has a commit with the subject of each of them.
func (c *cleaner) inTrunkBySubject(trunk, rev string) (bool, error) {
	subjects, err := c.repo.Git("log", "--no-merges", "--format=%s", trunk+".."+rev)
	if err != nil || strings.TrimSpace(subjects) == "" {
		return false, err
	}
	inTrunk, err := c.subjectsOf(trunk)
	if err != nil {
		return false, err
	}
	own := strings.Split(strings.TrimSpace(subjects), "\n")
	return !slices.ContainsFunc(own, func(s string) bool { return !inTrunk[s] }), nil
}

// patchVerdict is the verdict of rev, all of whose commits are in the trunk by
// subject though its tree is not: in the trunk when each commit has its patch
// there, whatever later commits did to the same lines.
func (c *cleaner) patchVerdict(trunk, rev string, v verdict) (verdict, error) {
	if v.versionCompareError {
		return v, nil
	}
	commits, err := c.outsideCommits(trunk, rev)
	if err != nil {
		return verdict{}, err
	}
	var shas []string
	for _, commit := range commits {
		if commit.merge {
			return v, nil
		}
		shas = append(shas, commit.sha)
	}
	missing, err := c.patchesMissing(trunk, rev, shas)
	if err != nil {
		return verdict{}, err
	}
	if len(missing) == 0 {
		if len(v.versionChanges) != 0 {
			return v, nil
		}
		why, missingRequire, err := c.missingGoModChanges(trunk, rev)
		if err != nil {
			v.kind, v.why = "check", "cannot compare go.mod: "+err.Error()
			return v, nil
		}
		if missingRequire {
			v.kind, v.why = "check", why
			return v, nil
		}
		return verdict{merged: true, tree: v.tree}, nil
	}
	return v, nil
}

func (c *cleaner) missingGoModChanges(trunk, rev string) (string, bool, error) {
	base, err := c.repo.Git("merge-base", trunk, rev)
	if err != nil {
		return "", false, err
	}
	base = strings.TrimSpace(base)
	changed, err := c.repo.Git("diff", "--name-only", "-z", "--no-renames", base, rev, "--", ".")
	if err != nil {
		return "", false, err
	}
	var moduleFiles []string
	for path := range strings.SplitSeq(changed, "\x00") {
		if path != "" && filepath.Base(path) == "go.mod" {
			moduleFiles = append(moduleFiles, path)
		}
	}
	for _, path := range moduleFiles {
		baseFile, err := c.readGoMod(base, path, "base")
		if err != nil {
			return "", false, err
		}
		trunkFile, err := c.readGoMod(trunk, path, "trunk")
		if err != nil {
			return "", false, err
		}
		branchFile, err := c.readGoMod(rev, path, "branch")
		if err != nil {
			return "", false, err
		}
		if why := missingGoModFileChanges(path, baseFile, branchFile, trunkFile); why != "" {
			return why, true, nil
		}
	}
	return "", false, nil
}

func (c *cleaner) readGoMod(revision, path, label string) (*modfile.File, error) {
	data, exists, err := c.treeFile(revision, path)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &modfile.File{}, nil
	}
	parsed, err := modfile.Parse(path, data, nil)
	if err != nil {
		return nil, fmt.Errorf("parsing %s %s: %w", label, path, err)
	}
	return parsed, nil
}

func missingGoModFileChanges(path string, base, branch, trunk *modfile.File) string {
	baseGo, branchGo := goDirective(base), goDirective(branch)
	if baseGo != branchGo && !directiveVersionAtLeast(goDirective(trunk), branchGo) {
		return fmt.Sprintf("branch changes the go directive in %s to %q, which is not in trunk", path, branchGo)
	}
	baseToolchain, branchToolchain := toolchainDirective(base), toolchainDirective(branch)
	if baseToolchain != branchToolchain && !toolchainVersionAtLeast(toolchainDirective(trunk), branchToolchain) {
		return fmt.Sprintf("branch changes the toolchain directive in %s to %q, which is not in trunk", path, branchToolchain)
	}
	for _, kind := range []string{"replace", "exclude"} {
		var baseDirectives, branchDirectives, trunkDirectives map[string]string
		if kind == "replace" {
			baseDirectives, branchDirectives, trunkDirectives = replaceDirectives(base), replaceDirectives(branch), replaceDirectives(trunk)
		} else {
			baseDirectives, branchDirectives, trunkDirectives = excludeDirectives(base), excludeDirectives(branch), excludeDirectives(trunk)
		}
		if missing := missingModfileDirectives(kind, baseDirectives, branchDirectives, trunkDirectives); missing != "" {
			return fmt.Sprintf("branch changes %s in %s, which is not reflected in trunk", missing, path)
		}
	}
	return missingGoModRequires(path, requireDirectives(base), requireDirectives(branch), requireDirectives(trunk))
}

func missingGoModRequires(path string, base, branch, trunk map[string]string) string {
	keys := make(map[string]bool, len(base)+len(branch))
	for module := range base {
		keys[module] = true
	}
	for module := range branch {
		keys[module] = true
	}
	for _, module := range slices.Sorted(maps.Keys(keys)) {
		baseVersion, basePresent := base[module]
		branchVersion, branchPresent := branch[module]
		if basePresent == branchPresent && baseVersion == branchVersion {
			continue
		}
		trunkVersion, trunkPresent := trunk[module]
		if !branchPresent {
			if trunkPresent {
				return fmt.Sprintf("branch removes require %s from %s, but it remains in trunk", module, path)
			}
			continue
		}
		if !trunkPresent || semver.Compare(trunkVersion, branchVersion) < 0 || basePresent && branchVersion != baseVersion && trunkVersion == baseVersion {
			return fmt.Sprintf("branch requires %s %s in %s, which is not in trunk at the changed or a higher version", module, branchVersion, path)
		}
	}
	return ""
}

func goDirective(file *modfile.File) string {
	if file.Go == nil {
		return ""
	}
	return file.Go.Version
}

func toolchainDirective(file *modfile.File) string {
	if file.Toolchain == nil {
		return ""
	}
	return strings.TrimPrefix(file.Toolchain.Name, "go")
}

func directiveVersionAtLeast(got, required string) bool {
	if required == "" {
		return got == ""
	}
	gotVersion, requiredVersion := "go"+got, "go"+required
	if !goversion.IsValid(gotVersion) || !goversion.IsValid(requiredVersion) {
		return false
	}
	return goversion.Compare(gotVersion, requiredVersion) >= 0
}

func toolchainVersionAtLeast(got, required string) bool {
	return directiveVersionAtLeast(got, required)
}

func requireDirectives(file *modfile.File) map[string]string {
	result := make(map[string]string, len(file.Require))
	for _, req := range file.Require {
		result[req.Mod.Path] = req.Mod.Version
	}
	return result
}

func replaceDirectives(file *modfile.File) map[string]string {
	result := make(map[string]string, len(file.Replace))
	for _, replace := range file.Replace {
		key := replace.Old.Path + "@" + replace.Old.Version
		result[key] = replace.New.Path + "@" + replace.New.Version
	}
	return result
}

func excludeDirectives(file *modfile.File) map[string]string {
	result := make(map[string]string, len(file.Exclude))
	for _, exclude := range file.Exclude {
		key := exclude.Mod.Path + "@" + exclude.Mod.Version
		result[key] = "present"
	}
	return result
}

func missingModfileDirectives(kind string, base, branch, trunk map[string]string) string {
	keys := make(map[string]bool, len(base)+len(branch))
	for key := range base {
		keys[key] = true
	}
	for key := range branch {
		keys[key] = true
	}
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		baseValue, basePresent := base[key]
		branchValue, branchPresent := branch[key]
		if basePresent == branchPresent && baseValue == branchValue {
			continue
		}
		trunkValue, trunkPresent := trunk[key]
		if branchPresent != trunkPresent || branchValue != trunkValue {
			return kind + " " + key
		}
	}
	return ""
}

// branches handles the local branches no worktree holds.
func (c *cleaner) branches(held []string) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	out, err := c.repo.Git("for-each-ref", "--format=%(refname:short)%00%(objectname)", "refs/heads")
	if err != nil {
		return err
	}
	for l := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		name, sha, ok := strings.Cut(l, "\x00")
		if !ok || slices.Contains(held, name) {
			continue
		}
		what := "branch " + name
		used, err := c.branchUse(name)
		if err != nil {
			return err
		}
		if c.now.Sub(used) < c.opts.MinAge {
			c.line("in work", what, "used less than "+c.opts.MinAge.String()+" ago")
			continue
		}
		v, err := c.verdict(sha)
		if err != nil {
			return err
		}
		switch {
		case !v.merged:
			c.line(v.kind, what, v.why)
		default:
			if err := c.ctx.Err(); err != nil {
				return err
			}
			if err := c.deleteBranch(name); err != nil {
				return err
			}
			kind := "removed"
			if !c.opts.Apply {
				kind = "would remove"
			}
			c.line(kind, what, "in "+c.trunk)
		}
	}
	return c.remoteOnlyBranches()
}

// remoteOnlyBranches handles live remote heads after local cleanup.
func (c *cleaner) remoteOnlyBranches() error {
	if len(c.remotes) == 0 {
		return nil
	}
	if c.remoteDeletionDisabled() {
		return nil
	}
	for _, remote := range c.remotes {
		out, err := c.repo.Git("ls-remote", "--heads", remote)
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
			if err := c.ctx.Err(); err != nil {
				return err
			}
			_, ref, ok := strings.Cut(line, "\t")
			name, isBranch := strings.CutPrefix(ref, "refs/heads/")
			if !ok || !isBranch || name == "" {
				continue
			}
			if err := c.deleteRemoteCopy(remote, name); err != nil {
				return err
			}
		}
	}
	return nil
}

// branchUse is when the branch last moved: its reflog, or its last commit.
func (c *cleaner) branchUse(name string) (time.Time, error) {
	moved, err := lastReflogTime(filepath.Join(c.repo.CommonDir, "logs", "refs", "heads", filepath.FromSlash(name)))
	if err != nil || !moved.IsZero() {
		return moved, err
	}
	out, err := c.repo.Git("log", "-1", "--format=%ct", "refs/heads/"+name)
	if err != nil {
		return time.Time{}, err
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("branch %s: commit time %q: %w", name, out, err)
	}
	return time.Unix(sec, 0), nil
}

// deleteBranch deletes the local branch and applies the rules for remote
// branches to the branch of the same name on every remote. A dry run says what
// it would do.
func (c *cleaner) deleteBranch(name string) error {
	c.deleting = name
	defer func() { c.deleting = "" }()
	if !c.remoteDeletionDisabled() {
		for _, r := range c.remotes {
			if err := c.deleteRemoteCopy(r, name); err != nil {
				return err
			}
		}
	}
	if c.opts.Apply {
		if exists, err := c.repo.RevExists("refs/heads/" + name); err != nil {
			return err
		} else if exists {
			_, err = c.repo.Git("branch", "-D", name)
			return err
		}
	}
	return nil
}

// remoteDeletionDisabled keeps remote cleanup conservative when trunk
// selection cannot be mapped unambiguously to a branch name on every remote.
func (c *cleaner) remoteDeletionDisabled() bool {
	if c.opts.Trunk != "" {
		if !c.remoteSkipReported {
			c.app.printf("--trunk given: remote branches are left alone")
			c.remoteSkipReported = true
		}
		return true
	}
	for _, remote := range c.remotes {
		if strings.Contains(remote, "/") {
			if !c.remoteSkipReported {
				c.app.printf("remote name contains '/': remote branches are left alone")
				c.remoteSkipReported = true
			}
			return true
		}
	}
	return false
}

func (c *cleaner) deleteRemoteCopy(remote, name string) error {
	key := remote + "\x00" + name
	if c.remoteBranchChecked[key] {
		return nil
	}
	if c.remoteBranchChecked == nil {
		c.remoteBranchChecked = map[string]bool{}
	}
	c.remoteBranchChecked[key] = true
	trunkName := c.trunkBranch()
	sha, trunkSHA, ok, err := c.remoteBranchCandidate(remote, name, trunkName)
	if err != nil || !ok {
		return err
	}
	used, err := c.remoteBranchUse(sha)
	if err != nil {
		return err
	}
	if c.now.Sub(used) < c.opts.MinAge {
		c.line("in work", "branch "+remote+"/"+name, "used less than "+c.opts.MinAge.String()+" ago")
		return nil
	}
	merged, err := c.remoteBranchIsAncestor(sha, trunkSHA)
	if err != nil {
		return err
	}
	why := "in " + remote + "/" + trunkName
	if !merged {
		kind, kept, err := c.remoteByContent(remote, name, sha, trunkSHA)
		if err != nil {
			return err
		}
		if kind != "" {
			c.line(kind, "branch "+remote+"/"+name, kept)
			return nil
		}
		why = "by content in " + remote + "/" + trunkName
	} else if foreign, err := c.foreignMergedBranch(name, sha); err != nil {
		return err
	} else if foreign {
		c.line("kept", "branch "+remote+"/"+name, why+", but its last commit "+sha[:12]+" is not by an author of worktree_clean.authors")
		return nil
	}
	if c.readOnlyRemotes[remote] {
		c.line("kept", remote+"/"+name, remote+" is read-only (archived); the branch stays")
		return nil
	}
	if !c.opts.Apply {
		return c.wouldRemoveRemoteCopy(remote, name, sha, why)
	}
	if !merged {
		if moved, err := c.movedSince(remote, name, sha, trunkSHA); err != nil || moved {
			return err
		}
	}
	deleted, err := c.deleteRemoteBranch(remote, name, sha, false)
	if err != nil {
		return err
	}
	if deleted {
		c.line("removed", "branch "+remote+"/"+name, why)
	}
	return nil
}

// wouldRemoveRemoteCopy lists the branch a dry run leaves, unless the first
// deletion tried on that remote, a dry run too, finds it read-only.
func (c *cleaner) wouldRemoveRemoteCopy(remote, name, sha, why string) error {
	if c.dryRunRemoteChecked == nil {
		c.dryRunRemoteChecked = map[string]bool{}
	}
	if !c.dryRunRemoteChecked[remote] {
		c.dryRunRemoteChecked[remote] = true
		if _, err := c.deleteRemoteBranch(remote, name, sha, true); err != nil {
			return err
		}
		if c.readOnlyRemotes[remote] {
			return nil
		}
	}
	c.line("would remove", "branch "+remote+"/"+name, why)
	return nil
}

func (c *cleaner) remoteBranchCandidate(remote, name, trunkName string) (string, string, bool, error) {
	if name == trunkName {
		return "", "", false, nil
	}
	sha, trunkSHA, why, err := c.liveRemoteBranch(remote, name, trunkName)
	if err != nil || sha == "" || why != "" {
		return "", "", false, err
	}
	return sha, trunkSHA, true, nil
}

// liveRemoteBranch is where the branch and the trunk of the remote are now, the
// branch at "" when it is not there, and why that branch may not go at all.
func (c *cleaner) liveRemoteBranch(remote, name, trunkName string) (sha, trunkSHA, why string, err error) {
	branchRef := "refs/heads/" + name
	trunkRef := "refs/heads/" + trunkName
	out, err := c.repo.Git("ls-remote", "--symref", remote, "HEAD", trunkRef, branchRef)
	if err != nil {
		return "", "", "", err
	}
	sha, trunkSHA, head := parseLiveRemoteRefs(out, branchRef, trunkRef)
	if sha != "" {
		// The checks read the one URL, the deletion goes to the others.
		if other, err := pushesElsewhere(c.repo, remote); err != nil {
			return "", "", "", err
		} else if other {
			return sha, trunkSHA, remote + " pushes to another URL than it reads", nil
		}
	}
	switch {
	case sha == "":
		return "", "", "", nil
	case name == trunkName:
		return sha, trunkSHA, "it is the trunk", nil
	case trunkSHA == "":
		return sha, "", "there is no " + trunkName + " there", nil
	// A remote that does not name the branch its HEAD points to may point
	// it at this branch: nothing is deleted there.
	case head == "":
		return sha, trunkSHA, remote + " does not name its default branch", nil
	case head == branchRef:
		return sha, trunkSHA, "it is the default branch there", nil
	}
	for _, rev := range []string{sha, trunkSHA} {
		if ok, err := c.remoteCommitExists(rev); err != nil {
			return "", "", "", err
		} else if !ok {
			return sha, trunkSHA, "commit " + rev[:12] + " is not here", nil
		}
	}
	return sha, trunkSHA, "", nil
}

// pushesElsewhere tells whether a push to the remote goes to other URLs than
// the one a read of it asks.
func pushesElsewhere(repo *gitx.Repo, remote string) (bool, error) {
	push, err := repo.Git("remote", "get-url", "--push", "--all", remote)
	if err != nil {
		return false, err
	}
	read, err := repo.Git("remote", "get-url", remote)
	return push != read, err
}

func (c *cleaner) remoteBranchIsAncestor(branch, trunk string) (bool, error) {
	_, err := c.remoteGit("merge-base", "--is-ancestor", branch, trunk)
	if err == nil {
		return true, nil
	}
	if gitx.ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

func (c *cleaner) remoteCommitExists(rev string) (bool, error) {
	_, err := c.remoteGit("rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err == nil {
		return true, nil
	}
	if gitx.ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

func parseLiveRemoteRefs(out, branchRef, trunkRef string) (branchSHA, trunkSHA, head string) {
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "ref:" && fields[2] == "HEAD" {
			head = fields[1]
			continue
		}
		if len(fields) != 2 {
			continue
		}
		switch fields[1] {
		case branchRef:
			branchSHA = fields[0]
		case trunkRef:
			trunkSHA = fields[0]
		}
	}
	return branchSHA, trunkSHA, head
}

func (c *cleaner) remoteBranchUse(sha string) (time.Time, error) {
	out, err := c.remoteGit("log", "-1", "--format=%ct", sha)
	if err != nil {
		return time.Time{}, err
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("remote branch commit time %q: %w", out, err)
	}
	return time.Unix(sec, 0), nil
}

func (c *cleaner) remoteGit(args ...string) (string, error) {
	dir, err := os.MkdirTemp("", "graft-clean-no-grafts-")
	if err != nil {
		return "", fmt.Errorf("creating temporary graft file directory: %w", err)
	}
	out, gitErr := c.repo.GitEnv([]string{
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_GRAFT_FILE=" + filepath.Join(dir, "grafts"),
	}, args...)
	return out, errors.Join(gitErr, os.RemoveAll(dir))
}

// deleteRemoteBranch deletes only the remote head at the checked SHA. A
// concurrent push changes the lease and leaves that newer head in place.
func (c *cleaner) deleteRemoteBranch(remote, name, sha string, dryRun bool) (bool, error) {
	args := []string{"push", "--porcelain"}
	if dryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, remote, "--force-with-lease=refs/heads/"+name+":"+sha, "--delete", name)
	out, err := c.repo.Git(args...)
	if err == nil {
		return true, nil
	}
	if !dryRun && strings.Contains(out, "\t[rejected] (stale info)") {
		c.line("kept", remote+"/"+name, "new commits on "+remote+" since the check at "+sha[:12])
		return false, nil
	}
	var gitErr *gitx.Error
	if errors.As(err, &gitErr) && archivedReadOnlyPushResponse(gitErr.Stderr) {
		if c.readOnlyRemotes == nil {
			c.readOnlyRemotes = map[string]bool{}
		}
		c.readOnlyRemotes[remote] = true
		c.line("kept", remote+"/"+name, remote+" is read-only (archived); the branch stays")
		return false, nil
	}
	if dryRun {
		return false, nil
	}
	// Gone from the remote since the fetch: git tells only in stderr, in the
	// user's language, so ask the remote whether the ref still exists.
	if _, lsErr := c.repo.Git("ls-remote", "--exit-code", remote, "refs/heads/"+name); gitx.ExitCode(lsErr) == 2 {
		c.line("already gone", remote+"/"+name, "deleted on "+remote+" since the fetch")
		return false, nil
	}
	return false, err
}

func archivedReadOnlyPushResponse(stderr string) bool {
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "remote: ")
		if strings.TrimSpace(line) == "ERROR: This repository was archived so it is read-only." {
			return true
		}
	}
	return false
}

func branchDeletionCleaner(ctx context.Context, app *App, repo *gitx.Repo, cfg *config.Config, trunk string, explicitTrunk bool) (*cleaner, error) {
	c := &cleaner{ctx: ctx, app: app, repo: repo, cfg: cfg, opts: WorktreeCleanOptions{Apply: true}, trunk: trunk, now: time.Now(), counts: map[string]int{}}
	if explicitTrunk {
		c.opts.Trunk = trunk
	}
	var err error
	if c.remotes, err = repo.Remotes(); err != nil {
		return nil, err
	}
	for _, remote := range c.remotes {
		if _, err := repo.Git("fetch", "--quiet", "--prune", remote); err != nil {
			return nil, fmt.Errorf("git fetch %s failed, remote branch state is unknown: %w", remote, err)
		}
	}
	if c.cfg, err = c.readTrunkConfig(); err != nil {
		return nil, err
	}
	c.setVersionTargets()
	return c, nil
}

func (c *cleaner) summary() {
	if c.opts.Apply {
		c.app.printf("removed %d, kept %d, in work %d, unmerged %d, to check %d", c.counts["removed"]+c.counts["pruned"], c.counts["kept"], c.counts["in work"], c.counts["unmerged"], c.counts["check"])
		return
	}
	c.app.printf("dry run: graft worktree clean --apply removes %d; kept %d, in work %d, unmerged %d, to check %d", c.counts["would remove"]+c.counts["would prune"], c.counts["kept"], c.counts["in work"], c.counts["unmerged"], c.counts["check"])
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
