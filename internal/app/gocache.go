package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/pause"
	"github.com/aiseeq/graft/v2/internal/checks"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/gocache"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

const maxDirtyWritebackKB = 64 * 1024

// maxDirtyWait is how long the data other processes have yet to write may hold
// one batch: it is counted for the whole machine, so on a busy one it is seldom
// low, and a trim that waits for that alone never ends. Held by it, a trim
// removes at most 500 entries a second, where 1700 a second froze a machine. A
// busy disk holds a batch for as long as it is busy.
const maxDirtyWait = 2 * time.Second

const trimKind = "gocache-trim"

var gocacheTrimLockMaxWait = 3 * time.Minute

var freeSpace = availableFreeSpace
var trimSyncFS func(string) error
var trimWithOptions = gocache.TrimWithOptions

// GocacheTrim removes, with apply, the entries of the Go build cache of
// go env GOCACHE not used for longer than older, or tells how many it
// would; it needs no project.
func (a *App) GocacheTrim(ctx context.Context, older time.Duration, apply bool, maxWait time.Duration, freeBelow int64, batchSync string) (retErr error) {
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, "go", "env", "GOCACHE")
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go env GOCACHE: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	dir := strings.TrimSpace(string(out))
	if dir == "off" || !filepath.IsAbs(dir) {
		return fmt.Errorf("go env GOCACHE is %q: no build cache to trim", dir)
	}
	freeBefore, skip, err := checkTrimFreeSpace(a, dir, freeBelow)
	if err != nil || skip {
		return err
	}
	trimLock, skipped, err := acquireGocacheTrimLockForRun(ctx, dir, a.Stderr)
	if skipped || err != nil {
		return err
	}
	defer func() {
		if releaseErr := trimLock.Release(); releaseErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("releasing the gocache trim lock: %w", releaseErr))
		}
	}()
	if freeBelow > 0 {
		freeBefore, skip, err = checkTrimFreeSpace(a, dir, freeBelow)
		if err != nil || skip {
			return err
		}
	}
	options, waits, err := makeGocacheTrimOptions(ctx, a, apply, maxWait, batchSync)
	if err != nil {
		return err
	}
	r, err := trimFromLastStop(dir, older, options, a.Stderr)
	if err != nil {
		if apply && r.CacheValidated {
			var freeAfter *int64
			var freeAfterErr error
			if freeBelow > 0 {
				if measured, measureErr := freeSpace(dir); measureErr != nil {
					freeAfterErr = measureErr
				} else {
					freeAfter = &measured
				}
			}
			a.printf("%s", formatTrimSummary(dir, older, apply, options.BatchSync, r, waits, freeBelow > 0, freeBefore, freeAfter, freeAfterErr, err))
		}
		return err
	}
	freeAfter, measureErr := measureTrimFreeSpace(dir, freeBelow > 0)
	if measureErr != nil {
		return measureErr
	}
	a.printf("%s", formatTrimSummary(dir, older, apply, options.BatchSync, r, waits, freeBelow > 0, freeBefore, freeAfter, nil, nil))
	return nil
}

func measureTrimFreeSpace(dir string, required bool) (*int64, error) {
	if !required {
		return nil, nil
	}
	measured, err := freeSpace(dir)
	if err != nil {
		return nil, fmt.Errorf("measure free space on filesystem of %s after trim: %w", dir, err)
	}
	return &measured, nil
}

func acquireGocacheTrimLockForRun(ctx context.Context, dir string, stderr io.Writer) (*lock.Lock, bool, error) {
	lockCtx, cancelLockWait := context.WithTimeout(ctx, gocacheTrimLockMaxWait)
	trimLock, err := acquireGocacheTrimLock(lockCtx, dir, stderr)
	cancelLockWait()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			fmt.Fprintf(stderr, "graft: gocache trim: skipped after waiting %s for lock %s (%s)\n", gocacheTrimLockMaxWait, filepath.Base(gocacheTrimLockPath(dir)), lock.Describe(gocacheTrimLockPath(dir)))
			return nil, true, nil
		}
		return nil, false, err
	}
	return trimLock, false, nil
}

// gocacheTrimLockWait is the interval between messages while another process
// trims the same cache. GocacheTrim bounds this optional maintenance wait.
const gocacheTrimLockWait = 24 * time.Hour

// gocacheTrimLockPath sits beside the cache, so every trim of that cache
// meets the same lock whatever its environment; a symlinked path to the
// cache resolves to the same lock.
func gocacheTrimLockPath(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return filepath.Clean(dir) + ".graft-trim.lock"
}

// gocacheTrimStartPath is the file that says where the next trim starts, beside
// the lock it is read and written under.
func gocacheTrimStartPath(dir string) string {
	return strings.TrimSuffix(gocacheTrimLockPath(dir), ".lock") + ".next"
}

