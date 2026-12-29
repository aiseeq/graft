package tasks

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Check the archive against the manifest before touching the tree. On the
// second pass stream the contents directly into siblings of the targets.
func readHostArchive(data []byte, changes []hostChange, root *os.Root) error {
	var tr *tar.Reader
	for i := range changes {
		c := &changes[i]
		if c.dir || c.remove {
			continue
		}
		if tr == nil {
			gz, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				return err
			}
			defer gz.Close()
			tr = tar.NewReader(gz)
		}
		h, err := tr.Next()
		if err != nil {
			return fmt.Errorf("reading %s: %w", c.name, err)
		}
		if h.Typeflag != tar.TypeReg || h.Name != c.name || h.Size != c.size || h.FileInfo().Mode() != c.mode {
			return fmt.Errorf("unexpected archive entry for %s", c.name)
		}
		if root == nil {
			hash := sha256.New()
			if _, err := io.Copy(hash, tr); err != nil {
				return err
			}
			if hex.EncodeToString(hash.Sum(nil)) != c.sum {
				return fmt.Errorf("%s: SHA-256 mismatch", c.name)
			}
		} else if !c.skip {
			if err := c.stage(root, tr); err != nil {
				return err
			}
		}
	}
	if tr == nil {
		if len(data) != 0 {
			return errors.New("unexpected archive")
		}
	} else if _, err := tr.Next(); err != io.EOF {
		return errors.New("unexpected archive tail")
	}
	return nil
}

func (c *hostChange) stage(root *os.Root, src io.Reader) error {
	name := filepath.Join(filepath.Dir(c.name), ".graft-"+rand.Text())
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	c.tmp = name
	if _, err = io.Copy(f, src); err == nil {
		err = f.Chmod(c.mode)
	}
	return errors.Join(err, f.Close())
}

func cleanupHostFiles(root *os.Root, changes []hostChange) {
	var dirs []string
	for _, c := range changes {
		if c.tmp != "" {
			_ = root.Remove(c.tmp)
		}
		if c.made {
			dirs = append(dirs, c.name)
		}
	}
	slices.Sort(dirs)
	for _, name := range slices.Backward(dirs) {
		_ = root.Remove(name)
	}
}

func hostNames(changes []hostChange) []string {
	var names []string
	for _, c := range changes {
		name := c.name
		if c.remove {
			name = "deleted: " + name
		}
		names = append(names, name)
	}
	return names
}

// Install files first, then remove children before parents and finish
// directory modes last. Never undo a rename over a possible new edit.
func placeHostFiles(root *os.Root, changes []hostChange, sent time.Time) error {
	slices.SortStableFunc(changes, func(a, b hostChange) int {
		if a.tmp != "" && b.tmp != "" {
			return 0
		}
		if a.tmp != "" {
			return -1
		}
		if b.tmp != "" {
			return 1
		}
		return strings.Compare(b.name, a.name)
	})
	defer cleanupHostFiles(root, changes)
	for i := range changes {
		c := &changes[i]
		// Placing the others took time.
		_, err := c.sameHere(root, sent)
		switch {
		case err != nil:
		case c.tmp != "":
			err = root.Rename(c.tmp, c.name)
			if err == nil {
				c.tmp = ""
			}
		case c.remove:
			err = root.Remove(c.name)
		default:
			err = root.Chmod(c.name, c.mode)
			if err == nil {
				c.made = false
			}
		}
		if err != nil {
			return fmt.Errorf("returning files from host: %w (returned: %s, not returned: %s)", err,
				strings.Join(hostNames(changes[:i]), ", "), strings.Join(hostNames(changes[i:]), ", "))
		}
	}
	return nil
}

func (w *hostWrites) stage(ctx context.Context, root *os.Root, changes []hostChange) error {
	// The wrapper lists created directories in byte order, parents first.
	for i := range changes {
		c := &changes[i]
		if c.dir && c.create && !c.skip {
			if err := root.Mkdir(c.name, 0700); err != nil {
				return err
			}
			c.made = true
		}
	}
	if err := readHostArchive(w.archive.data, changes, root); err != nil {
		return err
	}
	if err := checkHostChanges(root, changes, w.sent, true); err != nil {
		return err
	}
	return ctx.Err()
}

func (w *hostWrites) bringBack(ctx context.Context, dir string, exit int) ([]hostChange, error) {
	if err := w.archive.whole(exit, "step"); err != nil {
		return nil, fmt.Errorf("archive (id, SHA-256 or exit): %w", err)
	}
	digest, large := strings.CutPrefix(w.archive.extra, "large-")
	changes, err := w.manifest(digest)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := checkHostChanges(root, changes, w.sent, false); err != nil {
		return nil, err
	}
	if !large {
		if err := readHostArchive(w.archive.data, changes, nil); err != nil {
			return nil, fmt.Errorf("archive: %w", err)
		}
	}
	if !slices.ContainsFunc(changes, func(c hostChange) bool { return !c.skip }) {
		return nil, nil
	}
	if large {
		return nil, hostConflict("archive over 4 MiB")
	}
	if err := w.stage(ctx, root, changes); err != nil {
		cleanupHostFiles(root, changes)
		return nil, err
	}
	changes = slices.DeleteFunc(changes, func(c hostChange) bool { return c.skip })
	w.returnErr = placeHostFiles(root, changes, w.sent)
	return changes, nil
}
