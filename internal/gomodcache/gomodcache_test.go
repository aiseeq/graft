package gomodcache

import (
	"archive/zip"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/sys/unix"
)

func TestGoModCacheT1RootedGoDownloadAllSurvivesTrim(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "outside-root")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	oldCacheArtifacts(t, fx.cache)
	if _, err := Trim(fx.cache, []string{root}, 14*24*time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatal(err)
	}
	fx.download(t, root, "file://"+filepath.ToSlash(filepath.Join(fx.cache, "cache", "download")))
}

// TestGoModCacheT2GoModOnlySumKeepsFullVersion: a version that only a
// "/go.mod" line of go.sum names, with no require for it, keeps all its cache
// files: go mod download all fetches the whole version for it.
func TestGoModCacheT2GoModOnlySumKeepsFullVersion(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	sumPath := filepath.Join(root, "go.sum")
	data, err := os.ReadFile(sumPath)
	if err != nil {
		t.Fatal(err)
	}
	var goModLine string
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, "example.com/m v1.0.0/go.mod ") {
			goModLine = line
			break
		}
	}
	if goModLine == "" {
		t.Fatal("fixture did not create a /go.mod checksum")
	}
	if err := os.WriteFile(sumPath, []byte(goModLine+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSyntheticVersion(t, fx.cache, "example.com/other", "v1.0.0")
	oldCacheArtifacts(t, fx.cache)
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"v1.0.0.zip", "v1.0.0.ziphash", "v1.0.0.mod", "v1.0.0.info"} {
		if _, err := os.Stat(cacheFile(fx.cache, "example.com/m", name)); err != nil {
			t.Fatalf("%s of the version go.sum names by /go.mod was removed: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(fx.cache, "example.com", "m@v1.0.0", "m.go")); err != nil {
		t.Fatalf("extracted version go.sum names by /go.mod was removed: %v", err)
	}
	assertRemoved(t, fx.cache, "example.com/other", "v1.0.0")
}

func TestGoModCacheWorkspaceProtectsUsedModuleOutsideRoot(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "workspace")
	project := filepath.Join(fx.base, "projectA")
	fx.project(t, project, "v1.0.0")
	fx.download(t, project, fx.proxyURL)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.26.0\n\nuse ../projectA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldCacheArtifacts(t, fx.cache)
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Kept == 0 {
		t.Fatal("workspace use did not protect its module version")
	}
	fx.download(t, project, "off")
}

func TestGoModCacheReviewSymlinkParentNeverRemovesOutsideCache(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	makeUnused(t, root)
	moduleParent := filepath.Join(fx.cache, "example.com")
	if err := makeWritable(moduleParent); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(moduleParent); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(fx.base, "external")
	modDir := filepath.Join(external, "m@v1.0.0")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(modDir, "keep.go")
	if err := os.WriteFile(sentinel, []byte("package m\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, moduleParent); err != nil {
		t.Fatal(err)
	}
	oldCacheArtifacts(t, fx.cache)
	old := time.Now().Add(-30 * 24 * time.Hour)
	_ = os.Chtimes(modDir, old, old)
	_ = os.Chtimes(sentinel, old, old)
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("outside cache file was removed: %v", err)
	}
	if r.SkippedSymlink != 1 {
		t.Fatalf("symlink skips = %d, want 1", r.SkippedSymlink)
	}
}

func TestGoModCacheReviewSafeRemoveRejectsSymlinkParent(t *testing.T) {
	base := t.TempDir()
	cache := filepath.Join(base, "gomodcache")
	external := filepath.Join(base, "outside")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(external, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(external, "keep")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(cache, "example.com")); err != nil {
		t.Fatal(err)
	}
	err := removeCachePath(cache, filepath.Join(cache, "example.com", "keep"), nil)
	if !errors.Is(err, errSymlinkPath) {
		t.Fatalf("remove through symlink error = %v, want %v", err, errSymlinkPath)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("outside file was removed: %v", err)
	}
}

func TestGoModCacheReviewReplaceVersionsAreNeeded(t *testing.T) {
	for _, tc := range []struct {
		name, file string
	}{
		{name: "go.mod", file: "go.mod"},
		{name: "go.work", file: "go.work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newGoFixture(t)
			root := filepath.Join(fx.base, "projectA")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			content := "module projectA\n\ngo 1.26.0\n\nreplace example.com/m v1.0.0 => example.com/m v1.1.0\n"
			if tc.file == "go.work" {
				content = "go 1.26.0\n\nreplace example.com/m v1.0.0 => example.com/m v1.1.0\n"
			}
			if err := os.WriteFile(filepath.Join(root, tc.file), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			writeSyntheticVersion(t, fx.cache, "example.com/m", "v1.1.0")
			oldCacheArtifacts(t, fx.cache)
			if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(fx.cache, "cache", "download", "example.com", "m", "@v", "v1.1.0.mod")); err != nil {
				t.Fatalf("replace target version was removed: %v", err)
			}
		})
	}
}

func TestGoModCacheReviewMissingRootFailsBeforeRemoval(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	makeUnused(t, root)
	oldCacheArtifacts(t, fx.cache)
	missing := filepath.Join(fx.base, "missing-root")
	if _, err := Trim(fx.cache, []string{missing}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err == nil {
		t.Fatal("missing root was accepted")
	}
	if _, err := os.Stat(filepath.Join(fx.cache, "cache", "download", "example.com", "m", "@v", "v1.0.0.zip")); err != nil {
		t.Fatalf("cache entry removed despite invalid root: %v", err)
	}
}

func TestGoModCacheReviewNonDirectoryRootFailsBeforeRemoval(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	makeUnused(t, root)
	oldCacheArtifacts(t, fx.cache)
	file := filepath.Join(fx.base, "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Trim(fx.cache, []string{file}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err == nil {
		t.Fatal("non-directory root was accepted")
	}
	if _, err := os.Stat(filepath.Join(fx.cache, "cache", "download", "example.com", "m", "@v", "v1.0.0.zip")); err != nil {
		t.Fatalf("cache entry removed despite invalid root: %v", err)
	}
}

func TestGoModCacheReviewSymlinkRootProtectsTarget(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	makeUnused(t, root)
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n\nrequire example.com/m v1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(fx.base, "project-link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	oldCacheArtifacts(t, fx.cache)
	if _, err := Trim(fx.cache, []string{link}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fx.cache, "cache", "download", "example.com", "m", "@v", "v1.0.0.zip")); err != nil {
		t.Fatalf("module needed through symlink root was removed: %v", err)
	}
}

func TestGoModCacheReviewFreshAfterScanIsKept(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	makeUnused(t, root)
	oldCacheArtifacts(t, fx.cache)
	modFile := filepath.Join(fx.cache, "cache", "download", "example.com", "m", "@v", "v1.0.0.mod")
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none", BeforeBatch: func() (bool, error) {
		now := time.Now()
		return true, os.Chtimes(modFile, now, now)
	}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Kept == 0 {
		t.Fatal("fresh entry was not counted as kept after flock recheck")
	}
	if _, err := os.Stat(modFile); err != nil {
		t.Fatalf("fresh module artifact was removed: %v", err)
	}
}

