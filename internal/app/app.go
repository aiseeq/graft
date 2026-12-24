// Package app implements graft's commands on top of the building blocks in the
// sibling packages.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/checks"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/hooks"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/services"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/aiseeq/graft/v2/internal/version"
)

// App carries the process context the commands run in.
type App struct {
	Dir string // directory graft was started in
	// ToolVersion is this graft build's version, checked against the
	// project's graft: key.
	ToolVersion string
	// NoCache runs the tasks with cache as if they had none (--no-cache).
	NoCache bool
	// PastLoad is a one-run reference to the user's explicit CPU-load override.
	PastLoad string
	// NoCacheEnv is GRAFT_NO_CACHE as main reads it: the same for every run.
	NoCacheEnv     bool
	ForceHeavyTask string
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	// Command is the graft command being run (commit, gate, deploy, ...):
	// the stats record tasks as run under it. Empty for graft <task>.
	Command    string
	lightStats *lightTaskStats
	// ReadOnlyStats keeps the admission control measurement out of its inputs.
	ReadOnlyStats bool
	// checkedLeakToken names a one-use proof file written after the checked
	// commit is created and removed after its push attempt.
	checkedLeakToken string
	// Nested reports that this process was started by another graft.
	Nested bool
	// Rush is shared by all runners of the CLI command.
	Rush *loadgate.RushRun

	stats *stats.Recorder
	// runCommitGate overrides the task runner in focused commit tests.
	runCommitGate func(context.Context, *gitx.Repo, *config.Config, string, string) error
	// afterLightTree is a deterministic seam for writes racing checks.
	afterLightTree func(*gitx.Repo, string) error
	// beforeLightRef is a deterministic seam for HEAD races at ref update.
	beforeLightRef func(*gitx.Repo) error
	// inIndexLock is a deterministic seam for another git acting while graft
	// holds the index lock, its entries read and not yet written.
	inIndexLock func(*gitx.Repo) error
	// beforeWorkTreeSwap is a deterministic seam for another writer acting
	// on a work tree file graft is about to compare and replace.
	beforeWorkTreeSwap func(path string)
	beforeOpen         func()
	reasonsNoted       bool
	beforeLockRelease  func() error
}

// lockFile is the lock's name inside the common git directory, shared by all
// worktrees of a repository.
const lockFile = "graft.lock"

func (a *App) open() (*gitx.Repo, *config.Config, error) {
	if a.beforeOpen != nil {
		a.beforeOpen()
	}
	repo, err := gitx.Open(a.Dir)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := config.Load(repo.Root)
	if err != nil {
		return nil, nil, err
	}
	if err := a.requireGraft(cfg); err != nil {
		return nil, nil, err
	}
	a.noteReasons(cfg)
	return repo, cfg, nil
}

// noteReasons prints, once a command, the reasons the project's config lacks.
func (a *App) noteReasons(cfg *config.Config) {
	if cfg == nil || a.reasonsNoted {
		return
	}
	a.reasonsNoted = true
	for _, note := range cfg.ReasonNotes() {
		fmt.Fprintln(a.Stderr, "graft: "+note)
	}
}

// requireGraft refuses to work on a project that needs a newer graft: an
// older one would reject or, worse, ignore what the config asks for.
func (a *App) requireGraft(cfg *config.Config) error {
	if cfg.MinGraft == "" {
		return nil
	}
	need, err := version.Parse(cfg.MinGraft)
	if err != nil {
		return fmt.Errorf("graft: %w", err)
	}
	have, err := version.ParseBuild(a.ToolVersion)
	if err != nil {
		return fmt.Errorf("this project needs graft >= %s and this build cannot tell its version (%w); install it, %s",
			need, err, hooks.InstallHint)
	}
	if have.Less(need) {
		return fmt.Errorf("this project needs graft >= %s, this is graft %s; install it, %s", need, a.ToolVersion, hooks.InstallHint)
	}
	return nil
}

func (a *App) printf(format string, args ...any) {
	fmt.Fprintf(a.Stdout, "graft: "+format+"\n", args...)
}

func (a *App) rushRun() *loadgate.RushRun {
	if a.Rush == nil {
		a.Rush = &loadgate.RushRun{}
	}
	return a.Rush
}

func (a *App) waitRush(ctx context.Context, dir, name string) error {
	_, err := a.rushRun().Wait(ctx, dir, name, a.Stderr, nil)
	return err
}

