// Package gitx runs git for graft. Every call goes through the git binary: the
// behaviour users see (hooks, config, credentials, index locking) is exactly the
// one plain git gives them.
package gitx

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/gitroot"

	"github.com/aiseeq/graft/v2/internal/envname"
)

// commitHashRe matches a word that can be a commit hash, short as git prints it or full.
var commitHashRe = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)

// NamesCommit reports whether message names sha by a prefix of its hash.
func NamesCommit(message, sha string) bool {
	for _, hash := range commitHashRe.FindAllString(message, -1) {
		if strings.HasPrefix(sha, hash) {
			return true
		}
	}
	return false
}

// CommitHashes returns hash-like words in message.
func CommitHashes(message string) []string { return commitHashRe.FindAllString(message, -1) }

// Repo is a work tree with its git directories resolved to absolute paths.
type Repo struct {
	// Root is the top level of the work tree.
	Root string
	// GitDir is the per-worktree git directory (MERGE_HEAD, rebase state).
	GitDir string
	// CommonDir is shared by all worktrees of the repository (refs, config).
	CommonDir string
	// IndexFile overrides the repository index for isolated staged snapshots.
	IndexFile string
	// Tree, when set, makes staged-content reads resolve against this tree.
	Tree string
	// immutable keeps the answers of the queries immutableQueryKey names, by
	// its key; without it they are asked every time.
	immutable *sync.Map
}

// ErrNotRepo is returned by Open outside a git work tree.
var ErrNotRepo = errors.New("not inside a git work tree")

