package checks

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// NewIgnoredSources checks only rules added to staged .gitignore files.
func NewIgnoredSources(repo *gitx.Repo, cfg config.IgnoredSources, staged []StagedFile) ([]Finding, error) {
	var mismatches []Finding
	changed := false
	var skipWorktree map[string]bool
	var err error
	for _, f := range staged {
		if path.Base(f.Path) != ".gitignore" {
			continue
		}
		changed = true
		if skipWorktree == nil {
			skipWorktree, err = skipWorktreeFiles(repo)
			if err != nil {
				return nil, err
			}
		}
		skipMismatch := false
		if skipWorktree[f.Path] {
			_, statErr := os.Lstat(filepath.Join(repo.Root, filepath.FromSlash(f.Path)))
			skipMismatch = os.IsNotExist(statErr)
		}
		excluded, err := excludedIgnoreFile(repo.Root, f.Path, cfg.Exceptions)
		if err != nil {
			return nil, err
		}
		if excluded {
			continue
		}
		reason := ""
		if !skipMismatch {
			reason, err = ignoreMismatch(repo, f)
			if err != nil {
				return nil, err
			}
		}
		if reason != "" {
			mismatches = append(mismatches, Finding{Path: f.Path, Reason: reason, IgnoredSource: true})
		}
	}
	if len(mismatches) > 0 {
		return mismatches, nil
	}
	if !changed {
		deleted, err := repo.Git("diff", "--cached", "--name-only", "--no-renames", "--diff-filter=D", "-z", "--no-ext-diff")
		if err != nil {
			return nil, fmt.Errorf("listing deleted ignore files: %w", err)
		}
		for name := range strings.SplitSeq(deleted, "\x00") {
			if path.Base(name) == ".gitignore" {
				changed = true
				break
			}
		}
	}
	if !changed {
		return nil, nil
	}
	mismatches, local, err := mismatchedIgnoreFiles(repo, cfg)
	if err != nil || len(mismatches) > 0 {
		return mismatches, err
	}
	rules := worktreeRules
	if len(local) > 0 {
		// The commit answers for the rules it holds: one of a file that
		// stays on this machine must neither count nor cover them.
		rules = func(repo *gitx.Repo, files []string) (string, error) {
			return checkIgnoreAt(repo, indexRules, files, "-v", "--non-matching")
		}
	}
	return ignoredSources(repo, cfg, rules, func(files []string) (map[string]bool, error) {
		return ignoredByHead(repo, files)
	})
}

// ignoredByHead are those of files that HEAD's ignore rules hide already. The
// commit's rules are what they hide on top: no line of a diff is read, so a
// rule repeated, moved or negated counts by what git does with it. Without
// HEAD (the first commit) nothing was hidden.
func ignoredByHead(repo *gitx.Repo, files []string) (map[string]bool, error) {
	out, err := checkIgnoreAt(repo, "HEAD", files)
	if err != nil {
		return nil, err
	}
	hidden := make(map[string]bool)
	for name := range strings.SplitSeq(out, "\x00") {
		if name != "" {
			hidden[name] = true
		}
	}
	return hidden, nil
}

// indexRules is the revision naming the index in git's REV:PATH.
const indexRules = ""

// checkIgnoreAt asks git check-ignore about files by the ignore rules of rev:
// its .gitignore files and the repository's info/exclude, written into an
// empty repository and asked with --no-index, which needs no file on disk.
func checkIgnoreAt(repo *gitx.Repo, rev string, files []string, flags ...string) (answer string, err error) {
	tmp, err := os.MkdirTemp("", "graft-ignore-rules-")
	if err != nil {
		return "", fmt.Errorf("making a directory for ignore rules: %w", err)
	}
	defer func() {
		if rerr := os.RemoveAll(tmp); rerr != nil && err == nil {
			err = fmt.Errorf("removing %s: %w", tmp, rerr)
		}
	}()
	// No template: an info/exclude of the user's template is not the repository's.
	if _, err := gitx.InOther(tmp, nil, "init", "-q", "--template="); err != nil {
		return "", fmt.Errorf("making a repository for ignore rules: %w", err)
	}
	if err := writeIgnores(repo, rev, tmp); err != nil {
		return "", err
	}
	exclude, err := repo.Git("rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	if err != nil {
		return "", fmt.Errorf("locating info/exclude: %w", err)
	}
	data, err := os.ReadFile(strings.TrimSpace(exclude))
	switch {
	case err == nil:
		if err := os.MkdirAll(filepath.Join(tmp, ".git", "info"), 0o700); err != nil {
			return "", fmt.Errorf("copying info/exclude: %w", err)
		}
		if err := os.WriteFile(filepath.Join(tmp, ".git", "info", "exclude"), data, 0o600); err != nil {
			return "", fmt.Errorf("copying info/exclude: %w", err)
		}
	case !os.IsNotExist(err):
		return "", fmt.Errorf("reading info/exclude: %w", err)
	}
	args, err := ignoreSettings(repo)
	if err != nil {
		return "", err
	}
	args = append(args, "check-ignore", "--no-index", "-z", "--stdin")
	args = append(args, flags...)
	out, err := gitx.InOther(tmp, strings.NewReader(strings.Join(files, "\x00")+"\x00"), args...)
	if err != nil && gitx.ExitCode(err) != 1 {
		return "", fmt.Errorf("checking ignore rules: %w", err)
	}
	return out, nil
}

