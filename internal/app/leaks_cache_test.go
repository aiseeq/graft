package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

func TestLeakRulesKeyTracksPrivateSourceChanges(t *testing.T) {
	source := t.TempDir()
	file := filepath.Join(source, "names.go")
	if err := os.WriteFile(file, []byte("package private\nfunc FirstPrivateName() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := &userconfig.Leaks{PrivateSources: []string{source}, MinNameLength: 9}
	first, err := leakRulesKey(settings, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("package private\nfunc OtherPrivateName() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	updated := time.Now().Add(time.Second)
	if err := os.Chtimes(file, updated, updated); err != nil {
		t.Fatal(err)
	}
	second, err := leakRulesKey(settings, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("private source change kept the same rule cache key")
	}
}

func TestLeakRulesCacheSurvivesProcessMemoryAndUsesStatFingerprint(t *testing.T) {
	root := t.TempDir()
	setEmptyLeakCorpusEnv(t, root)
	source := filepath.Join(root, "private")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(source, "names.go")
	original := []byte("package private\nfunc FirstPrivateName() {}\n")
	if err := os.WriteFile(file, original, 0o600); err != nil {
		t.Fatal(err)
	}
	cacheHome := filepath.Join(root, "cache")
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	settings := &userconfig.Leaks{PrivateSources: []string{source}, MinNameLength: 9}
	first, err := loadLeakRules(settings, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	firstData, err := first.MarshalCache()
	if err != nil {
		t.Fatal(err)
	}
	var firstRules struct {
		Names map[string]string `json:"names"`
	}
	if err := json.Unmarshal(firstData, &firstRules); err != nil {
		t.Fatal(err)
	}
	if _, ok := firstRules.Names["FirstPrivateName"]; !ok {
		t.Fatalf("initial rules did not include the synthetic identifier")
	}

	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	changed := []byte(strings.Replace(string(original), "FirstPrivateName", "OtherPrivateName", 1))
	if len(changed) != len(original) {
		t.Fatal("test identifiers must have the same length")
	}
	if err := os.WriteFile(file, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	// A fresh process has no memory entry; same stat metadata selects the disk
	// entry and avoids recollecting the changed source contents.
	leakRulesCache.Lock()
	leakRulesCache.key, leakRulesCache.rules = "", nil
	leakRulesCache.Unlock()
	second, err := loadLeakRules(settings, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	secondData, err := second.MarshalCache()
	if err != nil {
		t.Fatal(err)
	}
	var secondRules struct {
		Names map[string]string `json:"names"`
	}
	if err := json.Unmarshal(secondData, &secondRules); err != nil {
		t.Fatal(err)
	}
	if _, ok := secondRules.Names["FirstPrivateName"]; !ok {
		t.Fatalf("second process did not restore the cached synthetic rules")
	}
	if _, ok := secondRules.Names["OtherPrivateName"]; ok {
		t.Fatalf("second process unexpectedly recollected source contents")
	}
}

func TestLeakRulesCacheCorruptionRebuilds(t *testing.T) {
	root := t.TempDir()
	setEmptyLeakCorpusEnv(t, root)
	source := filepath.Join(root, "private")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(source, "names.go")
	if err := os.WriteFile(file, []byte("package private\nfunc ProjectASecret() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	settings := &userconfig.Leaks{PrivateSources: []string{source}, MinNameLength: 9}
	version := "test-version"
	key, err := leakRulesKey(settings, version)
	if err != nil {
		t.Fatal(err)
	}
	path, err := leakRulesCachePath(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	leakRulesCache.Lock()
	leakRulesCache.key, leakRulesCache.rules = "", nil
	leakRulesCache.Unlock()
	rules, err := loadLeakRules(settings, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if rules.Names() == 0 {
		t.Fatal("corrupt cache did not rebuild rules")
	}
}

func setEmptyLeakCorpusEnv(t *testing.T, root string) {
	t.Helper()
	goroot, modcache := filepath.Join(root, "goroot"), filepath.Join(root, "modcache")
	if err := os.MkdirAll(filepath.Join(goroot, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goroot, "VERSION"), []byte("go1.test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(modcache, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOROOT", goroot)
	t.Setenv("GOMODCACHE", modcache)
}

func TestWithoutCheckedCommitSkipsOnlyCheckedSHA(t *testing.T) {
	commits := []string{"aaa parent", "bbb aaa", "ccc bbb"}
	got := withoutCheckedCommit(commits, "bbb")
	if len(got) != 2 || got[0] != commits[0] || got[1] != "ccc bbb" {
		t.Fatalf("remaining commits = %v", got)
	}
}

func TestHookPrePushScansCommitWithoutGraftMarker(t *testing.T) {
	root := t.TempDir()
	setEmptyLeakCorpusEnv(t, root)
	source := filepath.Join(root, "private")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "names.go"), []byte("package private\nfunc ProjectASecret() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(root, "config", "graft")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	configText := fmt.Sprintf("leaks:\n  public_remotes: [example.com/]\n  private_sources: [%q]\n  min_name_length: 9\n", source)
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("GRAFT_LEAKS_CHECKED_COMMIT", "")

	repoDir := filepath.Join(root, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, stderr.String())
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "user.name", "Leak Hook Test")
	git("config", "user.email", "leak-hook@example.com")
	remoteDir := filepath.Join(root, "remote.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", remoteDir).CombinedOutput(); err != nil {
		t.Fatalf("git init bare remote: %v: %s", err, out)
	}
	targetURL := "https://example.com/projectA/repo"
	git("config", "url.file://"+remoteDir+".insteadOf", targetURL)
	git("remote", "add", "origin", targetURL)
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "base.txt")
	git("commit", "-qm", "base")
	git("push", "origin", "HEAD:refs/heads/main")
	baseSHA := git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repoDir, "secret.txt"), []byte("ProjectASecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "secret.txt")
	git("commit", "-qm", "change")
	localSHA := git("rev-parse", "HEAD")
	refInput := fmt.Sprintf("refs/heads/main %s refs/heads/main %s\n", localSHA, baseSHA)
	a := &App{Dir: repoDir, Stdin: strings.NewReader(refInput), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	err := a.HookPrePush(context.Background(), "origin", targetURL)
	if err == nil || !strings.Contains(err.Error(), "leak") {
		t.Fatalf("pre-push without graft marker did not reject the pushed commit: %v", err)
	}
}

// BenchmarkLeakChecks25k uses generated identifiers only. Its sub-benchmarks
// measure the repeat content check and the commit scan used by pre-push.
func BenchmarkLeakChecks25k(b *testing.B) {
	root := b.TempDir()
	source := filepath.Join(root, "private")
	if err := os.MkdirAll(source, 0o755); err != nil {
		b.Fatal(err)
	}
	var declarations strings.Builder
	declarations.WriteString("package private\n")
	for i := range 25000 {
		fmt.Fprintf(&declarations, "func ProjectAName%05d() {}\n", i)
	}
	if err := os.WriteFile(filepath.Join(source, "names.go"), []byte(declarations.String()), 0o600); err != nil {
		b.Fatal(err)
	}
	configHome, cacheHome := filepath.Join(root, "config"), filepath.Join(root, "cache")
	userConfigDir := filepath.Join(configHome, "graft")
	if err := os.MkdirAll(userConfigDir, 0o755); err != nil {
		b.Fatal(err)
	}
	userYAML := fmt.Sprintf("leaks:\n  public_remotes: [example.com/]\n  private_sources: [%q]\n  min_name_length: 9\n", source)
	if err := os.WriteFile(filepath.Join(userConfigDir, "config.yaml"), []byte(userYAML), 0o600); err != nil {
		b.Fatal(err)
	}
	b.Setenv("XDG_CONFIG_HOME", configHome)
	b.Setenv("XDG_CACHE_HOME", cacheHome)
	goroot, modcache := filepath.Join(root, "goroot"), filepath.Join(root, "modcache")
	if err := os.MkdirAll(filepath.Join(goroot, "src"), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goroot, "VERSION"), []byte("go1.99\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(modcache, 0o755); err != nil {
		b.Fatal(err)
	}
	b.Setenv("GOROOT", goroot)
	b.Setenv("GOMODCACHE", modcache)

	repoDir := filepath.Join(root, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		b.Fatal(err)
	}
	git := func(args ...string) string {
		b.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			b.Fatalf("git %v: %v: %s", args, err, stderr.String())
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "user.name", "Benchmark")
	git("config", "user.email", "benchmark@example.com")
	git("remote", "add", "origin", "https://example.com/projectA/repo")
	remoteDir := filepath.Join(root, "remote.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", remoteDir).CombinedOutput(); err != nil {
		b.Fatalf("git init bare remote: %v: %s", err, out)
	}
	git("config", "url.file://"+remoteDir+".insteadOf", "https://example.com/projectA/repo")
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	git("add", "base.txt")
	git("commit", "-qm", "base")
	git("push", "origin", "HEAD:refs/heads/main")
	baseSHA := git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repoDir, "change.txt"), []byte("one line\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	git("add", "change.txt")
	git("commit", "-qm", "change")
	if err := os.WriteFile(filepath.Join(repoDir, "change.txt"), []byte("one line\ntwo line\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	git("add", "change.txt")
	repo, err := gitx.Open(repoDir)
	if err != nil {
		b.Fatal(err)
	}
	cfg := &config.Config{}
	disabled := false
	cfg.Checks.Secrets.Enabled = &disabled
	cfg.Checks.LargeFiles.Enabled = &disabled
	cfg.Checks.IgnoredSources.Enabled = &disabled
	cfg.Checks.Reverts.Enabled = &disabled
	var log bytes.Buffer
	_, err = loadLeakRules(&userconfig.Leaks{PublicRemotes: []string{"example.com/"}, PrivateSources: []string{source}, MinNameLength: 9}, &log)
	if err != nil {
		b.Fatal(err)
	}
	sha := git("rev-parse", "HEAD")
	refInput := fmt.Sprintf("refs/heads/main %s refs/heads/main %s\n", sha, baseSHA)

	b.Run("contentFindings", func(b *testing.B) {
		b.ResetTimer()
		for range b.N {
			if _, err := contentFindings(context.Background(), repo, cfg, "benchmark", "", &log); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("prePushBefore", func(b *testing.B) {
		b.ResetTimer()
		for range b.N {
			leakRulesCache.Lock()
			leakRulesCache.key, leakRulesCache.rules = "", nil
			leakRulesCache.Unlock()
			a := &App{Dir: repoDir, Stdin: strings.NewReader(refInput), Stdout: &log, Stderr: &log}
			if err := a.HookPrePush(context.Background(), "origin", "https://example.com/projectA/repo"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("prePushAfter", func(b *testing.B) {
		b.Setenv("GRAFT_LEAKS_CHECKED_COMMIT", sha)
		b.ResetTimer()
		for range b.N {
			a := &App{Dir: repoDir, Stdin: strings.NewReader(refInput), Stdout: &log, Stderr: &log}
			if err := a.HookPrePush(context.Background(), "origin", "https://example.com/projectA/repo"); err != nil {
				b.Fatal(err)
			}
		}
	})
}