// Open resolves the repository that contains dir. Only git saying there is
// no work tree (no repository, a bare one, inside .git) is ErrNotRepo; git
// missing or refusing the repository (a dubious owner, a broken one) is an
// error of its own.
func Open(dir string) (*Repo, error) {
	// LC_ALL=C: the messages that tell there is no work tree are English.
	out, err := run(dir, []string{"LC_ALL=C"}, nil, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir")
	if gerr, ok := errors.AsType[*Error](err); ok && (strings.Contains(gerr.Stderr, "not a git repository") || strings.Contains(gerr.Stderr, "must be run in a work tree")) {
		return nil, fmt.Errorf("%w: %w", ErrNotRepo, err)
	}
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 {
		return nil, fmt.Errorf("unexpected git rev-parse output: %q", out)
	}
	return &Repo{
		Root:      filepath.FromSlash(lines[0]),
		GitDir:    filepath.FromSlash(lines[1]),
		CommonDir: filepath.FromSlash(lines[2]),
		immutable: &sync.Map{},
	}, nil
}

// Git runs git in the work tree root and returns its stdout.
func (r *Repo) Git(args ...string) (string, error) {
	if r.Tree != "" {
		var err error
		args, err = r.treeArgs(args)
		if err != nil {
			return "", err
		}
	}
	if key, ok := immutableQueryKey(r.Root, args); ok && r.immutable != nil {
		if kept, ok := r.immutable.Load(key); ok {
			if out, ok := kept.(string); ok {
				return out, nil
			}
		}
		out, err := run(r.Root, r.indexEnv(nil), nil, args...)
		if err == nil {
			r.immutable.Store(key, out)
		}
		return out, err
	}
	return run(r.Root, r.indexEnv(nil), nil, args...)
}

// immutableQueryKey tells whether the answer to a query cannot change while the
// repository lives: it names its objects by full ids, not by a ref or a short
// id.
func immutableQueryKey(root string, args []string) (string, bool) {
	var revisions []string
	switch {
	case len(args) >= 3 && args[0] == "rev-parse" && slices.Contains(args, "--verify"):
		var afterVerify []string
		for i := 1; i < len(args); i++ {
			if args[i] == "--verify" {
				afterVerify = args[i+1:]
				break
			}
		}
		for _, arg := range afterVerify {
			if !strings.HasPrefix(arg, "-") {
				revisions = append(revisions, arg)
				break
			}
		}
	case len(args) >= 2 && args[0] == "ls-tree":
		revisions = args[len(args)-1:]
	case len(args) >= 3 && args[0] == "diff-tree":
		if slices.Contains(args, "--root") {
			revisions = args[len(args)-1:]
		} else {
			revisions = args[len(args)-2:]
		}
	case len(args) == 3 && args[0] == "cat-file" && args[1] == "-t":
		revisions = args[2:]
	default:
		return "", false
	}
	for _, rev := range revisions {
		sha := rev
		if prefix, _, ok := strings.Cut(rev, "^"); ok {
			sha = prefix
		} else if prefix, _, ok := strings.Cut(rev, "~"); ok {
			sha = prefix
		}
		if !isFullObjectID(sha) {
			return "", false
		}
	}
	return root + "\x00" + strings.Join(args, "\x00"), true
}

func isFullObjectID(id string) bool {
	if len(id) != 40 {
		return false
	}
	for _, c := range id {
		if !('0' <= c && c <= '9') && !('a' <= c && c <= 'f') && !('A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

// treeArgs redirects index-facing inspection to the immutable tree selected
// for a light commit. Mutating commands are deliberately not redirected.
func (r *Repo) treeArgs(args []string) ([]string, error) {
	if len(args) == 1 && args[0] == "write-tree" {
		return []string{"rev-parse", r.Tree}, nil
	}
	if len(args) > 1 && args[0] == "diff" && slices.Contains(args, "--cached") {
		out := []string{"diff"}
		base := "HEAD"
		var paths []string
		pathspec := false
		for i := 1; i < len(args); i++ {
			if args[i] == "--cached" {
				continue
			}
			if args[i] == "--" {
				pathspec = true
				continue
			}
			if pathspec {
				paths = append(paths, args[i])
				continue
			}
			if !strings.HasPrefix(args[i], "-") {
				base = args[i]
				continue
			}
			out = append(out, args[i])
		}
		if base == "HEAD" {
			if _, err := run(r.Root, r.indexEnv(nil), nil, "rev-parse", "--verify", "HEAD"); err != nil {
				if ExitCode(err) != 128 && ExitCode(err) != 1 {
					return nil, err
				}
				base, err = run(r.Root, r.indexEnv(nil), strings.NewReader(""), "hash-object", "-t", "tree", "--stdin")
				if err != nil {
					return nil, err
				}
				base = strings.TrimSpace(base)
			}
		}
		out = append(out, base, r.Tree)
		if pathspec {
			out = append(out, "--")
		}
		return append(out, paths...), nil
	}
	return args, nil
}

// GitStrict runs git against this repository and treats warnings as errors.
// Like Git, it keeps the caller's index and other repository environment.
func (r *Repo) GitStrict(args ...string) (string, error) {
	stdout, stderr, err := runCaptured(r.Root, r.indexEnv(nil), nil, args...)
	if err != nil {
		return stdout, err
	}
	if strings.TrimSpace(stderr) != "" {
		return stdout, &Error{Args: args, Stderr: stderr, Err: errors.New("it could not read everything")}
	}
	return stdout, nil
}

// IgnoredSources lists the files of the work tree git ignores that a build or a
// check may read: Go files, the module files of the root and those with one of
// the extensions. Not a nested repository, which git lists as one directory.
func (r *Repo) IgnoredSources(extensions []string) ([]string, error) {
	args := []string{"ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--", "go.mod", "go.sum", "go.work", "*.go"}
	for _, ext := range extensions {
		args = append(args, "*."+ext)
	}
	listed, err := r.GitStrict(args...)
	if err != nil {
		return nil, fmt.Errorf("listing ignored sources: %w", err)
	}
	files := strings.FieldsFunc(listed, func(c rune) bool { return c == 0 })
	return slices.DeleteFunc(files, func(f string) bool { return strings.HasSuffix(f, "/") }), nil
}

// MainWorktree returns the main checkout of the repository, wherever its
// common directory is.
func (r *Repo) MainWorktree() (string, error) {
	return gitroot.MainWorktree(r.Root, r.GitDir, r.CommonDir, r.Git)
}

// MainWorktreePath returns the folder that holds the files of the main
// worktree: MainWorktree or, where git knows no main checkout (a bare
// repository; a linked worktree whose common directory is apart from the
// checkout and has no core.worktree), the folder git worktree list names
// first.
func (r *Repo) MainWorktreePath() (string, error) {
	main, err := r.MainWorktree()
	if err == nil {
		return main, nil
	}
	if _, failed := errors.AsType[*Error](err); failed {
		return "", err
	}
	// The error is the same for core.worktree not set and not read.
	if _, configErr := r.Git("config", "--path", "--default", "", "--get", "core.worktree"); configErr != nil {
		return "", fmt.Errorf("%w: %w", err, configErr)
	}
	return ProjectPath(r.CommonDir), nil
}

// ProjectPath is the folder of the repository with the common directory
// commonDir, told without git: the one that holds .git, or commonDir itself
// under another name.
func ProjectPath(commonDir string) string {
	if main := gitroot.MainFromCommon(commonDir); main != "" {
		return main
	}
	return commonDir
}

// GitEnv runs git with extra environment entries (KEY=VALUE).
func (r *Repo) GitEnv(env []string, args ...string) (string, error) {
	return run(r.Root, r.indexEnv(env), nil, args...)
}

// GitInput runs git with stdin fed from input.
func (r *Repo) GitInput(input io.Reader, env []string, args ...string) (string, error) {
	return run(r.Root, r.indexEnv(env), input, args...)
}

func (r *Repo) indexEnv(env []string) []string {
	if r.IndexFile == "" {
		return env
	}
	return append([]string{"GIT_INDEX_FILE=" + r.IndexFile}, env...)
}

// Command builds a git command in the work tree root for callers that need to
// stream its output themselves.
func (r *Repo) Command(args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Dir = r.Root
	return cmd
}

// Error carries the stderr of a failed git call.
type Error struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		return fmt.Sprintf("git %s: %v", strings.Join(e.Args, " "), e.Err)
	}
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.Args, " "), e.Err, msg)
}

