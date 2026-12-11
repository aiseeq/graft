package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
	"github.com/aiseeq/graft/v2/internal/checks"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/leaks"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/gofrs/flock"
)

// leakSettings returns the user's leak settings; ok is false when the user
// has none.
func leakSettings() (*userconfig.Leaks, bool, error) {
	ucfg, _, err := userconfig.Load()
	if errors.Is(err, userconfig.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if ucfg.Leaks == nil {
		return nil, false, nil
	}
	return ucfg.Leaks, true, nil
}

var leakRulesCache = struct {
	sync.Mutex
	key   string
	rules *leaks.Rules
}{}

const leakRulesCacheFormat = 1
const leakRulesCacheDirMode = 0o700
const leakRulesCacheFileMode = 0o600

type checkedLeakURLsContextKey struct{}

type leakRulesCacheFile struct {
	Format       int    `json:"format"`
	GraftVersion string `json:"graft_version"`
	Key          string `json:"key"`
	Checksum     string `json:"checksum"`
	Rules        []byte `json:"rules"`
}

func loadLeakRules(l *userconfig.Leaks, log io.Writer) (*leaks.Rules, error) {
	version := leakRulesGraftVersion()
	key, err := leakRulesKey(l, version)
	if err != nil {
		return nil, err
	}
	leakRulesCache.Lock()
	defer leakRulesCache.Unlock()
	var rules *leaks.Rules
	if leakRulesCache.rules != nil && leakRulesCache.key == key {
		rules = leakRulesCache.rules
	} else {
		rules, _ = readLeakRulesCache(key, version)
	}
	if rules == nil {
		allow := map[string]string{}
		for _, a := range l.Allow {
			allow[a.Term] = a.Reason
		}
		rules, err = leaks.Load(leaks.Options{Sources: l.PrivateSources, TermsFile: l.TermsFile, MinNameLength: l.MinNameLength, Allow: allow})
		if err != nil {
			return nil, fmt.Errorf("leak check (user config leaks): %w", err)
		}
		_ = writeLeakRulesCache(key, version, rules)
	}
	leakRulesCache.key, leakRulesCache.rules = key, rules
	// DropCommon mutates Rules; work on a copy so the in-memory cache keeps
	// unfiltered rules if the public corpus grows later.
	rawRules, err := rules.MarshalCache()
	if err != nil {
		return nil, err
	}
	rules, err = leaks.UnmarshalCache(rawRules)
	if err != nil {
		return nil, err
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("leak check: locating the cache: %w", err)
	}
	corpusDir := filepath.Join(cacheDir, "graft", "leaks")
	corpusKey, corpusKeyErr := leaks.CorpusFingerprint(corpusDir, slices.Concat(l.PublicRemotes, l.PrivateRemotes, rules.Modules()))
	if corpusKeyErr == nil {
		if filtered, err := readLeakRulesCache(key+"-corpus-"+corpusKey, version); err == nil {
			return filtered, nil
		}
	}
	// The user's own modules, public or private, are not the public code
	// that makes a name common.
	own := slices.Concat(l.PublicRemotes, l.PrivateRemotes, rules.Modules())
	corpus, err := leaks.LoadCorpus(corpusDir, own, log)
	if err != nil {
		return nil, fmt.Errorf("leak check: %w", err)
	}
	rules.DropCommon(corpus)
	corpusKey, err = leaks.CorpusFingerprint(corpusDir, slices.Concat(l.PublicRemotes, l.PrivateRemotes, rules.Modules()))
	if err != nil {
		return nil, fmt.Errorf("fingerprint leak corpus: %w", err)
	}
	_ = writeLeakRulesCache(key+"-corpus-"+corpusKey, version, rules)
	return rules, nil
}

func leakRulesGraftVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		var version strings.Builder
		version.WriteString(info.Main.Version)
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				version.WriteString("@" + setting.Value)
			}
		}
		if version.String() != "" {
			return version.String()
		}
	}
	return "unknown"
}

