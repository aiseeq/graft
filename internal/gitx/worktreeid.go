package gitx

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// WorkTreeID identifies the bytes, file types and executable bits on disk.
// Staging or committing the same files leaves the ID unchanged.
func (r *Repo) WorkTreeID() (string, error) {
	return r.ContentID(nil)
}

// ContentID omits ignored untracked paths and the paths exclude takes.
func (r *Repo) ContentID(exclude func(path string) bool) (string, error) {
	return r.contentID(exclude, nil)
}

// WorkTreeEntry shares one Lstat and, when requested, one read with the digest.
type WorkTreeEntry struct {
	Name            string
	Mode            os.FileMode
	Ignored         bool
	HasIgnoredBelow bool // the containing directory has ignored descendants
	path            string
	data            []byte
}

// ReadFile returns the bytes that will be hashed for a regular file.
func (e *WorkTreeEntry) ReadFile() ([]byte, error) {
	if e.data == nil {
		data, err := os.ReadFile(e.path)
		if err != nil {
			return nil, err
		}
		e.data = data
	}
	return e.data, nil
}

// CheckedWorkTreeID checks ignored entries too, but skips ignored regular
// files after the check. Links still contribute to the digest.
func (r *Repo) CheckedWorkTreeID(check func(*WorkTreeEntry) error) (string, error) {
	return r.contentID(nil, check)
}

func (r *Repo) contentID(exclude func(string) bool, check func(*WorkTreeEntry) error) (string, error) {
	names, ignored, err := r.workTreeNames(check != nil)
	if err != nil {
		return "", err
	}
	// Index ancestors up front so a check can see ignored siblings and
	// descendants regardless of their order in the Git listing.
	ignoredDirs := make(map[string]bool)
	for name := range ignored {
		for dir := filepath.Dir(name); !ignoredDirs[dir]; dir = filepath.Dir(dir) {
			ignoredDirs[dir] = true
		}
	}
	tree := sha256.New()
	tree.Write([]byte("graft-raw-tree-v2\x00"))
	content := sha256.New()
	buf := make([]byte, 32*1024)
	dirs := map[string]bool{r.Root: true}
	for _, name := range names {
		name = strings.TrimSuffix(name, "/")
		if name == "" {
			continue
		}
		path := filepath.Join(r.Root, filepath.FromSlash(name))
		if err := checkParents(filepath.Dir(path), dirs); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", err
		}
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue // Tracked but deleted on disk.
		}
		if err != nil {
			return "", err
		}
		if exclude != nil && exclude(name) {
			continue
		}
		mode := info.Mode()
		entry := WorkTreeEntry{Name: name, Mode: mode, path: path}
		if check != nil {
			entry.Ignored = ignored[name]
			entry.HasIgnoredBelow = ignoredDirs[filepath.Dir(name)]
			if err := check(&entry); err != nil {
				return "", err
			}
			if entry.Ignored && mode.IsRegular() {
				continue
			}
		}
		content.Reset()
		if err := entry.hashContent(content, buf); err != nil {
			return "", err
		}
		// Git paths cannot contain NUL. The digest has a fixed width.
		fmt.Fprintf(tree, "%s\x00%o\x00%t\x00", name, mode.Type(), mode.IsRegular() && mode&0o111 != 0)
		tree.Write(content.Sum(buf[:0]))
	}
	return hex.EncodeToString(tree.Sum(nil)), nil
}

func (e *WorkTreeEntry) hashContent(content hash.Hash, buf []byte) error {
	switch {
	case e.Mode.IsRegular():
		if e.data == nil {
			return hashFile(content, e.path, buf)
		}
		content.Write(e.data)
	case e.Mode&os.ModeSymlink != 0:
		target, err := os.Readlink(e.path)
		if err != nil {
			return fmt.Errorf("reading link %s: %w", e.Name, err)
		}
		content.Write([]byte(target))
		if e.Ignored {
			// An ignored link can expose another ignored file as an
			// input. Track target metadata without opening that file.
			info, err := os.Stat(e.path)
			if err != nil {
				return fmt.Errorf("checking target of %s: %w", e.Name, err)
			}
			if info.Mode().IsRegular() {
				fmt.Fprintf(content, "\x00%d\x00%d", info.Size(), info.ModTime().UnixNano())
			}
		}
	case e.Mode.IsDir():
		// Gitlinks and untracked nested repositories are opaque.
		content.Write([]byte("160000 dir"))
	default:
		return fmt.Errorf("unsupported work tree entry %s (%s)", e.Name, e.Mode)
	}
	return nil
}

func (r *Repo) workTreeNames(includeIgnored bool) ([]string, map[string]bool, error) {
	out, err := InOtherStrict(r.Root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, nil, fmt.Errorf("listing work tree files: %w", err)
	}
	names := strings.Split(out, "\x00")
	ignored := map[string]bool{}
	if includeIgnored {
		// Do not collapse directories: ignored sources and symlinks can
		// occur at any depth below an ignored directory.
		out, err := InOtherStrict(r.Root, "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
		if err != nil {
			return nil, nil, fmt.Errorf("listing ignored files: %w", err)
		}
		for name := range strings.SplitSeq(out, "\x00") {
			if name == "" {
				continue
			}
			ignored[strings.TrimSuffix(name, "/")] = true
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names), ignored, nil
}

// Lstat follows intermediate links. Verify each distinct parent from the
// root down before looking up a tracked child that may no longer exist.
func checkParents(dir string, dirs map[string]bool) error {
	if dirs[dir] {
		return nil
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return fmt.Errorf("directory outside work tree: %s", dir)
	}
	if err := checkParents(parent, dirs); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("work tree parent is not a directory: %s", dir)
	}
	dirs[dir] = true
	return nil
}

func hashFile(dst io.Writer, path string, buf []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// Hide File.WriteTo so CopyBuffer reuses the same buffer for every file.
	_, err = io.CopyBuffer(dst, struct{ io.Reader }{f}, buf)
	return err
}
