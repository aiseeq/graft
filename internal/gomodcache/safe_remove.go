package gomodcache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

var errSymlinkPath = errors.New("symlink in module cache path")

// openParent walks from the already-resolved cache root. O_NOFOLLOW on every
// open prevents a component below GOMODCACHE from redirecting an operation.
func openParent(cache, path string) (int, string, error) {
	rel, err := filepath.Rel(cache, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return -1, "", fmt.Errorf("path %s is outside module cache", path)
	}
	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	fd, err := unix.Open(cache, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, "", fmt.Errorf("open cache root %s: %w", cache, err)
	}
	for _, part := range parts[:len(parts)-1] {
		next, openErr := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			var statErr error
			var st unix.Stat_t
			if errors.Is(openErr, unix.ENOTDIR) {
				statErr = unix.Fstatat(fd, part, &st, unix.AT_SYMLINK_NOFOLLOW)
			}
			unix.Close(fd)
			return -1, "", cacheComponentOpenError(part, openErr, statErr, st.Mode)
		}
		unix.Close(fd)
		fd = next
	}
	return fd, parts[len(parts)-1], nil
}

// cacheComponentOpenError preserves openat's error when the follow-up lstat
// races with a changing cache path; only a confirmed symlink changes the result.
func cacheComponentOpenError(part string, openErr, statErr error, mode uint32) error {
	if errors.Is(openErr, unix.ELOOP) || (errors.Is(openErr, unix.ENOTDIR) && statErr == nil && mode&unix.S_IFMT == unix.S_IFLNK) {
		return errSymlinkPath
	}
	return fmt.Errorf("open cache component %s: %w", part, openErr)
}

func cachePathHasSymlink(cache, path string) (bool, error) {
	rel, err := filepath.Rel(cache, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false, fmt.Errorf("path %s is outside module cache", path)
	}
	current := cache
	for part := range strings.SplitSeq(filepath.Clean(rel), string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if errors.Is(statErr, fs.ErrNotExist) {
			return false, nil
		}
		if statErr != nil {
			return false, fmt.Errorf("inspect cache path %s: %w", current, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true, nil
		}
	}
	parent, leaf, err := openParent(cache, path)
	if err != nil {
		if errors.Is(err, errSymlinkPath) {
			return true, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer unix.Close(parent)
	var st unix.Stat_t
	err = unix.Fstatat(parent, leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect cache path %s: %w", path, err)
	}
	return st.Mode&unix.S_IFMT == unix.S_IFLNK, nil
}

func openCacheLock(cache, path string) (*os.File, error) {
	parent, leaf, err := openParent(cache, path)
	if err != nil {
		return nil, fmt.Errorf("inspect cache lock %s: %w", path, err)
	}
	defer unix.Close(parent)
	var st unix.Stat_t
	if err := unix.Fstatat(parent, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return nil, errSymlinkPath
	} else if err != nil && !errors.Is(err, unix.ENOENT) {
		return nil, err
	}
	fd, err := unix.Openat(parent, leaf, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o666)
	if errors.Is(err, unix.ELOOP) {
		return nil, errSymlinkPath
	}
	if err != nil {
		return nil, fmt.Errorf("open cache lock %s: %w", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// createCacheMark creates the empty file path, as go writes a .partial mark,
// and syncs its directory so the mark reaches the disk before any removal it
// guards: after a power loss the directory is never found incomplete
// without it.
func createCacheMark(cache, path string) error {
	parent, leaf, err := openParent(cache, path)
	if err != nil {
		return fmt.Errorf("create cache mark %s: %w", path, err)
	}
	defer unix.Close(parent)
	var st unix.Stat_t
	if err := unix.Fstatat(parent, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return errSymlinkPath
	} else if err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	fd, err := unix.Openat(parent, leaf, unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o666)
	if errors.Is(err, unix.ELOOP) {
		return errSymlinkPath
	}
	if err != nil {
		return fmt.Errorf("create cache mark %s: %w", path, err)
	}
	if err := unix.Close(fd); err != nil {
		return fmt.Errorf("close cache mark %s: %w", path, err)
	}
	if err := unix.Fsync(parent); err != nil {
		return fmt.Errorf("sync cache directory for mark %s: %w", path, err)
	}
	return nil
}

func removeCachePath(cache, path string, during func(string, string) error) error {
	parent, leaf, err := openParent(cache, path)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	_, err = removeAt(parent, leaf, path, during)
	return err
}

func removeAt(parent int, name, display string, during func(string, string) error) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("inspect %s: %w", display, err)
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return false, errSymlinkPath
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		if err := removeDirectoryAt(parent, name, display, st, during); err != nil {
			return false, err
		}
	} else if st.Mode&unix.S_IFMT == unix.S_IFREG {
		file, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if errors.Is(err, unix.ELOOP) {
			return false, errSymlinkPath
		}
		if err != nil {
			return false, fmt.Errorf("open file %s for removal: %w", display, err)
		}
		chmodErr := unix.Fchmod(file, st.Mode&0o7777|0o200)
		unix.Close(file)
		if chmodErr != nil {
			return false, fmt.Errorf("make file writable %s: %w", display, chmodErr)
		}
	}
	var parentStat unix.Stat_t
	if err := unix.Fstat(parent, &parentStat); err != nil {
		return false, fmt.Errorf("inspect parent of %s: %w", display, err)
	}
	if parentStat.Mode&0o200 == 0 {
		if err := unix.Fchmod(parent, parentStat.Mode&0o7777|0o200); err != nil {
			return false, fmt.Errorf("make parent of %s writable: %w", display, err)
		}
	}
	flags := 0
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(parent, name, flags); err != nil {
		return false, fmt.Errorf("unlink %s: %w", display, err)
	}
	return true, nil
}

func removeDirectoryAt(parent int, name, display string, st unix.Stat_t, during func(string, string) error) error {
	dirfd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ELOOP) {
		return errSymlinkPath
	}
	if err != nil {
		return fmt.Errorf("open directory %s: %w", display, err)
	}
	defer unix.Close(dirfd)
	if err := unix.Fchmod(dirfd, st.Mode&0o7777|0o200); err != nil {
		return fmt.Errorf("make directory writable %s: %w", display, err)
	}
	dup, err := unix.Dup(dirfd)
	if err != nil {
		return fmt.Errorf("duplicate directory %s: %w", display, err)
	}
	dirFile := os.NewFile(uintptr(dup), display)
	entries, readErr := dirFile.ReadDir(-1)
	closeErr := dirFile.Close()
	if readErr != nil {
		return fmt.Errorf("read directory %s: %w", display, readErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close directory %s: %w", display, closeErr)
	}
	for _, entry := range entries {
		child := filepath.Join(display, entry.Name())
		if _, err := removeAt(dirfd, entry.Name(), child, during); err != nil {
			return err
		}
		if during != nil {
			if err := during(display, child); err != nil {
				return err
			}
		}
	}
	return nil
}
