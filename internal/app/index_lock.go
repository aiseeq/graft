package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/gitx"
)

// indexLockWait is how long graft waits for another git to let go of the
// index; indexLockPoll is how often it tries meanwhile.
var (
	indexLockWait = 3 * time.Second
	indexLockPoll = 20 * time.Millisecond
)

// indexLockedError is an index lock still held by another process when graft
// stopped waiting for it.
type indexLockedError struct {
	path   string
	waited time.Duration
}

func (e *indexLockedError) Error() string {
	return fmt.Sprintf("%s is held by another git process (waited %s)", e.path, e.waited.Round(time.Millisecond))
}

// liveIndexPath is the file the repository's own index lives in.
func liveIndexPath(repo *gitx.Repo) (string, error) {
	if repo.IndexFile != "" {
		return repo.IndexFile, nil
	}
	out, err := repo.Git("rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", fmt.Errorf("finding the index: %w", err)
	}
	return filepath.FromSlash(strings.TrimSpace(out)), nil
}

// withLiveIndex runs fn holding git's own lock on the live index, the
// index.lock every git command that writes the index takes, and fn reads and
// writes a private copy of the index made under the lock. When fn says it
// changed the copy, the copy becomes the live index as git makes one: written
// into the lock file, which is renamed over the index. Another git that wants
// the index meanwhile finds it locked and says so; one that held it first is
// waited for, up to indexLockWait, and its index is the one fn reads.
func (a *App) withLiveIndex(repo *gitx.Repo, fn func(locked *gitx.Repo) (bool, error)) error {
	live, err := liveIndexPath(repo)
	if err != nil {
		return err
	}
	lockPath := live + ".lock"
	lock, err := acquireIndexLock(lockPath)
	if err != nil {
		return err
	}
	// A panic in fn, or a goroutine exit, still gives the lock up, and the
	// panic goes on: a lock left behind would refuse every later git.
	settled := false
	defer func() {
		if settled {
			return
		}
		if err := releaseIndexLock(lock, lockPath); err != nil {
			a.warn("%v", err)
		}
	}()
	data, changed, err := a.runOnIndexCopy(repo, live, fn)
	settled = true
	if err != nil || !changed {
		return errors.Join(err, releaseIndexLock(lock, lockPath))
	}
	return commitIndexLock(lock, lockPath, live, data)
}

// acquireIndexLock creates the lock file as git does, waiting for another
// holder up to indexLockWait.
func acquireIndexLock(lockPath string) (*os.File, error) {
	started := time.Now()
	for {
		lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("locking the index: %w", err)
		}
		if time.Since(started) >= indexLockWait {
			return nil, &indexLockedError{path: lockPath, waited: time.Since(started)}
		}
		time.Sleep(indexLockPoll)
	}
}

// releaseIndexLock gives the lock up and leaves the index as it was.
func releaseIndexLock(lock *os.File, lockPath string) error {
	if err := errors.Join(lock.Close(), os.Remove(lockPath)); err != nil {
		return fmt.Errorf("releasing the index lock: %w", err)
	}
	return nil
}

// commitIndexLock writes data into the lock file and renames it over the
// index, as git does.
func commitIndexLock(lock *os.File, lockPath, live string, data []byte) error {
	_, writeErr := lock.Write(data)
	if err := errors.Join(writeErr, lock.Sync()); err != nil {
		return errors.Join(fmt.Errorf("writing the new index: %w", err), releaseIndexLock(lock, lockPath))
	}
	if err := lock.Close(); err != nil {
		return errors.Join(fmt.Errorf("writing the new index: %w", err), removeIndexLock(lockPath))
	}
	if err := os.Rename(lockPath, live); err != nil {
		return errors.Join(fmt.Errorf("putting the new index in place: %w", err), removeIndexLock(lockPath))
	}
	return nil
}

func removeIndexLock(lockPath string) error {
	if err := os.Remove(lockPath); err != nil {
		return fmt.Errorf("removing the index lock: %w", err)
	}
	return nil
}

// runOnIndexCopy runs fn on a private copy of the index at live and gives
// the copy's bytes when fn changed it.
func (a *App) runOnIndexCopy(repo *gitx.Repo, live string, fn func(locked *gitx.Repo) (bool, error)) ([]byte, bool, error) {
	dir, err := os.MkdirTemp("", "graft-live-index-")
	if err != nil {
		return nil, false, fmt.Errorf("a directory for the index copy: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			a.warn("removing the index copy: %v", err)
		}
	}()
	copyPath := filepath.Join(dir, "index")
	data, err := os.ReadFile(live)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, false, fmt.Errorf("reading the index: %w", err)
	default:
		if err := os.WriteFile(copyPath, data, 0o600); err != nil {
			return nil, false, fmt.Errorf("copying the index: %w", err)
		}
	}
	locked := *repo
	locked.IndexFile = copyPath
	changed, err := fn(&locked)
	if err != nil || !changed {
		return nil, false, err
	}
	data, err = os.ReadFile(copyPath)
	if err != nil {
		return nil, false, fmt.Errorf("reading the new index: %w", err)
	}
	return data, true, nil
}