// leakRulesKey changes when a rule input changes. It only stats inputs, so a
// hit avoids reading the private source contents as well as parsing them.
func leakRulesKey(l *userconfig.Leaks, version string) (string, error) {
	h := sha256.New()
	write := func(s string) { _, _ = io.WriteString(h, s+"\x00") }
	write(fmt.Sprint(leakRulesCacheFormat))
	write(version)
	write(fmt.Sprint(l.MinNameLength))
	allow := slices.Clone(l.Allow)
	slices.SortFunc(allow, func(a, b userconfig.LeakAllow) int {
		if c := strings.Compare(a.Term, b.Term); c != 0 {
			return c
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	for _, a := range allow {
		write(a.Term)
		write(a.Reason)
	}
	sources := slices.Clone(l.PrivateSources)
	slices.Sort(sources)
	for _, src := range sources {
		write(src)
		err := walkLeakRuleInputs(src, func(path string, info os.FileInfo) {
			write(path)
			write(leakFileStatFingerprint(info))
		})
		if err != nil {
			return "", fmt.Errorf("fingerprinting private source %s: %w", src, err)
		}
	}
	if l.TermsFile != "" {
		info, err := os.Stat(l.TermsFile)
		if err != nil {
			return "", fmt.Errorf("fingerprinting private terms: %w", err)
		}
		write(l.TermsFile)
		write(leakFileStatFingerprint(info))
	}
	for _, module := range slices.Concat(l.PublicRemotes, l.PrivateRemotes) {
		write(module)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum), nil
}

func leakFileStatFingerprint(info os.FileInfo) string {
	stat, _ := info.Sys().(*syscall.Stat_t)
	if stat == nil {
		return fmt.Sprintf("%d:%d:%d", info.Size(), info.ModTime().UnixNano(), info.Mode())
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d:%d", info.Size(), info.ModTime().UnixNano(), info.Mode(), stat.Ino, stat.Ctim.Sec, stat.Ctim.Nsec)
}

// walkLeakRuleInputs reads directories in filesystem order. WalkDir sorts
// every directory, which dominates the stat-only fingerprint on large source
// trees even though the ordering has no meaning to the hash.
func walkLeakRuleInputs(root string, visit func(string, os.FileInfo)) error {
	var walk func(string) error
	walk = func(dir string) error {
		f, err := os.Open(dir)
		if err != nil {
			return err
		}
		entries, readErr := f.ReadDir(-1)
		closeErr := f.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		for _, entry := range entries {
			name := entry.Name()
			path := dir + string(os.PathSeparator) + name
			if entry.IsDir() {
				if strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" {
					continue
				}
				if err := walk(path); err != nil {
					return err
				}
				continue
			}
			if entry.Type().IsRegular() && (name == "go.mod" || strings.HasSuffix(name, ".go")) {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				visit(path, info)
			}
		}
		return nil
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() && (filepath.Base(root) == "go.mod" || strings.HasSuffix(root, ".go")) {
			visit(root, info)
		}
		return nil
	}
	return walk(root)
}

func leakRulesCachePath(key string) (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cacheDir, "graft", "leak-rules", key+".json"), nil
}

func readLeakRulesCache(key, version string) (*leaks.Rules, error) {
	path, err := leakRulesCachePath(key)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cached leakRulesCacheFile
	if err := json.Unmarshal(data, &cached); err != nil || cached.Format != leakRulesCacheFormat || cached.GraftVersion != version || cached.Key != key || cached.Checksum != leakRulesChecksum(cached.Rules) {
		return nil, errors.New("invalid or incompatible leak rules cache")
	}
	return leaks.UnmarshalCache(cached.Rules)
}

func writeLeakRulesCache(key, version string, rules *leaks.Rules) (retErr error) {
	path, err := leakRulesCachePath(key)
	if err != nil {
		return err
	}
	rawRules, err := rules.MarshalCache()
	if err != nil {
		return err
	}
	data, err := json.Marshal(leakRulesCacheFile{Format: leakRulesCacheFormat, GraftVersion: version, Key: key, Checksum: leakRulesChecksum(rawRules), Rules: rawRules})
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, leakRulesCacheDirMode); err != nil {
		return err
	}
	writeLock := flock.New(filepath.Join(dir, ".write.lock"))
	if err := writeLock.Lock(); err != nil {
		return fmt.Errorf("locking leak rules cache: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, writeLock.Unlock()) }()
	if err := atomicfile.Write(path, data, leakRulesCacheFileMode); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	wantKind := leakRulesCacheKind(key)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || name == filepath.Base(path) {
			continue
		}
		oldKey := strings.TrimSuffix(name, ".json")
		if leakRulesCacheKind(oldKey) == wantKind {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("removing stale leak rules cache: %w", err)
			}
		}
	}
	return nil
}

func leakRulesCacheKind(key string) string {
	if strings.Contains(key, "-corpus-") {
		return "corpus"
	}
	return "rules"
}

func leakRulesChecksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// publicRemote returns the first remote with any public fetch or push URL,
// together with the public URLs that were considered for leak checking.
func publicRemote(ctx context.Context, repo *gitx.Repo, l *userconfig.Leaks, log io.Writer) (string, []string, error) {
	remotes, err := repo.Remotes()
	if err != nil {
		return "", nil, err
	}
	for _, r := range remotes {
		var checked []string
		for _, args := range [][]string{{"remote", "get-url", "--all", r}, {"remote", "get-url", "--push", "--all", r}} {
			out, err := repo.Git(args...)
			if err != nil {
				return "", nil, err
			}
			for url := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
				if url == "" || slices.Contains(checked, url) {
					continue
				}
				checked = append(checked, url)
			}
		}
		var publicURLs []string
		for _, url := range checked {
			public, err := remoteIsPublic(ctx, url, l, log)
			if err != nil {
				return "", nil, err
			}
			if public {
				publicURLs = append(publicURLs, url)
			}
		}
		if len(publicURLs) > 0 {
			return r, publicURLs, nil
		}
	}
	return "", nil, nil
}