// withLock runs fn holding the repository lock.
func (a *App) withLock(ctx context.Context, path string, cfg *config.Config, holder string, fn func() error) error {
	asked := time.Now()
	lk, err := lock.AcquireFIFO(ctx, path, cfg.Lock.Timeout, holder, a.Stderr)
	if err != nil {
		tasks.WaitedIn(ctx, tasks.WhyLock, time.Since(asked))
		return err
	}
	tasks.WaitedIn(ctx, tasks.WhyLock, lk.Waited)
	a.rushRun().Start()
	err = fn()
	if releaseErr := lk.Release(); releaseErr != nil {
		err = errors.Join(err, &lockReleaseError{path: filepath.Base(path), err: releaseErr})
	}
	if a.beforeLockRelease != nil {
		if releaseErr := a.beforeLockRelease(); releaseErr != nil {
			err = errors.Join(err, &lockReleaseError{path: filepath.Base(path), err: releaseErr})
		}
	}
	return err
}

type lockReleaseError struct {
	path string
	err  error
}

func (e *lockReleaseError) Error() string {
	return fmt.Sprintf("releasing the lock %s: %v", e.path, e.err)
}
func (e *lockReleaseError) Unwrap() error { return e.err }

// repoLock is the lock shared by every worktree of the repository.
func repoLock(repo *gitx.Repo) string { return filepath.Join(repo.CommonDir, lockFile) }

// commitLock is the lock commits and amends take: the repository's, or with
// the config's lock: {scope: worktree} the worktree's own. The main worktree's git directory is
// the common one, so its commits still exclude a release.
func commitLock(repo *gitx.Repo, cfg *config.Config) string {
	if cfg.Lock.Scope == config.LockWorktree {
		return filepath.Join(repo.GitDir, lockFile)
	}
	return repoLock(repo)
}

// newRunner is a runner in root that records its tasks under the command.
func (a *App) newRunner(root string, cfg *config.Config) *tasks.Runner {
	r := tasks.NewRunner(root, cfg, a.Stdout, a.Stderr)
	r.Stdin, r.Rush = a.Stdin, a.rushRun()
	// One recorder per run: a failing stats file warns once, however many
	// runners the command makes.
	if a.stats == nil {
		a.stats = stats.NewRecorder(a.Stderr)
	}
	r.Stats, r.Top, r.PastLoad = a.stats, a.Command, a.PastLoad
	return r
}

// LastTaskRecord returns this command's latest task row for command accounting.
func (a *App) LastTaskRecord(task string) (stats.Record, bool) {
	if a.stats == nil {
		return stats.Record{}, false
	}
	return a.stats.LastTask(task)
}

// runner prepares the task runner for the repository.
func (a *App) runner(repo *gitx.Repo, cfg *config.Config) *tasks.Runner {
	r := a.newRunner(repo.Root, cfg)
	r.GraftVersion = a.ToolVersion
	r.NoCache = a.NoCache || a.NoCacheEnv
	r.ForceHeavyTask = a.ForceHeavyTask
	if path, err := stats.Path(); err == nil {
		r.HeavyHistoryPath = path
		r.HeavyHistoryKeyPrefix = repo.CommonDir
	}
	if user, _, err := userconfig.Load(); err == nil {
		r.LightLimit = user.Limits.Light
	} else {
		r.LightLimit = userconfig.DefaultLimits.Light
	}
	r.Repo, r.LockDir = repo, lockDir(repo)
	r.GateCommitHead = func() (string, error) { return gateStatsHead(r.Repo, r.Config) }
	var raised installRaiseGate
	r.InstallPrepare = func(ctx context.Context) (string, error) {
		raised = installRaiseGate{}
		// The code of a release is installed as it was tagged and gated; the
		// next release, or an install past the tag, takes the newer modules.
		if cfg.Version.Mode != config.ModeNone {
			tag, err := releasedAs(repo, cfg.Version.TagPrefix)
			if err != nil {
				return "", fmt.Errorf("install: reading the version tags of HEAD: %w", err)
			}
			if tag != "" {
				fmt.Fprintf(a.Stderr, "graft: modules not raised: HEAD is released as %s\n", tag)
				return "", nil
			}
		}
		revision, branch, err := a.raiseModulesBeforeGate(ctx, repo, cfg, raiseOptions{installGate: &raised})
		if errors.Is(err, errModulesNotRaised) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if revision != "" {
			a.pushRaisedInstallTrunk(repo, cfg, revision, branch)
		}
		return revision, nil
	}
	if hasTicketFolder(repo) {
		r.NoteInstalls = func(installed []tasks.Installed) { a.noteInstalls(repo, installed) }
	}
	r.InstallGate = func(ctx context.Context) error { return a.installGate(ctx, repo, r, raised) }
	if cfg.TestDB != nil {
		r.TestDB = func(ctx context.Context) (tasks.TestDB, error) { return a.testDB(ctx, repo.Root, cfg) }
	}
	r.Service = func(ctx context.Context, action, name string) error {
		return a.serviceAction(ctx, services.New(repo.Root, cfg, r, a.Stdout), ServiceAction(action), name)
	}
	r.ServiceRunning = func(ctx context.Context, name string) (bool, error) {
		return services.New(repo.Root, cfg, r, a.Stdout).IsRunning(ctx, name)
	}
	r.Version = func() (string, bool, error) {
		// r.Repo: a task with an install step may run in a clean clone of
		// HEAD, whose version has no -dirty.
		v, err := describeVersion(r.Repo, cfg)
		if errors.Is(err, errNoCommits) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		return v, true, nil
	}
	return r
}

