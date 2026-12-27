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
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/filelock"
	"github.com/aiseeq/graft/v2/internal/checks"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/leaks"
	"github.com/aiseeq/graft/v2/internal/userconfig"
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

var leakCorpusMu sync.Mutex

const leakRulesCacheFormat = 3

// leakRulesCacheKeep is how long the rules of a graft version stay after
// their last write.
const leakRulesCacheKeep = 7 * 24 * time.Hour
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
	for i, allow := range l.Allow {
		if strings.TrimSpace(allow.Reason) == "" {
			fmt.Fprintf(log, "graft: leaks.allow[%d] (%s): no reason given; say in the user config why the name is fine everywhere\n", i, allow.Term)
		}
	}
	version := leakRulesGraftVersion()
	key, inputs, err := leakRuleInputs(l, version)
	if err != nil {
		return nil, err
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("leak check: locating the cache: %w", err)
	}
	corpusDir := filepath.Join(cacheDir, "graft", "leaks")
	// The user's own modules, public or private, are not the public code
	// that makes a name common.
	own := slices.Concat(l.PublicRemotes, l.PrivateRemotes, inputs.Modules())
	leakCorpusMu.Lock()
	defer leakCorpusMu.Unlock()
	corpusKey, corpusKeyErr := leaks.CorpusFingerprint(corpusDir, own)
	if corpusKeyErr == nil {
		if filtered, err := readLeakRulesCache(key+"-corpus-"+corpusKey, version); err == nil {
			return filtered, nil
		}
	}
	rules, err := inputs.Rules()
	if err != nil {
		return nil, fmt.Errorf("leak check (user config leaks): %w", err)
	}
	corpus, err := leaks.LoadCorpus(corpusDir, own, log)
	if err != nil {
		return nil, fmt.Errorf("leak check: %w", err)
	}
	rules.DropCommon(corpus)
	corpusKey, err = leaks.CorpusFingerprint(corpusDir, own)
	if err != nil {
		return nil, fmt.Errorf("fingerprint leak corpus: %w", err)
	}
	_ = writeLeakRulesCache(context.Background(), key+"-corpus-"+corpusKey, version, rules) //nolint:context-first,ignored-error // The cache is optional and this API has no caller context.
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

func leakRuleInputs(l *userconfig.Leaks, version string) (string, *leaks.RuleInputs, error) {
	allow := map[string]string{}
	for _, entry := range l.Allow {
		allow[entry.Term] = entry.Reason
	}
	cacheDir, err := leakRulesCacheDir(version)
	if err != nil {
		return "", nil, err
	}
	sourceVersion := fmt.Sprintf("%d:%s", leakRulesCacheFormat, version)
	opts := leaks.Options{Sources: l.PrivateSources, TermsFile: l.TermsFile, MinNameLength: l.MinNameLength, Allow: allow}
	inputs, err := leaks.ReadRuleInputs(opts, filepath.Join(cacheDir, "source-files"), sourceVersion)
	if err != nil {
		return "", nil, fmt.Errorf("leak check (user config leaks): %w", err)
	}
	keyInputs, err := json.Marshal(struct {
		Version        string
		MinNameLength  int
		Allow          map[string]string
		PublicRemotes  []string
		PrivateRemotes []string
		Fingerprint    string
	}{sourceVersion, l.MinNameLength, allow, l.PublicRemotes, l.PrivateRemotes, inputs.Fingerprint()})
	if err != nil {
		return "", nil, fmt.Errorf("encoding leak rules cache key: %w", err)
	}
	return leakRulesChecksum(keyInputs), inputs, nil
}

func leakRulesCachePath(key, version string) (string, error) {
	dir, err := leakRulesCacheDir(version)
	if err != nil {
		return "", fmt.Errorf("finding leak rules cache directory: %w", err)
	}
	return filepath.Join(dir, key+".json"), nil
}

