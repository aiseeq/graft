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

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/gomods"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

var errModulesNotRaised = errors.New("modules were not raised")

type raiseOptions struct {
	alreadyLocked bool
	installGate   *installRaiseGate
}

// Only an install can consume the gate of its own dependency update.
type installRaiseGate struct {
	head, base, inputs string
	findings           string // what the gate printed without failing
}

// installGateKey gives an empty key with no error for a checkout that cannot
// share its gate, and an error when the key could not be worked out.
func installGateKey(ctx context.Context, r *tasks.Runner, base string) (installRaiseGate, error) {
	if err := gatePassEligible(ctx, r.Repo); err != nil {
		if errors.Is(err, errGatePassIneligible) {
			return installRaiseGate{}, nil
		}
		return installRaiseGate{}, err
	}
	inputs, err := gateInputsDigest(ctx, r)
	if err != nil {
		return installRaiseGate{}, fmt.Errorf("digesting gate inputs: %w", err)
	}
	head, err := cleanGateHead(r.Repo, r.Config)
	if err != nil {
		return installRaiseGate{}, err
	}
	return installRaiseGate{head: head, base: base, inputs: inputs}, nil
}

// raiseModulesBeforeGate builds a dependency update as a commit in a detached
// worktree, gates it, then fast-forwards the caller's checkout to that commit.
func (a *App) raiseModulesBeforeGate(ctx context.Context, repo *gitx.Repo, cfg *config.Config, opts raiseOptions) (revision, branch string, err error) {
	revision, branch, err = a.raiseModules(ctx, repo, cfg, opts)
	if err != nil {
		if ctx.Err() != nil {
			return revision, branch, err
		}
		if revision != "" {
			var releaseErr *lockReleaseError
			if errors.As(err, &releaseErr) {
				fmt.Fprintf(a.Stderr, "graft: warning: modules raised on branch %s at %s, but releasing the lock failed: %v\n", branch, revision, err)
				return revision, branch, nil
			}
			fmt.Fprintf(a.Stderr, "graft: modules not raised: %v\n", err)
			return revision, branch, err
		}
		fmt.Fprintf(a.Stderr, "graft: modules not raised: %v\n", err)
		return "", "", errModulesNotRaised
	}
	if revision == "" && shouldReportNoNewModuleVersions(cfg, branch) {
		fmt.Fprintln(a.Stderr, "graft: modules not raised: no newer module versions found")
	}
	return revision, branch, nil
}

func shouldReportNoNewModuleVersions(cfg *config.Config, branch string) bool {
	settings, err := userconfig.ModulesSettings()
	if err != nil || (len(settings.Latest) == 0 && !settings.ForeignGo) {
		return false
	}
	return modulesHeldBy(cfg, branch) == ""
}

func (a *App) raiseModules(ctx context.Context, repo *gitx.Repo, cfg *config.Config, opts raiseOptions) (revision, advanced string, raiseErr error) {
	branch, head, needed, err := moduleRaiseBase(ctx, repo)
	if err != nil || !needed {
		return "", "", err
	}
	tmp, err := os.MkdirTemp("", "graft-raise-*")
	if err != nil {
		return "", "", fmt.Errorf("creating temporary directory: %w", err)
	}
	wtPath := filepath.Join(tmp, "worktree")
	added := false
	defer func() {
		if added {
			if _, e := repo.Git("worktree", "remove", "--force", wtPath); e != nil {
				fmt.Fprintf(a.Stderr, "graft: %s not removed: %v\n", wtPath, e)
			}
		}
		if e := os.RemoveAll(tmp); e != nil {
			fmt.Fprintf(a.Stderr, "graft: %s not removed: %v\n", tmp, e)
		}
	}()
	if _, err := repo.Git("worktree", "add", "--detach", "--quiet", wtPath, head); err != nil {
		return "", "", fmt.Errorf("creating temporary worktree: %w", err)
	}
	added = true
	w, err := gitx.Open(wtPath)
	if err != nil {
		return "", "", fmt.Errorf("opening temporary worktree: %w", err)
	}
	restoreBranch, err := loadgate.WorkForBranch(branch)
	if err != nil {
		return "", "", err
	}
	defer func() { raiseErr = errors.Join(raiseErr, restoreBranch()) }()
	r, changed, err := a.commitRaise(ctx, w, cfg, branch)
	if err != nil || !changed {
		return "", "", err
	}
	install := opts.installGate
	if install != nil {
		// The gate of the update is reused only when the checkout's own gate
		// would take the same base; otherwise it runs as an ordinary gate. Off
		// a branch point the checkout takes the version tag before the update,
		// as this worktree does.
		if branchBase, _, found := branchGateBase(repo, cfg, head); found {
			if rawBase, _ := gateBase(w, cfg, ""); rawBase != branchBase {
				install = nil
			}
		}
	}
	if err := a.gateRaisedModules(ctx, w, wtPath, r, install); err != nil {
		return "", "", err
	}
	var advancedRevision, advancedBranch string
	advance := func() error {
		var advanceErr error
		advancedRevision, advancedBranch, advanceErr = advanceRaisedModules(repo, head, branch, r, a.Stderr)
		return advanceErr
	}
	if opts.alreadyLocked {
		err = advance()
	} else if err = raiseStillFits(repo, head, branch); err == nil { // the lock can take long
		err = a.withLock(ctx, repoLock(repo), cfg, "dependency update", advance)
	}
	if err != nil {
		return advancedRevision, advancedBranch, err
	}
	return advancedRevision, advancedBranch, nil
}