func TestGoModCacheT3FlockedVersionIsReportedAndKept(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	makeUnused(t, root)
	mod := filepath.Join(fx.cache, "example.com", "m@v1.0.0")
	lockPath := filepath.Join(fx.cache, "cache", "download", "example.com", "m", "@v", "v1.0.0.lock")
	_ = os.RemoveAll(mod)
	oldCacheArtifacts(t, fx.cache)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if r.SkippedLocked != 1 {
		t.Fatalf("locked skips = %d, want 1", r.SkippedLocked)
	}
}

// TestGoModCacheInterruptedAfterEveryStepBuildsOrIsAbsent interrupts the
// removal after each of its steps. The project that needs the version lies
// outside the trimmed root and keeps its require and go.sum, so its build
// really reads the cache: the version must be whole or absent.
func TestGoModCacheInterruptedAfterEveryStepBuildsOrIsAbsent(t *testing.T) {
	for step := 0; ; step++ {
		reached := false
		t.Run(fmt.Sprintf("after_%d", step), func(t *testing.T) {
			fx, project, root := newInterruptFixture(t)
			_, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none", AfterRemoveStep: func(_ string, i int) error {
				if i == step {
					reached = true
					return errors.New("injected interruption")
				}
				return nil
			}})
			if reached && err == nil {
				t.Fatal("injected interruption was not returned")
			}
			if !reached && err != nil {
				t.Fatal(err)
			}
			fx.assertWholeOrAbsent(t, project)
		})
		if !reached {
			if step < 5 {
				t.Fatalf("removal had only %d steps", step)
			}
			return
		}
	}
}

// TestGoModCacheInterruptedInsideModuleDirectoryBuildsOrIsAbsent interrupts
// the removal of the extracted module directory after each of its entries.
func TestGoModCacheInterruptedInsideModuleDirectoryBuildsOrIsAbsent(t *testing.T) {
	for after := 0; ; after++ {
		reached := false
		t.Run(fmt.Sprintf("after_entry_%d", after), func(t *testing.T) {
			fx, project, root := newInterruptFixture(t)
			moduleDir := filepath.Join(fx.cache, "example.com", "m@v1.0.0")
			removed := 0
			_, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none", DuringRemove: func(parent, _ string) error {
				if parent != moduleDir && !strings.HasPrefix(parent, moduleDir+string(filepath.Separator)) {
					return nil
				}
				if removed == after {
					reached = true
					return errors.New("injected interruption inside directory")
				}
				removed++
				return nil
			}})
			if reached && err == nil {
				t.Fatal("injected interruption was not returned")
			}
			if !reached && err != nil {
				t.Fatal(err)
			}
			fx.assertWholeOrAbsent(t, project)
		})
		if !reached {
			if after < 2 {
				t.Fatalf("module directory had only %d entries", after)
			}
			return
		}
	}
}

func TestGoModCacheRemovalStepOrder(t *testing.T) {
	fx, _, root := newInterruptFixture(t)
	var steps []string
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none", AfterRemoveStep: func(path string, _ int) error {
		steps = append(steps, filepath.Base(path))
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"v1.0.0.partial", "v1.0.0.ziphash", "m@v1.0.0", "v1.0.0.partial", "v1.0.0.zip", "v1.0.0.mod", "v1.0.0.info"}
	if strings.Join(steps, " ") != strings.Join(want, " ") {
		t.Fatalf("removal steps = %v, want %v", steps, want)
	}
	if _, err := os.Lstat(filepath.Join(fx.cache, "cache", "download", "example.com", "m", "@v", "v1.0.0.partial")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial mark left after a complete removal: %v", err)
	}
}

