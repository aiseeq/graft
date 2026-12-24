package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

const worktreeArchiveTagMarker = "Archived-by: graft worktree archive"

// archiveDraftRefs holds the snapshots of uncommitted changes; graft pushes
// none of them.
const archiveDraftRefs = "refs/graft/archive/"

// gitlinkMode is the mode of a repository inside a tree.
const gitlinkMode = "160000"

// WorktreeArchiveOptions describes a branch archived before its local worktree
// and branch are removed.
type WorktreeArchiveOptions struct {
	Branch, Name, Reason, Trunk string
	List                        bool
	Match                       string
}

// WorktreeArchive tags and pushes the branch before removing it here and on
// the remotes, with its worktree.
func (a *App) WorktreeArchive(ctx context.Context, o WorktreeArchiveOptions) error {
	repo, _, err := a.open()
	if err != nil {
		return err
	}
	trees, err := listWorktrees(repo)
	if err != nil {
		return err
	}
	if len(trees) == 0 {
		return fmt.Errorf("git lists no worktrees")
	}
	repo, err = gitx.Open(trees[0].path)
	if err != nil {
		return fmt.Errorf("open main worktree %s: %w", trees[0].path, err)
	}
	cfg, err := mainWorktreeConfig(repo)
	if err != nil {
		return err
	}
	if err := a.requireGraft(cfg); err != nil {
		return err
	}
	if o.List {
		return a.listWorktreeArchives(repo, o.Match)
	}
	plan, err := prepareWorktreeArchive(ctx, a, repo, cfg, o)
	if err != nil {
		return err
	}
	if plan.dirty {
		if err := plan.saveDraft(); err != nil {
			return err
		}
	}
	if !plan.continuing {
		plan.tagOID, err = createWorktreeArchiveTag(repo, plan.tag, plan.reason, plan.tip)
		if err != nil {
			return err
		}
	}
	if err := pushWorktreeArchiveTag(a, repo, plan.remotes, plan, o); err != nil {
		return err
	}
	c, err := plan.cleaner()
	if err != nil {
		return fmt.Errorf("tag %q is saved; %s: %w", plan.tag, plan.remains(), err)
	}
	if err := removeArchivedWorktree(ctx, a, repo, plan); err != nil {
		return err
	}
	a.printf("archived %s with reason: %s", plan.tag, plan.reason)
	if plan.draft != "" {
		a.printf("uncommitted changes are kept here as %s, on no remote: git show --first-parent %s", plan.draft, plan.draft)
	}
	if len(plan.remotes) == 0 {
		a.printf("tag is local only; no remotes configured")
	}
	return plan.removeRemoteBranches(a, c, o)
}

type worktreeArchivePlan struct {
	tag, branch, tagOID string
	// tip is the commit the tag keeps: the local branch, or without one the
	// branch of the remotes.
	tip string
	// path is the worktree of the branch, "" without one.
	path       string
	local      bool
	trunk      string
	reason     string
	continuing bool
	// remotes are those the tag goes to.
	remotes     []string
	remoteNeeds []string
	// dirty tells that the worktree holds uncommitted changes; draft is the
	// local ref of their snapshot.
	dirty    bool
	draft    string
	draftRef string
	snapshot archiveSnapshot
	// cleaner fetches the remotes the first time it is asked for.
	cleaner func() (*cleaner, error)
}

// archiveSnapshot is the content of a worktree: its files, index and HEAD.
type archiveSnapshot struct {
	tree, index, head string
}

func readArchiveSnapshot(tree *gitx.Repo) (archiveSnapshot, error) {
	var snap archiveSnapshot
	var err error
	if snap.tree, err = tree.WorkTreeTreeAll(); err != nil {
		return snap, fmt.Errorf("the files of %s not read: %w", tree.Root, err)
	}
	index, err := tree.Git("write-tree")
	if err != nil {
		return snap, fmt.Errorf("the index of %s not read: %w", tree.Root, err)
	}
	snap.index = strings.TrimSpace(index)
	snap.head, err = revParse(tree, "HEAD")
	return snap, err
}

