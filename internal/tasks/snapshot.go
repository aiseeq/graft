package tasks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/akit/v2/gitroot"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/gomods"
)

// clonePattern names the temporary directories of the clean clones.
const clonePattern = "graft-install-"

// cloneOwnerFile, in a clone's directory, is locked (flock) by the graft
// using it, and the reaper of every step gets the locked descriptor
// (proc.HoldInReaper), the command below it not, and so does the client of a
// step on remote_heavy's host: the lock lives while graft
// or a reaper does, one that outlives graft killed under it (SIGKILL,
// SIGTERM in a deploy, which does not catch it) included, but not with a
// daemon the step left. With the last of them gone the next clone removes
// the directory.
const cloneOwnerFile = ".graft-owner.lock"

// cloneOwnerGrace keeps a sweep off a directory whose owner may still be
// between creating its lock file and taking the lock.
const cloneOwnerGrace = time.Minute

type installSnapshot struct {
	root, path, head string
	main             *gitx.Repo // the work tree the clone stands in for
	owner            *os.File
	remove           func() error
	cfg              *config.Config
	done             map[string]bool
}

type installSnapshots struct {
	mu       sync.Mutex
	snapshot *installSnapshot
}

// installTreeContextKey marks what runs below an install task, whose tree,
// the clean clone or the main one, is chosen already.
type installTreeContextKey struct{}

// hasInstallStep says whether the task's own steps install files.
func hasInstallStep(t *config.Task) bool {
	return slices.ContainsFunc(t.Run, func(s config.Step) bool { return s.Install != nil })
}

// hasInstallInGraph reports whether a task, any dependency, or any nested
// task step installs a file.
func hasInstallInGraph(cfg *config.Config, name string) bool {
	return taskInGraph(cfg, name, hasInstallStep)
}

// releasesInGraph reports whether a task, any dependency, or any task its
// steps start runs graft release, which tags and pushes the main tree.
func releasesInGraph(cfg *config.Config, name string) bool {
	return taskInGraph(cfg, name, func(t *config.Task) bool { return slices.ContainsFunc(t.Run, runsRelease) })
}

// startsInstallInGraph reports whether a step of a task, any dependency or
// any nested task runs an install task by a graft command: that graft would
// take the clean clone for the main tree and not see a later commit.
func startsInstallInGraph(cfg *config.Config, name string) bool {
	return taskInGraph(cfg, name, func(t *config.Task) bool {
		return slices.ContainsFunc(t.Run, func(s config.Step) bool {
			return slices.ContainsFunc(cfg.GraftTasks(s), func(inner string) bool { return hasInstallInGraph(cfg, inner) })
		})
	})
}

// runsRelease finds graft release in a step: its argv, or one command of its
// shell text.
func runsRelease(s config.Step) bool {
	if s.Shell == "" {
		return namesRelease(s.Argv)
	}
	for line := range strings.Lines(strings.ReplaceAll(s.Shell, "\\\n", " ")) {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, command := range strings.FieldsFunc(line, func(c rune) bool { return strings.ContainsRune("`();&|", c) }) {
			if namesRelease(strings.FieldsFunc(command, func(c rune) bool { return unicode.IsSpace(c) || c == '\'' || c == '"' })) {
				return true
			}
		}
	}
	return false
}

// namesRelease reports whether the words hold graft and then release, with
// nothing but options between them.
func namesRelease(words []string) bool {
	for i, word := range words {
		if filepath.Base(word) != "graft" {
			continue
		}
		for rest := words[i+1:]; len(rest) > 0; rest = rest[1:] {
			if rest[0] == "release" {
				return true
			}
			if !strings.HasPrefix(rest[0], "-") {
				break
			}
			if rest[0] == "-C" && len(rest) > 1 { // its directory follows
				rest = rest[1:]
			}
		}
	}
	return false
}

