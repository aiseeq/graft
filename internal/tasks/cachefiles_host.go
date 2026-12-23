package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
)

// hostFilesScript starts a step on the host only over the cache.files this
// machine has: $1 of them, each a name, its path from the step's directory
// and its SHA-256 here, or absent. It refuses as hostGlintInputScript does.
const hostFilesScript = `n=$1; shift
while [ "$n" -gt 0 ]; do
  name=$1 file=$2 want=$3 have=absent; shift 3; n=$((n - 1))
  if [ -e "$file" ]; then have=$(sha256sum <"$file"); fi
  if [ "${have%% *}" != "$want" ]; then
    printf '\036graft-glint-input:%s (cache.files) there is not the one here\n' "$name" >&2
    exit 1
  fi
done
exec "$@"`

// cacheFilesHere is why the task's cache.files keep it on this machine, ""
// when they do not: the host gets the tree only. A file of the tree git
// ignores may be there too, which the step's start checks.
func (r *Runner) cacheFilesHere(t *config.Task) string {
	if t.Cache == nil {
		return ""
	}
	for _, name := range t.Cache.Files {
		inside, err := r.inTree(name)
		if err != nil {
			return "the task reads " + name + " (cache.files): " + err.Error()
		}
		if !inside {
			if r.cacheFileInWorktreeLink(name) {
				continue
			}
			return "the task reads " + name + " (cache.files), which the host does not have"
		}
	}
	return ""
}

func (r *Runner) cacheFileInWorktreeLink(name string) bool {
	path, err := r.inputPath(name)
	if err != nil || r.Config == nil {
		return false
	}
	for _, group := range r.Config.Worktree.Link {
		for _, link := range group.Paths {
			linkPath := filepath.Join(r.Root, filepath.FromSlash(link))
			target, refusal, err := r.hostWorktreeLink(linkPath)
			if err != nil || refusal != "" {
				continue
			}
			rel, err := filepath.Rel(linkPath, path)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
				return pathWithin(filepath.Join(target, rel), target)
			}
		}
	}
	return false
}

// inTree reports whether the file name of cache.files lies in the work tree,
// also where its links lead; a missing one, whether its directory does.
func (r *Runner) inTree(name string) (bool, error) {
	path, err := r.inputPath(name)
	if err != nil {
		return false, err
	}
	root, err := filepath.EvalSymlinks(r.Root)
	if err != nil {
		return false, fmt.Errorf("resolving the work tree: %w", err)
	}
	target, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		target, err = filepath.EvalSymlinks(filepath.Dir(path))
		if errors.Is(err, os.ErrNotExist) {
			return outsideGoContains(r.Root, path), nil
		}
	}
	if err != nil {
		return false, fmt.Errorf("resolving its links: %w", err)
	}
	return outsideGoContains(root, target), nil
}

// hostFileWords are the words that run t's step cmd on the host under
// hostFilesScript, nil when t has no cache.files.
func (r *Runner) hostFileWords(t *config.Task, cmd *exec.Cmd) []string {
	if t == nil || t.Cache == nil || len(t.Cache.Files) == 0 {
		return nil
	}
	dir := r.Root // as remoteCmd starts it
	if r.runNamesRoot() {
		dir = cmd.Dir
	}
	words := []string{"sh", "-c", hostFilesScript, "graft-host-files", strconv.Itoa(len(t.Cache.Files))}
	for _, name := range t.Cache.Files {
		rel, sum := name, "unreadable" // which no file there is
		if path, err := r.inputPath(name); err == nil {
			if from, err := filepath.Rel(dir, path); err == nil {
				rel = "./" + filepath.ToSlash(from)
			}
			data, err := os.ReadFile(path)
			if err == nil {
				hash := sha256.Sum256(data)
				sum = hex.EncodeToString(hash[:])
			} else if errors.Is(err, os.ErrNotExist) {
				sum = "absent"
			}
		}
		words = append(words, strings.ReplaceAll(name, "\n", " "), rel, sum)
	}
	return words
}
