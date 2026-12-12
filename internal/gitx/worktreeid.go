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

// WorkTreeID identifies the bytes and modes visible to checks on disk.
// Staging or committing the same files leaves the ID unchanged.
func (r *Repo) WorkTreeID() (string, error) {
	return r.ContentID(nil)
}

// ContentID is WorkTreeID with the paths exclude takes left out.
func (r *Repo) ContentID(exclude func(path string) bool) (string, error) {
	tree := sha256.New()
	tree.Write([]byte("graft-raw-tree-v1\x00"))
	content := sha256.New()
	buf := make([]byte, 32*1024)
	err := r.WalkWorkTree(func(name string, mode os.FileMode) error {
		if exclude != nil && exclude(name) {
			return nil
		}
		path := filepath.Join(r.Root, filepath.FromSlash(name))
		content.Reset()
		switch {
		case mode.IsRegular():
			if err := hashFile(content, path, buf); err != nil {
				return err
			}
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			io.WriteString(content, target)
		default:
			return fmt.Errorf("unsupported work tree entry %s (%s)", name, mode)
		}
		// Git paths cannot contain NUL. The digest has a fixed width.
		fmt.Fprintf(tree, "%s\x00%o\x00", name, mode)
		tree.Write(content.Sum(buf[:0]))
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(tree.Sum(nil)), nil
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

// WalkWorkTree visits existing tracked and non-ignored untracked paths in
// sorted order. Git supplies only names. Even a path Git considers clean
// may have different bytes or permissions on disk.
func (r *Repo) WalkWorkTree(visit func(name string, mode os.FileMode) error) error {
	out, err := InOtherStrict(r.Root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return fmt.Errorf("listing work tree files: %w", err)
	}
	names := strings.Split(out, "\x00")
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if name == "" {
			continue
		}
		info, err := os.Lstat(filepath.Join(r.Root, filepath.FromSlash(name)))
		if os.IsNotExist(err) {
			continue // Tracked but deleted on disk.
		}
		if err != nil {
			return err
		}
		if err := visit(name, info.Mode()); err != nil {
			return err
		}
	}
	return nil
}