// pushRaisedInstallTrunk publishes a dependency commit made by the install
// gate when it advanced the local trunk. A failed push leaves the raise in
// place and is advisory, like other best-effort publication after a raise.
func (a *App) pushRaisedInstallTrunk(repo *gitx.Repo, cfg *config.Config, revision, branch string) {
	warn := func(reason string, args ...any) {
		a.warn("raised modules on branch %s at %s; trunk may be ahead of remote: "+reason, append([]any{branch, revision}, args...)...)
	}
	warnUnpublishedAncestors := func(reason string, args ...any) {
		a.warn("raised modules on branch %s at %s; not pushed: "+reason, append([]any{branch, revision}, args...)...)
	}
	remotes, err := repo.Remotes()
	if err != nil {
		warn("could not resolve remotes: %v", err)
		return
	}
	trunk, err := trunkRef(repo, cfg, "", remotes)
	if err != nil {
		warn("could not determine trunk: %v", err)
		return
	}
	trunkBranch, isBranch, err := worktreeSyncResolvedTrunkBranch(repo, trunk, remotes)
	if err != nil {
		warn("could not resolve trunk branch: %v", err)
		return
	}
	if !isBranch || trunkBranch != branch {
		return
	}
	pushTo, err := pushRemotes(repo, cfg)
	if err != nil {
		warn("could not resolve push remotes: %v", err)
		return
	}
	if len(pushTo) == 0 {
		warn("no push remotes are configured")
		return
	}
	parent, err := repo.Git("rev-parse", "--verify", revision+"^1^{commit}")
	if err != nil {
		warn("could not resolve the raise parent: %v", err)
		return
	}
	parent = strings.TrimSpace(parent)
	for _, remote := range pushTo {
		urls, err := repo.Git("remote", "get-url", "--push", "--all", remote)
		if err != nil {
			warn("could not resolve push URLs for %s: %v", remote, err)
			return
		}
		pushURLs := strings.Fields(urls)
		if len(pushURLs) == 0 {
			warn("no push URL is configured for %s", remote)
			return
		}
		for _, url := range pushURLs {
			out, err := repo.Git("ls-remote", "--heads", url, "refs/heads/"+branch)
			if err != nil {
				warn("could not check branch %s at URL %s: %v", branch, url, err)
				return
			}
			remoteHead := ""
			for line := range strings.SplitSeq(out, "\n") {
				fields := strings.Fields(line)
				if len(fields) == 2 && fields[1] == "refs/heads/"+branch {
					remoteHead = fields[0]
					break
				}
			}
			if remoteHead != parent {
				if remoteHead == "" {
					warnUnpublishedAncestors("URL %s has no branch refs/heads/%s", url, branch)
					return
				}
				if _, err := repo.Git("fetch", "--no-tags", url, remoteHead); err != nil {
					warn("could not fetch branch %s at URL %s for comparison: %v", branch, url, err)
					return
				}
				remoteAhead, err := isAncestorCommit(repo, parent, remoteHead)
				if err != nil {
					warn("could not compare branch %s at URL %s with raise parent: %v", branch, url, err)
					return
				}
				if remoteAhead {
					warnUnpublishedAncestors("remote URL %s is ahead at %s; raise parent is %s. Fetch and reconcile the branch before pushing", url, remoteHead, parent)
					return
				}
				localAhead, err := isAncestorCommit(repo, remoteHead, parent)
				if err != nil {
					warn("could not compare branch %s at URL %s with raise parent: %v", branch, url, err)
					return
				}
				if localAhead {
					warnUnpublishedAncestors("local trunk has commits absent from URL %s at %s; publish them with `git push %q %q`", url, remoteHead, url, branch)
					return
				}
				warnUnpublishedAncestors("URL %s at %s has diverged from raise parent %s; fetch and reconcile the branch before pushing", url, remoteHead, parent)
				return
			}
		}
	}
	err = a.push(repo, pushTo, []string{revision + ":refs/heads/" + branch}, false, true)
	if err != nil {
		warn("push failed: %v", err)
	}
}

