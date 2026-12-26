package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// ExitWorktreeHolds is the exit status of graft worktree check on a tree whose
// removal would lose data; any other failure exits as graft does.
const ExitWorktreeHolds = 3

// WorktreeCheckOptions are the arguments of graft worktree check.
type WorktreeCheckOptions struct {
	// Path is the top of the linked worktree to look at.
	Path string
	// Trunk is the ref whose rules apply, by default as graft worktree clean's.
	Trunk string
	// JSON prints the answer as one JSON object.
	JSON bool
	// Merged adds to it whether HEAD's commits are in the trunk.
	Merged bool
}

// worktreeCheckRoot is one ignored path holding data.
type worktreeCheckRoot struct {
	Name      string `json:"name"`
	Directory bool   `json:"directory"`
	Files     int    `json:"files"`
	Bytes     int64  `json:"bytes"`
	// Partial: the walk stopped at the limit in this root or before it, so
	// Files and Bytes are lower bounds.
	Partial bool `json:"partial"`
}

// worktreeCheckResult is the answer of graft worktree check. Clear is what the
// caller decides on; the age of the data is the caller's to weigh, through
// Newest.
type worktreeCheckResult struct {
	Path  string `json:"path"`
	Clear bool   `json:"clear"`
	// Operation is the rebase, merge, cherry-pick or revert under way, whose
	// state is in the tree's git dir.
	Operation string `json:"operation"`
	// DetachedCommits counts the commits only the tree's HEAD or its own refs
	// reach.
	DetachedCommits int `json:"detached_commits"`
	// Changes names what git status shows, untracked files included.
	Changes []string `json:"changes"`
	// HiddenChanges names the tracked files git status does not look at.
	HiddenChanges []string `json:"hidden_changes"`
	// NestedWorktrees names the worktrees inside this one.
	NestedWorktrees []string            `json:"nested_worktrees"`
	Submodules      []string            `json:"submodules"`
	Roots           []worktreeCheckRoot `json:"roots"`
	// MoreRoots counts the roots past the limit, not listed in Roots.
	MoreRoots int   `json:"more_roots"`
	Files     int   `json:"files"`
	Bytes     int64 `json:"bytes"`
	// Limited: the walk stopped at its limit, so the totals are lower bounds
	// and the age of what it did not reach is unknown: Newest is left out.
	Limited bool       `json:"limited"`
	Newest  *time.Time `json:"newest,omitempty"`
	// worktreeCheckMerged is there only when asked for: a caller may take a
	// field it does not know for data to keep.
	*worktreeCheckMerged
}

// worktreeCheckMerged is the verdict of graft worktree clean on the commits of
// HEAD; what is not committed has no say in it.
type worktreeCheckMerged struct {
	Merged bool `json:"merged"`
	// Trunk is the ref they were looked for in.
	Trunk string `json:"trunk"`
	// UnmergedReason says what that ref lacks, empty when merged.
	UnmergedReason string `json:"unmerged_reason"`
}

// worktreeHolds is what removing a tree would lose.
type worktreeHolds struct {
	operation       string
	detachedCommits int
	refCommits      int
	contentMerged   bool
	contentReason   string
	trunk           string
	changes         []string
	hidden          []string
	nested          []string
	submodules      []string
	ignored         ignoredSummary
}

// WorktreeCheck says whether removing one linked worktree would lose anything,
// by the rules of graft worktree clean for ignored data. It removes nothing and
// does not reach a remote: the rules are those of the trunk as last fetched,
// found by the main worktree's config.
func (a *App) WorktreeCheck(o WorktreeCheckOptions) error {
	if err := unbindGitFromCaller(); err != nil {
		return err
	}
	// In a partial clone, reading a blob it lacks would reach the remote.
	if err := os.Setenv("GIT_NO_LAZY_FETCH", "1"); err != nil {
		return fmt.Errorf("setting GIT_NO_LAZY_FETCH: %w", err)
	}
	path := o.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(a.Dir, path)
	}
	repo, err := linkedWorktreeAt(path)
	if err != nil {
		return err
	}
	cfg, err := mainWorktreeConfig(repo)
	if err != nil {
		return err
	}
	if err := a.requireGraft(cfg); err != nil {
		return err
	}
	c := &cleaner{ctx: context.Background(), app: a, repo: repo, cfg: cfg, opts: WorktreeCleanOptions{Trunk: o.Trunk}, now: time.Now(), counts: map[string]int{}}
	if c.remotes, err = repo.Remotes(); err != nil {
		return err
	}
	if c.trunk, err = trunkRef(repo, cfg, o.Trunk, c.remotes); err != nil {
		return err
	}
	if c.cfg, err = c.readTrunkConfig(); err != nil {
		return err
	}
	for _, f := range c.cfg.VersionFiles() {
		c.exclude = append(c.exclude, ":(exclude)"+f)
	}
	holds, err := c.worktreeHolds(repo)
	if err != nil {
		return err
	}
	result := newWorktreeCheckResult(repo.Root, holds)
	if o.Merged {
		if result.worktreeCheckMerged, err = c.headMerged(repo); err != nil {
			return err
		}
	}
	if err := a.printWorktreeCheck(result, holds, o.JSON); err != nil {
		return err
	}
	if result.Clear {
		return nil
	}
	return &ExitCodeError{Code: ExitWorktreeHolds, Err: fmt.Errorf("%s holds data its removal would lose", repo.Root)}
}

