package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/hooks"
	"github.com/aiseeq/graft/v2/internal/message"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/aiseeq/graft/v2/internal/version"
)

const (
	sha1ObjectIDHexLength   = 40
	sha256ObjectIDHexLength = 64
)

func writeCheckedLeakMarker(repo *gitx.Repo, sha string, urls []string) (string, string, error) {
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", "", err
	}
	token := hex.EncodeToString(tokenBytes)
	path := filepath.Join(repo.CommonDir, "graft-leak-check-"+token)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", "", err
	}
	if _, err := fmt.Fprintln(f, sha); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", "", err
	}
	if _, err := f.WriteString(strings.Join(urls, "\n")); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", "", err
	}
	return token, path, nil
}

func writeCheckedLeakProof(repo *gitx.Repo, sha string, urls []string) (string, string, error) {
	if len(urls) == 0 {
		return "", "", nil
	}
	return writeCheckedLeakMarker(repo, sha, urls)
}

// CommitOptions are the arguments of graft commit.
type CommitOptions struct {
	Message      message.Source
	Level        version.Level
	AllowEmpty   bool
	NoDeps       bool
	NoDepsReason string
}

// Commit stages and checks a change, bumps its version, commits with the work
// item key, and pushes to every remote. It also finishes resolved merges.
// The whole run holds the repository lock.
func (a *App) Commit(ctx context.Context, opts CommitOptions) (retErr error) {
	commandStarted := time.Now()
	repo, cfg, err := a.open()
	if err != nil {
		return err
	}
	msg, err := message.Read(opts.Message)
	if err != nil {
		return err
	}
	uc, err := userconfig.CommitSettings()
	if err != nil {
		return err
	}
	conventional, source := uc.Conventional, "user config commit.conventional"
	if cfg.Commit.Conventional != nil {
		conventional, source = *cfg.Commit.Conventional, "project .graft.yaml commit.conventional"
	}
	if conventional {
		if err := message.CheckConventionalSource(msg, source); err != nil {
			return err
		}
	}
	if opts.Level != version.Patch && cfg.Version.Mode != config.ModeFile {
		return fmt.Errorf("--%s needs version.mode %s; with %s, versions come from graft release", opts.Level, config.ModeFile, cfg.Version.Mode)
	}
	stale, err := hooks.Outdated(repo, cfg.Hooks.Dir)
	if err != nil {
		return err
	}
	if len(stale) > 0 {
		a.warn("the hooks are out of date (%s); run graft init", strings.Join(stale, "; "))
	}
	a.warnUnversioned(repo, cfg)
	light := a.startLightStatsAt("commit", repo, commandStarted)
	defer func() { light.finish(retErr) }()
	err = a.withLock(ctx, commitLock(repo, cfg), cfg, "graft commit", func() error {
		light.mark("lock")
		plan, err := prepareCommit(repo, cfg, msg, opts.Level, opts.AllowEmpty)
		if err != nil {
			return err
		}
		if opts.NoDeps || strings.TrimSpace(opts.NoDepsReason) != "" {
			fmt.Fprintln(a.Stderr, "graft: --no-deps: graft commit no longer runs merge.deps")
		}
		if os.Getenv("GRAFT_MODULES_HOLD") != "" {
			a.warn("GRAFT_MODULES_HOLD is ignored by commit")
		}
		if err := a.commit(ctx, repo, cfg, plan); err != nil {
			return err
		}
		a.warnInstallFreshness(ctx, repo, cfg)
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// warnFirstCommitWithoutRemote explains which identity Git will use on an
// unborn repository that has no remote to select an includeIf identity.
func (a *App) warnFirstCommitWithoutRemote(repo *gitx.Repo, plan commitPlan) {
	if plan.head.sha != "" {
		return
	}
	remotes, err := repo.Remotes()
	if err != nil || len(remotes) != 0 {
		return
	}
	email, err := repo.Git("config", "--get", "user.email")
	identity := "user.email is not set"
	if err == nil {
		email = strings.TrimSpace(email)
		if email == "" {
			identity = "user.email is set but empty"
		} else {
			identity = "user.email is " + email
		}
	} else if gitx.ExitCode(err) != 1 {
		identity = fmt.Sprintf("user.email could not be read (%v)", err)
	}
	fmt.Fprintf(a.Stderr, "graft: no remote is configured; Git can choose the author email based on a remote URL. For this commit, %s. If that is wrong, add a remote and run graft amend --reset-author.\n", identity)
}

// commitPlan is everything a commit needs, worked out before the gate runs so
// a bad version file or an unknown remote fails fast.
type commitPlan struct {
	branch  string
	remotes []string
	message string
	bump    bumpPlan
	// head is HEAD when the commit starts: what the gate is about to check the
	// work on.
	head headState
	// release marks the commit graft release makes: it changes only the
	// version files and needs no work item under ticket.required.
	release    bool
	allowEmpty bool
}

func prepareCommit(repo *gitx.Repo, cfg *config.Config, msg string, level version.Level, allowEmpty bool) (commitPlan, error) {
	var plan commitPlan
	merge, err := mergeOrNormalContext(repo)
	if err != nil {
		return plan, err
	}
	branch, err := repo.Branch()
	if err != nil {
		return plan, err
	}
	remotes, err := pushRemotes(repo, cfg)
	if err != nil {
		return plan, err
	}
	clean, err := repo.IsClean()
	if err != nil {
		return plan, err
	}
	// --allow-empty only changes the clean-tree case. If there is work to
	// commit, prepare the ordinary version bump and gate plan.
	emptyOK := allowEmpty && clean
	if clean && !merge && !emptyOK {
		return plan, errNothingToCommit
	}
	bump := bumpPlan{cfg: cfg.Version}
	if !emptyOK {
		bump, err = planBump(repo, cfg, level, branch)
		if err != nil {
			return plan, err
		}
	}
	if cfg.Ticket != nil && !config.BranchMatches(cfg.Ticket.Skip, branch) {
		msg = message.WithKey(msg, message.BranchKey(branch, cfg.Ticket.Regexp))
	}
	if cfg.Ticket != nil {
		subject, _, _ := strings.Cut(msg, "\n")
		takesWork, err := isWorkRemovingRevert(repo, deliveredCommit{subject: subject, body: msg}, nil, unknownRevertTargetUsesSubject)
		if err != nil {
			return plan, err
		}
		if !takesWork {
			if token := smartCommitToken(msg); token != "" && cfg.Ticket.Regexp != nil && len(message.WordKeys(msg, cfg.Ticket.Regexp)) > 0 {
				return plan, fmt.Errorf("commit message contains Smart Commit token %s: change ticket transitions and comments in the ticket itself, not through a commit; rewrite the message without # (for example, %s)", token, strings.TrimPrefix(token, "#"))
			}
		}
	}
	return commitPlan{branch: branch, remotes: remotes, message: msg, bump: bump, allowEmpty: emptyOK}, nil
}

var smartCommitTokenPattern = regexp.MustCompile(`(^|[\s\p{Z}])(#\p{L}[\p{L}\p{N}_-]*)`)

// smartCommitToken finds a Jira Smart Commit command: # followed immediately
// by a letter at the start of a word. Numeric issue markers such as #123 do
// not match.
func smartCommitToken(msg string) string {
	match := smartCommitTokenPattern.FindStringSubmatch(msg)
	if len(match) < 3 {
		return ""
	}
	return match[2]
}

// requireTicket refuses, under ticket.required, a commit that names no work
// item: a revert and a commit that changes only files that ship nothing pass.
// The commit's files are the index against base, HEAD when it is "".
func requireTicket(repo *gitx.Repo, cfg *config.Config, msg, base string) error {
	return requireTicketWithVersion(repo, cfg, msg, base, false)
}

func requireTicketWithVersion(repo *gitx.Repo, cfg *config.Config, msg, base string, releaseVersion bool) error {
	if !cfg.Ticket.Required || hasTicketKey(cfg, msg) {
		return nil
	}
	subject, _, _ := strings.Cut(msg, "\n")
	takesWork, err := isWorkRemovingRevert(repo, deliveredCommit{subject: subject, body: msg}, nil, unknownRevertTargetUsesSubject)
	if err != nil {
		return err
	}
	if takesWork {
		return nil
	}
	changed, err := repo.StagedFiles(base)
	if err != nil {
		return err
	}
	versionFiles := make(map[string]bool)
	for _, target := range version.Targets(cfg.Version) {
		versionFiles[target.Path] = true
	}
	versionOnly := releaseVersion && len(changed) > 0
	contentFiles := make([]string, 0, len(changed))
	for _, path := range changed {
		if versionFiles[path] {
			if !releaseVersion {
				continue
			}
		} else {
			versionOnly = false
			contentFiles = append(contentFiles, path)
		}
	}
	if cfg.ShipsNothing(contentFiles) || versionOnly {
		return nil
	}
	message := fmt.Sprintf("the commit names no work item (ticket.required): put a key matching %s in the message or commit from a branch named for the item; only a revert and changes ignored by every approved_release target need none", cfg.Ticket.Pattern)
	if hint := strings.TrimSpace(cfg.Ticket.Hint); hint != "" {
		message += "\n" + hint
	}
	return errors.New(message)
}

// hasTicketKey tells whether some whole word of msg is a work item key; with
// release_notes.jira.project_keys, a KEY-123 key counts only for those projects.
func hasTicketKey(cfg *config.Config, msg string) bool {
	if cfg.Ticket == nil || cfg.Ticket.Regexp == nil {
		return false
	}
	return slices.ContainsFunc(message.WordKeys(msg, cfg.Ticket.Regexp), func(key string) bool {
		if cfg.ReleaseNotes == nil || cfg.ReleaseNotes.Jira == nil || len(cfg.ReleaseNotes.Jira.ProjectKeys) == 0 {
			return true
		}
		prefix, _, ok := strings.Cut(key, "-")
		return !ok || !uppercaseProjectPrefix(prefix) || slices.Contains(cfg.ReleaseNotes.Jira.ProjectKeys, prefix)
	})
}

func uppercaseProjectPrefix(prefix string) bool {
	if prefix == "" {
		return false
	}
	for _, r := range prefix {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

func (a *App) commit(ctx context.Context, repo *gitx.Repo, cfg *config.Config, plan commitPlan) error {
	head, err := currentHead(repo)
	if err != nil {
		return err
	}
	plan.head = head
	a.warnFirstCommitWithoutRemote(repo, plan)
	var snap lightTree
	var gated releaseGateResult
	if plan.release {
		gated, err = a.prepareReleaseGate(ctx, repo, cfg, plan)
		snap.tree = gated.tree
	} else {
		snap, err = a.stageLightCommit(ctx, repo, plan)
	}
	defer snap.close()
	if err != nil {
		return err
	}
	// A light commit has nothing to take back: up to the commit it writes
	// neither the live index nor the work tree after the snapshot. The
	// release bumped the work tree for its gate, and puts the version back.
	undo := func(cause error) error {
		if plan.release {
			return errors.Join(cause, a.restoreVersion(repo, gated.backup, plan.head))
		}
		return cause
	}
	// The Worker trailers come from what the commit stages: a light
	// commit's own index, not the live one.
	checkedRepo := snap.checked(repo)
	msg, err := a.withWorkers(checkedRepo, cfg, plan.message)
	if err != nil {
		return undo(err)
	}
	tree := checkedRepo.Tree
	if a.afterLightTree != nil {
		if err := a.afterLightTree(repo, tree); err != nil {
			return undo(err)
		}
	}
	plan.message = msg
	var checkedURLs []string
	checkCtx := context.WithValue(ctx, checkedLeakURLsContextKey{}, &checkedURLs)
	if err := a.checkCommitContents(checkCtx, checkedRepo, cfg, plan, undo); err != nil {
		return err
	}
	if err := checkHeadStayed(repo, plan.head, commitAgain); err != nil {
		return undo(err)
	}
	if a.beforeLightRef != nil {
		if err := a.beforeLightRef(repo); err != nil {
			return undo(err)
		}
	}
	created, err := createLightCommit(repo, tree, plan.head, msg, false, "", nil, false)
	if err != nil {
		return undo(err)
	}
	if len(plan.remotes) > 0 && !plan.release {
		token, marker, markerErr := writeCheckedLeakProof(repo, created, checkedURLs)
		if markerErr != nil {
			a.warn("pre-push will repeat the leak check because its one-use proof could not be written: %v", markerErr)
		} else if token != "" {
			a.checkedLeakToken = token
			defer func() {
				a.checkedLeakToken = ""
				_ = os.Remove(marker)
			}()
		}
	}
	a.takeCommitPaths(repo, snap)
	if a.lightStats != nil {
		a.lightStats.mark("commit")
	}
	return a.finishCommit(ctx, repo, cfg, plan, gated)
}

// createLightCommit writes the selected tree directly and advances HEAD with
// compare-and-swap; it never opens or changes the work tree index.
func createLightCommit(repo *gitx.Repo, tree string, head headState, message string, amend bool, old string, parents []string, resetAuthor bool) (string, error) {
	args, merge, err := lightCommitArgs(repo, tree, head, amend, parents)
	if err != nil {
		return "", err
	}
	env, err := lightCommitAuthor(repo, amend, old, resetAuthor)
	if err != nil {
		return "", err
	}
	created, err := repo.GitInput(strings.NewReader(message), env, args...)
	if err != nil {
		return "", fmt.Errorf("creating commit from checked tree: %w", err)
	}
	created = strings.TrimSpace(created)
	if err := advanceLightHead(repo, head, message, amend, merge, created); err != nil {
		return "", err
	}
	if !amend {
		if err := clearMergeHead(repo); err != nil {
			return "", err
		}
	}
	return created, nil
}

// lightCommitArgs builds commit-tree's arguments; merge says the commit
// concludes a merge, MERGE_HEAD naming its other parents.
func lightCommitArgs(repo *gitx.Repo, tree string, head headState, amend bool, parents []string) ([]string, bool, error) {
	args := []string{"commit-tree", tree}
	commitParents := parents
	merge := false
	if !amend && head.sha != "" {
		commitParents = append([]string{head.sha}, parents...)
		mergeParents, err := readMergeParents(repo)
		if err != nil {
			return nil, false, err
		}
		commitParents = append(commitParents, mergeParents...)
		merge = len(mergeParents) > 0
	}
	for _, parent := range commitParents {
		args = append(args, "-p", parent)
	}
	return append(args, "-F", "-"), merge, nil
}

func lightCommitAuthor(repo *gitx.Repo, amend bool, old string, resetAuthor bool) ([]string, error) {
	if !amend {
		return nil, nil
	}
	if !resetAuthor {
		meta, err := repo.Git("show", "-s", "--format=%an%x00%ae%x00%aI", old)
		if err != nil {
			return nil, err
		}
		fields := strings.Split(strings.TrimSpace(meta), "\x00")
		if len(fields) != 3 {
			return nil, fmt.Errorf("reading author of amended commit %s", old)
		}
		return []string{"GIT_AUTHOR_NAME=" + fields[0], "GIT_AUTHOR_EMAIL=" + fields[1], "GIT_AUTHOR_DATE=" + fields[2]}, nil
	}
	ident, err := repo.Git("var", "GIT_COMMITTER_IDENT")
	if err != nil {
		return nil, err
	}
	name, rest, ok := strings.Cut(strings.TrimSpace(ident), " <")
	if !ok {
		return nil, errors.New("reading current committer identity for amended author")
	}
	email, _, ok := strings.Cut(rest, "> ")
	if !ok {
		return nil, errors.New("reading current committer identity for amended author")
	}
	return []string{"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + email}, nil
}

func advanceLightHead(repo *gitx.Repo, head headState, message string, amend, merge bool, created string) error {
	_, err := repo.Git("symbolic-ref", "-q", "HEAD")
	if err != nil {
		return fmt.Errorf("reading HEAD ref: %w", err)
	}
	oldValue := head.sha
	if oldValue == "" {
		objectIDHexLength := sha1ObjectIDHexLength
		format, err := repo.Git("rev-parse", "--show-object-format")
		if err != nil {
			return fmt.Errorf("reading repository object format: %w", err)
		}
		if strings.TrimSpace(format) == "sha256" {
			objectIDHexLength = sha256ObjectIDHexLength
		}
		oldValue = strings.Repeat("0", objectIDHexLength)
	}
	subject, _, _ := strings.Cut(message, "\n")
	reflog := "commit: " + subject
	if amend {
		reflog = "commit (amend): " + subject
	} else if merge {
		reflog = "commit (merge): " + subject
	} else if head.sha == "" {
		reflog = "commit (initial): " + subject
	}
	if _, err := repo.Git("update-ref", "-m", reflog, "HEAD", created, oldValue); err != nil {
		return fmt.Errorf("HEAD moved while creating the checked commit; no commit was made: %w", err)
	}
	return nil
}

// mergeHeadPath is where MERGE_HEAD of this work tree is, as an absolute
// path: git answers relative to the root it runs in, not to this process.
func mergeHeadPath(repo *gitx.Repo) (string, error) {
	path, err := repo.Git("rev-parse", "--path-format=absolute", "--git-path", "MERGE_HEAD")
	if err != nil {
		return "", err
	}
	return filepath.FromSlash(strings.TrimSpace(path)), nil
}

func clearMergeHead(repo *gitx.Repo) error {
	path, err := mergeHeadPath(repo)
	if err != nil {
		return fmt.Errorf("finding completed merge state: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clearing completed merge state: %w", err)
	}
	return nil
}

func readMergeParents(repo *gitx.Repo) ([]string, error) {
	path, err := mergeHeadPath(repo)
	if err != nil {
		return nil, fmt.Errorf("finding merge parents: %w", err)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading merge parents: %w", err)
	}
	return strings.Fields(string(data)), nil
}

// stageLightCommit stages the work tree in a copy of the live index, takes
// the one snapshot of it and writes the bump and the ticket note over it in
// the commit's tree.
func (a *App) stageLightCommit(ctx context.Context, repo *gitx.Repo, plan commitPlan) (lightTree, error) {
	snap, err := snapshotWorkTree(repo, func(staged *gitx.Repo) { a.noteCommitAdds(staged, plan.head.sha != "") })
	if err != nil {
		return snap, err
	}
	ok := false
	defer func() {
		if !ok {
			snap.close()
		}
	}()
	var own []ownPath
	if !plan.allowEmpty {
		if own, err = plan.bump.ownPaths(repo, snap.base); err != nil {
			// A HEAD that moved under the work tree says why the
			// version is not the one the commit started from.
			return snap, errors.Join(checkHeadStayed(repo, plan.head, commitAgain), err)
		}
	}
	note, err := a.commitTicketNote(ctx, repo, plan, snap.base)
	if err != nil {
		a.warn("ticket journal was not written: %v", err)
	}
	if note != nil {
		own = append(own, *note)
	}
	if err := snap.withOwnPaths(repo, own); err != nil {
		return snap, err
	}
	if a.lightStats != nil {
		a.lightStats.mark("stage")
	}
	ok = true
	return snap, nil
}

// stageLightCommitStart stages the work tree in repo's index, keeping the
// skip-worktree paths out; a light commit runs it on a copy of the live index.
func stageLightCommitStart(repo *gitx.Repo) error {
	skipped, err := saveSkipWorktree(repo)
	if err != nil {
		return fmt.Errorf("saving skip-worktree paths before staging: %w", err)
	}
	args := []string{"add", "-A", "--", "."}
	for _, path := range skipped {
		args = append(args, ":(exclude,top,literal)"+path)
	}
	if _, err := repo.Git(args...); err != nil {
		return fmt.Errorf("staging the work tree before the light commit: %w", err)
	}
	if err := restoreSkipWorktree(repo, skipped); err != nil {
		return fmt.Errorf("restoring skip-worktree flags after staging: %w", err)
	}
	return nil
}

func (a *App) checkCommitContents(ctx context.Context, repo *gitx.Repo, cfg *config.Config, plan commitPlan, undo func(error) error) error {
	checksStarted := time.Now()
	if a.lightStats != nil {
		checksStarted = a.lightStats.last
	}
	var leaksElapsed time.Duration
	checksErr := runChecksTimed(ctx, repo, cfg, plan.message, plan.head.sha, a.Stderr, func(elapsed time.Duration) {
		leaksElapsed = elapsed
	})
	if err := checkHeadStayed(repo, plan.head, commitAgain); err != nil {
		return undo(err)
	}
	if checksErr != nil {
		return undo(checksErr)
	}
	if a.lightStats != nil {
		a.recordLightStep("checks", time.Since(checksStarted)-leaksElapsed)
		a.recordLightStep("leaks", leaksElapsed)
	}
	if !plan.release && cfg.Ticket != nil && !config.BranchMatches(cfg.Ticket.Skip, plan.branch) {
		if err := requireTicket(repo, cfg, plan.message, plan.head.sha); err != nil {
			return undo(err)
		}
	}
	if plan.release {
		return nil
	}
	changed, err := repo.Git("diff", "--cached", "--name-only", "--diff-filter=d")
	if err != nil {
		return undo(err)
	}
	var markdown []string
	for path := range strings.SplitSeq(changed, "\n") {
		if strings.HasSuffix(strings.ToLower(path), ".md") {
			markdown = append(markdown, path)
		}
	}
	if len(markdown) == 0 {
		return nil
	}
	ran, err := a.runner(repo, cfg).CheckLexOutputsTree(ctx, repo, repo.Tree, markdown)
	if err != nil {
		return undo(err)
	}
	if ran && a.lightStats != nil {
		a.lightStats.mark("lex check")
	}
	return nil
}

type releaseGateResult struct {
	tree           string
	backup         *version.Backup
	frozen         *activeFreeze
	advisoryFailed []string
}

func (a *App) prepareReleaseGate(ctx context.Context, repo *gitx.Repo, cfg *config.Config, plan commitPlan) (releaseGateResult, error) {
	backup, err := plan.bump.apply(repo)
	if err != nil {
		return releaseGateResult{}, err
	}
	// The version files start clean. Take back only entries still owned by
	// the bump and preserve any edits made while the gate ran.
	undo := func(cause error) (releaseGateResult, error) {
		return releaseGateResult{}, errors.Join(cause, a.restoreVersion(repo, backup, plan.head))
	}
	paths := backup.Paths()
	if _, err := repo.Git(append([]string{"add", "--"}, paths...)...); err != nil {
		return undo(err)
	}
	live, err := liveEntries(repo)
	if err != nil {
		return undo(err)
	}
	backup.Staged = make(map[string]string, len(paths))
	for _, path := range paths {
		backup.Staged[path] = live[path]
	}
	tree, err := snapshotIndex(repo)
	if err != nil {
		return undo(err)
	}
	if err := checksBeforeGate(ctx, repo, cfg, plan.message, plan.head.sha, plan.head, commitAgain, a.Stderr); err != nil {
		return undo(err)
	}
	frozen, advisoryFailed, err := a.gateForMessage(ctx, repo, cfg, plan.branch, plan.message, "", false)
	if err != nil {
		return undo(err)
	}
	if err := checkHeadStayed(repo, plan.head, commitAgain); err != nil {
		return undo(err)
	}
	if err := releaseGateUnchanged(repo, tree); err != nil {
		return undo(errors.Join(checkHeadStayed(repo, plan.head, commitAgain), err))
	}
	if err := checkHeadStayed(repo, plan.head, commitAgain); err != nil {
		return undo(err)
	}
	if !commitGateAllowsEmptyResult(tree == plan.head.tree, plan.allowEmpty) {
		return undo(errGateLeftHead)
	}
	if cfg.Ticket != nil && !config.BranchMatches(cfg.Ticket.Skip, plan.branch) {
		if err := requireTicketWithVersion(repo, cfg, plan.message, "", plan.release); err != nil {
			return undo(err)
		}
	}
	return releaseGateResult{tree: tree, backup: backup, frozen: frozen, advisoryFailed: advisoryFailed}, nil
}

// noteCommitAdds names paths the index adds to HEAD before the gate runs;
// hasHead says whether HEAD has a commit, as the commit read it.
// It is an advisory: a failure to list paths must not stop the commit.
func (a *App) noteCommitAdds(repo *gitx.Repo, hasHead bool) {
	var out string
	var err error
	if hasHead {
		out, err = repo.Git("diff", "--cached", "--name-only", "--diff-filter=A", "--find-renames", "-z", "HEAD")
	} else {
		out, err = repo.Git("ls-files", "--cached", "-z")
	}
	if err != nil {
		a.warn("could not list files added by commit: %v", err)
		return
	}
	var paths []string
	for path := range strings.SplitSeq(out, "\x00") {
		if path != "" {
			paths = append(paths, oneLinePath(path))
		}
	}
	if len(paths) == 0 {
		return
	}
	const limit = 5
	shown := paths
	if len(shown) > limit {
		shown = shown[:limit]
		fmt.Fprintf(a.Stderr, "graft: commit adds %d new files (first %d): %s\n", len(paths), limit, strings.Join(shown, ", "))
		return
	}
	fmt.Fprintf(a.Stderr, "graft: commit adds new files: %s\n", strings.Join(shown, ", "))
}

// oneLinePath keeps unusual file names from turning the advisory into several lines.
func oneLinePath(path string) string {
	return strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\r", "\\r", "\t", "\\t").Replace(path)
}

func (a *App) finishCommit(ctx context.Context, repo *gitx.Repo, cfg *config.Config, plan commitPlan, gated releaseGateResult) error {
	refs := []string{"HEAD"}
	var postCommitErrs []error
	if cfg.Version.TagOnCommit && !plan.release {
		fmt.Fprintln(a.Stderr, "graft: version.tag_on_commit is ignored: graft release tags")
	}
	if plan.release && plan.bump.tag != "" {
		if _, err := repo.Git("tag", "-a", plan.bump.tag, "-m", plan.bump.tag); err != nil {
			postCommitErrs = append(postCommitErrs, fmt.Errorf("commit made, but tagging it failed: %w", err))
		} else {
			refs = append(refs, "refs/tags/"+plan.bump.tag)
		}
	}
	head, err := repo.Git("rev-parse", "--short", "HEAD")
	if err != nil {
		postCommitErrs = append(postCommitErrs, fmt.Errorf("commit made, but reading it back failed: %w", err))
	} else {
		a.printf("committed %s on %s%s", strings.TrimSpace(head), plan.branch, plan.bump.describe())
	}
	pushed := len(plan.remotes) == 0
	if err := a.pushCommit(repo, cfg, plan, refs); err != nil {
		postCommitErrs = append(postCommitErrs, err)
	} else if len(plan.remotes) > 0 {
		pushed = true
	}
	if pushed && !plan.release {
		sha, shaErr := repo.Git("rev-parse", "--short=12", "HEAD")
		if shaErr == nil {
			first, _, _ := strings.Cut(plan.message, "\n")
			journalStarted := time.Now()
			a.ticketJournal(ctx, repo, plan.message, fmt.Sprintf("commit %s on %s: %s", strings.TrimSpace(sha), plan.branch, strings.TrimSpace(first)))
			if a.lightStats != nil {
				a.lightStats.steps["journal"] += time.Since(journalStarted)
				a.lightStats.last = time.Now()
			}
		}
	}
	if plan.release {
		if err := a.recordCommitAdvisoryAfterPush(repo, cfg, gated.frozen, gated.advisoryFailed); err != nil {
			postCommitErrs = append(postCommitErrs, err)
		}
	}
	return errors.Join(postCommitErrs...)
}

// pushCommit pushes the commit and its tag. A release pushes the branch
// first and its tag only once every remote took the branch: a tag must not
// name a commit no remote branch has. When the branch push fails, the local
// tag goes too, and the version file of the release commit stays for a
// graft release without a step once the branch is up to date.
func (a *App) pushCommit(repo *gitx.Repo, cfg *config.Config, plan commitPlan, refs []string) error {
	lease, noFollow := config.BranchMatches(cfg.Push.Lease, plan.branch), hasConfiguredFreeze(cfg)
	if !plan.release || len(refs) < 2 {
		return a.pushCommitBranch(repo, plan, refs, lease, noFollow)
	}
	if err := a.pushCommitBranch(repo, plan, refs[:1], lease, noFollow); err != nil {
		if _, delErr := repo.Git("tag", "-d", plan.bump.tag); delErr != nil {
			return errors.Join(err, fmt.Errorf("removing the local tag %s: %w", plan.bump.tag, delErr))
		}
		var pushErr *PushError
		if errors.As(err, &pushErr) {
			pushErr.LocalState = fmt.Sprintf("local branch and release commit are kept; the local tag %s was removed", plan.bump.tag)
		}
		return fmt.Errorf("%w\nthe release commit is made here, tag %s is not: bring %s up to date with its remote, push it, then run graft release to tag the committed version", err, plan.bump.tag, plan.branch)
	}
	return a.push(repo, plan.remotes, refs[1:], false, noFollow)
}

// pushCommitBranch sets the new upstream as part of the first push. Git's
// branch merge config, not the presence of a fetched tracking ref, tells us
// whether the branch already has one.
func (a *App) pushCommitBranch(repo *gitx.Repo, plan commitPlan, refs []string, lease, noFollow bool) error {
	if len(plan.remotes) == 0 {
		return a.push(repo, plan.remotes, refs, lease, noFollow)
	}
	merge, err := repo.Git("config", "--get", "branch."+plan.branch+".merge")
	if err != nil && gitx.ExitCode(err) != 1 {
		return err
	}
	setUpstreamRemote := ""
	if strings.TrimSpace(merge) == "" {
		setUpstreamRemote = plan.remotes[0]
	}
	return a.pushWithUpstreamRemote(repo, plan.remotes, refs, nil, lease, noFollow, setUpstreamRemote)
}

func (a *App) recordCommitAdvisoryAfterPush(repo *gitx.Repo, cfg *config.Config, frozen *activeFreeze, failed []string) error {
	if frozen == nil {
		return nil
	}
	if err := a.recordCommitAdvisory(repo, cfg, frozen, failed); err != nil {
		return fmt.Errorf("commit is made, but the freeze journal lacks the advisory record: %w", err)
	}
	return nil
}

// gateLeftHead says whether the staged tree is HEAD's: the gate put every
// path the commit started with back as HEAD has it. Without HEAD there is
// nothing to compare with. head is HEAD as stageGateChanges found it still
// after the gate; the staged tree is written from the index as it is now.
func gateLeftHead(repo *gitx.Repo, head headState) (bool, error) {
	if head.sha == "" {
		return false, nil
	}
	return stagedIs(repo, head.tree)
}

func commitGateAllowsEmptyResult(empty, allowEmpty bool) bool {
	return !empty || allowEmpty
}

// stagedIs says whether the staged tree is tree.
func stagedIs(repo *gitx.Repo, tree string) (bool, error) {
	staged, err := repo.Git("write-tree")
	if err != nil {
		return false, fmt.Errorf("writing the staged tree after the gate: %w", err)
	}
	return strings.TrimSpace(staged) == tree, nil
}

// headState is where HEAD is: its branch, "" when detached, and its commit,
// "" on an unborn branch, with that commit's tree.
type headState struct {
	branch string
	sha    string
	tree   string
}

func (h headState) String() string {
	sha := "no commit"
	if h.sha != "" {
		sha = gitx.Short(h.sha)
	}
	if h.branch == "" {
		return sha
	}
	return sha + " on " + h.branch
}

// currentHead reads HEAD, a few times in every commit: one git for its commit,
// its tree and its branch, which fails only on an unborn branch or a broken
// repository, the cases headOfUnusual tells apart.
func currentHead(repo *gitx.Repo) (headState, error) {
	out, err := repo.Git("rev-parse", "HEAD^{commit}", "HEAD^{tree}", "--symbolic-full-name", "HEAD")
	if gitx.ExitCode(err) == 128 {
		return headOfUnusual(repo)
	}
	if err != nil {
		return headState{}, fmt.Errorf("reading HEAD: %w", err)
	}
	fields := strings.Fields(out)
	if len(fields) != 3 {
		return headState{}, fmt.Errorf("reading HEAD: git rev-parse gave %q, want a commit, its tree and a ref", out)
	}
	h := headState{sha: fields[0], tree: fields[1]}
	if fields[2] != "HEAD" {
		h.branch = strings.TrimPrefix(fields[2], "refs/heads/")
	}
	return h, nil
}

// headOfUnusual is currentHead where git could not read both at once.
func headOfUnusual(repo *gitx.Repo) (headState, error) {
	var h headState
	branch, err := repo.Branch()
	if err != nil && !errors.Is(err, gitx.ErrDetachedHead) {
		return h, fmt.Errorf("reading the branch of HEAD: %w", err)
	}
	h.branch = branch
	out, err := repo.Git("rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if gitx.ExitCode(err) == 1 {
		return h, nil
	}
	if err != nil {
		return h, fmt.Errorf("reading HEAD: %w", err)
	}
	h.sha = strings.TrimSpace(out)
	tree, err := repo.Git("rev-parse", "--verify", "--quiet", h.sha+"^{tree}")
	if err != nil {
		return h, fmt.Errorf("reading the tree of HEAD: %w", err)
	}
	h.tree = strings.TrimSpace(tree)
	return h, nil
}

// What to do after a HEAD that moved. An amend run again would take the commit
// that came in for its own, so it does not say to run it again.
const (
	commitAgain = "this command committed nothing and left the index and the work tree as they are now; look at HEAD and the tree, and run the command again if the work belongs there"
	amendAgain  = "this command amended nothing, and the last commit is no longer the one it was for; the index and the work tree are left as they are now; look at HEAD and the tree, and make that a commit of its own with graft commit unless the last commit is yours to amend"
)

// checkHeadStayed refuses a commit whose HEAD is no longer the one its gate
// ran on: the commit would be built from the old HEAD's tree, and the merged
// or committed work would go back with it.
func checkHeadStayed(repo *gitx.Repo, start headState, next string) error {
	now, err := currentHead(repo)
	if err != nil {
		return err
	}
	if now == start {
		return nil
	}
	return fmt.Errorf("HEAD moved from %s to %s after the command started, by something beside graft: %s", start, now, next)
}

// saveSkipWorktree records index paths marked skip-worktree without touching
// the work tree. This also preserves flags set outside sparse-checkout.
func saveSkipWorktree(repo *gitx.Repo) ([]string, error) {
	out, err := repo.Git("ls-files", "-t", "-z")
	if err != nil {
		return nil, fmt.Errorf("listing skip-worktree paths: %w", err)
	}
	var paths []string
	for record := range strings.SplitSeq(out, "\x00") {
		if len(record) >= 2 && record[0] == 'S' && record[1] == ' ' {
			paths = append(paths, record[2:])
		}
	}
	return paths, nil
}

// restoreSkipWorktree reapplies saved flags to paths still present in the
// rebuilt index. It changes index metadata only and never visits the work tree.
func restoreSkipWorktree(repo *gitx.Repo, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	out, err := repo.Git("ls-files", "-z")
	if err != nil {
		return fmt.Errorf("listing indexed paths: %w", err)
	}
	present := make(map[string]bool)
	for path := range strings.SplitSeq(out, "\x00") {
		if path != "" {
			present[path] = true
		}
	}
	var input strings.Builder
	for _, path := range paths {
		if present[path] {
			input.WriteString(path)
			input.WriteByte(0)
		}
	}
	if input.Len() == 0 {
		return nil
	}
	if _, err := repo.GitInput(strings.NewReader(input.String()), nil, "update-index", "--skip-worktree", "-z", "--stdin"); err != nil {
		return fmt.Errorf("setting skip-worktree flags: %w", err)
	}
	return nil
}

type commitStart struct {
	tree    string
	paths   map[string]bool
	skipped []string
}

// stageCommitStart stages the initial work tree and records what the gate
// may update; head is HEAD as the caller just read it.
func stageCommitStart(repo *gitx.Repo, base string, head headState) (commitStart, error) {
	skipped, err := saveSkipWorktree(repo)
	if err != nil {
		return commitStart{}, fmt.Errorf("saving skip-worktree paths before staging: %w", err)
	}
	args := []string{"add", "-A", "--", "."}
	for _, path := range skipped {
		args = append(args, ":(exclude,top,literal)"+path)
	}
	if _, err := repo.Git(args...); err != nil {
		return commitStart{}, fmt.Errorf("staging the work tree before the gate: %w", err)
	}
	if err := restoreSkipWorktree(repo, skipped); err != nil {
		return commitStart{}, fmt.Errorf("restoring skip-worktree flags after staging: %w", err)
	}
	start, err := saveCommitStart(repo, base, head.sha != "")
	if err != nil {
		return commitStart{}, err
	}
	start.skipped = skipped
	return start, nil
}

// saveCommitStart records the staged tree and paths changed from base before
// the gate; with base "", from HEAD, which hasHead says has a commit.
func saveCommitStart(repo *gitx.Repo, base string, hasHead bool) (commitStart, error) {
	start := commitStart{paths: make(map[string]bool)}
	tree, err := repo.Git("write-tree")
	if err != nil {
		return start, fmt.Errorf("writing the staged tree before the gate: %w", err)
	}
	start.tree = strings.TrimSpace(tree)

	var out string
	if base != "" {
		out, err = repo.Git("diff-tree", "-r", "--name-only", "--no-renames", "-z", base, start.tree)
	} else {
		if hasHead {
			out, err = repo.Git("diff-tree", "-r", "--name-only", "--no-renames", "-z", "HEAD", start.tree)
		} else {
			out, err = repo.Git("ls-files", "-z")
		}
	}
	if err != nil {
		return start, fmt.Errorf("listing paths staged before the gate: %w", err)
	}
	for path := range strings.SplitSeq(out, "\x00") {
		if path != "" {
			start.paths[path] = true
		}
	}
	return start, nil
}

// releaseGateUnchanged checks both the staged tree that the release will
// commit and the work tree the gate ran on.
func releaseGateUnchanged(repo *gitx.Repo, tree string) error {
	staged, err := snapshotIndex(repo)
	if err != nil {
		return err
	}
	var changed []string
	for _, args := range [][]string{
		{"diff-tree", "-r", "--name-only", "--no-renames", "-z", tree, staged},
		{"diff", "--name-only", "--no-renames", "--ignore-submodules=none", "-z"},
		{"ls-files", "--others", "--exclude-standard", "-z"},
	} {
		out, err := repo.Git(args...)
		if err != nil {
			return fmt.Errorf("listing paths changed by the gate: %w", err)
		}
		for path := range strings.SplitSeq(out, "\x00") {
			if path != "" {
				changed = append(changed, oneLinePath(path))
			}
		}
	}
	if len(changed) == 0 {
		return nil
	}
	slices.Sort(changed)
	return fmt.Errorf("graft release: the gate changed %s while it ran: the release commit holds only what the gate checked; commit or undo the change, then run graft release again", strings.Join(slices.Compact(changed), ", "))
}

// stageGateChanges stages only paths already changed when the gate began.
// A HEAD that moved by then stops it, again checked after the listing: from
// there on a merge adds nothing to what the listing calls left out.
func (a *App) stageGateChanges(repo *gitx.Repo, start commitStart, command string, head headState, again string) error {
	after, err := repo.WorkTreeTree()
	if err != nil {
		return fmt.Errorf("writing the work tree tree after the gate: %w", err)
	}
	out, err := repo.Git("diff-tree", "-r", "--name-only", "--no-renames", "-z", start.tree, after)
	if err != nil {
		return fmt.Errorf("listing paths changed by the gate: %w", err)
	}
	if err := checkHeadStayed(repo, head, again); err != nil {
		return err
	}
	var kept []string
	for path := range strings.SplitSeq(out, "\x00") {
		if path == "" {
			continue
		}
		if start.paths[path] {
			a.printf("%s: %s changed while the gate ran (a gate step or another writer); committed as the gate left it", command, path)
			kept = append(kept, path)
		} else {
			a.printf("%s left out %s: changed only while the gate ran, by another writer or a gate step; commit it once its writer is done", command, path)
		}
	}
	// The index goes back to what the commit started with: a git add, mv or
	// rm another writer ran while the gate ran is left out as its paths are.
	skipped, err := saveSkipWorktree(repo)
	if err != nil {
		return fmt.Errorf("saving skip-worktree flags before restoring the index: %w", err)
	}
	if _, err := repo.Git("read-tree", start.tree); err != nil {
		return fmt.Errorf("restoring the index the gate started with: %w", err)
	}
	if err := stageKeptGateChanges(repo, kept, after); err != nil {
		return err
	}
	// The flags change no entry's content: the index read from start.tree
	// writes it back as it is.
	if err := restoreSkipWorktree(repo, skipped); err != nil {
		return fmt.Errorf("restoring skip-worktree flags after the gate: %w", err)
	}
	return nil
}

// stageKeptGateChanges stages, over the restored index, the paths the commit
// started with that the gate changed, as the gate left them in after.
func stageKeptGateChanges(repo *gitx.Repo, kept []string, after string) error {
	if len(kept) == 0 {
		return nil
	}
	keptSet := make(map[string]bool, len(kept))
	for _, path := range kept {
		keptSet[path] = true
	}
	entries, err := repo.Git("ls-tree", "-r", "-z", "--full-tree", after)
	if err != nil {
		return fmt.Errorf("listing work tree entries changed by the gate: %w", err)
	}
	var input strings.Builder
	seen := make(map[string]bool, len(kept))
	for record := range strings.SplitSeq(entries, "\x00") {
		if record == "" {
			continue
		}
		header, path, ok := strings.Cut(record, "\t")
		if !ok {
			return fmt.Errorf("parsing work tree entry changed by the gate: missing path separator")
		}
		if !keptSet[path] {
			continue
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return fmt.Errorf("parsing work tree entry changed by the gate: malformed entry")
		}
		fmt.Fprintf(&input, "%s %s 0\t%s\x00", fields[0], fields[2], path)
		seen[path] = true
	}
	for _, path := range kept {
		if !seen[path] {
			fmt.Fprintf(&input, "0 0000000000000000000000000000000000000000 0\t%s\x00", path)
		}
	}
	if _, err := repo.GitInput(strings.NewReader(input.String()), nil, "update-index", "-z", "--index-info"); err != nil {
		return fmt.Errorf("staging paths changed by the gate: %w", err)
	}
	return nil
}

// bumpPlan is the version change a commit will make.
type bumpPlan struct {
	cfg  config.Version
	next *version.Semver
	tag  string
	// skipped is the branch whose commits leave the version alone.
	skipped string
	// current is the version next is bumped from, as the work tree had it.
	current version.Semver
}

func planBump(repo *gitx.Repo, cfg *config.Config, level version.Level, branch string) (bumpPlan, error) {
	plan := bumpPlan{cfg: cfg.Version}
	if cfg.Version.Mode != config.ModeFile {
		return plan, nil
	}
	if config.BranchMatches(cfg.Version.Skip, branch) {
		if level != version.Patch {
			return plan, fmt.Errorf("--%s on %s: version.skip_branches leaves the version alone there; use graft release --%s on the branch the work is merged into", level, branch, level)
		}
		plan.skipped = branch
		return plan, nil
	}
	current, err := version.Current(repo.Root, cfg.Version)
	if err != nil {
		return plan, fmt.Errorf("reading the version: %w", err)
	}
	var next version.Semver
	switch {
	case config.BranchMatches(cfg.Version.Build, branch):
		if level != version.Patch {
			return plan, fmt.Errorf("--%s on %s: version.build_branches count builds in the fourth part there; bump on the trunk", level, branch)
		}
		next = current.BumpBuild()
	case current.Build > 0:
		return plan, fmt.Errorf("%s is %s, a build_branches version, on %s: a merge took it from a hotfix or release branch; put back the version %s had before the merge", cfg.Version.File, current, branch, branch)
	default:
		next = current.Bump(level)
	}
	plan.next, plan.current = &next, current
	if cfg.Version.TagOnCommit {
		plan.tag = cfg.Version.TagPrefix + next.String()
		exists, err := tagExists(repo, plan.tag)
		if err != nil {
			return plan, err
		}
		if exists {
			return plan, fmt.Errorf("tag %s already exists: the version file is behind the tags", plan.tag)
		}
	}
	return plan, nil
}

// apply writes the new version; without a bump the backup is empty.
func (p bumpPlan) apply(repo *gitx.Repo) (*version.Backup, error) {
	if p.next == nil {
		return &version.Backup{}, nil
	}
	return version.Write(repo.Root, p.cfg, *p.next)
}

func (p bumpPlan) describe() string {
	if p.skipped != "" {
		return ", version untouched on " + p.skipped + " (version.skip_branches)"
	}
	if p.next == nil {
		return ""
	}
	return ", version " + p.next.String()
}

// restoreVersion puts the version files back as they were and stages them
// that way, so a failed release leaves no bump behind for the next one to
// stack on; a file another writer changed meanwhile keeps that change. Over a HEAD that moved since start, a file that was as start had it
// comes back as the new HEAD has it: the old content would take the move back.
func (a *App) restoreVersion(repo *gitx.Repo, backup *version.Backup, start headState) error {
	if backup == nil {
		return nil
	}
	if len(backup.Paths()) == 0 {
		return nil
	}
	now, err := currentHead(repo)
	if err != nil {
		return fmt.Errorf("restoring version files: %w", err)
	}
	// A failed rebase leaves the backup as saved: the bump goes back all the same.
	var rebaseErr error
	if now.sha != start.sha && now.sha != "" && start.sha != "" {
		if err := rebaseVersionFiles(repo, backup, start.sha, now.sha); err != nil {
			rebaseErr = fmt.Errorf("following the moved HEAD with the version files: %w", err)
		}
	}
	if err := a.takeBackVersionFiles(repo, backup); err != nil {
		return errors.Join(rebaseErr, err)
	}
	return rebaseErr
}

// takeBackVersionFiles puts back each version file where it still holds the
// bump: in the work tree as the bump wrote it, in the index as it was staged.
// A place another writer changed since keeps that change, and one line says
// so; a place that already holds what would go back needs nothing.
func (a *App) takeBackVersionFiles(repo *gitx.Repo, backup *version.Backup) error {
	err := a.withLiveIndex(repo, func(locked *gitx.Repo) (bool, error) {
		live, err := liveEntries(locked)
		if err != nil {
			return false, err
		}
		if a.inIndexLock != nil {
			if err := a.inIndexLock(repo); err != nil {
				return false, err
			}
		}
		var add []string
		var index strings.Builder
		for _, path := range backup.Paths() {
			staged, err := a.takeBackVersionFile(locked, backup, path, live[path])
			if err != nil {
				return false, err
			}
			switch {
			case staged == stageByAdd:
				add = append(add, path)
			case staged != "":
				index.WriteString(staged)
			}
		}
		if len(add) > 0 {
			if _, err := locked.Git(append([]string{"add", "--"}, add...)...); err != nil {
				return false, fmt.Errorf("re-staging restored version files: %w", err)
			}
		}
		if index.Len() > 0 {
			if _, err := locked.GitInput(strings.NewReader(index.String()), nil, "update-index", "-z", "--index-info"); err != nil {
				return false, fmt.Errorf("re-staging restored version files: %w", err)
			}
		}
		return len(add) > 0 || index.Len() > 0, nil
	})
	var held *indexLockedError
	if errors.As(err, &held) {
		return fmt.Errorf("restoring version files: %w; the bump stays in the work tree and the index", err)
	}
	if err != nil {
		return fmt.Errorf("restoring version files: %w", err)
	}
	return nil
}

// stageByAdd asks for a path to be staged from the work tree.
const stageByAdd = "add"

// takeBackVersionFile takes the bump back from path: in the work tree where
// the file still holds it, and says how the index takes it back: stageByAdd,
// an --index-info line, or "" for nothing. live is the path's index entry.
// A place another writer changed keeps the change, and one line says so.
func (a *App) takeBackVersionFile(locked *gitx.Repo, backup *version.Backup, path, live string) (string, error) {
	saved, written, _ := backup.File(path)
	treeBack, err := a.takeBackWorkTreeFile(locked.Root, path, saved, written)
	if err != nil {
		return "", err
	}
	var kept []string
	if !treeBack {
		kept = append(kept, "the work tree")
	}
	var stage string
	// Without a staged entry the bump never reached the index.
	if staged, ok := backup.Staged[path]; ok {
		switch {
		case live == staged && treeBack:
			stage = stageByAdd
		case live == staged:
			mode, _, _ := strings.Cut(staged, " ")
			blob, err := locked.GitInput(bytes.NewReader(saved), nil, "hash-object", "-w", "--stdin", "--path="+path)
			if err != nil {
				return "", err
			}
			stage = fmt.Sprintf("%s %s\t%s\x00", mode, strings.TrimSpace(blob), path)
		default:
			blob, err := locked.GitInput(bytes.NewReader(saved), nil, "hash-object", "--stdin", "--path="+path)
			if _, liveBlob, _ := strings.Cut(live, " "); err != nil || liveBlob != strings.TrimSpace(blob) {
				kept = append(kept, "the index")
			}
		}
	}
	if len(kept) > 0 {
		verb := "keeps"
		if len(kept) > 1 {
			verb = "keep"
		}
		fmt.Fprintf(a.Stderr, "graft: %s: the bump was not taken back, %s %s another change made meanwhile; left as it is\n", oneLinePath(path), strings.Join(kept, " and "), verb)
	}
	return stage, nil
}

// takeBackWorkTreeFile puts saved back over the work tree file at path if it
// still holds written, what the bump wrote; it says whether the file now
// holds saved. A version target that is a symbolic link is written through.
// It runs under the index lock: a path that is not a regular file, a FIFO
// another writer put there say, is left unread, as one changed meanwhile.
func (a *App) takeBackWorkTreeFile(root, path string, saved, written []byte) (bool, error) {
	full := filepath.Join(root, filepath.FromSlash(path))
	target, err := filepath.EvalSymlinks(full)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err == nil:
		full = target
	}
	info, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	now, same, err := readUnchanged(full, info.Mode())
	if err != nil || !same {
		return false, err
	}
	if bytes.Equal(now, saved) {
		return true, nil
	}
	return a.swapWorkTreeFile(path, full, saved, info.Mode(), func(now []byte) (bool, error) {
		return bytes.Equal(now, written), nil
	})
}

// rebaseVersionFiles carries the backup from one commit to another. Commits
// and work tree are compared through git's own filters: under core.autocrlf a
// file the commit has unchanged differs from it in its bytes.
func rebaseVersionFiles(repo *gitx.Repo, backup *version.Backup, from, to string) error {
	blob := func(rev, path string) (string, error) {
		id, err := repo.Git("rev-parse", "--verify", "-q", rev+":"+filepath.ToSlash(path))
		if gitx.ExitCode(err) == 1 {
			return "", nil
		}
		return strings.TrimSpace(id), err
	}
	return backup.Rebase(func(path string, saved []byte) (bool, error) {
		old, err := blob(from, path)
		if err != nil || old == "" {
			return false, err
		}
		id, err := repo.GitInput(bytes.NewReader(saved), nil, "hash-object", "--stdin", "--path="+filepath.ToSlash(path))
		if err != nil {
			return false, err
		}
		return strings.TrimSpace(id) == old, nil
	}, func(path string) ([]byte, bool, error) {
		next, err := blob(to, path)
		if err != nil || next == "" {
			return nil, false, err
		}
		content, err := repo.Git("cat-file", "--filters", to+":"+filepath.ToSlash(path))
		if err != nil {
			return nil, false, err
		}
		return []byte(content), true, nil
	})
}

func tagExists(repo *gitx.Repo, tag string) (bool, error) {
	return repo.RefExists("refs/tags/" + tag)
}

// warnUnversioned warns on a project with no version: mode none without a
// reason for it, or git-tag mode before its first version tag.
func (a *App) warnUnversioned(repo *gitx.Repo, cfg *config.Config) {
	switch cfg.Version.Mode {
	case config.ModeNone:
		if strings.TrimSpace(cfg.Version.Reason) == "" {
			a.warn("the project has no version (version.mode %s): pick %s or %s, or say why in version.reason", config.ModeNone, config.ModeGitTag, config.ModeFile)
		}
	case config.ModeGitTag:
		_, found, err := latestTag(repo, cfg.Version.TagPrefix)
		switch {
		case err != nil:
			// A warning only: the tags it cannot read are graft release's
			// to refuse, not the commit's.
			a.warn("cannot tell the project's version from its %s* tags: %v", cfg.Version.TagPrefix, err)
		case !found:
			a.warn("the project has no version yet: no %s* version tag reachable from HEAD; graft release tags the first, %s%s", cfg.Version.TagPrefix, cfg.Version.TagPrefix, InitialRelease)
		}
	}
}
