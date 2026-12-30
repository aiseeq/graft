package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/graft/v2/internal/gocache"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

type trimSignalWriter struct{ waiting chan struct{} }

func TestGocacheExternalLockHolder(t *testing.T) {
	path := os.Getenv("GRAFT_TEST_CACHE_LOCK_PATH")
	if path == "" {
		return
	}
	lk, err := lock.Acquire(context.Background(), path, time.Second, "synthetic-holder", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Release()
	for {
		if _, err := os.Stat(os.Getenv("GRAFT_TEST_CACHE_LOCK_RELEASE")); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func externalCacheLockHolder(t *testing.T, path string) func() {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	releasePath := filepath.Join(t.TempDir(), "release")
	cmd := exec.Command(exe, "-test.run=^TestGocacheExternalLockHolder$")
	cmd.Env = append(os.Environ(), "GRAFT_TEST_CACHE_LOCK_PATH="+path, "GRAFT_TEST_CACHE_LOCK_RELEASE="+releasePath)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		holders, err := lock.Holders(path)
		if err == nil && len(holders) > 0 && strings.Contains(holders[0], "synthetic-holder") {
			var once sync.Once
			return func() {
				once.Do(func() {
					_ = os.WriteFile(releasePath, nil, 0o600)
					select {
					case err := <-done:
						if err != nil {
							t.Errorf("cache lock holder: %v", err)
						}
					case <-time.After(3 * time.Second):
						t.Error("cache lock holder did not stop")
					}
				})
			}
		}
		select {
		case err := <-done:
			t.Fatalf("cache lock holder exited before locking: %v", err)
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = os.WriteFile(releasePath, nil, 0o600)
	<-done
	t.Fatal("cache lock holder did not acquire lock")
	return func() {}
}

var runtimeSocketSeq atomic.Uint64

func setTestRuntimeSocket(t *testing.T) string {
	t.Helper()
	dir := fmt.Sprintf("@graft-test-%d-%d", os.Getpid(), runtimeSocketSeq.Add(1))
	t.Setenv("XDG_RUNTIME_DIR", dir)
	return filepath.Join(dir, "io-state.sock")
}

func (w trimSignalWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "waiting for the write lock") {
		select {
		case w.waiting <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestGocacheTrimSerializesCacheWalks(t *testing.T) {
	dir, _ := makeTrimCache(t)
	t.Setenv("GOCACHE", dir)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	releaseHolder := externalCacheLockHolder(t, gocacheTrimLockPath(dir))
	defer releaseHolder()
	var calls atomic.Int32
	previous := trimWithOptions
	trimWithOptions = func(dir string, older time.Duration, now time.Time, opts gocache.Options) (gocache.Result, error) {
		calls.Add(1)
		return gocache.TrimWithOptions(dir, older, now, opts)
	}
	t.Cleanup(func() { trimWithOptions = previous })

	waiting := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- (&App{Stdout: io.Discard, Stderr: trimSignalWriter{waiting}}).GocacheTrim(context.Background(), time.Hour, false, 0, 0, "none")
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("trim did not wait for the lock")
	}
	if calls.Load() != 0 {
		t.Fatal("trim entered the cache walk while another process held the lock")
	}
	releaseHolder()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("trim calls = %d, want 1", calls.Load())
	}
}

func TestGocacheTrimRechecksFreeBelowAfterLock(t *testing.T) {
	dir, _ := makeTrimCache(t)
	t.Setenv("GOCACHE", dir)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	releaseHolder := externalCacheLockHolder(t, gocacheTrimLockPath(dir))
	defer releaseHolder()
	var calls atomic.Int32
	previousTrim, previousFree := trimWithOptions, freeSpace
	trimWithOptions = func(dir string, older time.Duration, now time.Time, opts gocache.Options) (gocache.Result, error) {
		calls.Add(1)
		return gocache.TrimWithOptions(dir, older, now, opts)
	}
	var measures atomic.Int32
	freeSpace = func(string) (int64, error) {
		if measures.Add(1) == 1 {
			return 1, nil
		}
		return 80 << 30, nil
	}
	t.Cleanup(func() { trimWithOptions, freeSpace = previousTrim, previousFree })

	waiting := make(chan struct{}, 1)
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- (&App{Stdout: &out, Stderr: trimSignalWriter{waiting}}).GocacheTrim(context.Background(), time.Hour, false, 0, 80<<30, "none")
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("trim did not wait for the lock")
	}
	releaseHolder()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 || measures.Load() != 2 || !strings.Contains(out.String(), "nothing to do") {
		t.Fatalf("trim calls %d, measurements %d, output %q", calls.Load(), measures.Load(), out.String())
	}
}

func TestGocacheTrimLockWaitHonorsContextCancellation(t *testing.T) {
	dir, _ := makeTrimCache(t)
	t.Setenv("GOCACHE", dir)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := gocacheTrimLockPath(dir)
	releaseHolder := externalCacheLockHolder(t, path)
	defer releaseHolder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- (&App{Stdout: io.Discard, Stderr: trimSignalWriter{waiting}}).GocacheTrim(ctx, time.Hour, false, 0, 0, "none")
	}()
	select {
	case <-waiting:
	case <-time.After(time.Second):
		t.Fatal("trim did not start waiting for the cache lock")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("trim succeeded after context cancellation while waiting for lock")
		}
	case <-time.After(time.Second):
		t.Fatal("trim did not stop after context cancellation")
	}
}

func TestGocacheTrimSkipsWhenBoundedLockWaitExpires(t *testing.T) {
	dir, _ := makeTrimCache(t)
	t.Setenv("GOCACHE", dir)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	releaseHolder := externalCacheLockHolder(t, gocacheTrimLockPath(dir))
	defer releaseHolder()
	oldLimit := gocacheTrimLockMaxWait
	gocacheTrimLockMaxWait = 50 * time.Millisecond
	t.Cleanup(func() { gocacheTrimLockMaxWait = oldLimit })
	var output bytes.Buffer
	err := (&App{Stdout: io.Discard, Stderr: &output}).GocacheTrim(context.Background(), time.Hour, false, 0, 0, "none")
	if err != nil {
		t.Fatalf("trim after bounded lock wait: %v", err)
	}
	if !strings.Contains(output.String(), "gocache trim: skipped after waiting") {
		t.Fatalf("missing skipped trim message: %q", output.String())
	}
}

func TestGocacheFreeBelowSkipsCacheWalkWhenSpaceIsEnough(t *testing.T) {
	dir, old := makeTrimCache(t)
	t.Setenv("GOCACHE", dir)
	var calls int
	previous := freeSpace
	freeSpace = func(path string) (int64, error) {
		calls++
		if path != dir {
			t.Fatalf("measured %s, want %s", path, dir)
		}
		return 80 << 30, nil
	}
	t.Cleanup(func() { freeSpace = previous })
	var out bytes.Buffer
	err := (&App{Stdout: &out}).GocacheTrim(context.Background(), 6*time.Hour, true, 0, 80<<30, "fs")
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !strings.Contains(out.String(), "80.0 GiB free on "+dir+", at or above --free-below 80.0 GiB: nothing to do") {
		t.Fatalf("calls %d, output %q", calls, out.String())
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("skip removed stale entry: %v", err)
	}
}

func TestGocacheFreeBelowMeasuresBeforeAndAfterTrim(t *testing.T) {
	dir, old := makeTrimCache(t)
	t.Setenv("GOCACHE", dir)
	trimProc(t, 1, 1)
	serveTrimDisk(t, 0)
	configHome := quietConfigHome(t)
	limits := filepath.Join(configHome, "akit", "pressure.yaml")
	if err := os.MkdirAll(filepath.Dir(limits), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(limits, []byte("runnable: 10\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	previous := freeSpace
	values := []int64{40 << 30, 40 << 30, 42 << 30}
	freeSpace = func(string) (int64, error) {
		value := values[0]
		values = values[1:]
		return value, nil
	}
	t.Cleanup(func() { freeSpace = previous })
	var out bytes.Buffer
	err := (&App{Stdout: &out, Stderr: &bytes.Buffer{}}).GocacheTrim(context.Background(), 25*time.Hour, true, time.Second, 80<<30, "fs")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "removed 1 entries") || !strings.Contains(out.String(), "free space 40.0 GiB before, 42.0 GiB after") {
		t.Errorf("output %q", out.String())
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("low free space did not remove stale entry: %v", err)
	}
}

func makeTrimCache(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	old := filepath.Join(dir, "3f", strings.Repeat("3", 64)+"-d")
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("This directory holds cached build artifacts from the Go build system.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, old
}

func trimProc(t *testing.T, dirty, writeback int) string {
	t.Helper()
	root := t.TempDir()
	for name, data := range map[string]string{
		"meminfo":         fmt.Sprintf("Dirty: %d kB\nWriteback: %d kB\n", dirty, writeback),
		"stat":            "cpu 1 1 1 1\ncpu0 1 1 1 1\nprocs_running 1\n",
		"loadavg":         "0.00 0.00 0.00 1/100 1\n",
		"vmstat":          "nr_free_pages 1\npswpin 0\npswpout 0\n",
		"pressure/memory": "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n",
		"pressure/io":     "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(loadgate.ProcEnv, root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return root
}

func TestTrimWaitsForDirty(t *testing.T) {
	root := trimProc(t, maxDirtyWritebackKB, 1)
	var calls int
	// The new meminfo replaces the old one whole: written in place, a poll
	// could read it truncated, as the kernel's never is.
	next := filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(next, []byte("Dirty: 1 kB\nWriteback: 1 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = os.Rename(next, filepath.Join(root, "meminfo"))
	}()
	proceed, waits, err := waitForTrimBatch(context.Background(), time.Second, every(5*time.Millisecond),
		trimMemoryCalm, func(context.Context) (string, error) { calls++; return "", nil })
	if err != nil || !proceed || waits[loadgate.WhyWriteback] < 20*time.Millisecond || calls != 1 {
		t.Fatalf("proceed %v, waits %v, disk checks %d, error %v", proceed, waits, calls, err)
	}
}

// TestTrimDirtyDataHoldsABatchForTwoSeconds: the data of the whole machine is
// seldom low on a busy one, and waiting for it alone took all the time of a
// nightly trim; the disk still holds the batch for as long as it is busy.
func TestTrimDirtyDataHoldsABatchForTwoSeconds(t *testing.T) {
	never := func() (bool, error) { return false, nil }
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		proceed, waits, err := waitForTrimBatch(t.Context(), time.Hour, every(5*time.Second), never,
			func(context.Context) (string, error) { return "", nil })
		if err != nil || !proceed || time.Since(started) != maxDirtyWait || waits[loadgate.WhyWriteback] != maxDirtyWait {
			t.Errorf("calm disk: proceed %v after %s, waits %v, error %v", proceed, time.Since(started), waits, err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		proceed, waits, err := waitForTrimBatch(t.Context(), time.Hour, every(5*time.Second), never,
			func(context.Context) (string, error) {
				if time.Since(started) < time.Minute {
					return loadgate.WhyIO, nil
				}
				return "", nil
			})
		if err != nil || !proceed || waits[loadgate.WhyWriteback] != maxDirtyWait || waits[loadgate.WhyIO] < time.Minute-maxDirtyWait {
			t.Errorf("busy disk: proceed %v after %s, waits %v, error %v", proceed, time.Since(started), waits, err)
		}
	})
}

// TestGocacheTrimSavesWhereItStopped: the command keeps the place between its
// runs, a report without --apply leaves it alone, and a whole pass clears it.
func TestGocacheTrimSavesWhereItStopped(t *testing.T) {
	dir, old := makeTrimCache(t)
	quietConfigHome(t)
	serveTrimDisk(t, 0)
	t.Setenv("GOCACHE", dir)
	next := dir + ".graft-trim.next"
	trim := func(apply bool, dirty int, maxWait time.Duration) (string, string) {
		t.Helper()
		trimProc(t, dirty, 1)
		var out, log bytes.Buffer
		if err := (&App{Stdout: &out, Stderr: &log}).GocacheTrim(t.Context(), 25*time.Hour, apply, maxWait, 0, "none"); err != nil {
			t.Fatal(err)
		}
		return out.String(), log.String()
	}
	sub := filepath.Base(filepath.Dir(old))
	out, _ := trim(true, maxDirtyWritebackKB, 0)
	if data, err := os.ReadFile(next); err != nil || string(data) != sub+"\n" || !strings.Contains(out, "; the next run starts at "+sub+";") {
		t.Errorf("out of time: %s holds %q, %v; output %q", next, data, err, out)
	}
	trim(false, 1, time.Minute)
	if _, err := os.Stat(next); err != nil {
		t.Errorf("a report took the place away: %v", err)
	}
	if err := os.WriteFile(next, []byte("100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, log := trim(true, 1, time.Minute)
	if !strings.Contains(out, "removed 1 entries") || !strings.Contains(log, "starting at 00: where the last run stopped, in "+next) {
		t.Errorf("a broken place: output %q, log %q", out, log)
	}
	if _, err := os.Stat(next); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a whole pass left the place: %v", err)
	}
}

// TestGocacheTrimStartsWhereTheLastRunStopped: the saved place reaches the walk.
func TestGocacheTrimStartsWhereTheLastRunStopped(t *testing.T) {
	trimProc(t, 1, 1)
	dir, _ := makeTrimCache(t)
	quietConfigHome(t)
	t.Setenv("GOCACHE", dir)
	if err := os.WriteFile(dir+".graft-trim.next", []byte("9f\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := trimWithOptions
	t.Cleanup(func() { trimWithOptions = previous })
	start := -1
	trimWithOptions = func(dir string, older time.Duration, now time.Time, opts gocache.Options) (gocache.Result, error) {
		start = opts.Start
		return gocache.Result{CacheValidated: true}, nil
	}
	if err := (&App{Stdout: io.Discard, Stderr: io.Discard}).GocacheTrim(t.Context(), 25*time.Hour, true, time.Minute, 0, "none"); err != nil || start != 0x9f {
		t.Errorf("the walk started at %d, %v; want 159", start, err)
	}
}

func TestTrimWaitsForBusyDisk(t *testing.T) {
	trimProc(t, 1, 1)
	serveTrimDisk(t, 1000)
	configHome := quietConfigHome(t)
	limits := filepath.Join(configHome, "akit", "pressure.yaml")
	if err := os.MkdirAll(filepath.Dir(limits), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(limits, []byte("runnable: 10\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	load := userconfig.MachineLoad{Poll: 5 * time.Millisecond}
	checker := loadgate.NewDiskBusyChecker("gocache trim", trimKind, load, io.Discard)
	proceed, waits, err := waitForTrimBatch(context.Background(), 35*time.Millisecond, every(load.Poll),
		trimMemoryCalm, checker.Why)
	if err != nil || proceed || waits[loadgate.WhyIO] < 35*time.Millisecond {
		t.Fatalf("proceed %v, waits %v, error %v", proceed, waits, err)
	}
}

func TestTrimWaitCountsTheTimeOfItsChecks(t *testing.T) {
	proceed, waits, err := waitForTrimBatch(context.Background(), 50*time.Millisecond, every(time.Millisecond),
		func() (bool, error) { return true, nil },
		func(context.Context) (string, error) {
			time.Sleep(20 * time.Millisecond)
			return loadgate.WhyIO, nil
		})
	if err != nil || proceed || waits[loadgate.WhyIO] < 50*time.Millisecond {
		t.Fatalf("proceed %v, waits %v, error %v", proceed, waits, err)
	}
}

func TestTrimIgnoresCPUAndLoadAverage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		halfMode bool
	}{
		{name: "half disabled"},
		{name: "half enabled", halfMode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := trimProc(t, 1, 1)
			if err := os.WriteFile(filepath.Join(root, "stat"), []byte("cpu 1 1 1 1\ncpu0 1 1 1 1\nprocs_running 100\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "loadavg"), []byte("100.00 100.00 100.00 100/100 1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.halfMode {
				setTrimHalfMode(t)
			}
			serveTrimDisk(t, 0)
			configHome := quietConfigHome(t)
			limits := filepath.Join(configHome, "akit", "pressure.yaml")
			if err := os.MkdirAll(filepath.Dir(limits), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(limits, []byte("runnable: 1\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 1ms\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			load := userconfig.MachineLoad{Poll: 5 * time.Millisecond}
			checker := loadgate.NewDiskBusyChecker("gocache trim", trimKind, load, io.Discard)
			why, err := checker.Why(context.Background())
			if err != nil || why != "" {
				t.Fatalf("Why = %q, %v; want empty", why, err)
			}
			proceed, waits, err := waitForTrimBatch(context.Background(), 100*time.Millisecond, every(load.Poll),
				trimMemoryCalm, checker.Why)
			if err != nil || !proceed || waitTotal(waits) > 20*time.Millisecond {
				t.Fatalf("proceed %v, waits %v, error %v", proceed, waits, err)
			}
		})
	}
}

func TestTrimStillWaitsForIOInHalfMode(t *testing.T) {
	root := trimProc(t, 1, 1)
	if err := os.WriteFile(filepath.Join(root, "stat"), []byte("cpu 1 1 1 1\ncpu0 1 1 1 1\nprocs_running 100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "loadavg"), []byte("100.00 100.00 100.00 100/100 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setTrimHalfMode(t)
	serveTrimDisk(t, 1000)
	configHome := quietConfigHome(t)
	limits := filepath.Join(configHome, "akit", "pressure.yaml")
	if err := os.MkdirAll(filepath.Dir(limits), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(limits, []byte("runnable: 1\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	load := userconfig.MachineLoad{Poll: 5 * time.Millisecond}
	checker := loadgate.NewDiskBusyChecker("gocache trim", trimKind, load, io.Discard)
	why, err := checker.Why(context.Background())
	if err != nil || why != loadgate.WhyIO {
		t.Fatalf("Why = %q, %v; want %q", why, err, loadgate.WhyIO)
	}
}

func setTrimHalfMode(t *testing.T) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_STATE_HOME"), "akit", "half-until")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(time.Now().Add(time.Hour).Format(time.RFC3339)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTrimWaitTracksQuietAndWritebackSeparately(t *testing.T) {
	proceed, waits, err := waitForTrimBatch(context.Background(), 20*time.Millisecond, every(3*time.Millisecond),
		func() (bool, error) { return false, nil },
		func(context.Context) (string, error) { t.Fatal("busy check ran during writeback"); return "", nil })
	if err != nil || proceed || waits[loadgate.WhyWriteback] == 0 || waits[loadgate.WhyQuiet] != 0 {
		t.Fatalf("writeback: proceed %v, waits %v, error %v", proceed, waits, err)
	}
	checks := 0
	proceed, waits, err = waitForTrimBatch(context.Background(), 20*time.Millisecond, every(3*time.Millisecond),
		func() (bool, error) { return true, nil },
		func(context.Context) (string, error) {
			checks++
			if checks > 2 {
				return "", nil
			}
			return loadgate.WhyQuiet, nil
		})
	if err != nil || !proceed || waits[loadgate.WhyQuiet] == 0 || waits[loadgate.WhyWriteback] != 0 {
		t.Fatalf("quiet: proceed %v, waits %v, error %v", proceed, waits, err)
	}
}

func TestFormatTrimWaits(t *testing.T) {
	if got := formatTrimWaits(nil); got != "" {
		t.Fatalf("zero wait formatting = %q", got)
	}
	got := formatTrimWaits(loadgate.Waits{loadgate.WhyQuiet: time.Second, loadgate.WhyWriteback: 2 * time.Second, "custom": 3 * time.Second})
	if got != " (write-out 2s, quiet 1s, custom 3s)" {
		t.Fatalf("wait breakdown = %q", got)
	}
}

func TestTrimStopsAtMaxWait(t *testing.T) {
	trimProc(t, 1, 1)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("This directory holds cached build artifacts from the Go build system.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(dir, "00")
	if err := os.Mkdir(shard, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		path := filepath.Join(shard, fmt.Sprintf("%064x-a", i))
		if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now()
	result, err := gocache.TrimWithOptions(dir, 25*time.Hour, time.Now(), gocache.Options{BatchSync: "fs", Apply: true, BeforeBatch: func() (bool, error) {
		ok, _, err := waitForTrimBatch(context.Background(), 20*time.Millisecond, every(5*time.Millisecond),
			trimMemoryCalm, func(context.Context) (string, error) { return loadgate.WhyIO, nil })
		return ok, err
	}})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 5*time.Second || result.Removed != 0 || result.Remaining != 3 {
		t.Fatalf("elapsed %s, result %+v", time.Since(started), result)
	}
}

func TestGocacheTrimReportsPartialResultWhenContextIsCanceled(t *testing.T) {
	trimProc(t, 1, 1)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("This directory holds cached build artifacts from the Go build system.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(dir, "00")
	if err := os.Mkdir(shard, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 3*gocache.BatchEntries + 1 {
		path := filepath.Join(shard, fmt.Sprintf("%064x-a", i))
		if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	configHome := quietConfigHome(t)
	limits := filepath.Join(configHome, "akit", "pressure.yaml")
	if err := os.MkdirAll(filepath.Dir(limits), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(limits, []byte("runnable: 10\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", setTestRuntimeSocket(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = bufio.NewReader(conn).ReadString('\n')
		_, _ = fmt.Fprintf(conn, `{"v":1,"at":%q,"5s":{"io_full_ms":0},"open":{"open":false,"ms":0}}`+"\n", time.Now().Format(time.RFC3339Nano))
		time.AfterFunc(10*time.Millisecond, cancel)
	}()

	t.Setenv("GOCACHE", dir)
	var out bytes.Buffer
	err = (&App{Stdout: &out, Stderr: &bytes.Buffer{}}).GocacheTrim(ctx, 25*time.Hour, true, time.Second, 0, "fs")
	if err == nil {
		t.Fatal("GocacheTrim returned nil after context cancellation")
	}
	if !strings.Contains(out.String(), "removed ") || !strings.Contains(out.String(), "remain") || !strings.Contains(out.String(), "at least ") || !strings.Contains(out.String(), "interrupted: context canceled") {
		t.Fatalf("error %v, output %q", err, out.String())
	}
}

func TestGocacheTrimReportsZeroRemovedWhenCanceledInFirstWait(t *testing.T) {
	trimProc(t, maxDirtyWritebackKB, 1)
	dir, _ := makeTrimCache(t)
	quietConfigHome(t)
	t.Setenv("GOCACHE", dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(time.Second, cancel)

	var out bytes.Buffer
	err := (&App{Stdout: &out, Stderr: &bytes.Buffer{}}).GocacheTrim(ctx, 25*time.Hour, true, time.Minute, 0, "fs")
	if err == nil {
		t.Fatal("GocacheTrim returned nil after context cancellation")
	}
	if !strings.Contains(out.String(), "removed 0 entries") || !strings.Contains(out.String(), "remain") || !strings.Contains(out.String(), "interrupted: context canceled") {
		t.Fatalf("error %v, output %q", err, out.String())
	}
}

func serveTrimDisk(t *testing.T, ioFullMS int) {
	t.Helper()
	listener, err := net.Listen("unix", setTestRuntimeSocket(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = bufio.NewReader(conn).ReadString('\n')
			_, _ = fmt.Fprintf(conn, `{"v":1,"at":%q,"5s":{"io_full_ms":%d},"open":{"open":false,"ms":0}}`+"\n", time.Now().Format(time.RFC3339Nano), ioFullMS)
			_ = conn.Close()
		}
	}()
}

// TestGocacheFreeBelowDryRunKeepsEntries: low free space without --apply only
// reports the would-be removals.
func TestGocacheFreeBelowDryRunKeepsEntries(t *testing.T) {
	dir, old := makeTrimCache(t)
	t.Setenv("GOCACHE", dir)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	previous := freeSpace
	freeSpace = func(string) (int64, error) { return 40 << 30, nil }
	t.Cleanup(func() { freeSpace = previous })
	var out bytes.Buffer
	if err := (&App{Stdout: &out, Stderr: &bytes.Buffer{}}).GocacheTrim(context.Background(), 25*time.Hour, false, 0, 80<<30, "fs"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "dry run: graft gocache trim --apply removes 1 entries") {
		t.Errorf("output %q", out.String())
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("dry run removed the stale entry: %v", err)
	}
}

// quietConfigHome points XDG_CONFIG_HOME at a fresh directory with go
// telemetry off: go writes its telemetry under the config directory from a
// child that can outlive the command, racing the directory's cleanup. The load
// window is short there (testLoadConfig).
func quietConfigHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mode := filepath.Join(dir, "go", "telemetry", "mode")
	if err := os.MkdirAll(filepath.Dir(mode), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mode, []byte("off"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeTestLoadConfig(dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", dir)
	return dir
}

func TestGocacheTrimBatchSyncReachesFilesystem(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		calls    int
		duration string
	}{{"fs", 1, "syncfs "}, {"none", 0, "syncfs -"}} {
		t.Run(tc.mode, func(t *testing.T) {
			dir, _ := makeTrimCache(t)
			t.Setenv("GOCACHE", dir)
			trimProc(t, 1, 1)
			serveTrimDisk(t, 0)
			quietConfigHome(t)
			calls := 0
			previous := trimSyncFS
			trimSyncFS = func(path string) error {
				if path != dir {
					t.Errorf("sync path %q, want %q", path, dir)
				}
				calls++
				return nil
			}
			t.Cleanup(func() { trimSyncFS = previous })
			var stdout, stderr bytes.Buffer
			err := (&App{Stdout: &stdout, Stderr: &stderr}).GocacheTrim(context.Background(), 25*time.Hour, true, time.Second, 0, tc.mode)
			if err != nil {
				t.Fatal(err)
			}
			if calls != tc.calls || !strings.Contains(stdout.String(), "; sync "+tc.mode) || !strings.Contains(stderr.String(), "sync "+tc.mode+", "+tc.duration) {
				t.Fatalf("sync calls %d, want %d; stdout %q; stderr %q", calls, tc.calls, stdout.String(), stderr.String())
			}
		})
	}
}

// every is a fixed poll for waitForTrimBatch.
func every(d time.Duration) func() time.Duration {
	return func() time.Duration { return d }
}

func TestGocacheTrimLockPathFollowsSymlink(t *testing.T) {
	real := filepath.Join(t.TempDir(), "go-build")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "cache-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if got, want := gocacheTrimLockPath(link), gocacheTrimLockPath(real); got != want {
		t.Fatalf("lock through symlink = %s, want %s", got, want)
	}
}
