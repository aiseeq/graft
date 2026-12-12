package gitx

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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

// CheckedWorkTreeID includes ignored files too. Check can veto reuse before
// an entry is read. Both the check and the digest use the same Lstat result.
func (r *Repo) CheckedWorkTreeID(check func(name string, mode os.FileMode, ignored bool) error) (string, error) {
	return r.contentID(nil, check)
}

func (r *Repo) contentID(exclude func(string) bool, check func(string, os.FileMode, bool) error) (string, error) {
	names, ignored, err := r.workTreeNames(check != nil)
	if err != nil {
		return "", err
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
		if check != nil {
			if err := check(name, mode, ignored[name]); err != nil {
				return "", err
			}
		}
		content.Reset()
		switch {
		case mode.IsRegular():
			if err := hashFile(content, path, buf); err != nil {
				return "", err
			}
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return "", err
			}
			io.WriteString(content, target)
		case mode.IsDir():
			// Gitlinks and untracked nested repositories are opaque.
			io.WriteString(content, "160000 dir")
		default:
			return "", fmt.Errorf("unsupported work tree entry %s (%s)", name, mode)
		}
		// Git paths cannot contain NUL. The digest has a fixed width.
		fmt.Fprintf(tree, "%s\x00%o\x00%t\x00", name, mode.Type(), mode.IsRegular() && mode&0o111 != 0)
		tree.Write(content.Sum(buf[:0]))
	}
	return hex.EncodeToString(tree.Sum(nil)), nil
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