func prepareWorktreeArchive(ctx context.Context, a *App, repo *gitx.Repo, cfg *config.Config, o WorktreeArchiveOptions) (*worktreeArchivePlan, error) {
	// The reason is stored trimmed and verbatim (createWorktreeArchiveTag), so
	// the continuation check compares it with what the tag holds.
	o.Reason = cmp.Or(strings.TrimSpace(o.Reason), config.NoReason)
	if o.Branch == "" {
		return nil, fmt.Errorf("worktree archive requires <branch>")
	}
	slug := o.Name
	if slug == "" {
		slug = o.Branch
	}
	plan := &worktreeArchivePlan{tag: "archive/" + slug, draftRef: archiveDraftRefs + slug + "-draft", branch: o.Branch, reason: o.Reason}
	if _, err := repo.Git("check-ref-format", "refs/tags/"+plan.tag); err != nil {
		return nil, fmt.Errorf("invalid archive tag %q: %w", plan.tag, err)
	}
	var err error
	if plan.local, err = repo.RefExists("refs/heads/" + o.Branch); err != nil {
		return nil, err
	}
	if plan.remotes, err = pushRemotes(repo, cfg); err != nil {
		return nil, err
	}
	if plan.trunk, err = trunkRef(repo, cfg, o.Trunk, plan.remotes); err != nil {
		return nil, err
	}
	if isLocalTrunkBranch(plan.trunk, plan.remotes, o.Branch) {
		return nil, fmt.Errorf("refusing to archive trunk branch %q; choose another --trunk or switch the main worktree", o.Branch)
	}
	if plan.local {
		if plan.tip, err = revParse(repo, "refs/heads/"+o.Branch); err != nil {
			return nil, err
		}
		if err := plan.checkWorktree(ctx, a, repo); err != nil {
			return nil, err
		}
	}
	if !plan.local {
		if plan.tip, err = remoteOnlyTip(repo, plan.remotes, o.Branch); err != nil {
			return nil, err
		}
	}
	if err := prepareArchiveRemoteTags(repo, plan, plan.remotes); err != nil {
		return nil, err
	}
	plan.cleaner = sync.OnceValues(func() (*cleaner, error) {
		return branchDeletionCleaner(ctx, a, repo, cfg, plan.trunk, o.Trunk != "")
	})
	if err := plan.checkAuthors(); err != nil {
		return nil, err
	}
	return plan, nil
}

// checkWorktree finds the worktree of the branch and refuses one that may not
// go.
func (p *worktreeArchivePlan) checkWorktree(ctx context.Context, a *App, repo *gitx.Repo) error {
	trees, err := listWorktrees(repo)
	if err != nil {
		return err
	}
	target := archiveWorktree(trees, p.branch)
	if target == nil {
		return nil
	}
	if filepath.Clean(target.path) == filepath.Clean(trees[0].path) {
		return fmt.Errorf("branch %q is checked out in the main worktree %s; switch the main worktree to another branch before archiving", p.branch, trees[0].path)
	}
	if target.locked {
		return fmt.Errorf("refusing to archive worktree %s: it is locked: %s; branch and worktree remain", target.path, target.lockReason)
	}
	p.path = target.path
	p.dirty, err = p.checkWorktreeData(ctx, a)
	return err
}

// checkWorktreeData refuses a worktree in use or with data neither a tag nor a
// snapshot keeps, and reports whether it holds uncommitted changes.
func (p *worktreeArchivePlan) checkWorktreeData(ctx context.Context, a *App) (bool, error) {
	if err := refuseBusyWorktree(p.path); err != nil {
		return false, err
	}
	tree, err := gitx.Open(p.path)
	if err != nil {
		return false, fmt.Errorf("open worktree %s: %w", p.path, err)
	}
	changes, err := checkWorktreeArchiveData(ctx, a, tree, p.trunk)
	return len(changes) > 0, err
}

// refuseBusyWorktree refuses a worktree a process other than this one works in.
func refuseBusyWorktree(path string) error {
	paths, err := processPaths()
	if err != nil {
		return err
	}
	own := fmt.Sprintf(", pid %d", os.Getpid())
	procs := slices.DeleteFunc(busyIn(paths, path), func(who string) bool {
		return strings.HasSuffix(strings.TrimSuffix(who, openFileMark), own)
	})
	if len(procs) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to archive worktree %s: in use by %s; branch and worktree remain", path, listSome(procs, 5))
}