// ignoreSettings are -c options giving the empty repository the settings by
// which the repository itself matches ignore rules: its own config may set
// core.excludesFile (or core.ignoreCase) over the global one that the empty
// repository would read. Unset everywhere, both use the same default.
func ignoreSettings(repo *gitx.Repo) ([]string, error) {
	ignoreCase, excludesFile, err := ignoreSourceSettings(repo)
	if err != nil {
		return nil, err
	}
	args := []string{"-c", "core.ignoreCase=" + strconv.FormatBool(ignoreCase)}
	if excludesFile != "" {
		if !filepath.IsAbs(excludesFile) {
			excludesFile = filepath.Join(repo.Root, excludesFile)
		}
		args = append(args, "-c", "core.excludesFile="+excludesFile)
	}
	return args, nil
}

// writeIgnores writes every .gitignore of rev under dir at its path.
func writeIgnores(repo *gitx.Repo, rev, dir string) error {
	list := []string{"ls-files", "--stage", "-z"}
	if rev != indexRules {
		// rev-parse -q exits 1, saying nothing, only when HEAD is not there
		// yet (the first commit); any other failure is an error, not "no rules".
		if _, err := repo.Git("rev-parse", "--verify", "-q", rev+"^{commit}"); err != nil {
			if gitx.ExitCode(err) == 1 {
				return nil
			}
			return fmt.Errorf("resolving %s: %w", rev, err)
		}
		list = []string{"ls-tree", "-r", "-z", rev}
	}
	listed, err := repo.Git(list...)
	if err != nil {
		return fmt.Errorf("listing files with their ignore rules: %w", err)
	}
	for entry := range strings.SplitSeq(listed, "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		// git reads no rules through a symlinked .gitignore: only a
		// regular file (100644, 100755) counts.
		if !ok || path.Base(name) != ".gitignore" || !strings.HasPrefix(meta, "100") {
			continue
		}
		data, err := repo.ShowFile(rev, name)
		if err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("copying %s: %w", name, err)
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			return fmt.Errorf("copying %s: %w", name, err)
		}
	}
	return nil
}

const (
	reasonIgnoreDiffers = ".gitignore staged differs from the work tree"
	reasonIgnoreSymlink = "symlinked .gitignore: git reads no rules through it and warns, so its rules cannot be checked; make it a regular file"
)

// ignoreMismatch says why the work tree's .gitignore at f.Path is not the
// indexed f, or "" when it is.
func ignoreMismatch(repo *gitx.Repo, f StagedFile) (string, error) {
	filename := filepath.Join(repo.Root, filepath.FromSlash(f.Path))
	info, err := os.Lstat(filename)
	if os.IsNotExist(err) {
		return reasonIgnoreDiffers, nil
	}
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", f.Path, err)
	}
	if f.Symlink || info.Mode()&os.ModeSymlink != 0 {
		return reasonIgnoreSymlink, nil
	}
	if !info.Mode().IsRegular() || f.Content == nil {
		return reasonIgnoreDiffers, nil
	}
	disk, err := os.ReadFile(filename)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", f.Path, err)
	}
	if !bytes.Equal(disk, f.Content) {
		return reasonIgnoreDiffers, nil
	}
	return "", nil
}
