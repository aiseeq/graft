package lock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/graft/v2/internal/fsx"
)

// liveAttempts bounds how often createLive tries a new name when a reader
// took the file for a dead one before its owner locked it.
const liveAttempts = 10

// beforeLock runs between writing a live file and locking it: a test takes
// it for dead there.
var beforeLock = func(string) {}

// createLive writes data to a new file named by pattern (os.CreateTemp, in
// dir) that stays live while the returned lock is held: its owner holds it
// shared, and gone reports a file no process holds. A lock, unlike a pid,
// means the same to a process in another PID namespace, a sandbox sharing
// the directory, and dies with its owner.
func createLive(dir, pattern string, data []byte) (*os.File, string, error) {
	for range liveAttempts {
		f, err := os.CreateTemp(dir, pattern)
		if err != nil {
			return nil, "", fmt.Errorf("creating a live file: %w", err)
		}
		name := f.Name()
		_, writeErr := f.Write(data)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return nil, "", errors.Join(err, fsx.Remove(name))
		}
		beforeLock(name)
		fl, err := os.OpenFile(name, os.O_RDONLY, 0)
		if errors.Is(err, os.ErrNotExist) {
			// A reader took it for dead before it was opened again.
			continue
		}
		if err != nil {
			return nil, "", errors.Join(fmt.Errorf("locking %s: %w", name, err), fsx.Remove(name))
		}
		err = filelock.TryLockFile(fl, filelock.Shared)
		if errors.Is(err, filelock.ErrBusy) {
			_ = fl.Close()
			// A reader holds it, about to remove it as dead.
			continue
		}
		if err != nil {
			return nil, "", errors.Join(fmt.Errorf("locking %s: %w", name, err), fl.Close(), fsx.Remove(name))
		}
		held, err := fl.Stat()
		if err != nil {
			filelock.Unlock(fl)
			return nil, "", errors.Join(err, fsx.Remove(name))
		}
		if now, err := os.Stat(name); err == nil && os.SameFile(held, now) {
			return fl, name, nil
		}
		// A reader took it for dead before the lock was taken.
		filelock.Unlock(fl)
	}
	return nil, "", fmt.Errorf("could not keep a live file %s in %s: readers took it for dead %d times", pattern, dir, liveAttempts)
}

// Reserve creates a live file with data and keeps it until release is called
// or the owner process exits.
func Reserve(dir, pattern string, data []byte) (release func() error, err error) {
	_, release, err = ReserveNamed(dir, pattern, data)
	return release, err
}

// ReserveNamed is Reserve that also returns the live file's path, so that
// others can ask Alive whether this reservation still stands.
func ReserveNamed(dir, pattern string, data []byte) (name string, release func() error, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, fmt.Errorf("creating reserve directory: %w", err)
	}
	fl, name, err := createLive(dir, pattern, data)
	if err != nil {
		return "", nil, err
	}
	var once sync.Once
	var releaseErr error
	return name, func() error {
		once.Do(func() { releaseErr = releaseLive(fl, name) })
		return releaseErr
	}, nil
}

// Alive reports whether a process still holds the live file at name: false
// once its owner released it or exited. A dead file is removed.
func Alive(name string) (bool, error) {
	dead, err := gone(name)
	return !dead && err == nil, err
}

// LiveFile is the path and contents of one live file.
type LiveFile struct {
	Path string
	Data []byte
}

// LiveData reads live files matching glob and removes dead ones.
// A live file that cannot be read fails the scan with its path.
func LiveData(dir, glob string) ([]LiveFile, error) {
	return liveData(dir, glob, true)
}

// LiveDataRaw reads live files matching glob and removes dead ones without
// validating their contents as JSON. Callers can then treat damaged records
// conservatively instead of failing the entire scan.
func LiveDataRaw(dir, glob string) ([]LiveFile, error) {
	return liveData(dir, glob, false)
}

func liveData(dir, glob string, validateJSON bool) ([]LiveFile, error) {
	pattern := filepath.Join(dir, glob)
	names, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("listing live files %s: %w", pattern, err)
	}
	var rows []LiveFile
	for _, name := range names {
		dead, err := gone(name)
		if err != nil {
			return nil, err
		}
		if dead {
			continue
		}
		data, err := os.ReadFile(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading live file %s: %w", name, err)
		}
		if validateJSON && !json.Valid(data) {
			return nil, fmt.Errorf("decoding live file %s: invalid JSON", name)
		}
		rows = append(rows, LiveFile{Path: name, Data: data})
	}
	return rows, nil
}

// releaseLive gives a live file up and removes it.
func releaseLive(fl *os.File, name string) error {
	filelock.Unlock(fl)
	return removeDead(name)
}

// gone removes the live file at name when no process holds it and reports
// whether it did, or found it removed already.
func gone(name string) (bool, error) {
	return probe(name, func() error { return removeDead(name) })
}

// probe reports whether no process holds the live file at name, or whether it
// is removed already. dead, when not nil, is called for a file nobody holds
// while the probe's lock keeps an owner off it.
func probe(name string, dead func() error) (bool, error) {
	fl, err := os.OpenFile(name, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("probing %s: %w", filepath.Base(name), err)
	}
	err = filelock.TryLockFile(fl, filelock.Exclusive)
	if errors.Is(err, filelock.ErrBusy) {
		return false, fl.Close()
	}
	if err != nil {
		return false, errors.Join(fmt.Errorf("probing %s: %w", filepath.Base(name), err), fl.Close())
	}
	if dead != nil {
		// The lock still held, an owner that locks the file next finds no file.
		err = dead()
	}
	filelock.Unlock(fl)
	return true, err
}

// removeDead removes a live file no process holds.
func removeDead(name string) error {
	if err := fsx.Remove(name); err != nil && !busy(err) {
		return err
	}
	return nil
}