func taskInGraph(cfg *config.Config, name string, match func(*config.Task) bool) bool {
	seen := make(map[string]bool)
	var visit func(string) bool
	visit = func(name string) bool {
		if seen[name] {
			return false
		}
		seen[name] = true
		t := cfg.Tasks[name]
		if t == nil {
			return false
		}
		if match(t) || slices.ContainsFunc(t.Deps, visit) {
			return true
		}
		for _, step := range t.Run {
			if step.Task != "" && visit(step.Task) || slices.ContainsFunc(cfg.GraftTasks(step), visit) {
				return true
			}
		}
		return false
	}
	return visit(name)
}

// enterInstallSnapshot runs a task with its own install step in a clean clone
// of one commit: HEAD when the first of them starts, once InstallPrepare has
// raised the modules. The gate, the deps and the steps then see that commit
// alone, whatever is written to the tree or merged into its branch meanwhile,
// and later install tasks of this runner take the same clone; only a raise of
// their own replaces it. A clone and not a linked worktree: go build stamps
// vcs.revision only where .git is a directory, so the binary passes
// prepareInstall's revision check honestly. The tasks are the clone's
// .graft.yaml. Files git ignores (generated ones, .env, worktree.copy) are
// not in the clone, and Close removes it.
//
// The task stays in the main tree, where a changed HEAD or tree refuses the
// install after the gate, when a clean tree cannot be cloned faithfully
// (noCloneReason, a local replace outside the root, a linked worktree, whose
// Go binaries prepareInstall refuses) or the task runs graft release. With
// uncommitted changes a tree that cannot be cloned is refused before the gate.
func (r *Runner) enterInstallSnapshot(ctx context.Context, name string) (leave func(error) error, err error) {
	repo, err := r.repo()
	if err != nil {
		return nil, fmt.Errorf("install: opening repository: %w", err)
	}
	hasHead, err := repo.HasHead()
	if err != nil {
		return nil, fmt.Errorf("install: reading HEAD: %w", err)
	}
	inTree := ""
	if hasHead {
		if inTree, err = r.installInTree(repo, name); err != nil {
			return nil, err
		}
	}
	raised := ""
	if r.InstallPrepare != nil && r.Config.Tasks[name].Verify == config.VerifyFull {
		// A raise makes and gates a commit no full run has seen.
		fmt.Fprintf(r.Stderr, "graft: %s: modules not raised: verify: full installs the tree the full run passed on\n", name)
	} else if r.InstallPrepare != nil {
		if raised, err = r.InstallPrepare(r.waitsContext(ctx)); err != nil {
			return nil, err
		}
	}
	if !hasHead {
		return func(err error) error { return err }, nil
	}
	if inTree != "" {
		fmt.Fprintf(r.Stderr, "graft: %s: installs from the main tree, not from a clean clone: %s; a commit or an edit made meanwhile refuses the install\n", name, inTree)
		return func(err error) error { return err }, nil
	}
	r.installSnapshots.mu.Lock()
	leave, err = r.activateInstallSnapshotLocked(ctx, repo, name, raised)
	if err != nil {
		r.installSnapshots.mu.Unlock()
		return nil, err
	}
	return leave, nil
}

// requireInstallVerify refuses an install task with verify: full while a task
// of verify.full has no passing full run on what gets installed: the clean
// clone, or the main tree of an install that stays there. The clone has the
// commit alone, so the inputs the tasks declare outside Git are read in the
// main tree, where the runs were made.
func (r *Runner) requireInstallVerify(ctx context.Context, name string, t *config.Task) error {
	if t.Verify != config.VerifyFull {
		return nil
	}
	where := "this tree"
	if r.snapshot != nil {
		where = "HEAD " + shortRevision(r.snapshot.head)
		r.inputRoot = r.snapshot.main.Root
		defer func() { r.inputRoot = "" }()
	}
	missing, err := r.fullMissing(ctx, true)
	if err != nil {
		return fmt.Errorf("%s: looking for full verification: %w", name, err)
	}
	if len(missing) == 0 {
		return nil
	}
	refusal := fmt.Errorf("%s: full verification is missing on %s:\n  %s", name, where, strings.Join(missing, "\n  "))
	if r.snapshot == nil {
		return refusal
	}
	clean, err := r.snapshot.main.IsClean()
	if err != nil {
		return errors.Join(refusal, fmt.Errorf("checking clean tree: %w", err))
	}
	if !clean {
		return fmt.Errorf("%w\nthe work tree has uncommitted changes, which the install leaves out: commit or clean the tree first", refusal)
	}
	return refusal
}