// linkedWorktreeAt opens the linked worktree whose top is path: a directory
// inside one, or the main worktree, has no business being removed as a tree,
// and one whose .git leads to another tree's git dir would answer for that one.
func linkedWorktreeAt(path string) (*gitx.Repo, error) {
	repo, err := gitx.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	asked, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", path, err)
	}
	top, err := filepath.EvalSymlinks(repo.Root)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", repo.Root, err)
	}
	if asked != top {
		return nil, fmt.Errorf("%s is not the top of a work tree: that is %s", path, repo.Root)
	}
	if filepath.Clean(repo.GitDir) == filepath.Clean(repo.CommonDir) {
		return nil, fmt.Errorf("%s is the main worktree of its repository", path)
	}
	data, err := os.ReadFile(filepath.Join(repo.GitDir, "gitdir"))
	if err != nil {
		return nil, fmt.Errorf("%s: its git dir does not say whose it is: %w", path, err)
	}
	link := filepath.FromSlash(strings.TrimSpace(string(data)))
	if !filepath.IsAbs(link) {
		link = filepath.Join(repo.GitDir, link)
	}
	if back, err := filepath.EvalSymlinks(filepath.Dir(link)); err != nil || back != top {
		return nil, fmt.Errorf("%s: its .git leads to the git dir of %s", path, filepath.Dir(link))
	}
	return repo, nil
}

// mainWorktreeConfig is the config that finds the trunk: a branch's own config
// would choose whose rules judge it.
func mainWorktreeConfig(repo *gitx.Repo) (*config.Config, error) {
	main, err := repo.MainWorktreePath()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(main)
	if errors.Is(err, config.ErrNotFound) {
		return &config.Config{}, nil
	}
	return cfg, err
}

// headMerged is the verdict clean gives the HEAD of a tree without uncommitted
// changes, whatever changes this one has. A branch without a commit stands for
// the last one HEAD was at (headTip): the tree may be the only trace of it.
// With none there is nothing the trunk could lack.
func (c *cleaner) headMerged(repo *gitx.Repo) (*worktreeCheckMerged, error) {
	head, err := headTip(repo)
	if err != nil {
		return nil, fmt.Errorf("the HEAD of %s not read: %w", repo.Root, err)
	}
	if head == "" {
		return &worktreeCheckMerged{Merged: true, Trunk: c.trunk}, nil
	}
	// clean masks the version in the version files, while the check leaves the
	// files out whole.
	byClean := &cleaner{ctx: c.ctx, app: c.app, repo: c.repo, cfg: c.cfg, opts: c.opts, remotes: c.remotes, trunk: c.trunk, now: c.now, counts: map[string]int{}}
	byClean.setVersionTargets()
	v, err := byClean.verdict(head)
	if err != nil {
		return nil, fmt.Errorf("the commits of %s not compared with %s: %w", repo.Root, c.trunk, err)
	}
	return &worktreeCheckMerged{Merged: v.merged, Trunk: c.trunk, UnmergedReason: v.why}, nil
}

func (c *cleaner) worktreeHolds(repo *gitx.Repo) (worktreeHolds, error) {
	holds := worktreeHolds{trunk: c.trunk}
	var err error
	if holds.operation, err = gitOperation(repo, repo.Root); err != nil {
		return holds, fmt.Errorf("the state of %s not read: %w", repo.Root, err)
	}
	if holds.detachedCommits, err = detachedCommits(repo); err != nil {
		return holds, fmt.Errorf("the commits of %s not read: %w", repo.Root, err)
	}
	if holds.refCommits, err = worktreeRefCommits(repo); err != nil {
		return holds, fmt.Errorf("the worktree refs of %s not read: %w", repo.Root, err)
	}
	if holds.changes, err = repo.ChangedFiles(); err != nil {
		return holds, fmt.Errorf("the changes of %s not read: %w", repo.Root, err)
	}
	head, err := headTip(repo)
	if err != nil {
		return holds, fmt.Errorf("the HEAD of %s not read: %w", repo.Root, err)
	}
	if head == "" {
		holds.contentMerged = len(holds.changes) == 0
		if !holds.contentMerged {
			holds.contentReason = "HEAD at no commit with uncommitted content"
		}
	} else {
		states, err := c.worktreeContentVerdicts(repo, head, holds.changes, "")
		if err != nil {
			return holds, fmt.Errorf("the content of %s not compared with %s: %w", repo.Root, c.trunk, err)
		}
		holds.contentMerged = states.merged()
		if !holds.contentMerged {
			name, v := states.firstUnmerged()
			holds.contentReason = name + " is not in " + c.trunk + ": " + v.why
		}
	}
	if holds.hidden, err = hiddenChanges(repo.Root); err != nil {
		return holds, fmt.Errorf("the marked files of %s not read: %w", repo.Root, err)
	}
	trees, err := listWorktrees(repo)
	if err != nil {
		return holds, fmt.Errorf("the worktrees of %s not read: %w", repo.Root, err)
	}
	if holds.nested, err = nestedWorktrees(trees, repo.Root); err != nil {
		return holds, err
	}
	if holds.submodules, err = c.heldSubmodules(repo.Root); err != nil {
		return holds, fmt.Errorf("submodules of %s not read: %w", repo.Root, err)
	}
	if holds.ignored, err = c.ignoredData(repo.Root); err != nil {
		return holds, fmt.Errorf("ignored files of %s not read: %w", repo.Root, err)
	}
	return holds, nil
}

