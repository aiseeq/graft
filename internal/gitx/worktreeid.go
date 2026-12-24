package gitx

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// WorkTreeID identifies what the work tree holds: every file git would
// commit with git add -A, by content. It does not depend on the commit: a
// rebase or a commit of the same changes keeps it. It writes nothing to the
// repository.
func (r *Repo) WorkTreeID() (string, error) {
	return r.ContentID(nil)
}

// ContentID is WorkTreeID with the paths exclude takes left out.
func (r *Repo) ContentID(exclude func(path string) bool) (string, error) {
	tree, err := r.Content()
	if err != nil {
		return "", err
	}
	return tree.ID(exclude), nil
}

// Content is one reading of the work tree. Multiple keys made from this
// snapshot see the same files and hash changed files just once.
type Content struct {
	entries map[string]string
	paths   []string
	Dirty   bool
	Head    string
}

func (r *Repo) Content() (*Content, error) {
	// Resolve HEAD once. A concurrent commit must not put the list of
	// unchanged files and the diff on two different revisions.
	head, err := r.Git("rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil && ExitCode(err) != 1 {
		return nil, err
	}
	head = strings.TrimSpace(head)
	entries, err := r.headEntries(head)
	if err != nil {
		return nil, err
	}
	changed, err := r.changedPaths(head)
	if err != nil {
		return nil, err
	}
	if err := r.hashChanged(entries, changed); err != nil {
		return nil, err
	}
	return &Content{entries: entries, paths: slices.Sorted(maps.Keys(entries)), Dirty: len(changed) > 0, Head: head}, nil
}

// RegularFiles yields the repository paths of files in the snapshot,
// excluding symbolic links and submodules.
func (tree *Content) RegularFiles() iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, p := range tree.paths {
			if strings.HasPrefix(tree.entries[p], "100") && !yield(p) {
				return
			}
		}
	}
}

// Changed returns the paths whose entry differs in before, sorted.
func (tree *Content) Changed(before *Content) []string {
	var paths []string
	for _, p := range slices.Concat(tree.paths, before.paths) {
		a, aok := tree.entries[p]
		b, bok := before.entries[p]
		if aok != bok || a != b {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

func (tree *Content) ID(exclude func(path string) bool) string {
	h := sha256.New()
	for _, p := range tree.paths {
		if exclude == nil || !exclude(p) {
			fmt.Fprintf(h, "%s\x00%s\n", p, tree.entries[p])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// headEntries are the files of HEAD, path to "mode object".
func (r *Repo) headEntries(head string) (map[string]string, error) {
	entries := map[string]string{}
	if head == "" {
		return entries, nil
	}
	out, err := r.Git("ls-tree", "-r", "-z", "--full-tree", head)
	if err != nil {
		return nil, err
	}
	for rec := range strings.SplitSeq(out, "\x00") {
		meta, path, found := strings.Cut(rec, "\t")
		if !found {
			continue
		}
		f := strings.Fields(meta) // mode type object
		if len(f) != 3 {
			return nil, fmt.Errorf("git ls-tree: unexpected line %q", rec)
		}
		entries[path] = f[0] + " " + f[2]
	}
	return entries, nil
}

// changedPaths are the files that differ from HEAD (all tracked files
// before the first commit) and the untracked files that are not ignored.
func (r *Repo) changedPaths(head string) ([]string, error) {
	tracked := []string{"diff", head, "--name-only", "-z", "--no-renames", "--no-ext-diff"}
	if head == "" {
		tracked = []string{"ls-files", "-z"}
	}
	var paths []string
	for _, args := range [][]string{tracked, {"ls-files", "--others", "--exclude-standard", "-z"}} {
		out, err := r.Git(args...)
		if err != nil {
			return nil, err
		}
		for p := range strings.SplitSeq(out, "\x00") {
			if p != "" {
				paths = append(paths, p)
			}
		}
	}
	return paths, nil
}

// hashChanged puts the changed paths into entries as git would store them:
// regular files by their blob id (clean filters applied), symlinks by their
// target, removed files left out.
func (r *Repo) hashChanged(entries map[string]string, paths []string) error {
	var regular []string
	modes := map[string]string{}
	for _, p := range paths {
		full := filepath.Join(r.Root, filepath.FromSlash(p))
		st, err := os.Lstat(full)
		switch {
		case errors.Is(err, os.ErrNotExist):
			delete(entries, p)
		case err != nil:
			return err
		case st.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return fmt.Errorf("symlink %s: %w", full, err)
			}
			entries[p] = "120000 link:" + target
		case st.IsDir():
			entries[p] = "160000 dir" // a submodule: its own tree is not looked into
		default:
			mode := "100644"
			if st.Mode()&0o111 != 0 {
				mode = "100755"
			}
			modes[p] = mode
			regular = append(regular, p)
		}
	}
	if len(regular) == 0 {
		return nil
	}
	out, err := r.GitInput(strings.NewReader(strings.Join(regular, "\n")+"\n"), nil, "hash-object", "--stdin-paths")
	if err != nil {
		return err
	}
	ids := strings.Fields(out)
	if len(ids) != len(regular) {
		return fmt.Errorf("git hash-object: %d ids for %d files", len(ids), len(regular))
	}
	for i, p := range regular {
		entries[p] = modes[p] + " " + ids[i]
	}
	return nil
}
