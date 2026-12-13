package gitx

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// WorkTreeID identifies the tree used by test statistics.
func (r *Repo) WorkTreeID() (string, error) {
	return r.ContentID(nil)
}

// ContentID uses the index's mode and object ID, hashing only new or
// modified paths through Git's clean filters. Gitlinks keep their pin.
func (r *Repo) ContentID(exclude func(string) bool) (string, error) {
	index, err := r.GitStrict("ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	entries := map[string]string{}
	dirs := map[string]bool{r.Root: true}
	for rec := range strings.SplitSeq(index, "\x00") {
		if meta, name, ok := strings.Cut(rec, "\t"); ok {
			// Git may see unchanged bytes through a replaced parent.
			if err := checkParents(filepath.Join(r.Root, filepath.Dir(name)), dirs); err != nil && !os.IsNotExist(err) {
				return "", err
			}
			entries[name] = meta[:strings.LastIndexByte(meta, ' ')]
		}
	}
	changed, err := r.GitStrict("ls-files", "--modified", "--others", "--exclude-standard", "--deduplicate", "-z")
	if err != nil {
		return "", err
	}
	var files []string
	// Git expects C-quoted paths, including paths containing newlines.
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`)
	var input strings.Builder
	for name := range strings.SplitSeq(changed, "\x00") {
		name = strings.TrimSuffix(name, "/")
		if name == "" || strings.HasPrefix(entries[name], "160000 ") {
			continue
		}
		full := filepath.Join(r.Root, name)
		info, err := treeInfo(full, dirs)
		switch {
		case os.IsNotExist(err):
			delete(entries, name)
		case err != nil:
			return "", err
		case info.IsDir():
			entries[name] = "160000 dir"
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return "", err
			}
			id, err := r.GitInput(strings.NewReader(target), nil, "hash-object", "--stdin")
			if err != nil {
				return "", err
			}
			entries[name] = "120000 " + strings.TrimSpace(id)
		case info.Mode().IsRegular():
			entries[name] = "100644 "
			if info.Mode()&0o111 != 0 {
				entries[name] = "100755 "
			}
			files = append(files, name)
			fmt.Fprintf(&input, "\"%s\"\n", quote.Replace(name))
		default:
			return "", fmt.Errorf("unsupported work tree entry %s", name)
		}
	}
	if len(files) > 0 {
		out, err := r.GitInput(strings.NewReader(input.String()), nil, "hash-object", "--stdin-paths")
		if err != nil {
			return "", err
		}
		ids := strings.Fields(out)
		if len(ids) != len(files) {
			return "", fmt.Errorf("git hash-object: %d ids for %d files", len(ids), len(files))
		}
		for i, name := range files {
			entries[name] += ids[i]
		}
	}
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		if exclude == nil || !exclude(name) {
			fmt.Fprintf(h, "%s\x00%s\n", name, entries[name])
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func treeInfo(path string, dirs map[string]bool) (os.FileInfo, error) {
	if err := checkParents(filepath.Dir(path), dirs); err != nil {
		return nil, err
	}
	return os.Lstat(path)
}

// Lstat follows intermediate links. Verify each distinct parent from the
// root down before looking up a tracked child that may no longer exist.
func checkParents(dir string, dirs map[string]bool) error {
	if dirs[dir] {
		return nil
	}
	if filepath.Dir(dir) == dir {
		return fmt.Errorf("directory outside work tree: %s", dir)
	}
	info, err := treeInfo(dir, dirs)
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

// RawWorkTreeID hashes disk bytes for the gate, including extra ignored
// fixtures. If check reads a regular file, it returns those bytes to hash.
func (r *Repo) RawWorkTreeID(extra []string, check func(string, os.FileMode) ([]byte, error)) (string, error) {
	out, err := InOtherStrict(r.Root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return "", err
	}
	names := strings.Split(out, "\x00")
	names = append(names[:len(names)-1], extra...)
	slices.Sort(names)
	tree, content := sha256.New(), sha256.New()
	tree.Write([]byte("graft-raw-tree-v3\x00"))
	buf := make([]byte, 32*1024)
	dirs := map[string]bool{r.Root: true}
	for _, name := range slices.Compact(names) {
		path := filepath.Join(r.Root, name)
		info, err := treeInfo(path, dirs)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		mode := info.Mode()
		var data []byte
		if check != nil {
			data, err = check(name, mode)
			if err != nil {
				return "", err
			}
		}
		content.Reset()
		switch {
		case mode.IsRegular() && data == nil:
			if err := hashFile(content, path, buf); err != nil {
				return "", err
			}
		case mode.IsRegular():
			content.Write(data)
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return "", err
			}
			content.Write([]byte(target))
		default:
			return "", fmt.Errorf("unsupported work tree entry %s (%s)", name, mode)
		}
		fmt.Fprintf(tree, "%s\x00%o\x00%t\x00", name, mode.Type(), mode.IsRegular() && mode&0o111 != 0)
		tree.Write(content.Sum(buf[:0]))
	}
	return hex.EncodeToString(tree.Sum(nil)), nil
}
