package checks

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// mismatchedIgnoreFiles checks even ignored and untracked .gitignore files:
// Git can read them while deciding which files a staged rule hides. local
// are the untracked ones that only hide files on this machine.
func mismatchedIgnoreFiles(repo *gitx.Repo, cfg config.IgnoredSources) (findings []Finding, local map[string]bool, err error) {
	skipWorktree, err := skipWorktreeFiles(repo)
	if err != nil {
		return nil, nil, err
	}
	indexed, err := indexedIgnoreFiles(repo, cfg.Exceptions)
	if err != nil {
		return nil, nil, err
	}
	var untracked []string
	seen := make(map[string]bool)
	err = walkIgnoreFiles(repo.Root, cfg.Exceptions, func(rel string, d fs.DirEntry) error {
		seen[rel] = true
		f, ok := indexed[rel]
		reason := reasonIgnoreDiffers
		switch {
		case ok:
			var err error
			reason, err = ignoreMismatch(repo, f)
			if err != nil {
				return err
			}
		case d.Type()&fs.ModeSymlink != 0:
			reason = reasonIgnoreSymlink
		case d.Type().IsRegular():
			untracked = append(untracked, rel)
			reason = ""
		}
		if reason != "" {
			findings = append(findings, Finding{Path: rel, Reason: reason, IgnoredSource: true})
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("checking worktree ignore files: %w", err)
	}
	local, err = selfHidden(repo, untracked)
	if err != nil {
		return nil, nil, err
	}
	for _, name := range untracked {
		if !local[name] {
			findings = append(findings, Finding{Path: name, Reason: reasonIgnoreDiffers, IgnoredSource: true})
		}
	}
	// An indexed .gitignore not seen is missing, even with its whole directory,
	// unless Git marked it skip-worktree and will read it from the index.
	for name := range indexed {
		if !seen[name] && !skipWorktree[name] && !config.Matches(cfg.Exceptions, name) {
			findings = append(findings, Finding{Path: name, Reason: reasonIgnoreDiffers, IgnoredSource: true})
		}
	}
	slices.SortFunc(findings, func(a, b Finding) int { return strings.Compare(a.Path, b.Path) })
	return findings, local, nil
}

// walkIgnoreFiles calls fn for every .gitignore on disk outside excluded
// directories and nested repositories.
func walkIgnoreFiles(root string, exceptions []config.Exception, fn func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			skip, err := skipIgnoredDir(root, rel, p, exceptions)
			if err != nil {
				return err
			}
			if skip {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != ".gitignore" || config.Matches(exceptions, rel) {
			return nil
		}
		return fn(rel, d)
	})
}

// selfHidden picks from untracked .gitignore files those hidden by a rule of
// their own and without a negated one: such a file cannot be staged, only
// hides files in its directory of this machine and uncovers none, so there is
// nothing for the index to agree with.
func selfHidden(repo *gitx.Repo, untracked []string) (map[string]bool, error) {
	var names []string
	for _, name := range untracked {
		data, err := os.ReadFile(filepath.Join(repo.Root, filepath.FromSlash(name)))
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", name, err)
		}
		// Git skips a byte order mark before the first rule.
		rules := bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
		if !bytes.HasPrefix(rules, []byte("!")) && !bytes.Contains(rules, []byte("\n!")) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	out, err := repo.GitInput(strings.NewReader(strings.Join(names, "\x00")+"\x00"), nil,
		"check-ignore", "-v", "-z", "--no-index", "--stdin")
	// Exit 1: no name is ignored.
	if err != nil && gitx.ExitCode(err) != 1 {
		return nil, fmt.Errorf("checking untracked ignore files: %w", err)
	}
	// Four fields a name: the rule's file, its line, the pattern, the name.
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	hidden := make(map[string]bool)
	for rule := range slices.Chunk(fields, 4) {
		if len(rule) == 4 && rule[0] == rule[3] {
			hidden[rule[3]] = true
		}
	}
	return hidden, nil
}

func skipWorktreeFiles(repo *gitx.Repo) (map[string]bool, error) {
	listed, err := repo.GitStrict("ls-files", "-v", "-z", "--", ":(glob)**/.gitignore")
	if err != nil {
		return nil, fmt.Errorf("listing skip-worktree files: %w", err)
	}
	skipped := make(map[string]bool)
	for entry := range strings.SplitSeq(listed, "\x00") {
		// S, or s when also assume-unchanged.
		if len(entry) >= 3 && (entry[0] == 'S' || entry[0] == 's') && entry[1] == ' ' {
			skipped[entry[2:]] = true
		}
	}
	return skipped, nil
}

func indexedIgnoreFiles(repo *gitx.Repo, exceptions []config.Exception) (map[string]StagedFile, error) {
	index, err := repo.GitStrict("ls-files", "--stage", "-z", "--", ":(glob)**/.gitignore")
	if err != nil {
		return nil, fmt.Errorf("listing indexed ignore files: %w", err)
	}
	indexed := make(map[string]StagedFile)
	var names, oids []string
	for entry := range strings.SplitSeq(index, "\x00") {
		if entry == "" {
			continue
		}
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[2] != "0" {
			return nil, fmt.Errorf("unexpected indexed ignore file %q", entry)
		}
		excluded, err := excludedIgnoreFile(repo.Root, name, exceptions)
		if err != nil {
			return nil, err
		}
		if excluded {
			continue
		}
		names = append(names, name)
		oids = append(oids, fields[1])
		indexed[name] = StagedFile{Path: name, Symlink: fields[0] == "120000"}
	}
	blobs, err := repo.ReadBlobs(oids, maxScanBytes)
	if err != nil {
		return nil, fmt.Errorf("reading indexed ignore files: %w", err)
	}
	for n, name := range names {
		f := indexed[name]
		f.Blob = blobs[n]
		indexed[name] = f
	}
	return indexed, nil
}