// installInTree is why the install task runs in the main tree, "" for a
// clean clone.
func (r *Runner) installInTree(repo *gitx.Repo, name string) (string, error) {
	clean, err := repo.IsClean()
	if err != nil {
		return "", fmt.Errorf("install: checking clean tree: %w", err)
	}
	if clean && releasesInGraph(r.Config, name) {
		return "it runs graft release", nil
	}
	if clean && startsInstallInGraph(r.Config, name) {
		return "one of its steps starts an install task by itself", nil
	}
	r.installSnapshots.mu.Lock()
	pinned := r.installSnapshots.snapshot != nil
	r.installSnapshots.mu.Unlock()
	if pinned {
		return "", nil
	}
	why, err := noCloneReason(repo)
	if err != nil {
		return "", fmt.Errorf("install: checking clean clone: %w", err)
	}
	if why == "" {
		if err := gomods.CheckLocalReplacesOutsideRoot(repo); err != nil {
			why = err.Error()
		} else if filepath.Clean(repo.GitDir) != filepath.Clean(repo.CommonDir) {
			why = "linked worktree"
		}
	}
	if why != "" && !clean {
		return "", fmt.Errorf("install: the tree has uncommitted changes and HEAD cannot be built in a clean clone: %s; commit or clean the tree", why)
	}
	return why, nil
}

// newInstallSnapshot clones the raised commit, or HEAD without one.
func (r *Runner) newInstallSnapshot(ctx context.Context, repo *gitx.Repo, name, head string) (*installSnapshot, error) {
	if head == "" {
		out, err := repo.Git("rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return nil, fmt.Errorf("install: reading HEAD: %w", err)
		}
		head = strings.TrimSpace(out)
	}
	sweepClones(r.Stderr)
	root, owner, remove, err := cloneHead(ctx, repo, head)
	if err != nil {
		return nil, fmt.Errorf("install: a clean clone of HEAD %s: %w", shortRevision(head), err)
	}
	cfg, err := config.Load(root)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("install: the clean clone of HEAD %s: %w", shortRevision(head), err), remove())
	}
	fmt.Fprintf(r.Stderr, "graft: %s: building HEAD %s in a clean clone (what its steps write there goes with it)\n", name, shortRevision(head))
	return &installSnapshot{root: root, path: filepath.Dir(root), head: head, main: repo, owner: owner, remove: remove, cfg: cfg, done: map[string]bool{}}, nil
}

// activateInstallSnapshotLocked points the runner at the retained clone, which it
// makes first when there is none or the modules were raised. The caller holds
// installSnapshots.mu, and leave releases it.
func (r *Runner) activateInstallSnapshotLocked(ctx context.Context, repo *gitx.Repo, name, raised string) (leave func(error) error, err error) {
	snapshot := r.installSnapshots.snapshot
	if snapshot != nil && raised != "" && raised != snapshot.head {
		r.installSnapshots.snapshot = nil
		if err := snapshot.remove(); err != nil {
			return nil, fmt.Errorf("install: removing the clean clone of %s, the commit before the raise: %w", shortRevision(snapshot.head), err)
		}
		snapshot = nil
	}
	if snapshot == nil {
		if snapshot, err = r.newInstallSnapshot(ctx, repo, name, raised); err != nil {
			return nil, err
		}
		r.installSnapshots.snapshot = snapshot
	}
	if snapshot.cfg.Tasks[name] == nil {
		return nil, fmt.Errorf("install: HEAD %s has no task %s", shortRevision(snapshot.head), name)
	}
	// The main tree's golangci-lint cache: the clone's path is new each time.
	r.lookLintCache()
	savedRoot, savedRepo, savedConfig, savedDone, savedVersion := r.Root, r.Repo, r.Config, r.done, r.version
	gitDir := filepath.Join(snapshot.root, ".git")
	// Deps run again in the clone: what they made in the tree is not there.
	// skipsByCache keeps the task cache to those that make nothing.
	r.Root, r.Repo, r.Config, r.done, r.version = snapshot.root, &gitx.Repo{Root: snapshot.root, GitDir: gitDir, CommonDir: gitDir}, snapshot.cfg, snapshot.done, nil
	r.snapshot = snapshot
	return func(err error) error {
		snapshot.done = r.done
		r.Root, r.Repo, r.Config, r.done, r.version = savedRoot, savedRepo, savedConfig, savedDone, savedVersion
		r.snapshot = nil
		if err != nil {
			err = fmt.Errorf("%w (task %s ran in a clean clone of HEAD %s, without the uncommitted changes and the files git ignores, generated ones, .env and worktree.copy among them: commit what it needs or make it in a dep)", err, name, shortRevision(snapshot.head))
		}
		r.installSnapshots.mu.Unlock()
		return err
	}, nil
}