// remoteOnlyTip is the commit a branch that is not here has on the remotes,
// brought here.
func remoteOnlyTip(repo *gitx.Repo, remotes []string, branch string) (string, error) {
	ref := "refs/heads/" + branch
	var tip, from string
	for _, remote := range remotes {
		if other, err := pushesElsewhere(repo, remote); err != nil {
			return "", err
		} else if other {
			return "", fmt.Errorf("branch %q is not here, and %s pushes to another URL than it reads", branch, remote)
		}
		out, err := repo.Git("ls-remote", remote, ref)
		if err != nil {
			return "", err
		}
		sha, _, _ := parseLiveRemoteRefs(out, ref, "")
		switch {
		case sha == "":
			continue
		case tip == "":
			tip, from = sha, remote
		case sha != tip:
			return "", fmt.Errorf("branch %q is not here, and it is at %s on %s but at %s on %s", branch, tip[:12], from, sha[:12], remote)
		}
	}
	if tip == "" {
		return "", fmt.Errorf("branch %q is neither here nor on a push remote", branch)
	}
	if _, err := repo.Git("fetch", "--quiet", "--no-tags", "--no-write-fetch-head", from, ref); err != nil {
		return "", err
	}
	if ok, err := repo.RevExists(tip + "^{commit}"); err != nil || !ok {
		return "", errors.Join(fmt.Errorf("branch %q moved on %s while read", branch, from), err)
	}
	return tip, nil
}

// checkAuthors refuses a branch with a commit of someone else. A branch that
// was never here is the user's own only by the commits' authors.
func (p *worktreeArchivePlan) checkAuthors() error {
	settings, err := loadCleanSettings()
	if err != nil {
		return err
	}
	if len(settings.Authors) == 0 {
		if p.local {
			return nil
		}
		return fmt.Errorf("refusing to archive %q: it is only on a remote, and worktree_clean.authors of the user config names no authors whose branches may go", p.branch)
	}
	c, err := p.cleaner()
	if err != nil {
		return err
	}
	commits, err := c.outsideCommits(p.trunk, p.tip)
	if err != nil {
		return err
	}
	if foreign, ok := foreignCommit(commits, settings.Authors); ok {
		return fmt.Errorf("refusing to archive %q: commit %s is not by an author of worktree_clean.authors", p.branch, foreign.sha[:12])
	}
	return nil
}

// saveDraft keeps the uncommitted changes in a local ref: a commit of the
// files whose parents are HEAD and a commit of the index.
func (p *worktreeArchivePlan) saveDraft() error {
	tree, err := gitx.Open(p.path)
	if err != nil {
		return fmt.Errorf("open worktree %s: %w", p.path, err)
	}
	snap, err := readArchiveSnapshot(tree)
	if err != nil {
		return fmt.Errorf("refusing to archive worktree %s: its uncommitted changes are not saved; branch and worktree remain: %w", p.path, err)
	}
	if snap.head != p.tip {
		return fmt.Errorf("refusing to archive worktree %s: branch %q moved while checked; branch and worktree remain", p.path, p.branch)
	}
	// A repository inside is one link in a tree: its content would go.
	for _, t := range []string{snap.tree, snap.index} {
		out, err := tree.Git("diff-tree", "-r", "-z", "--no-renames", "--ignore-submodules=none", snap.head, t)
		if err != nil {
			return err
		}
		if strings.Contains(out, " "+gitlinkMode+" ") || strings.Contains(out, ":"+gitlinkMode+" ") {
			return fmt.Errorf("refusing to archive worktree %s: a repository or submodule inside it changed, a snapshot does not keep it; branch and worktree remain", p.path)
		}
	}
	if err := checkSnapshotBytes(tree, snap); err != nil {
		return fmt.Errorf("refusing to archive worktree %s: %w; branch and worktree remain", p.path, err)
	}
	p.snapshot = snap
	exists, err := tree.RefExists(p.draftRef)
	if err != nil {
		return err
	}
	if exists {
		var was archiveSnapshot
		if was.tree, err = revParse(tree, p.draftRef+"^{tree}"); err != nil {
			return err
		}
		if was.head, err = revParse(tree, p.draftRef+"^1"); err != nil {
			return err
		}
		if was.index, err = revParse(tree, p.draftRef+"^2^{tree}"); err != nil {
			return err
		}
		if was != snap {
			return fmt.Errorf("refusing to archive worktree %s: %s already holds other uncommitted changes; choose a different --name; branch and worktree remain", p.path, p.draftRef)
		}
		p.draft = p.draftRef
		return nil
	}
	index, err := archiveCommit(tree, snap.index, "worktree archive: index", snap.head)
	if err != nil {
		return err
	}
	draft, err := archiveCommit(tree, snap.tree, p.reason, snap.head, index)
	if err != nil {
		return err
	}
	// The empty old value: a ref made meanwhile is not overwritten.
	if _, err := tree.Git("update-ref", p.draftRef, draft, ""); err != nil {
		return fmt.Errorf("save the uncommitted changes of %s in %s: %w", p.path, p.draftRef, err)
	}
	p.draft = p.draftRef
	return nil
}