func moduleRaiseBase(ctx context.Context, repo *gitx.Repo) (branch, head string, needed bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", "", false, err
	}
	settings, err := userconfig.ModulesSettings()
	if err != nil {
		return "", "", false, err
	}
	if len(settings.Latest) == 0 && !settings.ForeignGo {
		return "", "", false, nil
	}
	if held, err := modulesHoldEnabled(); err != nil {
		return "", "", false, err
	} else if held {
		return "", "", false, errors.New("held by GRAFT_MODULES_HOLD")
	}
	branch, err = repo.Branch()
	if err != nil && !errors.Is(err, gitx.ErrDetachedHead) {
		return "", "", false, fmt.Errorf("reading branch: %w", err)
	}
	if err := gomods.CheckLocalReplacesOutsideRoot(repo); err != nil {
		return "", "", false, err
	}
	h, err := repo.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", false, fmt.Errorf("reading HEAD: %w", err)
	}
	return branch, strings.TrimSpace(h), true, nil
}

func (a *App) commitRaise(ctx context.Context, w *gitx.Repo, cfg *config.Config, branch string) (string, bool, error) {
	if err := a.raiseOwnModules(ctx, w, cfg, branch); err != nil {
		return "", false, err
	}
	files, err := w.ChangedFiles()
	if err != nil {
		return "", false, fmt.Errorf("listing raised files: %w", err)
	}
	if len(files) == 0 {
		return "", false, nil
	}
	slices.Sort(files)
	moduleRoots, err := raisedModuleRoots(w)
	if err != nil {
		return "", false, err
	}
	var disallowed []string
	for _, name := range files {
		if !allowedRaisedPath(name, moduleRoots) {
			disallowed = append(disallowed, name)
		}
	}
	if len(disallowed) > 0 {
		return "", false, fmt.Errorf("raise changed unexpected files: %s", strings.Join(disallowed, ", "))
	}
	r, err := commitRaisedModules(w, files)
	if err != nil {
		return "", false, err
	}
	return r, true, nil
}

func commitRaisedModules(w *gitx.Repo, files []string) (string, error) {
	args := append([]string{"add", "--"}, files...)
	if _, err := w.Git(args...); err != nil {
		return "", fmt.Errorf("staging raised files: %w", err)
	}
	body := raiseSubject + "\n\n" + strings.Join(files, "\n")
	if _, err := w.GitInput(strings.NewReader(body), markerEnv, "commit", "-F", "-"); err != nil {
		return "", fmt.Errorf("committing raised modules: %w", err)
	}
	r, err := w.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("reading raise commit: %w", err)
	}
	return strings.TrimSpace(r), nil
}

// gateRaisedModules gates the raise in its work tree by the config of the raise:
// the checkout may have an edited one.
func (a *App) gateRaisedModules(ctx context.Context, w *gitx.Repo, wtPath, revision string, install *installRaiseGate) error {
	cfg, err := config.Load(wtPath)
	if err != nil {
		return fmt.Errorf("build(deps) %s: %w", revision, err)
	}
	internal := a.runner(w, cfg)
	defer func() { _ = internal.Close() }()
	waited, err := internal.WaitGateRush(ctx)
	if err != nil {
		return err
	}
	if waited {
		_ = internal.Close()
		w, err = gitx.Open(wtPath)
		if err != nil {
			return err
		}
		internal = a.runner(w, cfg)
	}
	internal.GateBase, _ = gateBase(w, cfg, "")
	if install != nil {
		internal.NoCache = true
		key, err := installGateKey(ctx, internal, internal.GateBase)
		if err != nil {
			fmt.Fprintf(a.Stderr, "graft: install: the module raise gate will not cover the install: %v\n", err)
		}
		*install = key
	}
	if err := a.recordCommitGate(ctx, w, cfg, internal, func() error { return internal.Gate(ctx) }); err != nil {
		return fmt.Errorf("build(deps) %s fails the gate: %w", revision, err)
	}
	if install != nil {
		install.findings = internal.GateFindings()
		// Generated gate outputs would be left behind in this worktree.
		left, err := leftIgnoredFiles(w)
		if err != nil {
			fmt.Fprintf(a.Stderr, "graft: install: the module raise gate will not cover the install: %v\n", err)
		}
		head, headErr := cleanGateHead(w, cfg)
		if headErr != nil {
			fmt.Fprintf(a.Stderr, "graft: install: the module raise gate will not cover the install: %v\n", headErr)
		}
		if err != nil || headErr != nil || left || head != revision {
			*install = installRaiseGate{}
		}
	}
	return nil
}