// noCloneReason is why a plain clone of HEAD would not build what the tree
// at HEAD builds, "" when it would: a .graft.yaml with uncommitted changes
// (the tasks would not be the tree's), submodules or LFS files at HEAD, which
// the clone does not fetch, a shallow repository or a sparse checkout.
func noCloneReason(repo *gitx.Repo) (string, error) {
	status, err := repo.Git("status", "--porcelain", "--untracked-files=normal", "--", config.FileName)
	if err != nil {
		return "", fmt.Errorf("checking %s: %w", config.FileName, err)
	}
	if strings.TrimSpace(status) != "" {
		return config.FileName + " has uncommitted changes, so its tasks are not HEAD's", nil
	}
	modules, err := repo.Git("ls-tree", "--name-only", "HEAD", "--", ".gitmodules")
	if err != nil {
		return "", fmt.Errorf("looking for submodules: %w", err)
	}
	if strings.TrimSpace(modules) != "" {
		return "it has submodules (.gitmodules), which a clone does not fetch", nil
	}
	lfs, err := repo.Git("grep", "-l", "-e", "filter=lfs", "HEAD", "--", ".gitattributes", ":(glob)**/.gitattributes")
	if err != nil && gitx.ExitCode(err) != 1 {
		return "", fmt.Errorf("looking for LFS files: %w", err)
	}
	if strings.TrimSpace(lfs) != "" {
		return "it has LFS files (filter=lfs in .gitattributes), which a clone does not fetch", nil
	}
	shallow, err := repo.Git("rev-parse", "--is-shallow-repository")
	if err != nil {
		return "", fmt.Errorf("checking for a shallow repository: %w", err)
	}
	if strings.TrimSpace(shallow) == "true" {
		return "the repository is shallow", nil
	}
	sparse, err := repo.Git("config", "--type=bool", "--default=false", "core.sparseCheckout")
	if err != nil {
		return "", fmt.Errorf("checking for a sparse checkout: %w", err)
	}
	if strings.TrimSpace(sparse) == "true" {
		return "the work tree is a sparse checkout", nil
	}
	return "", nil
}

// cloneHead checks head out detached in a local clone of repo under a new
// temporary directory, whose owner file it locks and returns open; remove
// deletes the directory and closes the file, which lets the lock go once no
// step holds it any more. The clone has its own objects, hard links
// or, on another file system, copies: a prune of the repository cannot take
// them away mid-build. Its directory has the tree's name: a build may read
// it.
func cloneHead(ctx context.Context, repo *gitx.Repo, head string) (root string, owner *os.File, remove func() error, err error) {
	return cloneHeadWithGit(ctx, repo, head, runCloneGit)
}