// trimFromLastStop trims from the place the last run left and saves its own. A
// place that cannot be read costs only the order: the trim starts at 00.
func trimFromLastStop(dir string, older time.Duration, options gocache.Options, stderr io.Writer) (gocache.Result, error) {
	if !options.Apply {
		return trimWithOptions(dir, older, time.Now(), options)
	}
	start, err := readTrimStart(dir)
	if err != nil {
		fmt.Fprintf(stderr, "graft: gocache trim: starting at 00: %v\n", err)
	}
	options.Start = start
	r, err := trimWithOptions(dir, older, time.Now(), options)
	if r.CacheValidated {
		err = errors.Join(err, writeTrimStart(dir, r))
	}
	return r, err
}

// readTrimStart is the subdirectory the last trim stopped at, the first one
// when it went through the whole cache.
func readTrimStart(dir string) (int, error) {
	path := gocacheTrimStartPath(dir)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("where the last run stopped: %w", err)
	}
	start, err := strconv.ParseUint(strings.TrimSpace(string(data)), 16, 8)
	if err != nil {
		return 0, fmt.Errorf("where the last run stopped, in %s: %w", path, err)
	}
	return int(start), nil
}

func writeTrimStart(dir string, r gocache.Result) error {
	path := gocacheTrimStartPath(dir)
	if r.Stopped {
		if err := atomicfile.Write(path, fmt.Appendf(nil, "%02x\n", r.Next), 0o600); err != nil {
			return fmt.Errorf("saving where the next gocache trim starts: %w", err)
		}
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing where the last gocache trim stopped: %w", err)
	}
	return nil
}

func acquireGocacheTrimLock(ctx context.Context, dir string, log io.Writer) (*lock.Lock, error) {
	lockPath := gocacheTrimLockPath(dir)
	started := time.Now()
	trimLock, err := lock.Acquire(ctx, lockPath, gocacheTrimLockWait, "graft gocache trim", log)
	if err != nil {
		return nil, fmt.Errorf("gocache trim lock: %w", err)
	}
	if waited := time.Since(started); waited > 3*time.Second {
		fmt.Fprintf(log, "graft: gocache trim: waited %s for lock %s (%s)\n", waited.Round(time.Second), filepath.Base(lockPath), trimLock.WaitedBehind)
	}
	return trimLock, nil
}

// makeGocacheTrimOptions makes the options of a cache trim.
func makeGocacheTrimOptions(ctx context.Context, a *App, apply bool, maxWait time.Duration, batchSync string) (gocache.Options, loadgate.Waits, error) {
	waits := loadgate.Waits{}
	remainingWait := maxWait
	options := gocache.Options{Apply: apply, BatchSync: batchSync, SyncFS: trimSyncFS}
	if !apply {
		return options, waits, nil
	}
	var reportedWait time.Duration
	options.OnBatch = func(number, entries int, bytes int64, started time.Time, unlink, syncTime time.Duration) {
		waited := waitTotal(waits) - reportedWait
		reportedWait = waitTotal(waits)
		syncDuration := "-"
		if options.BatchSync == "fs" {
			syncDuration = fmt.Sprintf("%dms", syncTime.Milliseconds())
		}
		fmt.Fprintf(a.Stderr, "graft: gocache trim: batch %d: started %s, %d entries, %s, unlink %dms, sync %s, syncfs %s, waited %dms\n",
			number, started.Format(time.RFC3339Nano), entries, checks.FormatSize(bytes), unlink.Milliseconds(), options.BatchSync, syncDuration, waited.Milliseconds())
	}
	load, err := userconfig.LoadSettings()
	if err != nil {
		return options, waits, fmt.Errorf("load machine pressure settings: %w", err)
	}
	checker := loadgate.NewDiskBusyChecker("gocache trim", trimKind, load, a.Stderr)
	options.BeforeBatch = func() (bool, error) {
		ok, batchWaits, err := waitForTrimBatch(ctx, remainingWait, checker.Poll, trimMemoryCalm, checker.Why)
		for why, d := range batchWaits {
			waits[why] += d
		}
		remainingWait = max(0, remainingWait-waitTotal(batchWaits))
		return ok, err
	}
	return options, waits, nil
}

func checkTrimFreeSpace(a *App, dir string, freeBelow int64) (int64, bool, error) {
	if freeBelow <= 0 {
		return 0, false, nil
	}
	free, err := freeSpace(dir)
	if err != nil {
		return 0, false, fmt.Errorf("measure free space on filesystem of %s: %w", dir, err)
	}
	if free >= freeBelow {
		a.printf("%s free on %s, at or above --free-below %s: nothing to do",
			checks.FormatSize(free), dir, checks.FormatSize(freeBelow))
		return free, true, nil
	}
	return free, false, nil
}

