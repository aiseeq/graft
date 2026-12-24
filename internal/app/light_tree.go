package app

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/version"
)

// ownPath is a file graft itself writes into a light commit: a version target
// of the bump or the ticket note. base is its blob in the snapshot, next the
// blob the commit records; mode is the same in both.
type ownPath struct {
	path string
	mode string
	base string
	next string
}

// stagedEntry is what staging the work tree did to one path: its entry in the
// live index as copied, and in the snapshot ("mode blob"; "" for none).
type stagedEntry struct {
	before string
	after  string
}

// lightTree is what a light commit checks and records. base is the work tree
// staged as git add -A stages it, in index, a copy of the live index: staged
// says what that changed. tree is base with graft's own files written over it
// in index, which the checks then read. Neither the live index nor the work
// tree is written to make it; the commit's paths go there only once HEAD
// names it (takeCommitPaths).
type lightTree struct {
	dir    string
	index  string
	base   string
	tree   string
	staged map[string]stagedEntry
	own    []ownPath
}

// close removes the commit's index.
func (s lightTree) close() {
	if s.dir != "" {
		_ = os.RemoveAll(s.dir) //nolint:ignored-error // Cleanup cannot change the result of the completed light task.
	}
}

// checked is repo reading the commit's index and tree.
func (s lightTree) checked(repo *gitx.Repo) *gitx.Repo {
	checked := *repo
	checked.IndexFile, checked.Tree = s.index, s.tree
	return &checked
}

// snapshotIndex writes the index as a tree.
func snapshotIndex(repo *gitx.Repo) (string, error) {
	tree, err := repo.Git("write-tree")
	if err != nil {
		return "", fmt.Errorf("writing the staged tree: %w", err)
	}
	return strings.TrimSpace(tree), nil
}

// snapshotWorkTree stages the work tree in a copy of the live index, as
// git add -A would with the skip-worktree paths left out, and writes it as
// the base of the commit; inspect sees the staged copy before it goes.
func snapshotWorkTree(repo *gitx.Repo, inspect func(*gitx.Repo)) (lightTree, error) {
	var snap lightTree
	live := repo.IndexFile
	if live == "" {
		out, err := repo.Git("rev-parse", "--path-format=absolute", "--git-path", "index")
		if err != nil {
			return snap, fmt.Errorf("finding the index: %w", err)
		}
		live = filepath.FromSlash(strings.TrimSpace(out))
	}
	dir, err := os.MkdirTemp("", "graft-commit-index-")
	if err != nil {
		return snap, fmt.Errorf("a directory for the commit's index: %w", err)
	}
	snap.dir, snap.index = dir, filepath.Join(dir, "index")
	ok := false
	defer func() {
		if !ok {
			snap.close()
		}
	}()
	staged := *repo
	staged.IndexFile = snap.index
	data, err := os.ReadFile(live)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// No index yet: git add -A builds one.
	case err != nil:
		return snap, fmt.Errorf("reading the index: %w", err)
	default:
		if err := os.WriteFile(staged.IndexFile, data, 0o600); err != nil {
			return snap, fmt.Errorf("copying the index: %w", err)
		}
	}
	before, err := snapshotIndex(&staged)
	if err != nil {
		return snap, err
	}
	if err := stageLightCommitStart(&staged); err != nil {
		return snap, err
	}
	if inspect != nil {
		inspect(&staged)
	}
	if snap.base, err = snapshotIndex(&staged); err != nil {
		return snap, err
	}
	snap.tree = snap.base
	if snap.staged, err = treeChanges(repo, before, snap.base); err != nil {
		return snap, err
	}
	ok = true
	return snap, nil
}

// treeChanges lists the entries that differ from one tree to the other.
func treeChanges(repo *gitx.Repo, from, to string) (map[string]stagedEntry, error) {
	changes := map[string]stagedEntry{}
	if from == to {
		return changes, nil
	}
	out, err := repo.Git("diff-tree", "-r", "-z", "--no-renames", from, to)
	if err != nil {
		return nil, fmt.Errorf("listing the staged paths: %w", err)
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		raw := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(raw) != 5 {
			return nil, fmt.Errorf("listing the staged paths: unexpected record %q", fields[i])
		}
		changes[fields[i+1]] = stagedEntry{before: entryOf(raw[0], raw[2]), after: entryOf(raw[1], raw[3])}
	}
	return changes, nil
}

func entryOf(mode, blob string) string {
	if strings.Trim(mode, "0") == "" {
		return ""
	}
	return mode + " " + blob
}

// withOwnPaths writes own over the base tree in the commit's index.
func (s *lightTree) withOwnPaths(repo *gitx.Repo, own []ownPath) error {
	if len(own) == 0 {
		return nil
	}
	var input strings.Builder
	for _, p := range own {
		fmt.Fprintf(&input, "%s %s\t%s\x00", p.mode, p.next, p.path)
	}
	env := []string{"GIT_INDEX_FILE=" + s.index}
	if _, err := repo.GitInput(strings.NewReader(input.String()), env, "update-index", "-z", "--index-info"); err != nil {
		return fmt.Errorf("writing graft's files into the commit's index: %w", err)
	}
	tree, err := repo.GitEnv(env, "write-tree")
	if err != nil {
		return fmt.Errorf("writing the commit's tree: %w", err)
	}
	s.tree, s.own = strings.TrimSpace(tree), own
	return nil
}

