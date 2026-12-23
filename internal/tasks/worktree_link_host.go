package tasks

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
)

const hostWorktreeLinksScript = `n=$1; shift
while [ "$n" -gt 0 ]; do
  if [ ! -d "$1" ]; then
    printf '\036graft-glint-input:%s (worktree.link) directory is not on the host\n' "$1" >&2
    exit 1
  fi
  shift; n=$((n - 1))
done
exec "$@"`

// hostWorktreeLinks returns the main-worktree directories the host needs for
// eligible worktree.link links, plus the first reason one cannot be sent.
func (r *Runner) hostWorktreeLinks() ([]string, string, error) {
	var targets []string
	if r.Config == nil {
		return nil, "", nil
	}
	for _, group := range r.Config.Worktree.Link {
		for _, name := range group.Paths {
			path := filepath.Join(r.Root, filepath.FromSlash(name))
			target, refusal, err := r.hostWorktreeLink(path)
			if refusal != "" {
				return nil, name + ": " + refusal, nil
			}
			if err != nil {
				return nil, "", fmt.Errorf("reading worktree.link %s: %w", name, err)
			}
			if target != "" {
				targets = append(targets, target)
			}
		}
	}
	return targets, "", nil
}

// hostWorktreeLink is the shared placement and transfer decision for a
// worktree.link path: target is its corresponding directory in the main tree.
func (r *Runner) hostWorktreeLink(path string) (target, refusal string, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && info.Mode()&os.ModeSymlink == 0 {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("stat worktree.link path: %w", err)
	}
	travels, err := linksInTree(r.Root, path)
	if err != nil {
		return "", "", err
	}
	if travels {
		return "", "", nil
	}
	expected, main, err := r.mainWorktreeLinkTarget(path)
	if err != nil {
		return "", "", err
	}
	if expected == "" {
		return "", "target is not the matching path in the main work tree", nil
	}
	if err := realDirectoryNoLinks(main, expected); err != nil {
		return "", fmt.Sprintf("target %s is not a real directory without linked parents: %v", expected, err), err
	}
	if err := safeFirstLevelLinks(main, expected); err != nil {
		return "", fmt.Sprintf("a first-level node_modules link leaves the main work tree: %v", err), err
	}
	if r.glintHostPath(expected) != "" {
		return "", "target overlaps the step tree or contains the home directory", nil
	}
	return expected, "", nil
}

// linksInTree reports whether the host's copy of the tree has what the link
// leads to: a relative link that stays inside, even one that leads nowhere.
func linksInTree(root, path string) (bool, error) {
	link, err := os.Readlink(path)
	if err != nil {
		return false, fmt.Errorf("reading worktree.link path: %w", err)
	}
	target := filepath.Join(filepath.Dir(path), link)
	if filepath.IsAbs(link) || !pathWithin(target, root) {
		return false, nil
	}
	resolved, err := filepath.EvalSymlinks(target)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("resolving worktree.link target: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false, fmt.Errorf("resolving the work tree: %w", err)
	}
	return pathWithin(resolved, realRoot), nil
}

func (r *Runner) mainWorktreeLinkTarget(path string) (string, string, error) {
	repo, err := r.repo()
	if err != nil {
		return "", "", err
	}
	main, err := repo.MainWorktree()
	if err != nil {
		return "", "", err
	}
	main, err = filepath.Abs(main)
	if err != nil {
		return "", "", fmt.Errorf("resolve main worktree path: %w", err)
	}
	main = filepath.Clean(main)
	rel, err := filepath.Rel(r.Root, path)
	if err != nil {
		return "", "", fmt.Errorf("resolve worktree.link path: %w", err)
	}
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", main, nil
	}
	expected := filepath.Join(main, rel)
	link, err := os.Readlink(path)
	if err != nil {
		return "", "", fmt.Errorf("read worktree.link target: %w", err)
	}
	got := link
	if !filepath.IsAbs(got) {
		got = filepath.Join(filepath.Dir(path), got)
	}
	got, err = filepath.Abs(got)
	if err != nil {
		return "", "", fmt.Errorf("resolve worktree.link target: %w", err)
	}
	if filepath.Clean(got) != filepath.Clean(expected) {
		return "", main, nil
	}
	return expected, main, nil
}

func realDirectoryNoLinks(root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fs.ErrPermission
	}
	cur := root
	if info, err := os.Lstat(cur); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fs.ErrPermission
	}
	if rel == "." {
		return nil
	}
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("stat directory component %s: %w", cur, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fs.ErrPermission
		}
	}
	return nil
}

// Relative links in the first two node_modules levels may point elsewhere
// in the main tree: there they resolve to its copy, so the step needs none.
func safeFirstLevelLinks(root, target string) error {
	entries, err := os.ReadDir(target)
	if err != nil {
		return fmt.Errorf("read node_modules directory %s: %w", target, err)
	}
	for _, entry := range entries {
		if entry.Name() == ".bin" {
			continue
		}
		child := filepath.Join(target, entry.Name())
		info, err := os.Lstat(child)
		if err != nil {
			return fmt.Errorf("stat node_modules entry %s: %w", child, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if err := mainTreeLink(root, child); err != nil {
				return err
			}
			continue
		}
		if !strings.HasPrefix(entry.Name(), "@") || !info.IsDir() {
			continue
		}
		scoped, err := os.ReadDir(child)
		if err != nil {
			return fmt.Errorf("read scoped node_modules directory %s: %w", child, err)
		}
		for _, packageEntry := range scoped {
			packagePath := filepath.Join(child, packageEntry.Name())
			packageInfo, err := os.Lstat(packagePath)
			if err != nil {
				return fmt.Errorf("stat scoped node_modules entry %s: %w", packagePath, err)
			}
			if packageInfo.Mode()&os.ModeSymlink != 0 {
				if err := mainTreeLink(root, packagePath); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func mainTreeLink(root, path string) error {
	target, err := os.Readlink(path)
	if err != nil {
		return fmt.Errorf("read node_modules link %s: %w", path, err)
	}
	if filepath.IsAbs(target) {
		return fs.ErrPermission
	}
	resolved, err := filepath.Abs(filepath.Join(filepath.Dir(path), target))
	if err != nil || !pathWithin(resolved, root) {
		return fs.ErrPermission
	}
	resolved, err = filepath.EvalSymlinks(resolved)
	if err != nil || !pathWithin(resolved, root) {
		return fs.ErrPermission
	}
	return nil
}

func worktreeLinkEnvSet(t *config.Task) bool {
	if t != nil {
		if t.Env[pcTreesEnv] != "" {
			return true
		}
	}
	return os.Getenv(pcTreesEnv) != ""
}
