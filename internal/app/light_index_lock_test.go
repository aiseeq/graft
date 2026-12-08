package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/version"
)

// foreignAdd is another git staging path in the live index, as a process
// outside graft would: it records the error git gave it.
func foreignAdd(t *testing.T, root, path, content string, addErr *error) func(*gitx.Repo) error {
	t.Helper()
	return func(repo *gitx.Repo) error {
		writeLightFile(t, root, path, content)
		live := *repo
		live.IndexFile = ""
		_, *addErr = live.Git("add", "--", path)
		return nil
	}
}

// checkForeignAddNotLost: another git's add while graft held the index is
// refused by git over the lock, or, had it gone through, still in the index.
func checkForeignAddNotLost(t *testing.T, addErr error, staged string, want string) {
	t.Helper()
	if addErr == nil {
		if staged != want {
			t.Fatalf("another git's add went through and was lost: index has %q, want %q", staged, want)
		}
		t.Fatal("another git's add went through while graft held the index")
	}
	if !strings.Contains(addErr.Error(), "index.lock") {
		t.Fatalf("another git's add failed with %v, want git's refusal over index.lock", addErr)
	}
}

// TestLightCommitIndexLockRefusesForeignAdd: a git add another process makes
// while a light commit carries its paths into the index, between graft
// reading the index and writing it, meets the index lock and fails, as with
// any git writing the index: it is not taken and then silently overwritten.
func TestLightCommitIndexLockRefusesForeignAdd(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "tracked.txt", "work\n")
	var stderr bytes.Buffer
	var addErr error
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr, Command: "commit"}
	app.inIndexLock = foreignAdd(t, root, "VERSION", "1.0.9\n", &addErr)
	if err := lightCommit(app, "feat: PROJ-123 work"); err != nil {
		t.Fatal(err)
	}
	checkForeignAddNotLost(t, addErr, git("show", ":VERSION"), "1.0.9")
	// The add never happened: the index takes the commit; the work tree
	// keeps the other writer's file.
	checkVersionAt(t, root, git, "1.0.1", "1.0.1", "1.0.9")
	if !strings.Contains(stderr.String(), "graft: VERSION: HEAD has graft's new version, the work tree keeps") {
		t.Fatalf("stderr=%q, want the work tree named", stderr.String())
	}
}

// TestLightCommitIndexLockHeldLeavesIndexAndSays: an index lock another git
// holds through the wait leaves the index as it was and one line says the
// paths were not carried over and why; the commit stays made.
func TestLightCommitIndexLockHeldLeavesIndexAndSays(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "tracked.txt", "work\n")
	saved := indexLockWait
	indexLockWait = 100 * time.Millisecond
	t.Cleanup(func() { indexLockWait = saved })
	lockPath := filepath.Join(root, ".git", "index.lock")
	var stderr bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr, Command: "commit"}
	app.beforeLightRef = func(*gitx.Repo) error {
		return os.WriteFile(lockPath, nil, 0o600)
	}
	if err := lightCommit(app, "feat: PROJ-123 work"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("another git's index.lock: %v", err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if got := git("show", "HEAD:tracked.txt"); got != "work" {
		t.Fatalf("HEAD:tracked.txt=%q, want the commit made", got)
	}
	checkVersionAt(t, root, git, "1.0.1", "1.0.0", "1.0.1")
	if got := git("show", ":tracked.txt"); got != "before" {
		t.Fatalf("index tracked.txt=%q, want the index left as it was", got)
	}
	want := "graft: warning: the commit is made, but its paths were not staged over it, the index is left as it was: " + lockPath + " is held by another git process"
	if !strings.Contains(stderr.String(), want) {
		t.Fatalf("stderr=%q, want %q", stderr.String(), want)
	}
}

// TestLightCommitWorkTreeEditBeforeSwapIsKept: a work tree edit made after
// graft readied its file and before it compared and renamed it stays.
func TestLightCommitWorkTreeEditBeforeSwapIsKept(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "tracked.txt", "work\n")
	var stderr bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr, Command: "commit"}
	app.beforeWorkTreeSwap = func(path string) { writeLightFile(t, root, path, "1.0.9\n") }
	if err := lightCommit(app, "feat: PROJ-123 work"); err != nil {
		t.Fatal(err)
	}
	checkVersionAt(t, root, git, "1.0.1", "1.0.1", "1.0.9")
	if !strings.Contains(stderr.String(), "graft: VERSION: HEAD has graft's new version, the work tree keeps") {
		t.Fatalf("stderr=%q, want the work tree named", stderr.String())
	}
	if entries, err := filepath.Glob(filepath.Join(root, ".graft-VERSION-*")); err != nil || len(entries) != 0 {
		t.Fatalf("leftover files %v (%v)", entries, err)
	}
}