// checkSnapshotBytes refuses a snapshot whose changed files are not byte for
// byte those of the worktree: a clean filter or an end-of-line conversion
// stores other bytes, and the file itself goes with the worktree.
func checkSnapshotBytes(tree *gitx.Repo, snap archiveSnapshot) error {
	out, err := tree.Git("diff-tree", "-r", "-z", "--no-renames", "--diff-filter=d", snap.head, snap.tree)
	if err != nil {
		return err
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	var blobs, paths []string
	for i := 0; i+1 < len(fields); i += 2 {
		// :<old mode> <mode> <old blob> <blob> <status>
		meta := strings.Fields(fields[i])
		if len(meta) != 5 {
			return fmt.Errorf("unexpected diff-tree record %q", fields[i])
		}
		if strings.HasPrefix(meta[1], "100") {
			blobs, paths = append(blobs, meta[3]), append(paths, fields[i+1])
		}
	}
	for len(paths) > 0 {
		n := min(len(paths), 200)
		// Paths of diff-tree are from the root, where this git runs.
		out, err := tree.Git(append([]string{"hash-object", "--no-filters", "--"}, paths[:n]...)...)
		if err != nil {
			return err
		}
		hashes := strings.Fields(out)
		if len(hashes) != n {
			return fmt.Errorf("git hash-object gave %d hashes of %d files", len(hashes), n)
		}
		for i, hash := range hashes {
			if hash != blobs[i] {
				return fmt.Errorf("git stores %s with other bytes than the file has (a filter or an end-of-line conversion), a snapshot does not keep it", paths[i])
			}
		}
		blobs, paths = blobs[n:], paths[n:]
	}
	return nil
}

func archiveCommit(repo *gitx.Repo, tree, message string, parents ...string) (string, error) {
	args := []string{"commit-tree", tree}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	out, err := repo.GitEnv(snapshotIdentity, append(args, "-m", message)...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func archiveWorktree(trees []worktree, branch string) *worktree {
	for i := range trees {
		if trees[i].branch == branch {
			return &trees[i]
		}
	}
	return nil
}

func isLocalTrunkBranch(trunk string, remotes []string, branch string) bool {
	trunk = strings.TrimPrefix(trunk, "refs/heads/")
	if trunk == branch {
		return true
	}
	trunk = strings.TrimPrefix(trunk, "refs/remotes/")
	for _, remote := range remotes {
		if candidate, ok := strings.CutPrefix(trunk, remote+"/"); ok && candidate == branch {
			return true
		}
	}
	return false
}

// checkWorktreeArchiveData refuses a worktree with data a snapshot does not
// keep and returns its uncommitted changes.
func checkWorktreeArchiveData(ctx context.Context, a *App, repo *gitx.Repo, trunk string) ([]string, error) {
	mainCfg, err := mainWorktreeConfig(repo)
	if err != nil {
		return nil, err
	}
	c := &cleaner{ctx: ctx, app: a, repo: repo, cfg: mainCfg, opts: WorktreeCleanOptions{}, counts: map[string]int{}}
	if c.remotes, err = repo.Remotes(); err != nil {
		return nil, err
	}
	c.trunk = trunk
	if c.cfg, err = c.readTrunkConfig(); err != nil {
		return nil, err
	}
	for _, file := range c.cfg.VersionFiles() {
		c.exclude = append(c.exclude, ":(exclude)"+file)
	}
	holds, err := c.worktreeHolds(repo)
	if err != nil {
		return nil, err
	}
	if archiveHoldsBeyondSnapshot(holds) {
		return nil, archiveHoldsError(repo.Root, holds)
	}
	return holds.changes, nil
}

func archiveHoldsBeyondSnapshot(holds worktreeHolds) bool {
	return holds.operation != "" || holds.refCommits != 0 ||
		len(holds.hidden) != 0 || len(holds.nested) != 0 || len(holds.submodules) != 0 || holds.ignored.count != 0
}

func archiveHoldsError(root string, holds worktreeHolds) error {
	var parts []string
	if holds.operation != "" {
		parts = append(parts, operationInProgress(holds.operation))
	}
	if len(holds.hidden) > 0 {
		parts = append(parts, "files git status does not look at: "+strings.Join(holds.hidden, ", "))
	}
	if holds.refCommits > 0 {
		parts = append(parts, plural(holds.refCommits, "worktree-only commit"))
	}
	if len(holds.nested) > 0 {
		parts = append(parts, "nested worktrees: "+strings.Join(holds.nested, ", "))
	}
	if len(holds.submodules) > 0 {
		parts = append(parts, "submodule data: "+strings.Join(holds.submodules, ", "))
	}
	if holds.ignored.count > 0 {
		parts = append(parts, holds.ignored.describe())
	}
	return fmt.Errorf("refusing to archive worktree %s: %s; branch and worktree remain", root, strings.Join(parts, "; "))
}

func prepareArchiveRemoteTags(repo *gitx.Repo, plan *worktreeArchivePlan, remotes []string) error {
	localTag := "refs/tags/" + plan.tag
	exists, err := repo.RefExists(localTag)
	if err != nil {
		return err
	}
	if exists {
		kind, err := repo.Git("cat-file", "-t", localTag)
		if err != nil {
			return err
		}
		if strings.TrimSpace(kind) != "tag" {
			return fmt.Errorf("archive tag %q already exists locally and is not annotated", plan.tag)
		}
		plan.tagOID, err = revParse(repo, localTag)
		if err != nil {
			return err
		}
		peeled, err := revParse(repo, localTag+"^{}")
		if err != nil {
			return err
		}
		if peeled != plan.tip && !plan.local {
			// What an interrupted archive left on the remote is older than the tag.
			older, err := repo.IsAncestor(plan.tip, peeled)
			if err != nil {
				return err
			}
			if older {
				plan.tip = peeled
			}
		}
		if peeled != plan.tip {
			return fmt.Errorf("archive tag %q already exists locally but does not point to the current tip of %q; choose a different --name or delete the tag manually", plan.tag, plan.branch)
		}
		tagData, err := repo.Git("cat-file", "tag", localTag)
		if err != nil {
			return err
		}
		_, message, ok := strings.Cut(tagData, "\n\n")
		if !ok {
			return archiveTagContinuationError(plan.tag)
		}
		message = strings.TrimSuffix(message, "\n")
		reason, marked := strings.CutSuffix(message, "\n\n"+worktreeArchiveTagMarker)
		if !marked || reason != plan.reason {
			return archiveTagContinuationError(plan.tag)
		}
		plan.continuing = true
	}
	has, needs, err := archiveRemoteTags(repo, remotes, plan.tag, plan.tagOID)
	if err != nil {
		return err
	}
	if !plan.continuing && len(has) > 0 {
		return fmt.Errorf("archive tag %q already exists on remote(s): %s", plan.tag, strings.Join(has, ", "))
	}
	plan.remoteNeeds = needs
	return nil
}

func archiveTagContinuationError(tag string) error {
	return fmt.Errorf("archive tag %q already exists and was not created by this archive or has a different --reason; choose a different --name or delete the tag manually", tag)
}

func archiveRemoteTags(repo *gitx.Repo, remotes []string, tag, expectedOID string) ([]string, []string, error) {
	var has, needs []string
	for _, remote := range remotes {
		urls, err := repo.Git("remote", "get-url", "--push", "--all", remote)
		if err != nil {
			return nil, nil, fmt.Errorf("read push URLs for %s: %w", remote, err)
		}
		var remoteHas, remoteNeeds bool
		for url := range strings.SplitSeq(strings.TrimSpace(urls), "\n") {
			if url == "" {
				continue
			}
			out, err := repo.Git("ls-remote", "--refs", url, "refs/tags/"+tag)
			if err != nil {
				return nil, nil, fmt.Errorf("check archive tag %q on %s: %w", tag, remote, err)
			}
			if strings.TrimSpace(out) == "" {
				remoteNeeds = true
				continue
			}
			fields := strings.Fields(out)
			if len(fields) < 2 || fields[1] != "refs/tags/"+tag {
				return nil, nil, fmt.Errorf("unexpected ls-remote result for %s archive tag %q: %q", remote, tag, out)
			}
			if expectedOID != "" && fields[0] != expectedOID {
				return nil, nil, fmt.Errorf("remote %s already has archive tag %q at a different object", remote, tag)
			}
			remoteHas = true
		}
		if !remoteHas && !remoteNeeds {
			return nil, nil, fmt.Errorf("remote %s has no push URL", remote)
		}
		if remoteHas {
			has = append(has, remote)
		}
		if remoteNeeds {
			needs = append(needs, remote)
		}
	}
	return has, needs, nil
}

func revParse(repo *gitx.Repo, ref string) (string, error) {
	out, err := repo.Git("rev-parse", "--verify", ref)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func pushWorktreeArchiveTag(a *App, repo *gitx.Repo, remotes []string, plan *worktreeArchivePlan, o WorktreeArchiveOptions) error {
	if len(plan.remoteNeeds) == 0 {
		return nil
	}
	err := a.push(repo, plan.remoteNeeds, []string{"refs/tags/" + plan.tag}, false, true)
	if err == nil {
		return nil
	}
	has, needs, inspectErr := archiveRemoteTags(repo, remotes, plan.tag, plan.tagOID)
	if inspectErr != nil {
		return fmt.Errorf("push archive tag %q failed and remote state is unknown; local tag, branch and worktree are kept: %w", plan.tag, errors.Join(err, inspectErr))
	}
	if len(needs) == 0 {
		return nil
	}
	if len(has) > 0 {
		retry := archiveRetryCommand(o, plan.reason)
		var pushErr *PushError
		if errors.As(err, &pushErr) {
			pushErr.LocalState = fmt.Sprintf("local archive tag kept; tag is on %s and missing on %s; continue with: %s", strings.Join(has, ", "), strings.Join(needs, ", "), retry)
		}
		return fmt.Errorf("archive tag %q partially pushed: present on %s; missing on %s. %s; continue with: %s: %w", plan.tag, strings.Join(has, ", "), strings.Join(needs, ", "), plan.remains(), retry, err)
	}
	_, dropErr := repo.Git("tag", "-d", plan.tag)
	if dropErr != nil {
		return fmt.Errorf("push archive tag %q failed on all remotes; local tag removal failed, %s: %w", plan.tag, plan.remains(), errors.Join(err, fmt.Errorf("remove local archive tag: %w", dropErr)))
	}
	var pushErr *PushError
	if errors.As(err, &pushErr) {
		pushErr.LocalState = fmt.Sprintf("no remote accepted the tag; local tag removed; %s", plan.remains())
	}
	return fmt.Errorf("push archive tag %q failed on all remotes; local tag removed; %s: %w", plan.tag, plan.remains(), err)
}

func archiveRetryCommand(o WorktreeArchiveOptions, reason string) string {
	args := []string{"graft worktree archive", "--reason", shellQuote(reason)}
	if o.Name != "" {
		args = append(args, "--name", shellQuote(o.Name))
	}
	if o.Trunk != "" {
		args = append(args, "--trunk", shellQuote(o.Trunk))
	}
	args = append(args, shellQuote(o.Branch))
	return strings.Join(args, " ")
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// remains says what of the branch is still there.
func (p *worktreeArchivePlan) remains() string {
	switch {
	case p.path == "":
		return fmt.Sprintf("branch %q remains", p.branch)
	case p.draft != "":
		return fmt.Sprintf("branch %q and worktree %s remain, its uncommitted changes also in %s", p.branch, p.path, p.draft)
	default:
		return fmt.Sprintf("branch %q and worktree %s remain", p.branch, p.path)
	}
}

func removeArchivedWorktree(ctx context.Context, a *App, repo *gitx.Repo, plan *worktreeArchivePlan) error {
	if !plan.local {
		return nil
	}
	if plan.path != "" {
		if err := plan.lookAgain(ctx, a); err != nil {
			return fmt.Errorf("tag %q is saved, but the worktree is not removed: %w", plan.tag, err)
		}
		args := []string{"worktree", "remove"}
		if plan.draft != "" {
			args = append(args, "--force")
		}
		if _, err := repo.Git(append(args, plan.path)...); err != nil {
			return fmt.Errorf("tag %q is saved, but removing worktree %s failed; %s: %w", plan.tag, plan.path, plan.remains(), err)
		}
	}
	return plan.deleteLocalBranch(repo)
}

// deleteLocalBranch deletes the branch at the tip the tag keeps and no other:
// a commit made meanwhile stays.
func (p *worktreeArchivePlan) deleteLocalBranch(repo *gitx.Repo) error {
	ref := "refs/heads/" + p.branch
	failed := func(err error) error {
		return fmt.Errorf("tag %q is saved, but deleting branch %q failed: %w", p.tag, p.branch, err)
	}
	if tip, err := revParse(repo, ref); err != nil || tip != p.tip {
		return errors.Join(fmt.Errorf("tag %q is saved, but branch %q moved meanwhile and remains", p.tag, p.branch), err)
	}
	trees, err := listWorktrees(repo)
	if err != nil {
		return failed(err)
	}
	for _, tree := range trees {
		if tree.branch == p.branch {
			return failed(fmt.Errorf("it is checked out in %s", tree.path))
		}
	}
	// branch -D would delete whatever the branch points at by then.
	if _, err := repo.Git("update-ref", "-d", ref, p.tip); err != nil {
		return failed(err)
	}
	section := "branch." + p.branch
	if has, err := repo.Git("config", "--local", "--get-regexp", "^"+regexp.QuoteMeta(section)+"\\."); err == nil && has != "" {
		if _, err := repo.Git("config", "--local", "--remove-section", section); err != nil {
			return fmt.Errorf("branch %q is deleted, but its settings are not: %w", p.branch, err)
		}
	}
	return nil
}

// lookAgain refuses a worktree that is not what was saved.
func (p *worktreeArchivePlan) lookAgain(ctx context.Context, a *App) error {
	dirty, err := p.checkWorktreeData(ctx, a)
	if err != nil {
		return err
	}
	tree, err := gitx.Open(p.path)
	if err != nil {
		return fmt.Errorf("open worktree %s: %w", p.path, err)
	}
	same := dirty == p.dirty
	if same && dirty {
		again, err := readArchiveSnapshot(tree)
		if err != nil {
			return err
		}
		same = again == p.snapshot
	}
	head, err := revParse(tree, "HEAD")
	if err != nil {
		return err
	}
	if !same || head != p.tip {
		return fmt.Errorf("worktree %s changed meanwhile; %s", p.path, p.remains())
	}
	return nil
}

// removeRemoteBranches deletes the branch from the remotes where the tag or
// the trunk keeps its work, and says where it stays.
func (p *worktreeArchivePlan) removeRemoteBranches(a *App, c *cleaner, o WorktreeArchiveOptions) error {
	found := false
	var errs []error
	disabled := c.remoteDeletionDisabled()
	for _, remote := range c.remotes {
		sha, trunkSHA, why, err := c.liveRemoteBranch(remote, p.branch, c.trunkBranch())
		if err == nil && sha == "" {
			continue
		}
		found = true
		if err == nil && why == "" {
			if disabled {
				why = "the trunk of the remote is not known"
			} else {
				why, err = p.keptOnRemote(c, remote, sha, trunkSHA)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("remote branch %s on %s is not removed: %w", p.branch, remote, err))
			continue
		}
		if why != "" {
			a.printf("remote branch %s remains on %s: %s", p.branch, remote, why)
			continue
		}
		deleted, err := c.deleteRemoteBranch(remote, p.branch, sha, false)
		if err != nil {
			errs = append(errs, fmt.Errorf("remote branch %s on %s is not removed: %w", p.branch, remote, err))
		} else if deleted {
			a.printf("remote branch %s removed from %s", p.branch, remote)
		}
	}
	if !found {
		a.printf("no remote branch %s to remove", p.branch)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w; continue with: %s", errors.Join(errs...), archiveRetryCommand(o, p.reason))
	}
	return nil
}

// keptOnRemote says why the branch at sha stays on the remote, "" when it may
// go.
func (p *worktreeArchivePlan) keptOnRemote(c *cleaner, remote, sha, trunkSHA string) (string, error) {
	if merged, err := c.remoteBranchIsAncestor(sha, trunkSHA); err != nil || merged {
		return "", err
	}
	if tagged, err := c.remoteBranchIsAncestor(sha, p.tip); err != nil {
		return "", err
	} else if !tagged {
		return "it has commits the tag does not keep", nil
	}
	if protectedBranch(p.branch) {
		return "a release or hotfix branch goes only once it is in the trunk", nil
	}
	if _, needs, err := archiveRemoteTags(c.repo, []string{remote}, p.tag, p.tagOID); err != nil {
		return "", err
	} else if len(needs) > 0 {
		return "the tag is not there", nil
	}
	settings, err := c.cleanSettings()
	if err != nil {
		return "", err
	}
	if len(settings.Authors) == 0 {
		return "worktree_clean.authors of the user config names no authors whose branches may go", nil
	}
	commits, err := c.outsideCommits(trunkSHA, sha)
	if err != nil {
		return "", err
	}
	if foreign, ok := foreignCommit(commits, settings.Authors); ok {
		return "commit " + foreign.sha[:12] + " is not by an author of worktree_clean.authors", nil
	}
	prs := c.openPRsOf(remote)
	if prs.err != nil {
		return fmt.Sprintf("its open pull requests are not known: %v", prs.err), nil
	}
	if prs.branches[p.branch] {
		return "an open pull request comes from it or goes to it", nil
	}
	return "", nil
}

func createWorktreeArchiveTag(repo *gitx.Repo, tag, reason, commit string) (string, error) {
	exists, err := repo.RefExists("refs/tags/" + tag)
	if err != nil {
		return "", err
	}
	if exists {
		return "", fmt.Errorf("archive tag %q already exists", tag)
	}
	if _, err := repo.Git("tag", "-a", "--cleanup=verbatim", tag, "-m", reason, "-m", worktreeArchiveTagMarker, commit); err != nil {
		return "", fmt.Errorf("create archive tag %q: %w", tag, err)
	}
	return revParse(repo, "refs/tags/"+tag)
}

func (a *App) listWorktreeArchives(repo *gitx.Repo, match string) error {
	var re *regexp.Regexp
	var err error
	if match != "" {
		re, err = regexp.Compile(match)
		if err != nil {
			return fmt.Errorf("archive list expression: %w", err)
		}
	}
	out, err := repo.Git("for-each-ref", "--format=%(refname:short)", "refs/tags/archive/")
	if err != nil {
		return err
	}
	found, unread := false, false
	for tag := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		if tag == "" {
			continue
		}
		ref := "refs/tags/" + tag
		kind, err := repo.Git("cat-file", "-t", ref)
		if err != nil {
			if re != nil && !re.MatchString(tag) {
				continue
			}
			a.printArchiveTagError(tag, err)
			unread = true
			continue
		}
		var reason, line string
		if strings.TrimSpace(kind) == "tag" {
			record, err := repo.Git("cat-file", "tag", ref)
			if err != nil {
				a.printArchiveTagError(tag, err)
				unread = true
				continue
			}
			_, reason, _ = strings.Cut(record, "\n\n")
			reason = strings.Join(strings.Fields(reason), " ")
			line = tag + ": " + reason
		} else if strings.TrimSpace(kind) == "commit" {
			commit, err := revParse(repo, ref)
			if err != nil {
				a.printArchiveTagError(tag, err)
				unread = true
				continue
			}
			reason = "no reason recorded"
			line = fmt.Sprintf("%s: %s (no reason recorded)", tag, commit)
		} else {
			objectType := strings.TrimSpace(kind)
			object, err := revParse(repo, ref)
			if err != nil {
				a.printArchiveTagError(tag, err)
				unread = true
				continue
			}
			reason = "no reason recorded"
			line = fmt.Sprintf("%s: %s %s (no reason recorded)", tag, objectType, object)
		}
		if re != nil && !re.MatchString(tag+"\n"+reason) {
			continue
		}
		fmt.Fprintln(a.Stdout, strings.TrimSpace(line))
		found = true
	}
	out, err = repo.Git("for-each-ref", "--format=%(refname)", archiveDraftRefs)
	if err != nil {
		return err
	}
	for ref := range strings.FieldsSeq(out) {
		reason, err := repo.Git("log", "-1", "--format=%B", ref)
		if err != nil {
			return err
		}
		reason = strings.Join(strings.Fields(reason), " ")
		if re != nil && !re.MatchString(ref+"\n"+reason) {
			continue
		}
		fmt.Fprintf(a.Stdout, "%s: %s (local draft, on no remote: git show --first-parent %s)\n", ref, reason, ref)
		found = true
	}
	if !found && !unread {
		a.printf("no archive tags")
	}
	if unread {
		return errors.New("one or more archive tags could not be read")
	}
	return nil
}

// printArchiveTagError is one line of the list, whatever git printed.
func (a *App) printArchiveTagError(tag string, err error) {
	fmt.Fprintf(a.Stdout, "%s: error: %s\n", tag, strings.Join(strings.Fields(err.Error()), " "))
}