func formatTrimSummary(dir string, older time.Duration, apply bool, batchSync string, r gocache.Result, waits loadgate.Waits, measureFree bool, freeBefore int64, freeAfter *int64, freeAfterErr, interrupted error) string {
	verb := "removed"
	if !apply {
		verb = "dry run: graft gocache trim --apply removes"
	}
	var summary strings.Builder
	fmt.Fprintf(&summary, "%s %d entries, %s, unused for %s in %s", verb, r.Removed,
		checks.FormatSize(r.RemovedBytes), older, dir)
	if apply {
		if interrupted != nil {
			countWord, remainWord := "entries", "remain"
			if r.Remaining == 1 {
				countWord, remainWord = "entry", "remains"
			}
			fmt.Fprintf(&summary, "; at least %d %s %s (%s; walk stopped)", r.Remaining, countWord, remainWord, checks.FormatSize(r.RemainingBytes))
		} else {
			fmt.Fprintf(&summary, "; %d entries, %s remain", r.Remaining, checks.FormatSize(r.RemainingBytes))
		}
	}
	if r.Stopped {
		fmt.Fprintf(&summary, "; the next run starts at %02x", r.Next)
	}
	fmt.Fprintf(&summary, "; %d entries, %s kept", r.Kept, checks.FormatSize(r.KeptBytes))
	if measureFree {
		fmt.Fprintf(&summary, "; free space %s before", checks.FormatSize(freeBefore))
		if freeAfter != nil {
			fmt.Fprintf(&summary, ", %s after", checks.FormatSize(*freeAfter))
		} else if freeAfterErr != nil {
			fmt.Fprintf(&summary, ", after unavailable: %v", freeAfterErr)
		}
	}
	if apply {
		fmt.Fprintf(&summary, "; waited %s%s; sync %s", waitTotal(waits).Round(time.Second), formatTrimWaits(waits), batchSync)
	}
	if interrupted != nil {
		fmt.Fprintf(&summary, "; interrupted: %v", interrupted)
	}
	return summary.String()
}

func trimMemoryCalm() (bool, error) {
	dirtyWriteback, err := loadgate.DirtyWritebackKB()
	if err != nil {
		return false, err
	}
	return dirtyWriteback < maxDirtyWritebackKB, nil
}

func waitForTrimBatch(ctx context.Context, maxWait time.Duration, poll func() time.Duration, dirty func() (bool, error), why func(context.Context) (string, error)) (bool, loadgate.Waits, error) {
	waits := loadgate.Waits{}
	// The budget runs on the clock, so a wait is the whole time since the
	// last one ended, the checks with it, not only the sleep between them.
	started := time.Now()
	deadline, dirtyDeadline := started.Add(maxWait), started.Add(maxDirtyWait)
	charge := func(why string) {
		now := time.Now()
		waits[why] += now.Sub(started)
		started = now
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, waits, err
		}
		calm, err := dirty()
		if err != nil {
			return false, waits, err
		}
		blockedBy, wakeAt := loadgate.WhyWriteback, dirtyDeadline
		if calm || !time.Now().Before(dirtyDeadline) {
			wakeAt = deadline
			blockedBy, err = why(ctx)
			if err != nil {
				return false, waits, err
			}
			if blockedBy == "" {
				return true, waits, nil
			}
		}
		if !time.Now().Before(deadline) {
			charge(blockedBy)
			return false, waits, nil
		}
		pauseErr := pause.For(ctx, min(poll(), time.Until(wakeAt), time.Until(deadline)))
		charge(blockedBy)
		if pauseErr != nil {
			return false, waits, ctx.Err()
		}
	}
}

func waitTotal(waits loadgate.Waits) time.Duration {
	var total time.Duration
	for _, d := range waits {
		total += d
	}
	return total
}

func formatTrimWaits(waits loadgate.Waits) string {
	order := []string{loadgate.WhyIO, loadgate.WhyWriteback, loadgate.WhySwap, loadgate.WhyQuiet}
	names := map[string]string{
		loadgate.WhyIO: "disk", loadgate.WhyWriteback: "write-out",
		loadgate.WhySwap: "memory", loadgate.WhyQuiet: "quiet",
	}
	known := map[string]bool{}
	parts := make([]string, 0, len(waits))
	appendWait := func(why string) {
		if d := waits[why].Round(time.Second); d > 0 {
			name := names[why]
			if name == "" {
				name = why
			}
			parts = append(parts, fmt.Sprintf("%s %s", name, d))
		}
	}
	for _, why := range order {
		known[why] = true
		appendWait(why)
	}
	var other []string
	for why := range waits {
		if !known[why] {
			other = append(other, why)
		}
	}
	sort.Strings(other)
	for _, why := range other {
		appendWait(why)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