// leakFindings scans the staged lines and the message of a commit to a public
// repository for the user's private names and terms.
func leakFindings(ctx context.Context, repo *gitx.Repo, message string, log io.Writer) ([]checks.Finding, error) {
	settings, ok, err := leakSettings()
	if err != nil || !ok {
		return nil, err
	}
	_, publicURLs, err := publicRemote(ctx, repo, settings, log)
	if err != nil || len(publicURLs) == 0 {
		return nil, err
	}
	rules, err := loadLeakRules(settings, log)
	if err != nil {
		return nil, err
	}
	lines, err := leaks.StagedLines(repo)
	if err != nil {
		return nil, err
	}
	base := ""
	hasHead, err := repo.HasHead()
	if err != nil {
		return nil, err
	}
	if hasHead {
		base = "HEAD"
	}
	found, err := rules.Scan(repo, base, lines, message)
	if err != nil {
		return nil, err
	}
	if checkedURLs, ok := ctx.Value(checkedLeakURLsContextKey{}).(*[]string); ok {
		*checkedURLs = slices.Clone(publicURLs)
	}
	findings := make([]checks.Finding, 0, len(found))
	for _, f := range found {
		findings = append(findings, checks.Finding{Path: f.Path, Line: f.Line, Reason: f.Reason, Leak: true})
	}
	return findings, nil
}

// Leaks scans commits selected by revisions the way graft commit scans a
// public repository's changes: each commit's added lines and message, names
// the repository already had in the parent excluded. It reports and fails on
// findings, for auditing history.
func (a *App) Leaks(revisions []string) error {
	repo, err := gitx.Open(a.Dir)
	if err != nil {
		return err
	}
	settings, ok, err := leakSettings()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("no leaks section in the user config: nothing to look for")
	}
	rules, err := loadLeakRules(settings, a.Stderr)
	if err != nil {
		return err
	}
	args := append([]string{"rev-list", "--reverse", "--parents"}, revisions...)
	args = append(args, "--")
	out, err := repo.Git(args...)
	if err != nil {
		return err
	}
	// Each line is a commit followed by its parents.
	var commits []string
	if out = strings.TrimSpace(out); out != "" {
		commits = strings.Split(out, "\n")
	}
	return a.scanLeakCommits(repo, rules, commits)
}

func (a *App) scanLeakCommits(repo *gitx.Repo, rules *leaks.Rules, commits []string) error {
	total := 0
	var err error
	for _, entry := range commits {
		fields := strings.Fields(entry)
		c := fields[0]
		var lines []leaks.Line
		switch parents := len(fields) - 1; {
		case parents > 2:
			// git diff-tree --remerge-diff skips an octopus merge with a
			// warning: refuse rather than pass its edits unchecked.
			return fmt.Errorf("leak check for merge commit %s: %d parents, only two-parent merges can be scanned", c, parents)
		case parents == 2:
			lines, err = leaks.MergeCommitLines(repo, c)
			if err != nil {
				return fmt.Errorf("leak check for merge commit %s: reading remerge diff: %w", c, err)
			}
		default:
			lines, err = leaks.CommitLines(repo, c)
			if err != nil {
				return err
			}
		}
		msg, err := repo.Git("log", "-1", "--format=%B", c)
		if err != nil {
			return err
		}
		base := ""
		if ok, err := repo.RevExists(c + "^"); err != nil {
			return err
		} else if ok {
			base = c + "^"
		}
		found, err := rules.Scan(repo, base, lines, strings.TrimRight(msg, "\n"))
		if err != nil {
			return err
		}
		if len(found) == 0 {
			continue
		}
		subject, _, _ := strings.Cut(msg, "\n")
		a.printf("%s %s", gitx.Short(c), subject)
		for _, f := range found {
			fmt.Fprintf(a.Stdout, "  %s:%d: %s\n", f.Path, f.Line, f.Reason)
		}
		total += len(found)
	}
	a.printf("%d commits scanned against %d private names", len(commits), rules.Names())
	if total > 0 {
		return fmt.Errorf("%d private names or terms found; inspect the named commit with graft leaks <commit>", total)
	}
	return nil
}