func isAncestorCommit(repo *gitx.Repo, ancestor, descendant string) (bool, error) {
	_, err := repo.Git("merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if gitx.ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

// gateForMessage runs the gate of a commit whose message is known: steps find
// it in the file named by GRAFT_COMMIT_MESSAGE_FILE, removed afterwards.
// newTree says that repo is a work tree made for this gate.
func (a *App) gateForMessage(ctx context.Context, repo *gitx.Repo, cfg *config.Config, branch, message, base string, newTree bool) (frozen *activeFreeze, failed []string, retErr error) {
	f, err := os.CreateTemp(repo.GitDir, "GRAFT_COMMIT_MESSAGE.*")
	if err != nil {
		return nil, nil, fmt.Errorf("writing the commit message for the gate: %w", err)
	}
	defer func() {
		if rmErr := os.Remove(f.Name()); rmErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("removing %s: %w", f.Name(), rmErr))
		}
	}()
	if _, err := f.WriteString(message); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("writing %s: %w", f.Name(), err), f.Close())
	}
	if err := f.Close(); err != nil {
		return nil, nil, fmt.Errorf("writing %s: %w", f.Name(), err)
	}
	a.warnStaleWorktreeLinks(repo, cfg)
	if configuredFreezeAdvisory(cfg) {
		frozen, err = a.frozenForBranch(repo, cfg, branch)
		if err != nil && !errors.Is(err, errNoActiveFreeze) {
			return nil, nil, err
		}
	}
	r := a.runner(repo, cfg)
	r.NewTree = newTree
	var baseNote string
	r.GateBase, baseNote = gateBase(repo, cfg, base)
	if baseNote != "" {
		fmt.Fprintln(a.Stdout, baseNote)
	}
	defer r.Close()
	r.Extra = map[string]string{tasks.MessageFileEnv: f.Name()}
	var gateErr error
	if frozen != nil {
		gateErr = r.Unit(ctx, "commit advisory gate", func() error {
			return r.GateWithAdvisory(ctx, func(task string) bool {
				return freezeAdvisory(frozen, task)
			}, func(task string, err error) {
				a.warnFreezeAdvisory(frozen, task, err)
				failed = append(failed, task)
			})
		})
	} else if a.runCommitGate != nil {
		gateErr = a.runCommitGate(ctx, repo, cfg, branch, message)
	} else {
		gateErr = r.Gate(ctx)
	}
	if gateErr != nil {
		return nil, nil, gateErr
	}
	return frozen, failed, nil
}

// markerEnv lets graft's own git commit through the pre-commit hook.
var markerEnv = []string{tasks.MarkerEnv + "=1"}

// ChecksError lists what the staged content checks found.
type ChecksError struct {
	Findings []checks.Finding
	// NoConfig: the repository has no .graft.yaml, so an exception there is
	// not a step ready to take.
	NoConfig bool
}

func (e *ChecksError) Error() string {
	var b strings.Builder
	b.WriteString("staged changes failed the checks:")
	for _, f := range e.Findings {
		b.WriteString("\n  " + f.String())
	}
	// Leaks pass only by graft:leak-ok and leaks.allow; .graft.yaml
	// exceptions belong to the other checks.
	if slices.ContainsFunc(e.Findings, func(f checks.Finding) bool { return f.Leak }) {
		b.WriteString("\nprivate names and terms come from the user config (leaks); rewrite them in neutral words, or mark")
		b.WriteString("\nthe line with graft:leak-ok <reason>, or allow a term everywhere in leaks.allow")
	}
	switch {
	case !slices.ContainsFunc(e.Findings, func(f checks.Finding) bool { return !f.Leak && !f.IgnoredSource }):
	case e.NoConfig:
		b.WriteString("\nfix the files: take the value out of them; this repository has no .graft.yaml, and an exception")
		b.WriteString("\nneeds one with checks.secrets.exceptions (path and reason);")
		b.WriteString("\nto drop a file from the commit: git rm --cached <file> and add it to .gitignore")
	default:
		b.WriteString("\nfix the files, or add an exception with a reason to .graft.yaml (checks.*.exceptions);")
		b.WriteString("\nto drop a file from the commit: git rm --cached <file> and add it to .gitignore")
	}
	if slices.ContainsFunc(e.Findings, func(f checks.Finding) bool { return f.IgnoredSource }) {
		b.WriteString("\nanchor the ignore rule (for example /name) or narrow it; reconcile staged .gitignore files with the work tree")
		if !e.NoConfig {
			b.WriteString("; or add an exception with a reason to checks.ignored_sources.exceptions")
		}
	}
	return b.String()
}