// fileReleaseFixture is a pushed file mode repository at version 0.7.0.
func fileReleaseFixture(t *testing.T) *syncPushFixture {
	t.Helper()
	f := newSyncPushFixture(t, false)
	writeLightFile(t, f.work, ".graft.yaml", "schema: 1\nversion: {mode: file, file: VERSION}\n")
	writeLightFile(t, f.work, "VERSION", "0.7.0\n")
	f.git(f.work, "add", ".graft.yaml", "VERSION")
	f.git(f.work, "commit", "-q", "-m", "configure release")
	f.git(f.work, "push", "-q", "origin", "main")
	return f
}

func refusedRelease(app *App) error {
	app.runCommitGate = func(context.Context, *gitx.Repo, *config.Config, string, string) error {
		return errors.New("synthetic red gate")
	}
	return app.Release(context.Background(), ReleaseOptions{Level: version.Patch, Patch: true})
}

// TestReleaseRefusalIndexLockRefusesForeignAdd: a git add another process
// makes while a refused release takes its bump back from the index meets the
// index lock and fails: the bump goes back, nothing is lost silently.
func TestReleaseRefusalIndexLockRefusesForeignAdd(t *testing.T) {
	f := fileReleaseFixture(t)
	var addErr error
	app := &App{Dir: f.work, Stdout: io.Discard, Stderr: io.Discard}
	app.inIndexLock = foreignAdd(t, f.work, "VERSION", "9.9.9\n", &addErr)
	if err := refusedRelease(app); err == nil {
		t.Fatal("the release went through a red gate")
	}
	checkForeignAddNotLost(t, addErr, f.git(f.work, "show", ":VERSION"), "9.9.9")
	if got := f.git(f.work, "show", ":VERSION"); got != "0.7.0" {
		t.Fatalf("index VERSION=%q, want the bump taken back", got)
	}
	if got := readLightFile(t, f.work, "VERSION"); got != "9.9.9\n" {
		t.Fatalf("work tree VERSION=%q, want the other writer's file", got)
	}
}