func cloneHeadWithGit(ctx context.Context, repo *gitx.Repo, head string, runGit func(context.Context, string, ...string) error) (root string, owner *os.File, remove func() error, err error) {
	if err := ctx.Err(); err != nil {
		return "", nil, nil, err
	}
	parent, err := os.MkdirTemp("", clonePattern)
	if err != nil {
		return "", nil, nil, fmt.Errorf("a temporary directory: %w", err)
	}
	owner, err = os.OpenFile(filepath.Join(parent, cloneOwnerFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return "", nil, nil, errors.Join(fmt.Errorf("the owner file of the clean clone: %w", err), os.RemoveAll(parent))
	}
	remove = func() error {
		var errs []error
		if err := os.RemoveAll(parent); err != nil {
			errs = append(errs, fmt.Errorf("removing the clean clone %s: %w", parent, err))
		}
		if err := owner.Close(); err != nil {
			errs = append(errs, fmt.Errorf("releasing the clean clone %s: %w", parent, err))
		}
		return errors.Join(errs...)
	}
	if err := filelock.TryLockFile(owner, filelock.Exclusive); err != nil {
		return "", nil, nil, errors.Join(fmt.Errorf("locking %s: %w", owner.Name(), err), remove())
	}
	root = filepath.Join(parent, filepath.Base(repo.Root))
	// No hooks: a global core.hooksPath would run them on the checkout.
	noHooks := []string{"-c", "core.hooksPath=" + os.DevNull}
	clone := func(how string) error {
		return runGit(ctx, parent, append(noHooks, "clone", "--quiet", how, "--no-checkout", "--", repo.Root, root)...)
	}
	// Hard links where they can be; another file system (a tmpfs TMPDIR)
	// refuses them, and git does not copy instead on its own.
	if linkErr := clone("--local"); linkErr != nil {
		if err := ctx.Err(); err != nil {
			return "", nil, nil, errors.Join(linkErr, remove())
		}
		if err := os.RemoveAll(root); err != nil {
			return "", nil, nil, errors.Join(linkErr, err, remove())
		}
		if err := clone("--no-hardlinks"); err != nil {
			return "", nil, nil, errors.Join(linkErr, err, remove())
		}
	}
	if err := runGit(ctx, root, append(noHooks, "checkout", "--quiet", "--detach", head)...); err != nil {
		return "", nil, nil, errors.Join(err, remove())
	}
	return root, owner, remove, nil
}

func runCloneGit(ctx context.Context, dir string, args ...string) error {
	return runCloneGitStarted(ctx, dir, nil, args...)
}

func runCloneGitStarted(ctx context.Context, dir string, started func(*exec.Cmd), args ...string) error {
	env, err := gitroot.CleanLocalEnv(os.Environ())
	if err != nil {
		return fmt.Errorf("listing git environment variables: %w", err)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return &gitx.Error{Args: args, Stderr: stderr.String(), Err: err}
	}
	if started != nil {
		started(cmd)
	}
	if err := cmd.Wait(); err != nil {
		err = errors.Join(err, ctx.Err())
		return &gitx.Error{Args: args, Stderr: stderr.String(), Err: err}
	}
	return nil
}

// sweepClones removes the clean clones of grafts that died with them: their
// owner file is unlocked and older than cloneOwnerGrace. A directory without
// one is left: its graft may be creating it. What it cannot check or remove
// it says on stderr and leaves: the clone to make does not depend on it.
func sweepClones(stderr io.Writer) {
	warn := func(dir string, err error) {
		fmt.Fprintf(stderr, "graft: install: the clean clone %s left by a graft that ended stays: %v\n", dir, err)
	}
	dirs, err := filepath.Glob(filepath.Join(os.TempDir(), clonePattern+"*"))
	if err != nil {
		warn(clonePattern+"*", err)
		return
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, cloneOwnerFile)
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue // no owner file yet, or a directory that is not a clone
		}
		if err != nil {
			warn(dir, err)
			continue
		}
		if time.Since(info.ModTime()) < cloneOwnerGrace {
			continue
		}
		owner, err := filelock.TryLockExisting(path, filelock.Exclusive)
		if err != nil && !errors.Is(err, filelock.ErrBusy) {
			warn(dir, err)
			continue
		}
		if errors.Is(err, filelock.ErrBusy) {
			continue // its graft lives
		}
		err = errors.Join(os.RemoveAll(dir), owner.Close())
		if err != nil {
			warn(dir, err)
		}
	}
}

// project is the work tree the stats name: the tree a clean clone stands
// in for while its tasks run there, so that the project's history has them.
func (r *Runner) project() string {
	if r.snapshot != nil {
		return r.snapshot.main.Root
	}
	return r.Root
}