// checksBeforeGate runs the content checks on the index the gate starts with:
// what they refuse no gate step mends, and the gate can wait long for the
// machine. runChecks runs them again on what the gate leaves. A HEAD that moved
// while they ran is said instead of what they found: the files it brought look
// taken back.
func checksBeforeGate(ctx context.Context, repo *gitx.Repo, cfg *config.Config, message, revertBase string, head headState, again string, log io.Writer) error {
	findings, err := contentFindings(ctx, repo, cfg, message, revertBase, log)
	if moved := checkHeadStayed(repo, head, again); moved != nil {
		return moved
	}
	if err != nil {
		return err
	}
	if findings, _ = splitSizes(findings); len(findings) > 0 {
		return &ChecksError{Findings: findings}
	}
	return nil
}

// splitSizes parts the findings that refuse from the files over a size limit,
// which runChecks prints.
func splitSizes(findings []checks.Finding) (refused, sizes []checks.Finding) {
	for _, f := range findings {
		if f.Size {
			sizes = append(sizes, f)
		} else {
			refused = append(refused, f)
		}
	}
	return refused, sizes
}

// runChecks inspects the index: the content checks and the version files
// agreeing with each other.
func runChecks(ctx context.Context, repo *gitx.Repo, cfg *config.Config, message, revertBase string, log io.Writer) error {
	return runChecksTimed(ctx, repo, cfg, message, revertBase, log, nil)
}

func runChecksTimed(ctx context.Context, repo *gitx.Repo, cfg *config.Config, message, revertBase string, log io.Writer, leaksTime func(time.Duration)) error {
	findings, err := contentFindingsTimed(ctx, repo, cfg, message, revertBase, log, leaksTime)
	if err != nil {
		return err
	}
	findings, sizes := splitSizes(findings)
	for _, f := range sizes {
		fmt.Fprintf(log, "graft: large file: %s\n", f)
	}
	drift, err := checks.VersionSync(repo, cfg.Version)
	if err != nil {
		return err
	}
	if findings = append(findings, drift...); len(findings) > 0 {
		return &ChecksError{Findings: findings}
	}
	return nil
}

// contentFindings inspects the index: secrets, binaries and sizes in the
// changed files, what they take back, and in a public repository, the user's
// private names in the added lines and in message. revertBase is what the
// revert check holds the index to (checks.Reverts).
func contentFindings(ctx context.Context, repo *gitx.Repo, cfg *config.Config, message, revertBase string, log io.Writer) ([]checks.Finding, error) {
	return contentFindingsTimed(ctx, repo, cfg, message, revertBase, log, nil)
}

func contentFindingsTimed(ctx context.Context, repo *gitx.Repo, cfg *config.Config, message, revertBase string, log io.Writer, leaksTime func(time.Duration)) ([]checks.Finding, error) {
	staged, err := checks.Staged(repo)
	if err != nil {
		return nil, err
	}
	var findings []checks.Finding
	if cfg.Checks.Secrets.IsEnabled() {
		findings = append(findings, checks.Secrets(staged, cfg.Checks.Secrets)...)
	}
	if cfg.Checks.LargeFiles.IsEnabled() {
		findings = append(findings, checks.LargeFiles(staged, cfg.Checks.LargeFiles)...)
	}
	if cfg.Checks.IgnoredSources.IsEnabled() {
		ignored, err := checks.NewIgnoredSources(repo, cfg.Checks.IgnoredSources, staged)
		if err != nil {
			return nil, err
		}
		findings = append(findings, ignored...)
	}
	if cfg.Checks.Reverts.IsEnabled() {
		if message == "" {
			if message, err = machineryMessage(repo); err != nil {
				return nil, err
			}
		}
		back, err := checks.Reverts(repo, cfg.Checks.Reverts, cfg.VersionFiles(), message, revertBase)
		if err != nil {
			return nil, err
		}
		findings = append(findings, back...)
	}
	problems, err := attributionProblems(repo, cfg)
	if err != nil {
		return nil, err
	}
	for _, p := range problems {
		findings = append(findings, checks.Finding{Path: config.FileName, Reason: p})
	}
	ruleFindings, err := flagRuleFindings(repo, cfg)
	if err != nil {
		return nil, err
	}
	findings = append(findings, ruleFindings...)
	leaksStarted := time.Now()
	leakFound, err := leakFindings(ctx, repo, message, log)
	if leaksTime != nil {
		leaksTime(time.Since(leaksStarted))
	}
	if err != nil {
		return nil, err
	}
	return append(findings, leakFound...), nil
}

// machineryMessage is the message of the commit git's machinery is making:
// a rebase's, or a merge's, cherry-pick's or revert's; "" when none is in
// progress.
func machineryMessage(repo *gitx.Repo) (string, error) {
	for _, f := range []string{filepath.Join("rebase-merge", "message"), "MERGE_MSG"} {
		data, err := os.ReadFile(filepath.Join(repo.GitDir, f))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		return string(data), err
	}
	return "", nil
}