// leakRulesCacheDir is where the given graft version keeps the leak rules.
// Every version has its own: an installed graft and one run from a tree take
// turns, and in a shared place each would make the other read every private
// source again.
func leakRulesCacheDir(version string) (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("finding user cache directory: %w", err)
	}
	return filepath.Join(cacheDir, "graft", "leak-rules", leakRulesChecksum([]byte(version))[:16]), nil
}

func readLeakRulesCache(key, version string) (*leaks.Rules, error) {
	path, err := leakRulesCachePath(key, version)
	if err != nil {
		return nil, fmt.Errorf("finding leak rules cache path: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading leak rules cache: %w", err)
	}
	var cached leakRulesCacheFile
	if err := json.Unmarshal(data, &cached); err != nil || cached.Format != leakRulesCacheFormat || cached.GraftVersion != version || cached.Key != key || cached.Checksum != leakRulesChecksum(cached.Rules) {
		return nil, errors.New("invalid or incompatible leak rules cache")
	}
	return leaks.UnmarshalCache(cached.Rules)
}

func writeLeakRulesCache(ctx context.Context, key, version string, rules *leaks.Rules) (retErr error) {
	path, err := leakRulesCachePath(key, version)
	if err != nil {
		return err
	}
	rawRules, err := rules.MarshalCache()
	if err != nil {
		return err
	}
	data, err := json.Marshal(leakRulesCacheFile{Format: leakRulesCacheFormat, GraftVersion: version, Key: key, Checksum: leakRulesChecksum(rawRules), Rules: rawRules})
	if err != nil {
		return fmt.Errorf("encoding leak rules cache: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, leakRulesCacheDirMode); err != nil {
		return fmt.Errorf("creating leak rules cache directory: %w", err)
	}
	writeLock, err := filelock.Lock(ctx, filepath.Join(dir, ".write.lock"), filelock.Exclusive)
	if err != nil {
		return fmt.Errorf("locking leak rules cache: %w", err)
	}
	defer filelock.Unlock(writeLock)
	if err := atomicfile.Write(path, data, leakRulesCacheFileMode); err != nil {
		return fmt.Errorf("writing leak rules cache: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("listing leak rules cache: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || name == filepath.Base(path) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing stale leak rules cache: %w", err)
		}
	}
	return dropOldLeakRules(dir)
}

// dropOldLeakRules removes what other graft versions left beside dir and have
// not written for leakRulesCacheKeep.
func dropOldLeakRules(dir string) error {
	root := filepath.Dir(dir)
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("listing leak rules of other versions: %w", err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading leak rules of another version: %w", err)
		}
		if entry.Name() == filepath.Base(dir) || time.Since(info.ModTime()) < leakRulesCacheKeep {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return fmt.Errorf("removing leak rules of another version: %w", err)
		}
	}
	return nil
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

// unscannableMerge refuses a commit the leak check cannot read, given as git
// rev-list --parents prints it. git diff-tree --remerge-diff skips an octopus
// merge with a warning: refuse rather than pass its edits unchecked.
func unscannableMerge(entry string) error {
	fields := strings.Fields(entry)
	if parents := len(fields) - 1; parents > 2 {
		return fmt.Errorf("leak check for merge commit %s: %d parents, only two-parent merges can be scanned", fields[0], parents)
	}
	return nil
}

func (a *App) scanLeakCommits(repo *gitx.Repo, rules *leaks.Rules, commits []string) error {
	total := 0
	var err error
	for _, entry := range commits {
		if err := unscannableMerge(entry); err != nil {
			return err
		}
		fields := strings.Fields(entry)
		c := fields[0]
		var lines []leaks.Line
		if parents := len(fields) - 1; parents == 2 {
			lines, err = leaks.MergeCommitLines(repo, c)
			if err != nil {
				return fmt.Errorf("leak check for merge commit %s: reading remerge diff: %w", c, err)
			}
		} else {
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
