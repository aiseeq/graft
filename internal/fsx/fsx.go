// Package fsx holds file system steps the packages of graft share.
package fsx

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// Remove removes path; a path already gone is no error.
func Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Day spaces the runs of Daily.
const Day = 24 * time.Hour

// Daily runs do unless it ran within the day before now: a sweep of a large
// directory costs more than the write it follows. The modification time of the
// file mark is the last run; one in the future does not count.
func Daily(mark string, now time.Time, do func() error) error {
	if info, err := os.Stat(mark); err == nil && now.Sub(info.ModTime()) < Day && !info.ModTime().After(now) {
		return nil
	}
	if err := do(); err != nil {
		return err
	}
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		return fmt.Errorf("marking a daily run: %w", err)
	}
	if err := os.Chtimes(mark, now, now); err != nil {
		return fmt.Errorf("marking a daily run: %w", err)
	}
	return nil
}