// pushRemotes resolves the remotes to publish to and verifies the configured
// ones exist before anything is changed.
func pushRemotes(repo *gitx.Repo, cfg *config.Config) ([]string, error) {
	existing, err := repo.Remotes()
	if err != nil {
		return nil, err
	}
	if len(cfg.Push.Remotes) == 0 {
		return existing, nil
	}
	for _, r := range cfg.Push.Remotes {
		if !slices.Contains(existing, r) {
			return nil, fmt.Errorf("push.remotes names %q, but the repository has no such remote (have: %s)", r, strings.Join(existing, ", "))
		}
	}
	return cfg.Push.Remotes, nil
}

// PushError reports the remotes a push did not reach.
type PushError struct {
	Failed         []string
	Total          int
	Refs           []string
	GitConfig      []string
	Lease          bool
	NoFollowTags   bool
	UpstreamRemote string
	LocalState     string
	Advice         string
}

func (e *PushError) Error() string {
	if e.Advice != "" {
		localState := e.LocalState
		if localState == "" {
			localState = "local refs are kept"
		}
		return fmt.Sprintf("push failed for %d of %d remotes (%s); %s. %s",
			len(e.Failed), e.Total, strings.Join(e.Failed, ", "), localState, e.Advice)
	}
	var retry []string
	for _, r := range e.Failed {
		retry = append(retry, retryPushCommand(r, e.Refs, e.GitConfig, e.Lease, e.NoFollowTags, r == e.UpstreamRemote))
	}
	localState := e.LocalState
	if localState == "" {
		localState = "local refs are kept"
	}
	return fmt.Sprintf("push failed for %d of %d remotes (%s); %s, retry with: %s",
		len(e.Failed), e.Total, strings.Join(e.Failed, ", "), localState, strings.Join(retry, "; "))
}

func retryPushCommand(remote string, refs, gitConfig []string, lease, noFollowTags, setUpstream bool) string {
	args := append([]string{"git"}, gitConfig...)
	push := pushArgs(remote, lease, noFollowTags)
	if setUpstream {
		push = append(push[:len(push)-1], append([]string{"--set-upstream"}, push[len(push)-1:]...)...)
	}
	args = append(args, push...)
	args = append(args, refs...)
	return strings.Join(args, " ")
}

// push publishes refs to every remote at once. A failed remote stops none of
// the others: they still get the commit, and the summary names each one that
// did not.
func (a *App) push(repo *gitx.Repo, remotes, refs []string, lease, noFollowTags bool) error {
	return a.pushWithGitConfig(repo, remotes, refs, nil, lease, noFollowTags)
}

func (a *App) pushWithGitConfig(repo *gitx.Repo, remotes, refs, gitConfig []string, lease, noFollowTags bool) error {
	return a.pushWithUpstreamRemote(repo, remotes, refs, gitConfig, lease, noFollowTags, "")
}

// pushWithUpstreamRemote adds --set-upstream only to the selected remote's
// push, while retaining the failure handling for all remotes.
func (a *App) pushWithUpstreamRemote(repo *gitx.Repo, remotes, refs, gitConfig []string, lease, noFollowTags bool, upstreamRemote string) error {
	if len(remotes) == 0 {
		a.printf("no remotes configured, nothing pushed")
		return nil
	}
	var pushEnv []string
	if a.checkedLeakToken != "" {
		pushEnv = []string{"GRAFT_LEAKS_CHECKED_COMMIT=" + a.checkedLeakToken}
	}
	pushErrors := a.gitPushAll(repo, remotes, pushEnv, func(remote string) []string {
		push := pushArgs(remote, lease, noFollowTags)
		if remote == upstreamRemote {
			push = append(push[:len(push)-1], append([]string{"--set-upstream"}, push[len(push)-1:]...)...)
		}
		return slices.Concat(gitConfig, push, refs)
	})
	var failed []string
	var failedErrors []error
	for i, err := range pushErrors {
		if err != nil {
			failed = append(failed, remotes[i])
			failedErrors = append(failedErrors, err)
		}
	}
	if len(failed) > 0 {
		pushErr := &PushError{Failed: failed, Total: len(remotes), Refs: refs, GitConfig: gitConfig, Lease: lease, NoFollowTags: noFollowTags, UpstreamRemote: upstreamRemote}
		advice, adviceErr := rebasedUpstreamPushAdvice(repo, failed, failedErrors, refs, gitConfig, lease, noFollowTags, upstreamRemote)
		if adviceErr != nil {
			fmt.Fprintf(a.Stderr, "graft: could not check the failed push's upstream history: %v\n", adviceErr)
		}
		if advice != "" {
			pushErr.Advice = advice
		}
		return pushErr
	}
	return nil
}