// baseFile reads path as tree holds it: a regular file is required.
func baseFile(repo *gitx.Repo, tree, path string) (mode, blob string, content []byte, err error) {
	out, err := repo.Git("ls-tree", "-z", "--full-tree", tree, "--", path)
	if err != nil {
		return "", "", nil, fmt.Errorf("reading %s in the staged tree: %w", path, err)
	}
	header, name, ok := strings.Cut(strings.TrimSuffix(out, "\x00"), "\t")
	fields := strings.Fields(header)
	if !ok || name != path || len(fields) != 3 {
		return "", "", nil, fmt.Errorf("%s is not in the staged tree", path)
	}
	if fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
		return "", "", nil, fmt.Errorf("%s is not a regular file in the staged tree", path)
	}
	data, err := repo.Git("cat-file", "blob", fields[2])
	if err != nil {
		return "", "", nil, fmt.Errorf("reading %s in the staged tree: %w", path, err)
	}
	return fields[0], fields[2], []byte(data), nil
}

// writeBlob stores content as it is, with no filter: it comes from a blob.
func writeBlob(repo *gitx.Repo, content []byte) (string, error) {
	out, err := repo.GitInput(bytes.NewReader(content), nil, "hash-object", "-w", "--no-filters", "--stdin")
	if err != nil {
		return "", fmt.Errorf("storing a file of the commit: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// ownPaths writes the bump into blobs from the version targets as base holds
// them; the work tree's files are not read.
func (p bumpPlan) ownPaths(repo *gitx.Repo, base string) ([]ownPath, error) {
	if p.next == nil {
		return nil, nil
	}
	entries := map[string][2]string{}
	changes, err := version.Plan(func(path string) ([]byte, error) {
		mode, blob, content, err := baseFile(repo, base, path)
		if err != nil {
			return nil, err
		}
		entries[path] = [2]string{mode, blob}
		return content, nil
	}, p.cfg, *p.next)
	if err != nil {
		return nil, err
	}
	if len(changes) > 0 {
		staged, err := version.Targets(p.cfg)[0].Parse(changes[0].Original)
		if err != nil {
			return nil, err
		}
		if staged != p.current {
			return nil, fmt.Errorf("%s changed while the commit started (%s, staged now %s): run graft commit again", changes[0].Path, p.current, staged)
		}
	}
	own := make([]ownPath, 0, len(changes))
	for _, c := range changes {
		next, err := writeBlob(repo, c.Updated)
		if err != nil {
			return nil, err
		}
		entry := entries[c.Path]
		own = append(own, ownPath{path: c.Path, mode: entry[0], base: entry[1], next: next})
	}
	return own, nil
}

// takeCommitPaths carries the commit just made into the live index and the
// work tree: every path staging changed, and graft's own files, each only
// where it still holds what the commit was made from. Another writer's change
// since stays; for graft's own files one line says so. Nothing else in the
// index or the work tree is touched.
func (a *App) takeCommitPaths(repo *gitx.Repo, snap lightTree) {
	if len(snap.staged) == 0 && len(snap.own) == 0 {
		return
	}
	want := make(map[string]stagedEntry, len(snap.staged)+len(snap.own))
	maps.Copy(want, snap.staged)
	kept := map[string][]string{}
	for _, p := range snap.own {
		before := p.mode + " " + p.base
		if entry, ok := snap.staged[p.path]; ok {
			before = entry.before
		}
		want[p.path] = stagedEntry{before: before, after: p.mode + " " + p.next}
	}
	indexErr := a.withLiveIndex(repo, func(locked *gitx.Repo) (bool, error) {
		live, err := liveEntries(locked)
		if err != nil {
			return false, err
		}
		if a.inIndexLock != nil {
			if err := a.inIndexLock(repo); err != nil {
				return false, err
			}
		}
		var input strings.Builder
		for path, entry := range want {
			switch {
			case live[path] == entry.before && entry.after != "":
				fmt.Fprintf(&input, "%s\t%s\x00", entry.after, path)
			case live[path] == entry.before:
				_, blob, _ := strings.Cut(entry.before, " ")
				fmt.Fprintf(&input, "0 %s\t%s\x00", strings.Repeat("0", len(blob)), path)
			default:
				kept[path] = append(kept[path], "the index")
			}
		}
		if input.Len() == 0 {
			return false, nil
		}
		if _, err := locked.GitInput(strings.NewReader(input.String()), nil, "update-index", "-z", "--index-info"); err != nil {
			return false, err
		}
		return true, nil
	})
	if indexErr != nil {
		a.warn("the commit is made, but its paths were not staged over it, the index is left as it was: %v", indexErr)
	}
	for _, p := range snap.own {
		replaced, err := a.replaceOwnFile(repo, p)
		switch {
		case err != nil:
			kept[p.path] = append(kept[p.path], fmt.Sprintf("the work tree (%v)", err))
		case !replaced:
			kept[p.path] = append(kept[p.path], "the work tree")
		}
		if len(kept[p.path]) > 0 {
			verb := "keeps"
			if len(kept[p.path]) > 1 {
				verb = "keep"
			}
			fmt.Fprintf(a.Stderr, "graft: %s: HEAD has graft's new version, %s %s another change made meanwhile; left as it is\n", oneLinePath(p.path), strings.Join(kept[p.path], " and "), verb)
		}
	}
}

// liveEntries reads the live index: each path's stage 0 entry as
// "mode blob"; a path in conflict reads as "conflict".
func liveEntries(repo *gitx.Repo) (map[string]string, error) {
	out, err := repo.Git("ls-files", "-s", "-z")
	if err != nil {
		return nil, fmt.Errorf("reading the index: %w", err)
	}
	entries := map[string]string{}
	for record := range strings.SplitSeq(out, "\x00") {
		header, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 {
			continue
		}
		if fields[2] != "0" {
			entries[path] = "conflict"
			continue
		}
		entries[path] = fields[0] + " " + fields[1]
	}
	return entries, nil
}

// replaceOwnFile puts p.next into the work tree as checkout would write it,
// where the file is still regular and holds p.base, compared through git's
// own filters.
func (a *App) replaceOwnFile(repo *gitx.Repo, p ownPath) (bool, error) {
	full := filepath.Join(repo.Root, filepath.FromSlash(p.path))
	info, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", p.path, err)
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	content, err := repo.Git("cat-file", "--filters", "--path="+p.path, p.next)
	if err != nil {
		return false, err
	}
	base, err := repo.Git("cat-file", "--filters", "--path="+p.path, p.base)
	if err != nil {
		return false, err
	}
	return a.swapWorkTreeFile(p.path, full, []byte(content), info.Mode(), func(now []byte) (bool, error) {
		if bytes.Equal(now, []byte(base)) {
			return true, nil
		}
		// Bytes checkout would not write may still clean to the same blob.
		id, err := repo.GitInput(bytes.NewReader(now), nil, "hash-object", "--stdin", "--path="+p.path)
		if err != nil {
			return false, err
		}
		return strings.TrimSpace(id) == p.base, nil
	})
}

// swapWorkTreeFile replaces the file at full with content, through a file
// beside it renamed over it, only if the file still has mode, its type and
// permissions as graft saw them, and holds says it still holds what graft
// expects. holds may run git and its filters; the file is then read again,
// without following a symbolic link, and only if its type, permissions and
// bytes are still the ones holds judged is it renamed over, with nothing
// between that comparison and the rename: git has no lock on work tree files,
// and a change another writer makes in that short window is lost, as under
// git checkout.
func (a *App) swapWorkTreeFile(path, full string, content []byte, mode os.FileMode, holds func([]byte) (bool, error)) (bool, error) {
	tmp, err := os.CreateTemp(filepath.Dir(full), ".graft-"+filepath.Base(full)+"-*")
	if err != nil {
		return false, fmt.Errorf("a new %s beside it: %w", path, err)
	}
	_, writeErr := tmp.Write(content)
	closeErr := tmp.Close()
	chmodErr := os.Chmod(tmp.Name(), mode.Perm())
	if err := errors.Join(writeErr, closeErr, chmodErr); err != nil {
		return false, errors.Join(err, os.Remove(tmp.Name()))
	}
	if a.beforeWorkTreeSwap != nil {
		a.beforeWorkTreeSwap(path)
	}
	now, same, err := readUnchanged(full, mode)
	if err == nil && same {
		same, err = holds(now)
	}
	if err == nil && same {
		var again []byte
		again, same, err = readUnchanged(full, mode)
		same = same && bytes.Equal(again, now)
	}
	if err != nil || !same {
		return false, errors.Join(err, os.Remove(tmp.Name()))
	}
	if err := os.Rename(tmp.Name(), full); err != nil {
		return false, errors.Join(err, os.Remove(tmp.Name()))
	}
	return true, nil
}

// readUnchanged reads the file at full without following a symbolic link and
// says whether it is still there with mode, its type and permissions; a path
// gone, turned into a link or made unreadable by a new mode is not unchanged,
// and not an error.
func readUnchanged(full string, mode os.FileMode) ([]byte, bool, error) {
	file, err := os.OpenFile(full, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ELOOP) {
		return nil, false, nil
	}
	if errors.Is(err, os.ErrPermission) {
		info, statErr := os.Lstat(full)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			return nil, false, nil
		case statErr != nil:
			return nil, false, fmt.Errorf("reading %s: %w", full, statErr)
		case info.Mode() != mode:
			return nil, false, nil
		}
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading %s: %w", full, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("reading %s: %w", full, err)
	}
	if info.Mode() != mode {
		return nil, false, nil
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, false, fmt.Errorf("reading %s: %w", full, err)
	}
	return data, true, nil
}
