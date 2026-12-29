package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// file_states sends operation (+, ~, -) and type (f, d), octal mode, for a
// directory whose mode changed the one before, else whether the parent of a
// new path had entries, then size, digest and relative name.
type hostChange struct {
	name, sum                        string
	size                             int64
	mode, before                     fs.FileMode
	create, remove, dir, emptyParent bool
	skip, made                       bool
	tmp                              string
}

func (w *hostWrites) manifest(digest string) ([]hostChange, error) {
	seen := map[string]bool{}
	var changes []hostChange
	var total int64
	h := sha256.New()
	for _, line := range w.files {
		state, ok := strings.CutPrefix(line, hostStateMark)
		f := strings.SplitN(state, " ", 6)
		if !ok || len(f) != 6 || len(f[0]) != 2 || !strings.ContainsAny(f[0][:1], "+~-") || !strings.ContainsAny(f[0][1:], "fd") {
			return nil, errors.New("invalid file state")
		}
		fmt.Fprintln(h, state)
		mode, modeErr := hostMode(f[1])
		before, beforeErr := hostMode(f[2])
		size, sizeErr := strconv.ParseInt(f[3], 10, 64)
		c := hostChange{
			name: f[5], sum: f[4], size: size, mode: mode, before: before,
			create: f[0][0] == '+', remove: f[0][0] == '-', dir: f[0][1] == 'd', emptyParent: f[2] == "0",
		}
		if modeErr != nil || beforeErr != nil || sizeErr != nil || size < 0 || size > hostStateBytes-total ||
			!filepath.IsLocal(c.name) || c.name == "." || filepath.Clean(c.name) != c.name || strings.Contains("/"+c.name+"/", "/.git/") || seen[c.name] ||
			!c.dir && !c.remove && len(c.sum) != sha256.Size*2 {
			return nil, fmt.Errorf("invalid state for %q", c.name)
		}
		total += size
		seen[c.name] = true
		changes = append(changes, c)
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return nil, errors.New("list SHA-256 mismatch")
	}
	return changes, nil
}

// hostMode reads the octal mode find and stat print.
func hostMode(octal string) (fs.FileMode, error) {
	bits, err := strconv.ParseUint(octal, 8, 12)
	mode := fs.FileMode(bits & 0777)
	if bits&04000 != 0 {
		mode |= fs.ModeSetuid
	}
	if bits&02000 != 0 {
		mode |= fs.ModeSetgid
	}
	if bits&01000 != 0 {
		mode |= fs.ModeSticky
	}
	return mode, err
}

var errChangedHere = errors.New("the file changed here")

// hostConflict is why files cannot come back that holds on the next run too.
type hostConflict string

func (c hostConflict) Error() string { return string(c) }

func changedAfter(info fs.FileInfo, sent time.Time) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return !ok || !time.Unix(st.Ctim.Unix()).Before(sent)
}

// conflictHere is a hostConflict, unless what it is about came here during
// the step.
func conflictHere(info fs.FileInfo, sent time.Time, why string) error {
	if changedAfter(info, sent) {
		return errChangedHere
	}
	return hostConflict(why)
}

// Check each component: os.Root itself permits links within the tree.
func localStatus(root *os.Root, name string, sent time.Time) (fs.FileInfo, error) {
	var prefix string
	for part := range strings.SplitSeq(name, "/") {
		prefix = filepath.Join(prefix, part)
		info, err := root.Lstat(prefix)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, conflictHere(info, sent, "symbolic link at "+prefix)
		}
		if prefix == name {
			return info, nil
		}
		if !info.IsDir() {
			return nil, conflictHere(info, sent, prefix+" is not a directory")
		}
	}
	return nil, errChangedHere
}

func (c *hostChange) sameHere(root *os.Root, sent time.Time) (bool, error) {
	info, err := localStatus(root, c.name, sent)
	if err != nil {
		return false, err
	}
	if info == nil {
		if !c.create || c.made {
			return false, errChangedHere
		}
		return false, nil
	}
	if info.IsDir() != c.dir || !c.dir && !info.Mode().IsRegular() {
		return false, conflictHere(info, sent, "different file type")
	}
	mode := info.Mode() &^ fs.ModeDir
	if c.dir {
		if c.made {
			return false, nil
		}
		if c.create && mode != c.mode {
			return false, conflictHere(info, sent, "directory already exists with different permissions")
		}
		// Its ctime tells nothing: any new entry changes it.
		if c.remove && mode != c.mode || !c.create && !c.remove && mode != c.mode && mode != c.before {
			return false, errChangedHere
		}
		return !c.remove && mode == c.mode, nil
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, errors.New("its status here is unknown")
	}
	if !c.create && changedAfter(info, sent) {
		return false, errChangedHere
	}
	if !c.create && st.Nlink > 1 {
		return false, hostConflict("hard link")
	}
	if c.remove {
		return false, nil
	}
	if mode == c.mode && info.Size() == c.size {
		file, err := root.OpenFile(c.name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return false, err
		}
		defer file.Close()
		h := sha256.New()
		if _, err := io.Copy(h, file); err != nil {
			return false, err
		}
		after, err := file.Stat()
		if err != nil {
			return false, err
		}
		if st2, ok := after.Sys().(*syscall.Stat_t); !ok || !os.SameFile(info, after) || st2.Ctim != st.Ctim {
			return false, errChangedHere
		}
		if hex.EncodeToString(h.Sum(nil)) == c.sum {
			return true, nil
		}
	}
	if c.create {
		return false, conflictHere(info, sent, "already exists here with different contents or permissions")
	}
	return false, nil
}

// checkHostChanges runs before staging and before installation. Ignore only
// our own staging paths when checking what the host saw in a directory.
func checkHostChanges(root *os.Root, changes []hostChange, sent time.Time, staged bool) error {
	deleted := map[string]bool{}
	ours := map[string]bool{}
	for i := range changes {
		c := &changes[i]
		same, err := c.sameHere(root, sent)
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		if staged && same != c.skip {
			return fmt.Errorf("%s: %w", c.name, errChangedHere)
		}
		c.skip = same
		if c.remove {
			deleted[c.name] = true
		}
		if c.made {
			ours[c.name] = true
		}
		if c.tmp != "" {
			ours[c.tmp] = true
		}
	}
	checked := map[string]bool{}
	for _, c := range changes {
		var dir string
		switch {
		case c.remove && c.dir:
			dir = c.name
		case c.create && c.emptyParent && !c.skip:
			dir = filepath.Dir(c.name)
		default:
			continue
		}
		if checked[dir] {
			continue
		}
		checked[dir] = true
		d, err := root.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if !staged && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		names, err := d.Readdirnames(-1)
		d.Close()
		if err != nil {
			return err
		}
		for _, name := range names {
			path := filepath.Join(dir, name)
			if ours[path] || c.remove && deleted[path] {
				continue
			}
			info, err := root.Lstat(path)
			if err != nil {
				return err
			}
			return fmt.Errorf("%s: %w", path, conflictHere(info, sent, dir+" is not empty here"))
		}
	}
	return nil
}

// shownFiles names as many files as the wrapper would and counts the rest.
func shownFiles(files []string) []string {
	if len(files) <= hostWroteShown {
		return files
	}
	return append(files[:hostWroteShown:hostWroteShown], fmt.Sprintf("and %d more", len(files)-hostWroteShown))
}