func (e *Error) Unwrap() error { return e.Err }

// InOther runs git in dir, a work tree other than the one a hook may run in,
// with stdin fed from input: without the variables git sets for the hook
// (LocalEnvVars), which would bind it to the hook's repository and index.
func InOther(dir string, input io.Reader, args ...string) (string, error) {
	drop, err := LocalEnvVars()
	if err != nil {
		return "", fmt.Errorf("listing git environment variables: %w", err)
	}
	return runEnviron(dir, Without(os.Environ(), drop), input, args...)
}

// InOtherStrict is InOther for a command that warns and exits 0 when it could
// not read all it was asked to, as git ls-files does: a warning is an error.
func InOtherStrict(dir string, args ...string) (string, error) {
	drop, err := LocalEnvVars()
	if err != nil {
		return "", fmt.Errorf("listing git environment variables: %w", err)
	}
	stdout, stderr, err := runCaptured(dir, Without(os.Environ(), drop), nil, args...)
	if err != nil {
		return stdout, err
	}
	if strings.TrimSpace(stderr) != "" {
		return stdout, &Error{Args: args, Stderr: stderr, Err: errors.New("it could not read everything")}
	}
	return stdout, nil
}

func run(dir string, env []string, input io.Reader, args ...string) (string, error) {
	var environ []string
	if len(env) > 0 {
		environ = append(os.Environ(), env...)
	}
	return runEnviron(dir, environ, input, args...)
}

// runEnviron runs git with the environment environ, nil inheriting this
// process's.
func runEnviron(dir string, environ []string, input io.Reader, args ...string) (string, error) {
	stdout, _, err := runCaptured(dir, environ, input, args...)
	return stdout, err
}

func runCaptured(dir string, environ []string, input io.Reader, args ...string) (string, string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = environ
	cmd.Stdin = input
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), stderr.String(), &Error{Args: args, Stderr: stderr.String(), Err: err}
	}
	return stdout.String(), stderr.String(), nil
}

// ExitCode reports the exit status of a failed git call, or -1 when the
// process did not run at all.
func ExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// ErrDetachedHead means HEAD does not point at a branch.
var ErrDetachedHead = errors.New("HEAD is detached")