// detachedCommits counts the commits only HEAD and the tree's own refs reach:
// on a branch none, for the branch outlives the tree. A commit it cannot read
// is an error, not none.
func detachedCommits(repo *gitx.Repo) (int, error) {
	tips, err := perWorktreeTips(repo)
	if err != nil {
		return 0, err
	}
	head, err := headTip(repo)
	if err != nil {
		return 0, err
	}
	if head != "" {
		tips = append(tips, head)
	}
	return commitsOnlyFrom(repo, tips)
}

// headTip is what HEAD stands for: on a branch that is gone, a deleted one or
// an unborn one, its last commit by the reflog, the only trace of it left, or
// nothing when it never had one.
func headTip(repo *gitx.Repo) (string, error) {
	out, err := repo.Git("symbolic-ref", "-q", "HEAD")
	if err != nil {
		if gitx.ExitCode(err) == 1 {
			return "HEAD", nil
		}
		return "", err
	}
	exists, err := repo.RefExists(strings.TrimSpace(out))
	if err != nil {
		return "", err
	}
	if exists {
		return "HEAD", nil
	}
	data, err := os.ReadFile(filepath.Join(repo.GitDir, "logs", "HEAD"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the reflog: %w", err)
	}
	// Deleting the branch logs a line ending at zeros: the commit is before it.
	lines := strings.Split(string(data), "\n")
	for _, line := range slices.Backward(lines) {
		if fields := strings.Fields(line); len(fields) >= 2 && strings.Trim(fields[1], "0") != "" {
			return fields[1], nil
		}
	}
	return "", nil
}

func newWorktreeCheckResult(root string, holds worktreeHolds) worktreeCheckResult {
	ignored := holds.ignored
	result := worktreeCheckResult{
		Path: root, Operation: holds.operation, DetachedCommits: holds.detachedCommits,
		Changes: orEmpty(holds.changes), HiddenChanges: orEmpty(holds.hidden), NestedWorktrees: orEmpty(holds.nested),
		Submodules: orEmpty(holds.submodules), Roots: []worktreeCheckRoot{},
		MoreRoots: ignored.more, Files: ignored.count,
		Clear: holds.operation == "" && holds.contentMerged && holds.refCommits == 0 && len(holds.hidden) == 0 &&
			len(holds.nested) == 0 && len(holds.submodules) == 0 && ignored.count == 0,
	}
	for _, r := range ignored.roots {
		partial := r.cut || r.omitted
		result.Roots = append(result.Roots, worktreeCheckRoot{Name: r.name, Directory: r.directory, Files: r.count, Bytes: r.size, Partial: partial})
		result.Bytes += r.size
		result.Limited = result.Limited || partial
	}
	if ignored.count > 0 && !result.Limited {
		newest := ignored.newest
		result.Newest = &newest
	}
	return result
}

// orEmpty makes an empty list [] in JSON, not null.
func orEmpty(list []string) []string {
	return append([]string{}, list...)
}

func (a *App) printWorktreeCheck(result worktreeCheckResult, holds worktreeHolds, asJSON bool) error {
	if asJSON {
		data, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("encoding the answer: %w", err)
		}
		fmt.Fprintln(a.Stdout, string(data))
		return nil
	}
	if result.Clear {
		a.printf("clear     %s: nothing its removal would lose", result.Path)
		return nil
	}
	var parts []string
	if result.Operation != "" {
		parts = append(parts, operationInProgress(result.Operation))
	}
	if holds.contentReason != "" {
		parts = append(parts, holds.contentReason)
	}
	if holds.refCommits > 0 {
		parts = append(parts, plural(holds.refCommits, "commit")+" only its refs/worktree reach")
	}
	if len(result.Changes) > 0 {
		changes := plural(len(result.Changes), "uncommitted change")
		if holds.contentMerged {
			changes += ", all in " + holds.trunk
		}
		parts = append(parts, changes)
	}
	if len(result.HiddenChanges) > 0 {
		parts = append(parts, "files git status does not look at: "+strings.Join(result.HiddenChanges, ", "))
	}
	if len(result.NestedWorktrees) > 0 {
		parts = append(parts, "the worktree "+strings.Join(result.NestedWorktrees, ", "))
	}
	if len(result.Submodules) > 0 {
		parts = append(parts, "submodule "+strings.Join(result.Submodules, ", "))
	}
	if holds.ignored.count > 0 {
		parts = append(parts, holds.ignored.describe())
	}
	a.printf("holds     %s: %s", result.Path, strings.Join(parts, ", "))
	return nil
}
