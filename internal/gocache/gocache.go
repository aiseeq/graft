// Package gocache trims the Go build cache to an age shorter than the go
// command's own: go removes entries unused for five days, a limit it does
// not let the user change.
package gocache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/trimbatch"
)

// readme starts the README the go command writes into its cache: a
// directory without it is not trimmed.
const readme = "This directory holds cached build artifacts from the Go build system."

// Subdirs is the number of the cache's subdirectories, 00 to ff.
const Subdirs = 256

// MarkInterval is how seldom the go command refreshes the mtime of an entry
// it uses: an entry used within this long may look that much older.
const MarkInterval = time.Hour

// BatchEntries bounds the metadata work in one cache trim batch.
const BatchEntries = trimbatch.MaxEntries

// batchBytes bounds the estimated bytes removed in one cache trim batch.
const batchBytes = trimbatch.MaxBytes

// Result counts the entries a trim takes, with apply or without, and keeps.
// CacheValidated reports whether the cache README passed validation.
type Result struct {
	Removed, Kept, Remaining                int
	RemovedBytes, KeptBytes, RemainingBytes int64
	CacheValidated                          bool
	// Next is where a later run starts when this one stopped before the end
	// of the cache (Stopped): the subdirectory it had no time for, or the one
	// after an error, for an entry that cannot be removed must not keep every
	// run from the others.
	Next    int
	Stopped bool
}

// Options controls a trim. BeforeBatch is called before each batch of
// removals; false stops the trim without an error and leaves the rest for a
// later run. A nil callback removes entries without waiting.
type Options struct {
	Apply       bool
	Start       int                // the subdirectory (0 to 255) an apply starts at; it goes round all.
	BatchSync   string             // "fs" syncs the filesystem; "none" skips it.
	SyncFS      func(string) error // nil uses syncfs; may be supplied for testing.
	BeforeBatch func() (bool, error)
	OnBatch     func(number, entries int, bytes int64, started time.Time, unlink, sync time.Duration)
	RemoveEntry func(path string, directory bool) error
}

// TrimWithOptions trims a cache with optional admission before each batch.
func TrimWithOptions(dir string, older time.Duration, now time.Time, opts Options) (Result, error) {
	var r Result
	if opts.BatchSync != "fs" && opts.BatchSync != "none" {
		return r, fmt.Errorf("batch sync %q: want fs or none", opts.BatchSync)
	}
	data, err := os.ReadFile(filepath.Join(dir, "README"))
	if err != nil {
		return r, fmt.Errorf("%s is not a Go build cache: %w", dir, err)
	}
	if !strings.HasPrefix(string(data), readme) {
		return r, fmt.Errorf("%s is not a Go build cache: its README does not start with %q", dir, readme)
	}
	r.CacheValidated = true
	cutoff := now.Add(-older)
	if !opts.Apply {
		return trimDryRun(dir, cutoff, r)
	}
	return trimApply(dir, cutoff, r, opts)
}

func trimDryRun(dir string, cutoff time.Time, r Result) (Result, error) {
	for i := range Subdirs {
		sub := filepath.Join(dir, fmt.Sprintf("%02x", i))
		entries, err := os.ReadDir(sub)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return r, fmt.Errorf("read the cache: %w", err)
		}
		for _, e := range entries {
			size, tracked, old, err := entryInfo(sub, e, cutoff)
			if err != nil {
				return r, err
			}
			if tracked {
				r.count(size, old)
			}
		}
	}
	return r, nil
}

type trimBatch struct {
	batch  *trimbatch.Batch
	result *Result
	remove func(string, bool) error
}

func trimApply(dir string, cutoff time.Time, r Result, opts Options) (Result, error) {
	var syncBatch func() error
	if opts.BatchSync != "none" {
		syncBatch = func() error {
			syncFS := opts.SyncFS
			if syncFS == nil {
				syncFS = syncCacheFS
			}
			return syncFS(dir)
		}
	}
	batch := trimBatch{batch: trimbatch.New(opts.BeforeBatch, syncBatch, opts.OnBatch), result: &r, remove: opts.RemoveEntry}
	for n := range Subdirs {
		i := (opts.Start + n) % Subdirs
		err := batch.trimSubdir(filepath.Join(dir, fmt.Sprintf("%02x", i)), cutoff)
		// After a stop the walk goes on to count the rest: only the first
		// subdirectory with a remainder is the place to go on from.
		if !r.Stopped && r.Remaining > 0 {
			r.Next, r.Stopped = i, true
		}
		if err != nil {
			if !r.Stopped {
				r.Next, r.Stopped = (i+1)%Subdirs, true
			}
			return r, err
		}
	}
	return r, batch.batch.Finish()
}

func (b *trimBatch) trimSubdir(sub string, cutoff time.Time) error {
	entries, err := os.ReadDir(sub)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the cache: %w", err)
	}
	for _, e := range entries {
		if err := b.trimEntry(sub, e, cutoff); err != nil {
			return err
		}
	}
	return nil
}

func (b *trimBatch) trimEntry(sub string, e fs.DirEntry, cutoff time.Time) error {
	size, tracked, old, err := entryInfo(sub, e, cutoff)
	if err != nil || !tracked {
		return err
	}
	if !old {
		b.result.count(size, false)
		return nil
	}
	admitted, err := b.batch.Admit(size)
	if err != nil {
		return err
	}
	if !admitted {
		b.result.Remaining++
		b.result.RemainingBytes += size
		return nil
	}
	started := time.Now()
	removed, err := b.result.removeWith(sub, e, size, b.remove)
	b.batch.Unlinked(time.Since(started))
	if removed {
		b.batch.Record(size, started)
	}
	return err
}

// entryInfo classifies a cache entry and gives its estimated size and age.
func entryInfo(sub string, e fs.DirEntry, cutoff time.Time) (int64, bool, bool, error) {
	name, path := e.Name(), filepath.Join(sub, e.Name())
	executable := e.IsDir() && strings.HasSuffix(name, "-d")
	if !strings.HasSuffix(name, "-a") && !strings.HasSuffix(name, "-d") || !e.Type().IsRegular() && !executable {
		return 0, false, false, nil
	}
	info, err := e.Info()
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, fmt.Errorf("read the cache entry: %w", err)
	}
	size := info.Size()
	if executable {
		size, err = dirSize(path)
		if errors.Is(err, fs.ErrNotExist) {
			return 0, false, false, nil
		}
		if err != nil {
			return 0, false, false, err
		}
	}
	return size, true, info.ModTime().Before(cutoff), nil
}

func (r *Result) count(size int64, old bool) {
	if old {
		r.Removed++
		r.RemovedBytes += size
		return
	}
	r.Kept++
	r.KeptBytes += size
}

func (r *Result) removeWith(sub string, e fs.DirEntry, size int64, removeEntry func(string, bool) error) (bool, error) {
	path := filepath.Join(sub, e.Name())
	directory := e.IsDir() && strings.HasSuffix(e.Name(), "-d")
	if removeEntry != nil {
		err := removeEntry(path, directory)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		r.Removed++
		r.RemovedBytes += size
		return true, nil
	}
	remove := os.Remove
	if directory {
		remove = os.RemoveAll
	}
	err := remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	r.Removed++
	r.RemovedBytes += size
	return true, nil
}

// dirSize sums the sizes of the regular files under dir.
func dirSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		n += info.Size()
		return nil
	})
	return n, err
}
