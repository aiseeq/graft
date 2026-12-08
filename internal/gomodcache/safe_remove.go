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
		return -1, "", err
	}
	for _, part := range parts[:len(parts)-1] {
		next, openErr := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			if errors.Is(openErr, unix.ELOOP) {
				unix.Close(fd)
				return -1, "", errSymlinkPath
			}
			if errors.Is(openErr, unix.ENOTDIR) {
				var st unix.Stat_t
				if statErr := unix.Fstatat(fd, part, &st, unix.AT_SYMLINK_NOFOLLOW); statErr == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
					unix.Close(fd)
					return -1, "", errSymlinkPath
				}
			}
			unix.Close(fd)
			return -1, "", openErr
		}
		unix.Close(fd)
		fd = next
	}
	return fd, parts[len(parts)-1], nil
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
			return false, statErr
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
		return false, err
	}
	return st.Mode&unix.S_IFMT == unix.S_IFLNK, nil
}

func openCacheLock(cache, path string) (*os.File, error) {
	parent, leaf, err := openParent(cache, path)
	if err != nil {
		return nil, err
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
		return nil, err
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
		return err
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
		return err
	}
	if err := unix.Close(fd); err != nil {
		return err
	}
	return unix.Fsync(parent)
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
		return false, err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return false, errSymlinkPath
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		dirfd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if errors.Is(err, unix.ELOOP) {
			return false, errSymlinkPath
		}
		if err != nil {
			return false, err
		}
		defer unix.Close(dirfd)
		if err := unix.Fchmod(dirfd, st.Mode&0o7777|0o200); err != nil {
			return false, err
		}
		dup, err := unix.Dup(dirfd)
		if err != nil {
			return false, err
		}
		dirFile := os.NewFile(uintptr(dup), display)
		entries, readErr := dirFile.ReadDir(-1)
		closeErr := dirFile.Close()
		if readErr != nil {
			return false, readErr
		}
		if closeErr != nil {
			return false, closeErr
		}
		for _, entry := range entries {
			child := filepath.Join(display, entry.Name())
			if _, err := removeAt(dirfd, entry.Name(), child, during); err != nil {
				return false, err
			}
			if during != nil {
				if err := during(display, child); err != nil {
					return false, err
				}
			}
		}
	} else if st.Mode&unix.S_IFMT == unix.S_IFREG {
		file, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if errors.Is(err, unix.ELOOP) {
			return false, errSymlinkPath
		}
		if err != nil {
			return false, err
		}
		chmodErr := unix.Fchmod(file, st.Mode&0o7777|0o200)
		unix.Close(file)
		if chmodErr != nil {
			return false, chmodErr
		}
	}
	var parentStat unix.Stat_t
	if err := unix.Fstat(parent, &parentStat); err != nil {
		return false, err
	}
	if parentStat.Mode&0o200 == 0 {
		if err := unix.Fchmod(parent, parentStat.Mode&0o7777|0o200); err != nil {
			return false, err
		}
	}
	flags := 0
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(parent, name, flags); err != nil {
		return false, err
	}
	return true, nil
}