// TestReleaseRefusalIndexLockHeldLeavesBumpAndSays: an index lock another git
// holds through the wait leaves the bump in the work tree and the index, and
// the error says so and why.
func TestReleaseRefusalIndexLockHeldLeavesBumpAndSays(t *testing.T) {
	f := fileReleaseFixture(t)
	saved := indexLockWait
	indexLockWait = 100 * time.Millisecond
	t.Cleanup(func() { indexLockWait = saved })
	lockPath := filepath.Join(f.work, ".git", "index.lock")
	app := &App{Dir: f.work, Stdout: io.Discard, Stderr: io.Discard}
	app.runCommitGate = func(context.Context, *gitx.Repo, *config.Config, string, string) error {
		if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
			return err
		}
		return errors.New("synthetic red gate")
	}
	err := app.Release(context.Background(), ReleaseOptions{Level: version.Patch, Patch: true})
	if err == nil || !strings.Contains(err.Error(), lockPath+" is held by another git process") || !strings.Contains(err.Error(), "the bump stays in the work tree and the index") {
		t.Fatalf("release err=%v, want the held index lock named", err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if got := f.git(f.work, "show", ":VERSION"); got != "0.7.1" {
		t.Fatalf("index VERSION=%q, want the bump left", got)
	}
	if got := readLightFile(t, f.work, "VERSION"); got != "0.7.1\n" {
		t.Fatalf("work tree VERSION=%q, want the bump left", got)
	}
}

// TestReleaseRefusalWorkTreeEditBeforeSwapIsKept: a work tree edit made after
// the refused release readied the version file and before it compared and
// renamed it stays, and one line names it.
func TestReleaseRefusalWorkTreeEditBeforeSwapIsKept(t *testing.T) {
	f := fileReleaseFixture(t)
	var stderr bytes.Buffer
	app := &App{Dir: f.work, Stdout: io.Discard, Stderr: &stderr}
	app.beforeWorkTreeSwap = func(path string) { writeLightFile(t, f.work, path, "9.9.9\n") }
	if err := refusedRelease(app); err == nil {
		t.Fatal("the release went through a red gate")
	}
	if got := readLightFile(t, f.work, "VERSION"); got != "9.9.9\n" {
		t.Fatalf("work tree VERSION=%q, want the other writer's file", got)
	}
	if !strings.Contains(stderr.String(), "graft: VERSION: the bump was not taken back, the work tree keeps") {
		t.Fatalf("stderr=%q, want the work tree named", stderr.String())
	}
}

const indexLockPanic = "synthetic panic under the index lock"

// panicking runs fn and gives what it panicked with, nil when it returned.
func panicking(fn func()) (recovered any) {
	defer func() { recovered = recover() }()
	fn()
	return nil
}

// checkIndexLockGivenUp: after a panic under the lock the index lock is gone
// and git can stage again.
func checkIndexLockGivenUp(t *testing.T, root string, recovered any, git func(...string) string) {
	t.Helper()
	if recovered != indexLockPanic {
		t.Fatalf("recovered %v, want the panic to go on", recovered)
	}
	if _, err := os.Stat(filepath.Join(root, ".git", "index.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("index.lock after the panic: %v, want it removed", err)
	}
	writeLightFile(t, root, "after.txt", "after\n")
	git("add", "after.txt")
}

// TestLightCommitPanicUnderIndexLockGivesLockUp: a panic while a light commit
// holds the index lock, after HEAD moved, gives the lock up and goes on.
func TestLightCommitPanicUnderIndexLockGivesLockUp(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "tracked.txt", "work\n")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	app.inIndexLock = func(*gitx.Repo) error { panic(indexLockPanic) }
	recovered := panicking(func() { _ = lightCommit(app, "feat: PROJ-123 work") })
	checkIndexLockGivenUp(t, root, recovered, git)
	if got := git("show", "HEAD:tracked.txt"); got != "work" {
		t.Fatalf("HEAD:tracked.txt=%q, want the commit made", got)
	}
}

// TestReleaseRefusalPanicUnderIndexLockGivesLockUp: the same for a refused
// release taking its bump back.
func TestReleaseRefusalPanicUnderIndexLockGivesLockUp(t *testing.T) {
	f := fileReleaseFixture(t)
	app := &App{Dir: f.work, Stdout: io.Discard, Stderr: io.Discard}
	app.inIndexLock = func(*gitx.Repo) error { panic(indexLockPanic) }
	recovered := panicking(func() { _ = refusedRelease(app) })
	checkIndexLockGivenUp(t, f.work, recovered, func(args ...string) string { return f.git(f.work, args...) })
}

// TestLightCommitWorkTreeEditDuringCleanFilterIsKept: a work tree edit made
// while git's clean filter judges the version file, which runs when the file's
// bytes differ from what checkout writes, stays: the file is read again right
// before the rename.
func TestLightCommitWorkTreeEditDuringCleanFilterIsKept(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "tracked.txt", "work\n")
	dir := t.TempDir()
	mark := filepath.Join(dir, "mark")
	script := filepath.Join(dir, "clean.sh")
	writeLightFile(t, dir, "clean.sh", "if [ -f '"+mark+"' ]; then rm -f '"+mark+"'; printf '1.0.9\\n' > '"+filepath.Join(root, "VERSION")+"'; fi\nexec tr -d '\\r'\n")
	git("config", "filter.probe.clean", "sh '"+script+"'")
	writeLightFile(t, root, ".git/info/attributes", "VERSION filter=probe\n")
	var stderr bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr, Command: "commit"}
	app.beforeWorkTreeSwap = func(path string) {
		if path != "VERSION" {
			return
		}
		// Bytes checkout would not write, which clean to the base: graft
		// asks the filter, and the filter's run is the window.
		writeLightFile(t, root, "VERSION", "1.0.0\r\n")
		writeLightFile(t, dir, "mark", "")
	}
	if err := lightCommit(app, "feat: PROJ-123 work"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the clean filter never ran in the window: %v", err)
	}
	checkVersionAt(t, root, git, "1.0.1", "1.0.1", "1.0.9")
	if !strings.Contains(stderr.String(), "graft: VERSION: HEAD has graft's new version, the work tree keeps") {
		t.Fatalf("stderr=%q, want the work tree named", stderr.String())
	}
}

