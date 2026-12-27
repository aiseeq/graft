package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/leaks"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/gofrs/flock"
)

func TestLeakRulesKeyTracksPrivateSourceChanges(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	source := t.TempDir()
	file := filepath.Join(source, "names.go")
	if err := os.WriteFile(file, []byte("package private\nfunc FirstPrivateName() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := &userconfig.Leaks{PrivateSources: []string{source}, MinNameLength: 9}
	first, _, err := leakRuleInputs(settings, "test-version")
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
	second, _, err := leakRuleInputs(settings, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("private source change kept the same rule cache key")
	}
}

func TestLeakRulesCacheFindsNameAddedToPrivateSource(t *testing.T) {
	root := t.TempDir()
	setEmptyLeakCorpusEnv(t, root)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	source := filepath.Join(root, "private")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(source, "names.go")
	if err := os.WriteFile(file, []byte("package private\nfunc ExistingPrivateName() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := &userconfig.Leaks{PrivateSources: []string{source}, MinNameLength: 9}
	if _, err := loadLeakRules(settings, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("package private\nfunc ExistingPrivateName() {}\nfunc NewlyAddedPrivateName() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err := loadLeakRules(settings, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	hits, err := rules.ScanLine("func NewlyAddedPrivateName() {}")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Name != "NewlyAddedPrivateName" {
		t.Fatalf("new private identifier was not checked on the next load: %+v", hits)
	}
}

func TestLeakRulesKeyIgnoresMetadataAndBodyEdits(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	source := t.TempDir()
	path := filepath.Join(source, "names.go")
	settings := &userconfig.Leaks{PrivateSources: []string{source}, MinNameLength: 9}
	var key string
	for _, body := range []string{"return 1", "return 22"} {
		if err := os.WriteFile(path, []byte("package projectA\nfunc RouteInvoice() int { "+body+" }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		current, _, err := leakRuleInputs(settings, "test-version")
		if err != nil {
			t.Fatal(err)
		}
		if key != "" && current != key {
			t.Fatal("editing a function body changed the rule cache key")
		}
		key = current
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	current, _, err := leakRuleInputs(settings, "test-version")
	if err != nil || current != key {
		t.Fatalf("changing file permissions invalidated rules: %v", err)
	}
}

func TestLeakRulesKeyIncludesMinimumLengthAndGraftVersion(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	settings := &userconfig.Leaks{MinNameLength: 5}
	base, _, err := leakRuleInputs(settings, "version-one")
	if err != nil {
		t.Fatal(err)
	}
	changedLength := *settings
	changedLength.MinNameLength = 6
	lengthKey, _, err := leakRuleInputs(&changedLength, "version-one")
	if err != nil {
		t.Fatal(err)
	}
	versionKey, _, err := leakRuleInputs(settings, "version-two")
	if err != nil {
		t.Fatal(err)
	}
	if base == lengthKey || base == versionKey {
		t.Fatal("minimum length or graft version did not affect the cache key")
	}
}

func TestLeakRulesKeyTracksAllowTerms(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	settings := &userconfig.Leaks{MinNameLength: 9, Allow: []userconfig.LeakAllow{{Term: "ProjectA", Reason: "fixture"}}}
	first, _, err := leakRuleInputs(settings, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	changed := *settings
	changed.Allow = []userconfig.LeakAllow{{Term: "ProjectB", Reason: "fixture"}}
	second, _, err := leakRuleInputs(&changed, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("changing an allowed term kept the same rule cache key")
	}
}

func TestLeakRulesKeyTracksTermsFile(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	terms := filepath.Join(t.TempDir(), "terms.yaml")
	if err := os.WriteFile(terms, []byte("counterparty: ProjectA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := &userconfig.Leaks{MinNameLength: 9, TermsFile: terms}
	first, _, err := leakRuleInputs(settings, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(terms, []byte("counterparty: ProjectB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, _, err := leakRuleInputs(settings, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("changing the terms file kept the same rule cache key")
	}
}

func TestLeakRulesCacheKeepsOnlyLatestFilteredKey(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	rules, err := leaks.Load(leaks.Options{MinNameLength: 1, Allow: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	firstKey := strings.Repeat("a", 64)
	firstCorpusKey := firstKey + "-corpus-" + strings.Repeat("c", 64)
	secondCorpusKey := strings.Repeat("b", 64) + "-corpus-" + strings.Repeat("d", 64)
	if err := writeLeakRulesCache(context.Background(), firstCorpusKey, "test-version", rules); err != nil {
		t.Fatal(err)
	}
	// A filtered cache write also removes raw rules left by older versions.
	legacyPath, err := leakRulesCachePath(firstKey, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeLeakRulesCache(context.Background(), secondCorpusKey, "test-version", rules); err != nil {
		t.Fatal(err)
	}
	path, err := leakRulesCachePath(secondCorpusKey, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			got = append(got, entry.Name())
		}
	}
	want := []string{secondCorpusKey + ".json"}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("cache files = %v, want latest filtered key %v", got, want)
	}
	if _, err := readLeakRulesCache(secondCorpusKey, "test-version"); err != nil {
		t.Fatalf("latest corpus key is unreadable: %v", err)
	}
}

// A second graft version neither takes the first one's rules away nor makes it
// read the private sources again.
func TestLeakRulesCacheIsKeptPerVersion(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "names.go"), []byte("package projectA\nfunc RouteInvoice() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := &userconfig.Leaks{PrivateSources: []string{source}, MinNameLength: 9}
	keys := map[string]string{}
	for _, version := range []string{"version-one", "version-two"} {
		key, inputs, err := leakRuleInputs(settings, version)
		if err != nil {
			t.Fatal(err)
		}
		rules, err := inputs.Rules()
		if err != nil {
			t.Fatal(err)
		}
		if err := writeLeakRulesCache(context.Background(), key, version, rules); err != nil {
			t.Fatal(err)
		}
		keys[version] = key
	}
	for version, key := range keys {
		if _, err := readLeakRulesCache(key, version); err != nil {
			t.Errorf("the rules of %s are gone: %v", version, err)
		}
		dir, err := leakRulesCacheDir(version)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "source-files"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte(version)) {
			t.Errorf("the sources kept for %s were read by another version", version)
		}
	}
}

func TestLeakRulesOfAnUnusedVersionAreRemoved(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	rules, err := leaks.Load(leaks.Options{MinNameLength: 1, Allow: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("a", 64)
	kept := map[string]bool{"unused": false, "recent": true, "current": true}
	dirs := map[string]string{}
	for _, version := range []string{"unused", "recent"} {
		if err := writeLeakRulesCache(context.Background(), key, version, rules); err != nil {
			t.Fatal(err)
		}
	}
	for version := range kept {
		if dirs[version], err = leakRulesCacheDir(version); err != nil {
			t.Fatal(err)
		}
	}
	// What a graft before the separate folders left lies beside them.
	shared := filepath.Join(filepath.Dir(dirs["unused"]), "source-files")
	if err := os.WriteFile(shared, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-leakRulesCacheKeep - time.Hour)
	for _, path := range []string{shared, dirs["unused"]} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeLeakRulesCache(context.Background(), key, "current", rules); err != nil {
		t.Fatal(err)
	}
	for version, want := range kept {
		if _, err := os.Stat(dirs[version]); (err == nil) != want {
			t.Errorf("rules of the %s version: %v, want kept %v", version, err, want)
		}
	}
	if _, err := os.Stat(shared); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old shared file is still there: %v", err)
	}
}

func TestLeakRulesCacheUsesPrivatePermissions(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	rules, err := leaks.Load(leaks.Options{MinNameLength: 1, Allow: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeLeakRulesCache(context.Background(), "permission-check", "test-version", rules); err != nil {
		t.Fatal(err)
	}
	path, err := leakRulesCachePath("permission-check", "test-version")
	if err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Errorf("cache directory mode = %04o, want 0700", got)
	}
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Errorf("cache file mode = %04o, want 0600", got)
	}
}

func TestLeakFindingsReturnsOnlyURLsItScanned(t *testing.T) {
	root := t.TempDir()
	setEmptyLeakCorpusEnv(t, root)
	privateSource := filepath.Join(root, "private")
	if err := os.MkdirAll(privateSource, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privateSource, "names.go"), []byte("package private\nfunc ProjectASecret() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(root, "config", "graft")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configText := fmt.Sprintf("leaks:\n  github_visibility: true\n  public_remotes: [github.com/owner/]\n  private_sources: [%q]\n  min_name_length: 9\n", privateSource)
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	oldRun, oldValues := runGitHubVisibility, visibilityCache.values
	t.Cleanup(func() { runGitHubVisibility, visibilityCache.values = oldRun, oldValues })
	visibilityCache.values = map[string]string{}
	calls := 0
	runGitHubVisibility = func(context.Context, string, string) (string, error) {
		calls++
		if calls == 1 {
			return "private", nil
		}
		return "public", nil
	}

	repoDir := filepath.Join(root, "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string { return gittest.Run(t, repoDir, args...) }
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked.txt")
	git("commit", "-q", "-m", "base")
	privateName := "ProjectA" + "Secret"
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte(privateName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked.txt")
	targetURL := "https://github.com/owner/projectA"
	remoteDir := filepath.Join(root, "remote.git")
	if output, err := exec.Command("git", "init", "--bare", "-q", remoteDir).CombinedOutput(); err != nil {
		t.Fatalf("initialize bare remote: %v: %s", err, output)
	}
	git("remote", "add", "origin", targetURL)
	repo, err := gitx.Open(repoDir)
	if err != nil {
		t.Fatal(err)
	}

	var checkedURLs []string
	findings, err := leakFindings(context.WithValue(context.Background(), checkedLeakURLsContextKey{}, &checkedURLs), repo, "feat: PROJ-123 ordinary", &bytes.Buffer{})
	if err != nil || len(findings) != 0 {
		t.Fatalf("private remote scan: findings=%v err=%v", findings, err)
	}
	if checkedURLs != nil {
		t.Fatalf("unchecked URL evidence = %v, want none", checkedURLs)
	}
	if calls != 1 {
		t.Fatalf("visibility checks = %d, want one check during scan", calls)
	}
	if token, path, err := writeCheckedLeakProof(repo, strings.Repeat("a", 40), checkedURLs); err != nil || token != "" || path != "" {
		t.Fatalf("unchecked remote proof: token=%q path=%q err=%v", token, path, err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("ordinary\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked.txt")
	visibilityCache.values = map[string]string{}
	if err := os.Remove(filepath.Join(root, "cache", "graft", "visibility.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var publicURLs []string
	findings, err = leakFindings(context.WithValue(context.Background(), checkedLeakURLsContextKey{}, &publicURLs), repo, "feat: PROJ-123 ordinary", &bytes.Buffer{})
	if err != nil || len(findings) != 0 || !slices.Equal(publicURLs, []string{targetURL}) {
		t.Fatalf("public clean scan: findings=%v checked URLs=%v err=%v", findings, publicURLs, err)
	}
	token, proofPath, err := writeCheckedLeakProof(repo, strings.Repeat("b", 40), publicURLs)
	if err != nil || token == "" || proofPath == "" {
		t.Fatalf("public clean scan proof: token=%q path=%q err=%v", token, proofPath, err)
	}
	if err := os.Remove(proofPath); err != nil {
		t.Fatal(err)
	}
	git("config", "url.file://"+remoteDir+".insteadOf", targetURL)
	git("push", "-q", "origin", "HEAD:refs/heads/main")
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte(privateName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked.txt")
	git("commit", "-q", "-m", "feat: PROJ-123 ordinary")
	visibilityCache.values = map[string]string{}
	if err := os.Remove(filepath.Join(root, "cache", "graft", "visibility.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	localSHA, baseSHA := git("rev-parse", "HEAD"), git("rev-parse", "HEAD^")
	refs := fmt.Sprintf("refs/heads/main %s refs/heads/main %s\n", localSHA, baseSHA)
	app := &App{Dir: repoDir, Stdin: strings.NewReader(refs), Stdout: io.Discard, Stderr: &bytes.Buffer{}}
	if err := app.HookPrePush(context.Background(), "origin", targetURL); err == nil || !strings.Contains(err.Error(), "leak") {
		t.Fatalf("pre-push did not rescan and reject the now-public commit: %v", err)
	}
}

func TestLeakRulesCacheRejectsDifferentGraftVersion(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	rules, err := leaks.Load(leaks.Options{MinNameLength: 1, Allow: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	key := "version-check"
	if err := writeLeakRulesCache(context.Background(), key, "old-version", rules); err != nil {
		t.Fatal(err)
	}
	if _, err := readLeakRulesCache(key, "old-version"); err != nil {
		t.Fatalf("control cache was not valid: %v", err)
	}
	if _, err := readLeakRulesCache(key, "new-version"); err == nil {
		t.Fatal("cache from a different graft version was accepted")
	}
}

func TestLeakRulesCacheRefiltersWhenPublicModuleAppears(t *testing.T) {
	root := t.TempDir()
	setEmptyLeakCorpusEnv(t, root)
	source := filepath.Join(root, "private")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "names.go"), []byte("package private\nfunc SharedPublicIdentifier() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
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
	if _, ok := firstRules.Names["SharedPublicIdentifier"]; !ok {
		t.Fatal("private identifier missing before public module was indexed")
	}
	module := filepath.Join(root, "modcache", "example.org", "public@v1.0.0")
	if err := os.MkdirAll(module, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(module, "public.go"), []byte("package public\nfunc SharedPublicIdentifier() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	if _, ok := secondRules.Names["SharedPublicIdentifier"]; ok {
		t.Fatal("new public module did not remove the common identifier from private rules")
	}
}

func TestLeakRulesCacheTracksPrivateModuleChange(t *testing.T) {
	root := t.TempDir()
	setEmptyLeakCorpusEnv(t, root)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	source := filepath.Join(root, "projectA")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := &userconfig.Leaks{PrivateSources: []string{source}, MinNameLength: 9}
	for _, module := range []string{"example.com/projectA", "example.com/projectB"} {
		if err := os.WriteFile(filepath.Join(source, "go.mod"), []byte("module "+module+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		rules, err := loadLeakRules(settings, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		// Both module paths select the same empty public module cache, so
		// the filtered cache must also key the declared private module itself.
		if !slices.Equal(rules.Modules(), []string{module}) {
			t.Fatalf("go.mod declares %q, cached rules list %v", module, rules.Modules())
		}
	}
}

func TestLeakRulesCacheDetectsRenameWithPreservedSizeAndMtime(t *testing.T) {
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
	replacement := filepath.Join(source, "replacement.go")
	if err := os.WriteFile(replacement, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, file); err != nil {
		t.Fatal(err)
	}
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
	if _, ok := secondRules.Names["FirstPrivateName"]; ok {
		t.Fatalf("stale cache retained the old synthetic identifier")
	}
	if _, ok := secondRules.Names["OtherPrivateName"]; !ok {
		t.Fatalf("replacement identifier was not collected")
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
	version := leakRulesGraftVersion()
	if _, err := loadLeakRules(settings, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	key, inputs, err := leakRuleInputs(settings, version)
	if err != nil {
		t.Fatal(err)
	}
	corpusKey, err := leaks.CorpusFingerprint(filepath.Join(root, "cache", "graft", "leaks"), inputs.Modules())
	if err != nil {
		t.Fatal(err)
	}
	key += "-corpus-" + corpusKey
	path, err := leakRulesCachePath(key, version)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readLeakRulesCache(key, version); err != nil {
		t.Fatal(err)
	}
	corruptPayload := []byte(`{"names":{},"allow":{},"terms":[],"modules":[]}`)
	corruptHeader, err := json.Marshal(leakRulesCacheFile{Format: leakRulesCacheFormat, GraftVersion: version, Key: key, Checksum: "invalid", Rules: corruptPayload})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, corruptHeader, 0o600); err != nil {
		t.Fatal(err)
	}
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

func TestPrivateRemoteDoesNotWriteLeakProof(t *testing.T) {
	repo := &gitx.Repo{CommonDir: t.TempDir()}
	token, path, err := writeCheckedLeakProof(repo, strings.Repeat("a", 40), nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" || path != "" {
		t.Fatalf("proof for unchecked remote = token %q, path %q", token, path)
	}
	entries, err := os.ReadDir(repo.CommonDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unchecked remote wrote proof files: %v", entries)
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
	t.Setenv("GRAFT_LEAKS_CHECKED_COMMIT", strings.Repeat("a", 32))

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
	otherTargetURL := "https://example.com/another/repo"
	git("config", "--add", "url.file://"+remoteDir+".insteadOf", otherTargetURL)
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
	opened, err := gitx.Open(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("a", 32)
	marker := filepath.Join(opened.CommonDir, "graft-leak-check-"+token)
	if err := os.WriteFile(marker, []byte(localSHA+"\n"+targetURL), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&App{Dir: repoDir, Stdin: strings.NewReader(refInput), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}).HookPrePush(context.Background(), "origin", targetURL); err != nil {
		t.Fatalf("pre-push did not accept the commit with its proof file: %v", err)
	}
	err = (&App{Dir: repoDir, Stdin: strings.NewReader(refInput), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}).HookPrePush(context.Background(), "other", otherTargetURL)
	if err == nil || !strings.Contains(err.Error(), "leak") {
		t.Fatalf("pre-push to a different URL skipped the checked commit: %v", err)
	}
	// A proof token left in the environment cannot authorize another remote
	// after graft removed the one-use file.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	err = (&App{Dir: repoDir, Stdin: strings.NewReader(refInput), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}).HookPrePush(context.Background(), "other", otherTargetURL)
	if err == nil || !strings.Contains(err.Error(), "leak") {
		t.Fatalf("pre-push on another remote skipped the commit without its proof file: %v", err)
	}
}

// BenchmarkLeakChecks25k uses generated identifiers only. Its sub-benchmarks
// measure the content check with or without a private edit and the pre-push scan.
func BenchmarkLeakChecks25k(b *testing.B) {
	root := b.TempDir()
	source := filepath.Join(root, "private")
	if err := os.MkdirAll(source, 0o755); err != nil {
		b.Fatal(err)
	}
	const files, namesPerFile = 500, 50
	var firstFile string
	for file := range files {
		var declarations strings.Builder
		declarations.WriteString("package private\n")
		for i := range namesPerFile {
			fmt.Fprintf(&declarations, "func ProjectAName%05d() {}\n", file*namesPerFile+i)
		}
		if file == 0 {
			firstFile = declarations.String()
		}
		if err := os.WriteFile(filepath.Join(source, fmt.Sprintf("names%03d.go", file)), []byte(declarations.String()), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	configHome, cacheHome := filepath.Join(root, "config"), filepath.Join(root, "cache")
	userConfigDir := filepath.Join(configHome, "graft")
	if err := os.MkdirAll(userConfigDir, 0o755); err != nil {
		b.Fatal(err)
	}
	userYAML := fmt.Sprintf("leaks:\n  public_remotes: [example.com/, /]\n  private_sources: [%q]\n  min_name_length: 9\n", source)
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
	settings, ok, err := leakSettings()
	if err != nil || !ok {
		b.Fatalf("leak settings: %v", err)
	}
	_, err = loadLeakRules(settings, &log)
	if err != nil {
		b.Fatal(err)
	}
	sha := git("rev-parse", "HEAD")
	refInput := fmt.Sprintf("refs/heads/main %s refs/heads/main %s\n", sha, baseSHA)
	proofToken := strings.Repeat("b", 32)
	proofPath := filepath.Join(repo.CommonDir, "graft-leak-check-"+proofToken)
	if err := os.WriteFile(proofPath, []byte(sha+"\nhttps://example.com/projectA/repo"), 0o600); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.Remove(proofPath) })

	b.Run("contentFindings", func(b *testing.B) {
		b.ResetTimer()
		for range b.N {
			if _, err := contentFindings(context.Background(), repo, cfg, "benchmark", "", &log); err != nil {
				b.Fatal(err)
			}
		}
	})
	for _, edit := range []string{"body", "declaration"} {
		b.Run("afterPrivateEdit/"+edit, func(b *testing.B) {
			for i := 0; b.Loop(); i++ {
				b.StopTimer()
				name := fmt.Sprintf("ProjectAChanged%05d", i)
				content := strings.Replace(firstFile, "{}", fmt.Sprintf("{ /* update %d */ }", i), 1)
				if edit == "declaration" {
					content = firstFile + "func " + name + "() {}\n"
				}
				if err := os.WriteFile(filepath.Join(source, "names000.go"), []byte(content), 0o600); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				findings, err := contentFindings(context.Background(), repo, cfg, name, "", &log)
				if err != nil || (len(findings) > 0) != (edit == "declaration") {
					b.Fatalf("contentFindings after edit %d: %v, %v", i, findings, err)
				}
			}
		})
	}
	b.Run("prePushBefore", func(b *testing.B) {
		b.ResetTimer()
		for range b.N {
			a := &App{Dir: repoDir, Stdin: strings.NewReader(refInput), Stdout: &log, Stderr: &log}
			if err := a.HookPrePush(context.Background(), "origin", "https://example.com/projectA/repo"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("prePushAfter", func(b *testing.B) {
		b.Setenv("GRAFT_LEAKS_CHECKED_COMMIT", proofToken)
		b.ResetTimer()
		for range b.N {
			a := &App{Dir: repoDir, Stdin: strings.NewReader(refInput), Stdout: &log, Stderr: &log}
			if err := a.HookPrePush(context.Background(), "origin", "https://example.com/projectA/repo"); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestLeakRulesCacheWriteWaitsForWriteLock(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	rules, err := leaks.Load(leaks.Options{MinNameLength: 1, Allow: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("e", 64)
	path, err := leakRulesCachePath(key, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), leakRulesCacheDirMode); err != nil {
		t.Fatal(err)
	}
	held := flock.New(filepath.Join(filepath.Dir(path), ".write.lock"))
	if err := held.Lock(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- writeLeakRulesCache(context.Background(), key, "test-version", rules) }()
	select {
	case err := <-done:
		_ = held.Unlock()
		t.Fatalf("cache write finished while another writer held the lock (err %v); writers would remove each other's files", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		_ = held.Unlock()
		t.Fatalf("cache file written while another writer held the lock: %v", err)
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("cache write after the lock was released: %v", err)
	}
	if _, err := readLeakRulesCache(key, "test-version"); err != nil {
		t.Fatalf("cache written after the lock was released is unreadable: %v", err)
	}
}
