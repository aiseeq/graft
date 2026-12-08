package gomodcache

import (
	"archive/zip"
	"errors"
	"fmt"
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
		if strings.Contains(line, "/go.mod ") {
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
	oldCacheArtifacts(t, fx.cache)
	if _, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none"}); err != nil {
		t.Fatal(err)
	}
	fx.download(t, root, "off")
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

func TestGoModCacheReviewInterruptedAfterEveryStepCanRedownload(t *testing.T) {
	for interruptedStep := range 5 {
		t.Run(fmt.Sprintf("after_%d", interruptedStep), func(t *testing.T) {
			fx := newGoFixture(t)
			root := filepath.Join(fx.base, "projectA")
			fx.project(t, root, "v1.0.0")
			fx.download(t, root, fx.proxyURL)
			makeUnused(t, root)
			oldCacheArtifacts(t, fx.cache)
			var steps []string
			_, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none", AfterRemoveStep: func(path string, step int) error {
				steps = append(steps, filepath.Base(path))
				if step == interruptedStep {
					return errors.New("injected interruption")
				}
				return nil
			}})
			if err == nil {
				t.Fatal("expected injected interruption")
			}
			want := []string{"v1.0.0.ziphash", "m@v1.0.0", "v1.0.0.zip", "v1.0.0.mod", "v1.0.0.info"}
			if len(steps) != interruptedStep+1 || steps[len(steps)-1] != want[interruptedStep] {
				t.Fatalf("remove order through interruption = %v", steps)
			}
			fx.download(t, root, fx.proxyURL)
		})
	}
}

func TestGoModCacheReviewInterruptedInsideModuleDirectoryCanRedownload(t *testing.T) {
	fx := newGoFixture(t)
	root := filepath.Join(fx.base, "projectA")
	fx.project(t, root, "v1.0.0")
	fx.download(t, root, fx.proxyURL)
	makeUnused(t, root)
	oldCacheArtifacts(t, fx.cache)
	moduleDir := filepath.Join(fx.cache, "example.com", "m@v1.0.0")
	interrupted := false
	_, err := Trim(fx.cache, []string{root}, time.Hour, time.Now(), Options{Apply: true, BatchSync: "none", DuringRemove: func(parent, child string) error {
		if parent == moduleDir && !interrupted {
			interrupted = true
			return errors.New("injected interruption inside directory")
		}
		return nil
	}})
	if err == nil || !interrupted {
		t.Fatalf("expected interruption inside module directory, got err=%v interrupted=%v", err, interrupted)
	}
	fx.download(t, root, fx.proxyURL)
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