// TestLightCommitWorkTreeTypeOrModeChangeBeforeSwapIsKept: a version file
// another writer turns into a symbolic link to the same bytes, or makes
// executable, after graft saw it and before the rename, stays as that writer
// left it, and one line names it.
func TestLightCommitWorkTreeTypeOrModeChangeBeforeSwapIsKept(t *testing.T) {
	for _, kind := range []string{"symlink", "executable"} {
		t.Run(kind, func(t *testing.T) {
			root, git := newVersionedLightRepo(t)
			writeLightFile(t, root, "tracked.txt", "work\n")
			full := filepath.Join(root, "VERSION")
			var stderr bytes.Buffer
			app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr, Command: "commit"}
			app.beforeWorkTreeSwap = func(path string) {
				if path != "VERSION" {
					return
				}
				if kind == "executable" {
					if err := os.Chmod(full, 0o755); err != nil {
						t.Fatal(err)
					}
					return
				}
				writeLightFile(t, root, "target", "1.0.0\n")
				if err := os.Remove(full); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("target", full); err != nil {
					t.Fatal(err)
				}
			}
			if err := lightCommit(app, "feat: PROJ-123 work"); err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(full)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "symlink" && info.Mode()&os.ModeSymlink == 0 {
				t.Errorf("the late symbolic link was lost: mode %v", info.Mode())
			}
			if kind == "executable" && info.Mode().Perm() != 0o755 {
				t.Errorf("the late executable bit was lost: mode %v", info.Mode())
			}
			checkVersionAt(t, root, git, "1.0.1", "1.0.1", "1.0.0")
			if !strings.Contains(stderr.String(), "graft: VERSION: HEAD has graft's new version, the work tree keeps") {
				t.Errorf("stderr=%q, want the work tree named", stderr.String())
			}
		})
	}
}

// TestLightAmendIndexLockHeldLeavesIndexAndSays: an amend meeting an index
// lock another git holds through the wait leaves the index as it was and says
// so; the amended commit stays made.
func TestLightAmendIndexLockHeldLeavesIndexAndSays(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	git("commit", "--allow-empty", "-m", "work")
	writeLightFile(t, root, "tracked.txt", "amended\n")
	saved := indexLockWait
	indexLockWait = 100 * time.Millisecond
	t.Cleanup(func() { indexLockWait = saved })
	lockPath := filepath.Join(root, ".git", "index.lock")
	var stderr bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr, Command: "amend"}
	app.beforeLightRef = func(*gitx.Repo) error { return os.WriteFile(lockPath, nil, 0o600) }
	if err := app.Amend(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if got := git("show", "HEAD:tracked.txt"); got != "amended" {
		t.Fatalf("HEAD:tracked.txt=%q, want the amend made", got)
	}
	if got := git("show", ":tracked.txt"); got != "before" {
		t.Fatalf("index tracked.txt=%q, want the index left as it was", got)
	}
	if !strings.Contains(stderr.String(), "the index is left as it was: "+lockPath+" is held by another git process") {
		t.Fatalf("stderr=%q, want the held index lock named", stderr.String())
	}
}