// raiseStillFits refuses a raise made for head of branch when the checkout has
// moved from there.
func raiseStillFits(repo *gitx.Repo, head, branch string) error {
	currentBranch, err := repo.Git("symbolic-ref", "--quiet", "--short", "HEAD")
	if gitx.ExitCode(err) == 1 {
		currentBranch = ""
	} else if err != nil {
		return fmt.Errorf("reading current branch: %w", err)
	}
	if strings.TrimSpace(currentBranch) != branch {
		return fmt.Errorf("the branch changed during the raise (was %q, now %q)", branch, strings.TrimSpace(currentBranch))
	}
	current, err := repo.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("reading HEAD: %w", err)
	}
	if strings.TrimSpace(current) != head {
		return errors.New("the tree changed during the raise")
	}
	return nil
}

func advanceRaisedModules(repo *gitx.Repo, head, branch, revision string, warnings io.Writer) (string, string, error) {
	if err := raiseStillFits(repo, head, branch); err != nil {
		return "", "", err
	}
	changed, err := repo.Git("diff", "--name-only", "--no-renames", "-z", head, revision, "--")
	if err != nil {
		return "", "", fmt.Errorf("listing paths changed by raised modules: %w", err)
	}
	dirty, err := repo.Git("diff", "--name-only", "-z", "HEAD", "--")
	if err != nil {
		return "", "", fmt.Errorf("listing modified paths: %w", err)
	}
	untracked, err := repo.Git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", "", fmt.Errorf("listing untracked paths: %w", err)
	}
	changedSet := make(map[string]struct{})
	for name := range strings.SplitSeq(changed, "\x00") {
		if name != "" {
			changedSet[filepath.ToSlash(name)] = struct{}{}
		}
	}
	var overlap []string
	dirtySet := make(map[string]struct{})
	for _, names := range []string{dirty, untracked} {
		for name := range strings.SplitSeq(names, "\x00") {
			if name == "" {
				continue
			}
			name = filepath.ToSlash(name)
			if _, seen := dirtySet[name]; seen {
				continue
			}
			dirtySet[name] = struct{}{}
			if _, ok := changedSet[name]; ok {
				overlap = append(overlap, name)
			}
		}
	}
	if len(overlap) > 0 {
		slices.Sort(overlap)
		return "", "", fmt.Errorf("local changes overlap paths changed by the raise: %s", strings.Join(overlap, ", "))
	}
	if _, err := repo.GitEnv(markerEnv, "merge", "--ff-only", "--no-overwrite-ignore", revision); err != nil {
		return "", "", fmt.Errorf("advancing to raised modules: %w", err)
	}
	if _, err := repo.Git("update-ref", raiseOriginRef(revision), revision); err != nil {
		if warnings == nil {
			warnings = io.Discard
		}
		fmt.Fprintf(warnings, "graft: warning: raised modules advanced to %s but provenance ref was not recorded: %v\n", revision, err)
	}
	return revision, branch, nil
}

func raisedModuleRoots(repo *gitx.Repo) ([]string, error) {
	files, err := repo.Git("ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("listing raised modules: %w", err)
	}
	var roots []string
	for name := range strings.SplitSeq(files, "\x00") {
		if isRaiseModuleFile(name) {
			roots = append(roots, filepath.ToSlash(filepath.Dir(name)))
		}
	}
	return roots, nil
}

func allowedRaisedPath(name string, moduleRoots []string) bool {
	name = filepath.ToSlash(name)
	if name == "go.work.sum" {
		return true
	}
	for _, root := range moduleRoots {
		prefix := ""
		if root != "." {
			prefix = strings.TrimSuffix(root, "/") + "/"
		}
		rel := strings.TrimPrefix(name, prefix)
		if rel == name && prefix != "" {
			continue
		}
		if rel == "go.mod" || rel == "go.sum" || rel == "package.json" || rel == "package-lock.json" {
			return true
		}
		if strings.HasPrefix(rel, "vendor/") {
			return true
		}
	}
	return false
}