var pushSlowAfter = 60 * time.Second

// gitPushAll pushes to every remote at once and returns their errors in the
// order of remotes. A remote that shares a push URL with an earlier one waits
// for it: two pushes of one ref to one repository refuse each other. Each
// result is told as it comes, by this goroutine alone. A slow push is left
// running and reported once after a minute.
func (a *App) gitPushAll(repo *gitx.Repo, remotes, env []string, args func(remote string) []string) []error {
	type result struct {
		remote int
		err    error
	}
	started := time.Now()
	results := make(chan result, len(remotes))
	earlier := samePushURL(repo, remotes)
	pushed := make([]chan struct{}, len(remotes))
	for i := range pushed {
		pushed[i] = make(chan struct{})
	}
	for i, remote := range remotes {
		go func() {
			defer close(pushed[i])
			for _, j := range earlier[i] {
				<-pushed[j]
			}
			_, err := repo.GitEnv(env, args(remote)...)
			results <- result{i, err}
		}()
	}
	timer := time.NewTimer(pushSlowAfter)
	defer timer.Stop()
	errs := make([]error, len(remotes))
	done := make([]bool, len(remotes))
	for left := len(remotes); left > 0; {
		select {
		case r := <-results:
			left--
			done[r.remote], errs[r.remote] = true, r.err
			remote := remotes[r.remote]
			a.recordLightStep("push "+remote, time.Since(started))
			if r.err != nil {
				fmt.Fprintf(a.Stderr, "graft: push to %s FAILED: %v\n", remote, r.err)
			} else {
				a.printf("pushed to %s", remote)
			}
		case <-timer.C:
			for i, remote := range remotes {
				if !done[i] {
					fmt.Fprintf(a.Stderr, "graft: push to %s is taking longer than 60s; still waiting\n", remote)
				}
			}
		}
	}
	return errs
}

// samePushURL returns, for each remote, the earlier ones that share a push
// URL with it. A remote whose URLs git cannot name shares none: its push tells
// the error.
func samePushURL(repo *gitx.Repo, remotes []string) [][]int {
	earlier := make([][]int, len(remotes))
	if len(remotes) < 2 {
		return earlier
	}
	seen := map[string][]int{}
	for i, remote := range remotes {
		out, err := repo.Git("remote", "get-url", "--push", "--all", remote)
		if err != nil { //nolint:silent-error-handling // The push for this remote reports lookup failures itself.
			continue
		}
		for url := range strings.Lines(out) {
			earlier[i] = append(earlier[i], seen[url]...)
			seen[url] = append(seen[url], i)
		}
	}
	return earlier
}

// rebasedUpstreamPushAdvice replaces the generic retry command only for
// rejected branches whose current tips descend from an earlier local branch
// tip recorded in that branch's reflog.
func rebasedUpstreamPushAdvice(repo *gitx.Repo, failed []string, failures []error, refs, gitConfig []string, lease, noFollowTags bool, setUpstreamRemote string) (string, error) {
	if len(failed) == 0 || len(failed) != len(failures) || !slices.Contains(refs, "HEAD") {
		return "", nil
	}
	branch, err := repo.Branch()
	if err != nil {
		return "", err
	}
	upstreamRemote, upstreamBranch, _, err := worktreeBranchUpstream(repo, branch)
	if err != nil {
		return "", err
	}
	if upstreamRemote == "" || upstreamBranch != branch {
		return "", nil
	}
	actions := make(map[string]string, len(failed))
	var checkErrors []error
	for i, remote := range failed {
		if !pushWasNonFastForward(failures[i]) {
			continue
		}
		trackingRef := "refs/remotes/" + remote + "/" + branch
		fetchSpec := "+refs/heads/" + branch + ":" + trackingRef
		if _, err := repo.Git("fetch", "--quiet", remote, fetchSpec); err != nil {
			checkErrors = append(checkErrors, fmt.Errorf("fetching %s/%s for reflog check: %w", remote, branch, err))
			continue
		}
		staleTip, err := repo.Git("rev-parse", "--verify", trackingRef)
		if err != nil {
			checkErrors = append(checkErrors, fmt.Errorf("reading fetched tip %s: %w", trackingRef, err))
			continue
		}
		staleTip = strings.TrimSpace(staleTip)
		included, err := repo.IsAncestor(staleTip, "HEAD")
		if err != nil {
			checkErrors = append(checkErrors, fmt.Errorf("checking whether %s is already in HEAD: %w", trackingRef, err))
			continue
		}
		if included {
			continue
		}
		owned, err := branchReflogContains(repo, branch, staleTip)
		if err != nil {
			checkErrors = append(checkErrors, fmt.Errorf("checking %s against branch reflog: %w", trackingRef, err))
			continue
		}
		if !owned {
			continue
		}
		if remote == upstreamRemote {
			actions[remote] = remote + ": run `graft worktree sync --push`"
			continue
		}
		actions[remote] = fmt.Sprintf("%s: run `git push --force-with-lease=refs/heads/%s:%s %s HEAD:refs/heads/%s`", remote, branch, staleTip, remote, branch)
	}
	if len(actions) == 0 {
		return "", errors.Join(checkErrors...)
	}
	perRemote := make([]string, 0, len(failed))
	for _, remote := range failed {
		if action, ok := actions[remote]; ok {
			perRemote = append(perRemote, action)
			continue
		}
		perRemote = append(perRemote, remote+": retry with `"+retryPushCommand(remote, refs, gitConfig, lease, noFollowTags, remote == setUpstreamRemote)+"`")
	}
	return "handle each rejected remote: " + strings.Join(perRemote, "; "), errors.Join(checkErrors...)
}