// newInterruptFixture downloads example.com/m v1.0.0 for a project that keeps
// requiring it, outside the only root trimmed, and ages the cache.
func newInterruptFixture(t *testing.T) (*goFixture, string, string) {
	t.Helper()
	fx := newGoFixture(t)
	project := filepath.Join(fx.base, "projectA")
	fx.project(t, project, "v1.0.0")
	fx.download(t, project, fx.proxyURL)
	if _, err := os.Stat(filepath.Join(project, "go.sum")); err != nil {
		t.Fatalf("fixture project has no go.sum: %v", err)
	}
	if out, err := fx.goStrict(project, "off", "build", "./..."); err != nil {
		t.Fatalf("fixture does not build before trim: %v: %s", err, out)
	}
	root := filepath.Join(fx.base, "rootA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module rootA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldCacheArtifacts(t, fx.cache)
	return fx, project, root
}

// assertWholeOrAbsent checks the version project needs: with GOPROXY=off it
// builds or go reports it missing, with the proxy it builds, and then it
// verifies against go.sum.
func (f *goFixture) assertWholeOrAbsent(t *testing.T, project string) {
	t.Helper()
	if out, err := f.goStrict(project, "off", "build", "./..."); err != nil && !strings.Contains(out, "module lookup disabled by GOPROXY=off") {
		t.Fatalf("version is neither whole nor absent (GOPROXY=off): %v: %s", err, out)
	}
	if out, err := f.goStrict(project, f.proxyURL, "build", "./..."); err != nil {
		t.Fatalf("version does not build with the proxy: %v: %s", err, out)
	}
	if out, err := f.goStrict(project, "off", "mod", "verify"); err != nil {
		t.Fatalf("go mod verify: %v: %s", err, out)
	}
}

// goStrict runs go with -mod=readonly: go may not query for a package a
// damaged module lacks, so a damaged version cannot pass for an absent one.
func (f *goFixture) goStrict(dir, proxy string, args ...string) (string, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOMODCACHE="+f.cache, "GOPROXY="+proxy, "GOSUMDB=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestGoModCacheT5IncompleteVCSDoesNotBlockNewDownload(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.1.0")
	fx.proxyModule(t, "v1.1.0")
	fx.proxyModule(t, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	vcs := filepath.Join(fx.cache, "cache", "vcs", strings.Repeat("a", 40))
	if err := os.MkdirAll(vcs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vcs, "FETCH_HEAD"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	_ = os.Chtimes(filepath.Join(vcs, "FETCH_HEAD"), old, old)
	_, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.goCmd(root, "get", "example.com/m@v1.1.0", fx.proxyURL); err != nil {
		t.Fatal(err)
	}
}

func TestGoModCacheReviewLocalVCSDownloadSurvivesTrim(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	repo := filepath.Join(fx.base, "repo.git")
	work := filepath.Join(fx.base, "repo-work")
	git(t, fx.base, "init", "--bare", repo)
	git(t, fx.base, "init", work)
	git(t, work, "config", "user.email", "test@example.com")
	git(t, work, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(work, "go.mod"), []byte("module example.com/m.git\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "m.go"), []byte("package m\nconst V = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-m", "v1")
	git(t, work, "tag", "v1.0.0")
	if err := os.WriteFile(filepath.Join(work, "m.go"), []byte("package m\nconst V = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "commit", "-am", "v2")
	git(t, work, "tag", "v1.1.0")
	git(t, work, "remote", "add", "origin", repo)
	git(t, work, "push", "origin", "--all")
	git(t, work, "push", "origin", "--tags")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	writeProject := func(version string) {
		t.Helper()
		body := fmt.Sprintf("module projectA\n\ngo 1.26.0\n\nrequire example.com/m.git %s\n", version)
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeProject("v1.0.0")
	gitConfig := filepath.Join(fx.base, "gitconfig")
	if err := os.WriteFile(gitConfig, []byte("[url \"file://"+filepath.ToSlash(repo)+"\"]\n\tinsteadOf = https://example.com/m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	goDirect := func() {
		t.Helper()
		cmd := exec.Command("go", "mod", "download", "-x", "all")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOMODCACHE="+fx.cache, "GOPROXY=direct", "GOPRIVATE=example.com/*", "GOINSECURE=example.com/*", "GOSUMDB=off", "GOFLAGS=-mod=mod", "GIT_CONFIG_GLOBAL="+gitConfig, "GIT_ALLOW_PROTOCOL=file")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go mod download via local git: %v: %s", err, out)
		}
	}
	goDirect()
	writeProject("v1.1.0")
	old := time.Now().Add(-60 * 24 * time.Hour)
	_ = filepath.WalkDir(filepath.Join(fx.cache, "cache", "vcs"), func(path string, d os.DirEntry, err error) error {
		if err == nil {
			_ = os.Chtimes(path, old, old)
		}
		return nil
	})
	if _, err := Trim(fx.cache, []string{root}, 24*time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatal(err)
	}
	goDirect()
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func TestGoModCacheT6LockFilesAreNeverRemoved(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	makeUnused(t, root)
	lockPath := filepath.Join(fx.cache, "cache", "download", "example.com", "m", "@v", "v1.0.0.lock")
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock missing after trim: %v", err)
	}
}

func TestGoModCacheT7MissingEntriesDuringWalkAreTolerated(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	makeUnused(t, root)
	_, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGoModCacheT8BatchesBoundEntries(t *testing.T) {
	base := t.TempDir()
	cache := filepath.Join(base, "modcache")
	root := filepath.Join(base, "projectA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := range batchEntries + 3 {
		mod := fmt.Sprintf("example.com/m%d", i)
		version := "v1.0.0"
		dir := filepath.Join(cache, filepath.FromSlash(mod)+"@"+version)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package m\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		av := filepath.Join(cache, "cache", "download", filepath.FromSlash(mod), "@v")
		if err := os.MkdirAll(av, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(av, version+".mod"), []byte("module "+mod+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-48 * time.Hour)
		_ = os.Chtimes(dir, old, old)
		_ = os.Chtimes(filepath.Join(av, version+".mod"), old, old)
	}
	max := 0
	_, err := Trim(cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none", OnBatch: func(_, entries int, _ int64, _ time.Time, _, _ time.Duration) {
		if entries > max {
			max = entries
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if max > batchEntries || max < 2 {
		t.Fatalf("largest batch entries = %d", max)
	}
}

type goFixture struct{ base, cache, proxy, proxyURL string }

func newGoFixture(t *testing.T) *goFixture {
	t.Helper()
	base := t.TempDir()
	proxy := filepath.Join(base, "proxy")
	cache := filepath.Join(base, "gomodcache")
	f := &goFixture{base: base, cache: cache, proxy: proxy, proxyURL: "file://" + filepath.ToSlash(proxy)}
	t.Cleanup(func() { _ = makeWritable(cache) })
	return f
}
func (f *goFixture) project(t *testing.T, root, version string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n\nrequire example.com/m "+version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nimport _ \"example.com/m\"\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.proxyModule(t, version)
}
func (f *goFixture) proxyModule(t *testing.T, version string) {
	t.Helper()
	ev, _ := module.EscapeVersion(version)
	dir := filepath.Join(f.proxy, "example.com", "m", "@v")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	prefix := "example.com/m@" + version + "/"
	zf, err := os.Create(filepath.Join(dir, ev+".zip"))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	for name, data := range map[string]string{prefix + "go.mod": "module example.com/m\n\ngo 1.26.0\n", prefix + "m.go": "package m\nconst V = 1\n"} {
		w, e := zw.Create(name)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = w.Write([]byte(data)); e != nil {
			t.Fatal(e)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, ev+".mod"), []byte("module example.com/m\n\ngo 1.26.0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, ev+".info"), fmt.Appendf(nil, `{"Version":%q,"Time":"2026-01-01T00:00:00Z"}`, version), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "list"), []byte(version+"\n"), 0o644)
}
func (f *goFixture) download(t *testing.T, root, proxy string) {
	t.Helper()
	if err := f.goCmd(root, "mod", "download", "all", proxy); err != nil {
		t.Fatalf("go mod download all: %v", err)
	}
}
func (f *goFixture) goCmd(root string, args ...string) error {
	cmd := exec.Command("go", args[:len(args)-1]...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOMODCACHE="+f.cache, "GOPROXY="+args[len(args)-1], "GOSUMDB=off", "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go %v: %w: %s", args[:len(args)-1], err, out)
	}
	return nil
}
func oldCacheArtifacts(t *testing.T, cache string) {
	t.Helper()
	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	_ = filepath.WalkDir(cache, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if !strings.HasSuffix(path, ".lock") {
				_ = os.Chtimes(path, cutoff, cutoff)
			}
		}
		return nil
	})
	_ = filepath.WalkDir(filepath.Join(cache, "example.com"), func(path string, d os.DirEntry, err error) error {
		if err == nil {
			_ = os.Chtimes(path, cutoff, cutoff)
		}
		return nil
	})
}

func writeSyntheticVersion(t *testing.T, cache, modPath, version string) {
	t.Helper()
	escapedModule, err := module.EscapePath(modPath)
	if err != nil {
		t.Fatal(err)
	}
	modDir := filepath.Join(cache, filepath.FromSlash(escapedModule)+"@"+version)
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "m.go"), []byte("package m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	av := filepath.Join(cache, "cache", "download", filepath.FromSlash(escapedModule), "@v")
	if err := os.MkdirAll(av, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(av, version+".mod"), []byte("module "+modPath+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeUnused(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(root, "go.sum"))
}

func cacheFile(cache, modPath, name string) string {
	return filepath.Join(cache, "cache", "download", filepath.FromSlash(modPath), "@v", name)
}

func assertKept(t *testing.T, cache, modPath, version string) {
	t.Helper()
	if _, err := os.Stat(cacheFile(cache, modPath, version+".mod")); err != nil {
		t.Fatalf("%s@%s was removed: %v", modPath, version, err)
	}
}

func assertRemoved(t *testing.T, cache, modPath, version string) {
	t.Helper()
	if _, err := os.Stat(cacheFile(cache, modPath, version+".mod")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s@%s was not removed: %v", modPath, version, err)
	}
}

func skipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
}

// newScanFixture caches example.com/m v1.0.0, which a project under root
// needs, and example.com/other v1.0.0, which nothing needs, and ages both.
func newScanFixture(t *testing.T) (*goFixture, string) {
	t.Helper()
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	fx.project(t, filepath.Join(root, "projectA"), "v1.0.0")
	fx.download(t, filepath.Join(root, "projectA"), fx.proxyURL)
	writeSyntheticVersion(t, fx.cache, "example.com/other", "v1.0.0")
	oldCacheArtifacts(t, fx.cache)
	return fx, root
}

func TestGoModCacheUnreadableDirectoryUnderRootIsSkippedAndReported(t *testing.T) {
	skipAsRoot(t)
	fx, root := newScanFixture(t)
	private := filepath.Join(root, "private")
	if err := os.MkdirAll(filepath.Join(private, "projectB"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(private, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0o755) })
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatalf("an unreadable directory under a root stopped the trim: %v", err)
	}
	if strings.Join(r.Skipped, "\n") != "unreadable directory "+private {
		t.Fatalf("skipped = %q, want the unreadable directory", r.Skipped)
	}
	assertKept(t, fx.cache, "example.com/m", "v1.0.0")
	assertRemoved(t, fx.cache, "example.com/other", "v1.0.0")
}

func TestGoModCacheSearchableUnlistableDirectoryStopsBeforeRemoval(t *testing.T) {
	skipAsRoot(t)
	fx, root := newScanFixture(t)
	hidden := filepath.Join(root, "hidden")
	if err := os.MkdirAll(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hidden, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o755) })
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err == nil {
		t.Fatal("a directory go can search but the scan cannot list was accepted")
	}
	assertKept(t, fx.cache, "example.com/other", "v1.0.0")
}

func TestGoModCacheUnparsedGoModKeepsEveryModuleItMentions(t *testing.T) {
	fx, root := newScanFixture(t)
	writeSyntheticVersion(t, fx.cache, "example.com/other", "v1.1.0")
	writeSyntheticVersion(t, fx.cache, "example.com/third", "v1.0.0")
	oldCacheArtifacts(t, fx.cache)
	bad := filepath.Join(root, "testdata", "bad")
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "go.mod"), []byte("module bad\n\nrequire (\n\texample.com/other v1.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatalf("a go.mod that does not parse stopped the trim: %v", err)
	}
	if len(r.Skipped) != 1 || !strings.Contains(r.Skipped[0], filepath.Join(bad, "go.mod")) {
		t.Fatalf("skipped = %q, want the unparsed go.mod", r.Skipped)
	}
	assertKept(t, fx.cache, "example.com/other", "v1.0.0")
	assertKept(t, fx.cache, "example.com/other", "v1.1.0")
	assertKept(t, fx.cache, "example.com/m", "v1.0.0")
	assertRemoved(t, fx.cache, "example.com/third", "v1.0.0")
}

func TestGoModCacheUnparsedGoWorkKeepsTheDirectoriesItMentions(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	project := filepath.Join(fx.base, "projectA")
	fx.project(t, project, "v1.0.0")
	fx.download(t, project, fx.proxyURL)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.26.0\n\nuse (\n\t../projectA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldCacheArtifacts(t, fx.cache)
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatal(err)
	}
	assertKept(t, fx.cache, "example.com/m", "v1.0.0")
}

func TestGoModCacheUnreadableGoModIsSkippedAndReported(t *testing.T) {
	skipAsRoot(t)
	fx, root := newScanFixture(t)
	other := filepath.Join(root, "projectB")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	goMod := filepath.Join(other, "go.mod")
	if err := os.WriteFile(goMod, []byte("module projectB\n\ngo 1.26.0\n"), 0); err != nil {
		t.Fatal(err)
	}
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatalf("an unreadable go.mod stopped the trim: %v", err)
	}
	if strings.Join(r.Skipped, "\n") != "unreadable "+goMod {
		t.Fatalf("skipped = %q, want the unreadable go.mod", r.Skipped)
	}
	assertKept(t, fx.cache, "example.com/m", "v1.0.0")
}

// TestGoModCacheLinkOutsideTheRootsIsReportedNotWalked: a link under a root
// to a directory outside every root is not walked (system trees such as /run
// in container layers), so the go.mod behind it keeps nothing, and the
// report names the link.
func TestGoModCacheLinkOutsideTheRootsIsReportedNotWalked(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module rootA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(fx.base, "elsewhere", "projectB")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, "go.mod"), []byte("module projectB\n\ngo 1.26.0\n\nrequire example.com/other v1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "var", "run")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(elsewhere), link); err != nil {
		t.Fatal(err)
	}
	writeSyntheticVersion(t, fx.cache, "example.com/other", "v1.0.0")
	oldCacheArtifacts(t, fx.cache)
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatalf("a link outside the roots stopped the trim: %v", err)
	}
	if len(r.Skipped) != 1 || !strings.Contains(r.Skipped[0], "outside the roots") || !strings.Contains(r.Skipped[0], link) {
		t.Fatalf("skipped = %q, want one line naming %s", r.Skipped, link)
	}
	assertRemoved(t, fx.cache, "example.com/other", "v1.0.0")
}

// TestGoModCacheLinkInsideTheRootsIsWalkedOnce: a link to a directory under
// a root that the walk skips (vendor) is walked; links back to the root and
// to themselves end.
func TestGoModCacheLinkInsideTheRootsIsWalkedOnce(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	inVendor := filepath.Join(root, "vendor", "projectA")
	fx.project(t, inVendor, "v1.0.0")
	fx.download(t, inVendor, fx.proxyURL)
	writeSyntheticVersion(t, fx.cache, "example.com/other", "v1.0.0")
	for link, target := range map[string]string{
		filepath.Join(root, "linked"):   filepath.Dir(inVendor),
		filepath.Join(inVendor, "back"): root,
		filepath.Join(inVendor, "self"): ".",
		filepath.Join(root, "again"):    filepath.Dir(inVendor),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	oldCacheArtifacts(t, fx.cache)
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Skipped) != 0 {
		t.Fatalf("skipped = %q, want none", r.Skipped)
	}
	assertKept(t, fx.cache, "example.com/m", "v1.0.0")
	assertRemoved(t, fx.cache, "example.com/other", "v1.0.0")
}

func TestGoModCacheSymlinkIntoSkippedDirectoryIsWalked(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	inVendor := filepath.Join(root, "vendor", "projectA")
	fx.project(t, inVendor, "v1.0.0")
	fx.download(t, inVendor, fx.proxyURL)
	if err := os.Symlink(inVendor, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	oldCacheArtifacts(t, fx.cache)
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatal(err)
	}
	assertKept(t, fx.cache, "example.com/m", "v1.0.0")
}

func gitQuiet(t *testing.T, dir string, args ...string) {
	t.Helper()
	git(t, dir, append([]string{"-c", "user.email=test@example.com", "-c", "user.name=Test", "-c", "init.defaultBranch=main"}, args...)...)
}

// TestGoModCacheLinkIntoAWorktreeFoundLaterIsWalked: a link met before the
// repository whose worktree holds its target is followed once that worktree
// is found, even though the worktree lies outside the roots.
func TestGoModCacheLinkIntoAWorktreeFoundLaterIsWalked(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	repo := filepath.Join(root, "repoA")
	worktree := filepath.Join(fx.base, "worktrees", "repoA-wt")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitQuiet(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module repoA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitQuiet(t, repo, "add", "go.mod")
	gitQuiet(t, repo, "commit", "-q", "-m", "init")
	gitQuiet(t, repo, "worktree", "add", "-q", "-b", "wt", worktree)
	inVendor := filepath.Join(worktree, "vendor", "projectA")
	fx.project(t, inVendor, "v1.0.0")
	fx.download(t, inVendor, fx.proxyURL)
	// "a-link" sorts before "repoA", so the walk meets the link first.
	if err := os.Symlink(inVendor, filepath.Join(root, "a-link")); err != nil {
		t.Fatal(err)
	}
	writeSyntheticVersion(t, fx.cache, "example.com/other", "v1.0.0")
	oldCacheArtifacts(t, fx.cache)
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Skipped) != 0 {
		t.Fatalf("skipped = %q, want none", r.Skipped)
	}
	assertKept(t, fx.cache, "example.com/m", "v1.0.0")
	assertRemoved(t, fx.cache, "example.com/other", "v1.0.0")
}

func TestGoModCacheWorktreesAreFoundDespiteHookGitEnvironment(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	repo := filepath.Join(root, "repoA")
	worktree := filepath.Join(fx.base, "worktrees", "repoA-wt")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitQuiet(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module repoA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitQuiet(t, repo, "add", "go.mod")
	gitQuiet(t, repo, "commit", "-q", "-m", "init")
	gitQuiet(t, repo, "worktree", "add", "-q", "-b", "wt", worktree)
	fx.project(t, worktree, "v1.0.0")
	fx.download(t, worktree, fx.proxyURL)
	other := filepath.Join(fx.base, "otherRepo")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	gitQuiet(t, other, "init", "-q")
	oldCacheArtifacts(t, fx.cache)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatal(err)
	}
	assertKept(t, fx.cache, "example.com/m", "v1.0.0")
}

func TestGoModCacheGitFailureStopsBeforeRemoval(t *testing.T) {
	fx, root := newScanFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "projectA", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", fx.base)
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err == nil {
		t.Fatal("a repository git cannot list worktrees of was accepted")
	}
	assertKept(t, fx.cache, "example.com/other", "v1.0.0")
}

func TestGoModCacheVCSFetchedAfterScanIsKept(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	vcs := filepath.Join(fx.cache, "cache", "vcs", strings.Repeat("b", 40))
	if err := os.MkdirAll(vcs, 0o755); err != nil {
		t.Fatal(err)
	}
	fetchHead := filepath.Join(vcs, "FETCH_HEAD")
	if err := os.WriteFile(fetchHead, []byte("abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, p := range []string{fetchHead, vcs} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none", BeforeBatch: func() (bool, error) {
		// A fetch rewrites FETCH_HEAD in place: the directory keeps its time.
		now := time.Now()
		return true, os.Chtimes(fetchHead, now, now)
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fetchHead); err != nil {
		t.Fatalf("a clone fetched after the scan was removed: %v", err)
	}
	if r.Kept != 1 {
		t.Fatalf("kept = %d, want 1", r.Kept)
	}
}

func TestGoModCacheTrimSkipsDanglingFreshArtifactSize(t *testing.T) {
	for _, apply := range []bool{false, true} {
		t.Run(fmt.Sprintf("apply_%t", apply), func(t *testing.T) {
			fx := newGoFixture(t)
			root := filepath.Join(fx.base, "rootA")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			writeSyntheticVersion(t, fx.cache, "example.com/old", "v1.0.0")
			oldCacheArtifacts(t, fx.cache)
			writeSyntheticVersion(t, fx.cache, "example.com/linked", "v1.0.0")
			info := cacheFile(fx.cache, "example.com/linked", "v1.0.0.info")
			if err := os.Symlink(filepath.Join(fx.base, "missing"), info); err != nil {
				t.Fatal(err)
			}
			r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: apply, BatchSync: "none"})
			if err != nil {
				t.Fatalf("trim stopped on an unreadable artifact: %v", err)
			}
			if r.Removed != 1 {
				t.Fatalf("removed = %d, want 1", r.Removed)
			}
			if apply {
				assertRemoved(t, fx.cache, "example.com/old", "v1.0.0")
			} else if _, err := os.Stat(cacheFile(fx.cache, "example.com/old", "v1.0.0.mod")); err != nil {
				t.Fatalf("dry-run removed the old artifact: %v", err)
			}
			assertKept(t, fx.cache, "example.com/linked", "v1.0.0")
		})
	}
}

func TestGoModCacheTrimSkipsUnreadableFreshModuleTreeSize(t *testing.T) {
	for _, apply := range []bool{false, true} {
		t.Run(fmt.Sprintf("apply_%t", apply), func(t *testing.T) {
			fx := newGoFixture(t)
			root := filepath.Join(fx.base, "rootA")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			writeSyntheticVersion(t, fx.cache, "example.com/old", "v1.0.0")
			oldCacheArtifacts(t, fx.cache)
			writeSyntheticVersion(t, fx.cache, "example.com/fresh", "v1.0.0")
			sub := filepath.Join(fx.cache, "example.com", "fresh@v1.0.0", "sub")
			if err := os.MkdirAll(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(sub, 0); err != nil {
				t.Fatal(err)
			}
			originalWalk := walkTreeDir
			walkTreeDir = func(path string, walkFn fs.WalkDirFunc) error {
				return filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
					if p == sub && err == nil {
						return walkFn(p, d, fs.ErrPermission)
					}
					return walkFn(p, d, err)
				})
			}
			t.Cleanup(func() {
				walkTreeDir = originalWalk
				_ = os.Chmod(sub, 0o755)
			})
			r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: apply, BatchSync: "none"})
			if err != nil {
				t.Fatalf("trim stopped on an unreadable module tree: %v", err)
			}
			if r.Removed != 1 {
				t.Fatalf("removed = %d, want 1", r.Removed)
			}
			if apply {
				assertRemoved(t, fx.cache, "example.com/old", "v1.0.0")
			} else if _, err := os.Stat(cacheFile(fx.cache, "example.com/old", "v1.0.0.mod")); err != nil {
				t.Fatalf("dry-run removed the old artifact: %v", err)
			}
			assertKept(t, fx.cache, "example.com/fresh", "v1.0.0")
		})
	}
}

func TestGoModCacheTrimToleratesVCSFileDisappearingDuringSizeWalk(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	vcs := filepath.Join(fx.cache, "cache", "vcs", strings.Repeat("c", 40))
	fetchHead := filepath.Join(vcs, "FETCH_HEAD")
	disappearing := filepath.Join(vcs, "tmp_pack", "synthetic.pack")
	if err := os.MkdirAll(filepath.Dir(disappearing), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{fetchHead: "synthetic revision\n", disappearing: "temporary pack\n"} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldCacheArtifacts(t, fx.cache)
	originalWalk := walkTreeDir
	walkTreeDir = func(path string, walkFn fs.WalkDirFunc) error {
		return filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if path == vcs && p == disappearing && err == nil {
				if removeErr := os.Remove(p); removeErr != nil {
					return removeErr
				}
			}
			return walkFn(p, d, err)
		})
	}
	t.Cleanup(func() { walkTreeDir = originalWalk })
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatalf("trim stopped when a VCS file disappeared during sizing: %v", err)
	}
	if r.Removed != 1 {
		t.Fatalf("removed = %d, want 1", r.Removed)
	}
	if _, err := os.Stat(vcs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old VCS directory still exists or cannot be checked: %v", err)
	}
}

func TestGoModCacheModuleEntriesAreSorted(t *testing.T) {
	cache := t.TempDir()
	artifact := filepath.Join(cache, "v1.0.0.zip")
	if err := os.WriteFile(artifact, []byte("synthetic"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(artifact, old, old); err != nil {
		t.Fatal(err)
	}
	sets := make(map[string]*artifactSet, 64)
	want := make([]string, 64)
	for i := range want {
		mod := fmt.Sprintf("example.com/m%02d", i)
		want[i] = mod
		sets[mod+"@v1.0.0"] = &artifactSet{module: mod, version: "v1.0.0", files: []string{artifact}}
	}
	entries, err := moduleEntries(cache, sets, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) {
		t.Fatalf("entries = %d, want %d", len(entries), len(want))
	}
	for i, entry := range entries {
		if entry.module != want[i] {
			t.Fatalf("entry %d module = %q, want %q", i, entry.module, want[i])
		}
	}
}

func TestGoModCacheSymlinkInDownloadLockPathIsSkipped(t *testing.T) {
	fx, root := newScanFixture(t)
	lockPath := filepath.Join(fx.cache, "cache", "download", "example.com", "other", "@v", "v1.0.0.lock")
	if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	external := filepath.Join(fx.base, "outside-lock")
	if err := os.WriteFile(external, []byte("synthetic lock target"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, lockPath); err != nil {
		t.Fatal(err)
	}
	locked, symlink, _, err := withCacheLock(fx.cache, lockPath, func() (bool, bool, bool, error) {
		t.Fatal("a symlink lock path reached the removal callback")
		return false, false, false, nil
	})
	if err != nil || !locked || !symlink {
		t.Fatalf("withCacheLock = (%t, %t, err %v), want symlink refusal", locked, symlink, err)
	}
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if r.SkippedSymlink != 1 {
		t.Fatalf("symlink skips = %d, want 1", r.SkippedSymlink)
	}
	assertKept(t, fx.cache, "example.com/other", "v1.0.0")
	if _, err := os.Stat(external); err != nil {
		t.Fatalf("outside lock target changed: %v", err)
	}
}

func TestGoModCacheVCSUsesTwiceModuleAgeThreshold(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	vcs := filepath.Join(fx.cache, "cache", "vcs", strings.Repeat("d", 40))
	fetchHead := filepath.Join(vcs, "FETCH_HEAD")
	if err := os.MkdirAll(vcs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fetchHead, []byte("synthetic revision\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ninetyMinutesAgo := now.Add(-90 * time.Minute)
	if err := os.Chtimes(fetchHead, ninetyMinutesAgo, ninetyMinutesAgo); err != nil {
		t.Fatal(err)
	}
	r, err := Trim(fx.cache, []string{root}, time.Hour, now, Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Removed != 0 {
		t.Fatalf("removed = %d, want 0 for a VCS entry younger than twice the module age", r.Removed)
	}
	if r.Kept != 0 {
		t.Fatalf("kept = %d, want 0 because a VCS entry younger than twice the module age is not selected", r.Kept)
	}
	if _, err := os.Stat(vcs); err != nil {
		t.Fatalf("recent VCS entry was removed: %v", err)
	}
}

func TestGoModCacheComponentOpenErrorPreservesENOTDIRAfterStatRace(t *testing.T) {
	err := cacheComponentOpenError("changing", unix.ENOTDIR, unix.ENOENT, 0)
	if !errors.Is(err, unix.ENOTDIR) {
		t.Fatalf("component error = %v, want wrapped ENOTDIR", err)
	}
	if errors.Is(err, unix.ENOENT) {
		t.Fatalf("component error = %v, unexpectedly reports follow-up ENOENT", err)
	}
}

func TestGoModCacheTrimRemovesOldVCSDirectoryAndKeepsFreshVCS(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "rootA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	oldVCS := filepath.Join(fx.cache, "cache", "vcs", strings.Repeat("a", 40))
	freshVCS := filepath.Join(fx.cache, "cache", "vcs", strings.Repeat("b", 40))
	oldFetchHead := filepath.Join(oldVCS, "FETCH_HEAD")
	freshFetchHead := filepath.Join(freshVCS, "FETCH_HEAD")
	oldInfo := oldVCS + ".info"
	freshInfo := freshVCS + ".info"
	for _, vcs := range []struct {
		dir, fetchHead, info string
	}{{oldVCS, oldFetchHead, oldInfo}, {freshVCS, freshFetchHead, freshInfo}} {
		if err := os.MkdirAll(vcs.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vcs.fetchHead, []byte("synthetic revision\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vcs.info, []byte("synthetic VCS info\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, path := range []string{oldFetchHead, oldInfo, oldVCS, freshFetchHead, freshInfo, freshVCS} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{
		Apply:     true,
		BatchSync: "none",
		BeforeBatch: func() (bool, error) {
			// Model a fetch after the scan: FETCH_HEAD is rewritten in place.
			now := time.Now()
			return true, os.Chtimes(freshFetchHead, now, now)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Removed != 1 || r.Kept != 1 {
		t.Fatalf("removed = %d, kept = %d; want 1 each", r.Removed, r.Kept)
	}
	for _, path := range []string{oldVCS, oldInfo} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("trimmed VCS path %s still exists or cannot be checked: %v", path, err)
		}
	}
	for _, path := range []string{freshVCS, freshFetchHead, freshInfo} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("fresh VCS path %s was removed: %v", path, err)
		}
	}
	// Go cache lock files persist after unlocking so concurrent users share
	// the same inode; trimming removes the clone and its .info sidecar.
	for _, dir := range []string{oldVCS, freshVCS} {
		if _, err := os.Stat(dir + ".lock"); err != nil {
			t.Errorf("VCS lock file %s is missing: %v", dir+".lock", err)
		}
	}
}

func TestGoModCacheToolchainNamedByGoModIsKept(t *testing.T) {
	for _, tc := range []struct {
		name, goMod, kept, removed string
	}{
		{name: "toolchain", goMod: "module projectA\n\ngo 1.26.0\n\ntoolchain go1.99.1\n", kept: "v0.0.1-go1.99.1.linux-amd64", removed: "v0.0.1-go1.99.0.linux-amd64"},
		{name: "go", goMod: "module projectA\n\ngo 1.99.0\n", kept: "v0.0.1-go1.99.0.linux-amd64", removed: "v0.0.1-go1.99.1.linux-amd64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeProcesses(t, nil)
			fx := newGoFixture(t)
			root := filepath.Join(fx.base, "projectA")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(tc.goMod), 0o644); err != nil {
				t.Fatal(err)
			}
			writeSyntheticVersion(t, fx.cache, "golang.org/toolchain", tc.kept)
			writeSyntheticVersion(t, fx.cache, "golang.org/toolchain", tc.removed)
			oldCacheArtifacts(t, fx.cache)
			old := time.Now().Add(-30 * 24 * time.Hour)
			_ = filepath.WalkDir(filepath.Join(fx.cache, "golang.org"), func(path string, _ os.DirEntry, err error) error {
				if err == nil {
					_ = os.Chtimes(path, old, old)
				}
				return nil
			})
			if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
				t.Fatal(err)
			}
			assertKept(t, fx.cache, "golang.org/toolchain", tc.kept)
			assertRemoved(t, fx.cache, "golang.org/toolchain", tc.removed)
		})
	}
}

type procExe struct {
	exe string
	err error
}

// fakeProcesses replaces the processes runningExecutables reads with procs: a
// directory like /proc whose numeric entries are the pids, and their
// executable links, each a path or the error reading it gives.
func fakeProcesses(t *testing.T, procs map[string]procExe) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"self", "sys"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for pid := range procs {
		if err := os.Mkdir(filepath.Join(dir, pid), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldRoot, oldRead := procRoot, readProcLink
	procRoot = dir
	readProcLink = func(path string) (string, error) {
		if filepath.Base(path) != "exe" || filepath.Dir(filepath.Dir(path)) != dir {
			t.Errorf("unexpected process link %s", path)
		}
		p, ok := procs[filepath.Base(filepath.Dir(path))]
		if !ok {
			return "", unix.ENOENT
		}
		if p.err != nil {
			return "", &os.PathError{Op: "readlink", Path: path, Err: p.err}
		}
		return p.exe, nil
	}
	t.Cleanup(func() { procRoot, readProcLink = oldRoot, oldRead })
}

func writeOldToolchains(t *testing.T, cache string, versions ...string) {
	t.Helper()
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, v := range versions {
		writeSyntheticVersion(t, cache, "golang.org/toolchain", v)
	}
	for _, tree := range []string{filepath.Join(cache, "golang.org"), filepath.Join(cache, "cache", "download", "golang.org")} {
		if err := filepath.WalkDir(tree, func(path string, _ os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Chtimes(path, old, old)
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestGoModCacheToolchainCheckSkipsProcessesItMayNotRead: a process whose
// executable link the kernel refuses to show (another user's, or a
// non-dumpable one of this user) cannot run a toolchain from this cache; the
// trim goes on and still keeps the toolchain a readable process runs.
func TestGoModCacheToolchainCheckSkipsProcessesItMayNotRead(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	running, unused := "v0.0.1-go1.98.0.linux-amd64", "v0.0.1-go1.97.0.linux-amd64"
	// A process keeps running a toolchain whose bin/go was replaced.
	replaced := "v0.0.1-go1.96.0.linux-amd64"
	writeOldToolchains(t, fx.cache, running, unused, replaced)
	realCache, err := filepath.EvalSymlinks(fx.cache)
	if err != nil {
		t.Fatal(err)
	}
	fakeProcesses(t, map[string]procExe{
		"1":  {err: unix.EACCES},
		"2":  {err: unix.EPERM},
		"3":  {err: unix.ENOENT},
		"4":  {err: unix.ESRCH},
		"5":  {exe: "/usr/bin/sh"},
		"40": {exe: filepath.Join(realCache, "golang.org", "toolchain@"+running, "bin", "go")},
		"41": {exe: filepath.Join(realCache, "golang.org", "toolchain@"+replaced, "bin", "go") + " (deleted)"},
	})
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatalf("an unreadable process link stopped the trim: %v", err)
	}
	assertKept(t, fx.cache, "golang.org/toolchain", running)
	assertKept(t, fx.cache, "golang.org/toolchain", replaced)
	assertRemoved(t, fx.cache, "golang.org/toolchain", unused)
}

// TestGoModCacheProcessReadFailureStopsBeforeAnyRemoval: an error reading
// the processes that does not mean the process is out of reach stops the
// trim before its first removal, not in the middle of it.
func TestGoModCacheProcessReadFailureStopsBeforeAnyRemoval(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const others = 20
	for i := range others {
		writeSyntheticVersion(t, fx.cache, fmt.Sprintf("example.com/other%d", i), "v1.0.0")
	}
	oldCacheArtifacts(t, fx.cache)
	unused := "v0.0.1-go1.97.0.linux-amd64"
	writeOldToolchains(t, fx.cache, unused)
	fakeProcesses(t, map[string]procExe{"7": {err: unix.EIO}})
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err == nil {
		t.Fatal("a failure reading the processes was accepted")
	}
	assertKept(t, fx.cache, "golang.org/toolchain", unused)
	for i := range others {
		assertKept(t, fx.cache, fmt.Sprintf("example.com/other%d", i), "v1.0.0")
	}
}

// TestGoModCacheProcessReadFailureAfterTheStartKeepsTheToolchain: a failure
// reading the processes after removals began keeps that toolchain version
// with a skipped line and lets the trim finish.
func TestGoModCacheProcessReadFailureAfterTheStartKeepsTheToolchain(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module projectA\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSyntheticVersion(t, fx.cache, "example.com/other", "v1.0.0")
	oldCacheArtifacts(t, fx.cache)
	unused := "v0.0.1-go1.97.0.linux-amd64"
	writeOldToolchains(t, fx.cache, unused)
	fakeProcesses(t, map[string]procExe{"7": {exe: "/usr/bin/sh"}})
	read, calls := readProcLink, 0
	readProcLink = func(path string) (string, error) {
		calls++
		if calls > 1 {
			return "", &os.PathError{Op: "readlink", Path: path, Err: unix.EIO}
		}
		return read(path)
	}
	r, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"})
	if err != nil {
		t.Fatalf("a later failure reading the processes stopped the trim: %v", err)
	}
	if len(r.Skipped) != 1 || !strings.Contains(r.Skipped[0], "golang.org/toolchain@"+unused+" kept") {
		t.Fatalf("skipped = %q, want the kept toolchain", r.Skipped)
	}
	assertKept(t, fx.cache, "golang.org/toolchain", unused)
	assertRemoved(t, fx.cache, "example.com/other", "v1.0.0")
}