// Branch returns the short name of the checked-out branch. A detached HEAD is
// an error: there is no branch to push and no branch name to take a key from.
func (r *Repo) Branch() (string, error) {
	out, err := r.Git("symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		if ExitCode(err) == 1 {
			return "", fmt.Errorf("%w: check out a branch first", ErrDetachedHead)
		}
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// HasHead reports whether HEAD points at a commit (false on an unborn branch).
func (r *Repo) HasHead() (bool, error) {
	return r.RevExists("HEAD")
}

// RevExists reports whether rev resolves to a commit.
func (r *Repo) RevExists(rev string) (bool, error) {
	return r.gitTest("rev-parse", "--verify", "--quiet", rev+"^{commit}")
}

// IsAncestor reports whether ancestor is reachable from rev (a commit is its
// own ancestor).
func (r *Repo) IsAncestor(ancestor, rev string) (bool, error) {
	return r.gitTest("merge-base", "--is-ancestor", ancestor, rev)
}

// RefExists reports whether the fully qualified ref exists.
func (r *Repo) RefExists(ref string) (bool, error) {
	return r.gitTest("rev-parse", "--verify", "--quiet", ref)
}

// gitTest runs a git command that answers by its status: 0 yes, 1 no, any
// other a failure.
func (r *Repo) gitTest(args ...string) (bool, error) {
	_, err := r.Git(args...)
	if err == nil {
		return true, nil
	}
	if ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

// Remotes lists the configured remotes in git's order.
func (r *Repo) Remotes() ([]string, error) {
	out, err := r.Git("remote")
	if err != nil {
		return nil, err
	}
	return splitLines(out), nil
}

// IsClean reports whether the work tree and the index match HEAD, untracked
// files included.
func (r *Repo) IsClean() (bool, error) {
	out, err := r.Git("status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "", nil
}

// ChangedFiles lists the paths the work tree and the index change against
// HEAD, untracked files included; a rename lists both its paths.
func (r *Repo) ChangedFiles() ([]string, error) {
	out, err := r.Git("status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	return parseChangedFiles(out), nil
}

// ChangedFilesIncludingSubmodules ignores user submodule.ignore settings when
// reporting paths changed in the index or work tree.
func (r *Repo) ChangedFilesIncludingSubmodules() ([]string, error) {
	out, err := r.Git("status", "--porcelain=v2", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	return parseChangedFilesV2(out)
}

func parseChangedFilesV2(out string) ([]string, error) {
	var files []string
	entries := strings.Split(out, "\x00")
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if e == "" {
			continue
		}
		if strings.HasPrefix(e, "# ") {
			continue
		}
		switch {
		case strings.HasPrefix(e, "1 ") && len(strings.SplitN(e, " ", 9)) == 9:
			files = append(files, strings.SplitN(e, " ", 9)[8])
		case strings.HasPrefix(e, "2 ") && len(strings.SplitN(e, " ", 10)) == 10:
			files = append(files, strings.SplitN(e, " ", 10)[9])
			i++ // The next NUL-delimited field is the original rename path.
			if i < len(entries) && entries[i] != "" {
				files = append(files, entries[i])
			}
		case strings.HasPrefix(e, "u ") && len(strings.SplitN(e, " ", 11)) == 11:
			files = append(files, strings.SplitN(e, " ", 11)[10])
		case strings.HasPrefix(e, "? "):
			files = append(files, strings.TrimPrefix(e, "? "))
		case strings.HasPrefix(e, "! "):
		default:
			return nil, fmt.Errorf("unexpected git status porcelain v2 record %q", e)
		}
	}
	return files, nil
}

// ChangedFilesReadOnly lists changed paths without asking Git to refresh the
// index stat cache. This is useful for inspection commands that must not write.
func (r *Repo) ChangedFilesReadOnly() ([]string, error) {
	out, err := r.GitEnv([]string{"GIT_OPTIONAL_LOCKS=0"}, "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	return parseChangedFiles(out), nil
}

func parseChangedFiles(out string) []string {
	var files []string
	entries := strings.Split(out, "\x00")
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		files = append(files, e[3:])
		if e[0] == 'R' || e[0] == 'C' || e[1] == 'R' || e[1] == 'C' {
			i++
			if i < len(entries) && entries[i] != "" {
				files = append(files, entries[i])
			}
		}
	}
	return files
}

// StagedFiles lists the paths that differ in the index from base, or, when
// base is "", from HEAD (the empty tree when HEAD does not exist). A rename
// contributes both paths.
func (r *Repo) StagedFiles(base string) ([]string, error) {
	args := []string{"diff", "--cached", "--name-only", "--no-renames", "-z"}
	if base != "" {
		args = append(args, base, "--")
	}
	out, err := r.Git(args...)
	if err != nil {
		return nil, err
	}
	var files []string
	for name := range strings.SplitSeq(out, "\x00") {
		if name != "" {
			files = append(files, name)
		}
	}
	return files, nil
}

// ParentTree returns the tree of rev's first parent, or the empty tree when rev
// is a root commit.
func (r *Repo) ParentTree(rev string) (string, error) {
	parent, err := r.Parent(rev)
	if err != nil {
		return "", err
	}
	var tree string
	if parent != "" {
		tree, err = r.Git("rev-parse", parent+"^{tree}")
	} else {
		tree, err = r.GitInput(strings.NewReader(""), nil, "hash-object", "-t", "tree", "--stdin")
	}
	return strings.TrimSpace(tree), err
}

// Parent is the full hash of rev's first parent, "" for a root commit.
func (r *Repo) Parent(rev string) (string, error) {
	out, err := r.Git("rev-list", "--parents", "-n", "1", rev)
	if err != nil {
		return "", err
	}
	ids := strings.Fields(out)
	if len(ids) == 0 {
		return "", fmt.Errorf("git rev-list --parents %s: no commit", rev)
	}
	if len(ids) == 1 {
		return "", nil
	}
	return ids[1], nil
}

// RemoteBranch is a branch on a remote, from its remote-tracking ref.
type RemoteBranch struct {
	Remote string
	Branch string
}

// RemoteBranchesContaining returns the remote-tracking branches that already
// contain rev, the remotes' HEAD aliases left out.
func (r *Repo) RemoteBranchesContaining(rev string) ([]RemoteBranch, error) {
	out, err := r.Git("for-each-ref", "--contains", rev, "--format=%(refname)", "refs/remotes/")
	if err != nil {
		return nil, err
	}
	remotes, err := r.Remotes()
	if err != nil {
		return nil, err
	}
	var found []RemoteBranch
	for _, ref := range splitLines(out) {
		for _, remote := range remotes {
			branch, ok := strings.CutPrefix(ref, "refs/remotes/"+remote+"/")
			if ok && branch != "HEAD" {
				found = append(found, RemoteBranch{Remote: remote, Branch: branch})
				break
			}
		}
	}
	return found, nil
}

// RemotesContaining returns the remotes whose remote-tracking branches already
// contain rev.
func (r *Repo) RemotesContaining(rev string) ([]string, error) {
	branches, err := r.RemoteBranchesContaining(rev)
	if err != nil {
		return nil, err
	}
	remotes, err := r.Remotes()
	if err != nil {
		return nil, err
	}
	var found []string
	for _, remote := range remotes {
		if slices.ContainsFunc(branches, func(b RemoteBranch) bool { return b.Remote == remote }) {
			found = append(found, remote)
		}
	}
	return found, nil
}

// LocalEnvVars lists the variables git sets for hooks that bind a process to
// this repository (GIT_DIR, GIT_INDEX_FILE, ...). Child processes that may run
// git against other repositories must not inherit them. The list is a constant
// of the git binary: a process asks for it once, and again only after a failure.
func LocalEnvVars() ([]string, error) {
	localEnvVars.Lock()
	defer localEnvVars.Unlock()
	if !localEnvVars.asked {
		out, err := run("", nil, nil, "rev-parse", "--local-env-vars")
		if err != nil {
			return nil, err
		}
		localEnvVars.names, localEnvVars.asked = splitLines(out), true
	}
	return slices.Clone(localEnvVars.names), nil
}

var localEnvVars struct {
	sync.Mutex
	asked bool
	names []string
}

// SameEnvName reports whether a and b name one environment variable.
func SameEnvName(a, b string) bool {
	return envname.SameEnvName(a, b)
}

// Without is environ but the variables named in drop (SameEnvName).
func Without(environ, drop []string) []string {
	return without(environ, drop, runtime.GOOS)
}

func without(environ, drop []string, goos string) []string {
	var kept []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.ContainsFunc(drop, func(d string) bool {
			if goos == runtime.GOOS {
				return SameEnvName(d, name)
			}
			return envname.Same(goos, d, name)
		}) {
			kept = append(kept, kv)
		}
	}
	return kept
}

// ShowFile returns the content of path at rev.
func (r *Repo) ShowFile(rev, path string) ([]byte, error) {
	out, err := r.Git("cat-file", "blob", rev+":"+filepath.ToSlash(path))
	if err != nil {
		return nil, fmt.Errorf("%s is not in %s: %w", path, rev, err)
	}
	return []byte(out), nil
}

func splitLines(s string) []string {
	var lines []string
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// OpenObjects resolves the repository dir is in for commands that read its
// objects and refs only: a work tree as Open does, or else a bare repository
// (or the inside of .git), whose Root is then its git directory.
func OpenObjects(dir string) (*Repo, error) {
	repo, err := Open(dir)
	if !errors.Is(err, ErrNotRepo) {
		return repo, err
	}
	out, bareErr := run(dir, []string{"LC_ALL=C"}, nil, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if bareErr != nil {
		return nil, errors.Join(err, bareErr)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 {
		return nil, fmt.Errorf("unexpected git rev-parse output: %q", out)
	}
	gitDir := filepath.FromSlash(lines[0])
	return &Repo{Root: gitDir, GitDir: gitDir, CommonDir: filepath.FromSlash(lines[1])}, nil
}