func pushWasNonFastForward(err error) bool {
	gerr, ok := errors.AsType[*gitx.Error](err)
	return ok && (strings.Contains(gerr.Stderr, "non-fast-forward") || strings.Contains(gerr.Stderr, "fetch first"))
}

func worktreeBranchUpstream(repo *gitx.Repo, branch string) (remote, remoteBranch, trackingRef string, err error) {
	out, err := repo.Git("for-each-ref", "--format=%(upstream:remotename) %(upstream:remoteref) %(upstream)", "refs/heads/"+branch)
	if err != nil {
		return "", "", "", err
	}
	fields := strings.Fields(out)
	if len(fields) != 3 {
		return "", "", "", nil
	}
	remote = fields[0]
	trackingRef = fields[2]
	remoteBranch, ok := strings.CutPrefix(fields[1], "refs/heads/")
	if !ok || remote == "." {
		return "", "", "", nil
	}
	return remote, remoteBranch, trackingRef, nil
}

// branchReflogContains reports whether tip is an ancestor of a prior local
// value of refs/heads/branch. Patch-equivalent commits do not establish origin.
func branchReflogContains(repo *gitx.Repo, branch, tip string) (bool, error) {
	log, err := repo.Git("reflog", "show", "--format=%H", "refs/heads/"+branch)
	if err != nil {
		return false, err
	}
	for oldTip := range strings.FieldsSeq(log) {
		included, err := repo.IsAncestor(tip, oldTip)
		if err != nil {
			return false, err
		}
		if included {
			return true, nil
		}
	}
	return false, nil
}

// pushArgs is git push to remote, with --force-with-lease for a branch that is
// rebased after it was pushed: the push replaces only what this clone last saw.
func pushArgs(remote string, lease, noFollowTags bool) []string {
	args := []string{"push"}
	if noFollowTags {
		args = append(args, "--no-follow-tags")
	}
	if lease {
		args = append(args, "--force-with-lease")
	}
	return append(args, remote)
}

func hasConfiguredFreeze(cfg *config.Config) bool {
	if cfg == nil || cfg.Deploy == nil {
		return false
	}
	for _, target := range cfg.Deploy.Targets {
		if target.Freeze != nil {
			return true
		}
	}
	return false
}

// mergeOrNormalContext tells whether a merge is in progress, which a graft
// commit finishes once its conflicts are resolved, and refuses the other
// operations git can be in the middle of.
func mergeOrNormalContext(repo *gitx.Repo) (bool, error) {
	ctx, err := hooks.Detect(repo.GitDir)
	if err != nil || ctx == hooks.Normal {
		return false, err
	}
	if ctx != hooks.Merge {
		return false, fmt.Errorf("a %s is in progress: finish it with git (the pre-commit hook gates it) or abort it first", ctx)
	}
	out, err := repo.Git("diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return false, err
	}
	if unmerged := strings.Split(strings.TrimRight(out, "\x00"), "\x00"); unmerged[0] != "" {
		return false, fmt.Errorf("the merge has unresolved conflicts in %s: resolve them and git add the files, then graft commit", strings.Join(unmerged, ", "))
	}
	return true, nil
}

// requireNormalContext refuses to start on top of an operation git is in the
// middle of.
func requireNormalContext(repo *gitx.Repo) error {
	ctx, err := hooks.Detect(repo.GitDir)
	if err != nil {
		return err
	}
	if ctx != hooks.Normal {
		return fmt.Errorf("a %s is in progress: finish it with git (the pre-commit hook gates it) or abort it first", ctx)
	}
	return nil
}

var errNothingToCommit = errors.New("nothing to commit: the work tree is clean")
var errGateLeftHead = errors.New("nothing to commit: the gate left the work tree as HEAD has it")
