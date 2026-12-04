package checks

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// IgnoredSources reports ignored source files and the git rule hiding each one.
func IgnoredSources(repo *gitx.Repo, cfg config.IgnoredSources) ([]Finding, error) {
	return ignoredSources(repo, cfg, worktreeRules, nil)
}

// ignoredSources finds the ignored sources of the tree; before, when set,
// names those already hidden before the commit, which are left out. rules
// answers git check-ignore -v -z --non-matching for the files.
func ignoredSources(repo *gitx.Repo, cfg config.IgnoredSources, rules func(repo *gitx.Repo, files []string) (string, error), before func(files []string) (map[string]bool, error)) ([]Finding, error) {
	ignoreCase, excludesFile, err := ignoreSourceSettings(repo)
	if err != nil {
		return nil, err
	}
	listed, err := repo.GitStrict("ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return nil, fmt.Errorf("listing ignored files: %w", err)
	}
	paths, err := collectIgnoredSources(repo, cfg, listed)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	out, err := rules(repo, paths)
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(fields) != 4*len(paths) {
		return nil, fmt.Errorf("unexpected git check-ignore output: %d fields for %d paths", len(fields), len(paths))
	}
	findings := make([]Finding, 0, len(paths))
	for n := 0; n < len(fields); n += 4 {
		if fields[n] == "" || strings.HasPrefix(fields[n+2], "!") {
			continue
		}
		if exactIgnoredFile(fields[n], fields[n+2], fields[n+3], excludesFile, ignoreCase) {
			continue
		}
		findings = append(findings, Finding{Path: fields[n+3], Reason: fmt.Sprintf("ignored source (%s:%s: %s)", fields[n], fields[n+1], fields[n+2]), IgnoredSource: true})
	}
	if before == nil || len(findings) == 0 {
		return findings, nil
	}
	files := make([]string, len(findings))
	for i, f := range findings {
		files[i] = f.Path
	}
	hidden, err := before(files)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(findings, func(f Finding) bool { return hidden[f.Path] }), nil
}

func worktreeRules(repo *gitx.Repo, files []string) (string, error) {
	out, err := repo.GitInput(strings.NewReader(strings.Join(files, "\x00")+"\x00"), nil, "check-ignore", "-v", "-z", "--non-matching", "--stdin")
	if err != nil && gitx.ExitCode(err) != 1 {
		return "", fmt.Errorf("checking ignore rules: %w", err)
	}
	return out, nil
}

// exactIgnoredFile reports whether pattern of the ignore file source names
// file itself: a literal path, a backslash taking the next character as it is
// (`a\*.go` is the file a*.go), with no unescaped glob and no trailing slash.
func exactIgnoredFile(source, pattern, file, excludesFile string, ignoreCase bool) bool {
	if strings.HasSuffix(pattern, "/") {
		return false
	}
	var literal strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; c {
		case '\\':
			if i+1 == len(pattern) {
				return false
			}
			i++
			literal.WriteByte(pattern[i])
		case '*', '?', '[':
			return false
		default:
			literal.WriteByte(c)
		}
	}
	// info/exclude and the configured core.excludesFile apply from the top
	// of the work tree, regardless of their filename.
	base := ""
	if source != filepath.ToSlash(filepath.Join(".git", "info", "exclude")) && !path.IsAbs(source) && !sameIgnorePath(source, excludesFile, ignoreCase) {
		base = path.Dir(source)
	}
	matched := path.Join(base, strings.TrimPrefix(literal.String(), "/"))
	if ignoreCase {
		return strings.EqualFold(matched, file)
	}
	return matched == file
}

func ignoreSourceSettings(repo *gitx.Repo) (ignoreCase bool, excludesFile string, err error) {
	value, err := repo.Git("config", "--bool", "--get", "core.ignoreCase")
	switch {
	case err == nil:
		ignoreCase = strings.TrimSpace(value) == "true"
	case gitx.ExitCode(err) != 1:
		return false, "", fmt.Errorf("reading core.ignoreCase: %w", err)
	}
	value, err = repo.Git("config", "--path", "--get", "core.excludesFile")
	switch {
	case err == nil:
		excludesFile = strings.TrimSuffix(value, "\n")
	case gitx.ExitCode(err) != 1:
		return false, "", fmt.Errorf("reading core.excludesFile: %w", err)
	}
	return ignoreCase, excludesFile, nil
}

func sameIgnorePath(a, b string, ignoreCase bool) bool {
	if b == "" {
		return false
	}
	a = filepath.ToSlash(filepath.Clean(filepath.FromSlash(a)))
	b = filepath.ToSlash(filepath.Clean(filepath.FromSlash(b)))
	if ignoreCase {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func collectIgnoredSources(repo *gitx.Repo, cfg config.IgnoredSources, listed string) ([]string, error) {
	var paths []string
	seen := make(map[string]bool)
	for entry := range strings.SplitSeq(listed, "\x00") {
		if entry == "" {
			continue
		}
		entry = strings.TrimSuffix(entry, "/")
		err := filepath.WalkDir(filepath.Join(repo.Root, filepath.FromSlash(entry)), func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(repo.Root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				skip, err := skipIgnoredDir(repo.Root, rel, p, cfg.Exceptions)
				if err != nil {
					return err
				}
				if skip {
					return filepath.SkipDir
				}
				return nil
			}
			if config.Matches(cfg.Exceptions, rel) || path.Base(rel) == "next-env.d.ts" {
				return nil
			}
			ext := strings.TrimPrefix(strings.ToLower(path.Ext(rel)), ".")
			if slices.Contains(cfg.Extensions, ext) && !seen[rel] {
				paths = append(paths, rel)
				seen[rel] = true
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walking ignored path %q: %w", entry, err)
		}
	}
	return paths, nil
}

func skipIgnoredDir(root, rel, p string, exceptions []config.Exception) (bool, error) {
	if excludedIgnoredDir(root, rel, exceptions) {
		return true, nil
	}
	_, err := os.Lstat(filepath.Join(p, ".git"))
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

func excludedIgnoreFile(root, name string, exceptions []config.Exception) (bool, error) {
	if config.Matches(exceptions, name) {
		return true, nil
	}
	dir := path.Dir(name)
	if dir == "." {
		return false, nil
	}
	rel := ""
	for part := range strings.SplitSeq(dir, "/") {
		rel = path.Join(rel, part)
		skip, err := skipIgnoredDir(root, rel, filepath.Join(root, filepath.FromSlash(rel)), exceptions)
		if err != nil || skip {
			return skip, err
		}
	}
	return false, nil
}

func excludedIgnoredDir(root, rel string, exceptions []config.Exception) bool {
	if config.Matches(exceptions, rel) || config.Matches(exceptions, rel+"/") {
		return true
	}
	name := path.Base(rel)
	if slices.Contains([]string{"node_modules", ".next", ".nuxt", ".svelte-kit", ".turbo", "__pycache__", ".venv", ".git"}, name) {
		return true
	}
	if slices.Contains([]string{"out", "dist", "build"}, name) {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(path.Dir(rel)), "package.json"))
		return err == nil && info.Mode().IsRegular()
	}
	return false
}
