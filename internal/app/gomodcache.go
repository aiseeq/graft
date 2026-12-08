package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/checks"
	"github.com/aiseeq/graft/v2/internal/gomodcache"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
)

var gomodcacheTrimLockMaxWait = 3 * time.Minute

func gomodcacheTrimLockPath(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return filepath.Clean(dir) + ".graft-trim.lock"
}

// GomodcacheTrim removes module cache versions older than older that are not
// referenced by any module files under roots.
func (a *App) GomodcacheTrim(ctx context.Context, roots []string, older time.Duration, apply bool, batchSync string) (retErr error) {
	if len(roots) == 0 {
		return errors.New("at least one --root is required")
	}
	cmd := exec.CommandContext(ctx, "go", "env", "GOMODCACHE")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go env GOMODCACHE: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	cache := strings.TrimSpace(string(out))
	if !filepath.IsAbs(cache) {
		return fmt.Errorf("go env GOMODCACHE is %q: want an absolute path", cache)
	}
	lockPath := gomodcacheTrimLockPath(cache)
	lockCtx, cancel := context.WithTimeout(ctx, gomodcacheTrimLockMaxWait)
	trimLock, err := lock.Acquire(lockCtx, lockPath, 24*time.Hour, "graft gomodcache trim", a.Stderr)
	cancel()
	if err != nil {
		return fmt.Errorf("gomodcache trim lock: %w", err)
	}
	defer func() {
		if e := trimLock.Release(); e != nil {
			retErr = errors.Join(retErr, fmt.Errorf("releasing the gomodcache trim lock: %w", e))
		}
	}()
	var opts gomodcache.Options
	opts.Apply, opts.BatchSync = apply, batchSync
	waits := loadgate.Waits{}
	var reportedWait time.Duration
	if apply {
		checker, batchWaits, e := makeGocacheTrimOptions(ctx, a, "gomodcache trim", "gomodcache-trim", true, 2*time.Hour, batchSync)
		if e != nil {
			return e
		}
		waits = batchWaits
		opts.BeforeBatch = checker.BeforeBatch
		opts.OnBatch = func(number, entries int, bytes int64, at time.Time, unlink, syncTime time.Duration) {
			waited := waitTotal(waits) - reportedWait
			reportedWait = waitTotal(waits)
			fmt.Fprintf(a.Stderr, "graft: gomodcache trim: batch %d: started %s, %d entries, %s, unlink %dms, sync %s, syncfs %dms, waited %dms\n", number, at.Format(time.RFC3339Nano), entries, checks.FormatSize(bytes), unlink.Milliseconds(), batchSync, syncTime.Milliseconds(), waited.Milliseconds())
		}
	}
	r, err := gomodcache.Trim(cache, roots, older, time.Now(), opts)
	for _, skipped := range r.Skipped {
		a.printf("gomodcache trim: skipped %s", skipped)
	}
	verb := "removed"
	if !apply {
		verb = "dry run: graft gomodcache trim --apply removes"
	}
	line := fmt.Sprintf("%s %d versions, %s; %d versions, %s kept; %d needed", verb, r.Removed, checks.FormatSize(r.RemovedBytes), r.Kept, checks.FormatSize(r.KeptBytes), r.Needed)
	if r.SkippedLocked > 0 {
		line += fmt.Sprintf("; %d skipped: download lock held", r.SkippedLocked)
	}
	if r.SkippedSymlink > 0 {
		line += fmt.Sprintf("; %d skipped: symlink in module cache path", r.SkippedSymlink)
	}
	if r.Remaining > 0 {
		line += fmt.Sprintf("; %d remain, %s", r.Remaining, checks.FormatSize(r.RemainingBytes))
	}
	if apply {
		line += fmt.Sprintf("; waited %s%s; sync %s", waitTotal(waits).Round(time.Second), formatTrimWaits(waits), batchSync)
	}
	if err != nil {
		a.printf("%s; interrupted: %v", line, err)
		return err
	}
	a.printf("%s", line)
	return nil
}
