package app

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/gitx"
)

// raiseSubject is the subject line of the dependency raise commit release and
// install make; release also requires the commit's graft provenance ref.
const raiseSubject = "build(deps): raise modules"

func raiseOriginRef(rev string) string { return "refs/graft/raise/" + rev }

// requirePublishedHead refuses a HEAD a push remote does not have, unless
// what that remote lacks is only dependency raise commits (raiseOwnCommit)
// over a commit it has. Release publishes nothing else it made itself before
// the version commit: an install, or a release whose main gate was red,
// leaves a gated raise local, and the next release gates and publishes it.
// A remote has a commit when one of its remote-tracking branches contains it.
func requirePublishedHead(repo *gitx.Repo, remotes []string) error {
	rev := "HEAD"
	missing := remotes
	for {
		published, err := repo.RemotesContaining(rev)
		if err != nil {
			return err
		}
		missing = slices.DeleteFunc(slices.Clone(missing), func(r string) bool { return slices.Contains(published, r) })
		if len(missing) == 0 {
			return nil
		}
		parent, raise, err := raiseOwnCommit(repo, rev)
		if err != nil {
			return err
		}
		if !raise {
			short, err := repo.Git("rev-parse", "--short", rev)
			if err != nil {
				return err
			}
			commit, err := repo.Git("rev-parse", "--verify", rev+"^{commit}")
			if err != nil {
				return err
			}
			commit = strings.TrimSpace(commit)
			_, raiseShape, err := raiseCommitShape(repo, rev)
			if err != nil {
				return err
			}
			if raiseShape {
				return fmt.Errorf("the commit to tag is not on %s yet: %s has no dependency-update provenance record at ref %s; a manual raise must go through the gate. On a branch with a clean tree run `graft commit --allow-empty -m \"release prep\"`, then release; if HEAD is detached, check out a branch first",
					strings.Join(missing, ", "), strings.TrimSpace(short), raiseOriginRef(commit))
			}
			return fmt.Errorf("the commit to tag is not on %s yet: push it first (graft commit pushes it), then release; release publishes only commits a remote has and its own dependency raises and version commit over them, and %s is neither",
				strings.Join(missing, ", "), strings.TrimSpace(short))
		}
		rev = parent
	}
}

// raiseOwnCommit reports whether rev is a dependency raise recorded by its
// refs/graft/raise/<SHA> provenance ref and has the expected dependency-only
// shape. parent is rev's parent then.
func raiseOwnCommit(repo *gitx.Repo, rev string) (parent string, raise bool, err error) {
	parent, shape, err := raiseCommitShape(repo, rev)
	if err != nil || !shape {
		return parent, false, err
	}
	marked, err := hasRaiseOrigin(repo, rev)
	if err != nil {
		return "", false, err
	}
	return parent, marked, nil
}

func raiseCommitShape(repo *gitx.Repo, rev string) (parent string, raise bool, err error) {
	out, err := repo.Git("log", "-1", "--format=%P%x00%B", rev)
	if err != nil {
		return "", false, fmt.Errorf("reading commit %s: %w", rev, err)
	}
	parents, body, _ := strings.Cut(out, "\x00")
	fields := strings.Fields(parents)
	subject, _, _ := strings.Cut(strings.TrimLeft(body, "\n"), "\n")
	if len(fields) != 1 || strings.TrimSpace(subject) != raiseSubject {
		return "", false, nil
	}
	parent = fields[0]
	changed, err := repo.Git("diff-tree", "-r", "--name-only", "--no-renames", "-z", parent, rev)
	if err != nil {
		return "", false, fmt.Errorf("listing files of commit %s: %w", rev, err)
	}
	roots, err := moduleRootsAt(repo, parent)
	if err != nil {
		return "", false, err
	}
	paths := 0
	for name := range strings.SplitSeq(changed, "\x00") {
		if name == "" {
			continue
		}
		if !allowedRaisedPath(name, roots) {
			return "", false, nil
		}
		paths++
	}
	if paths == 0 {
		return "", false, nil
	}
	return parent, true, nil
}

// hasRaiseOrigin checks that refs/graft/raise/<SHA> points to rev itself.
func hasRaiseOrigin(repo *gitx.Repo, rev string) (bool, error) {
	commit, err := repo.Git("rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return false, fmt.Errorf("resolving raise commit %s: %w", rev, err)
	}
	commit = strings.TrimSpace(commit)
	ref := raiseOriginRef(commit)
	refs, err := repo.Git("for-each-ref", "--format=%(refname) %(objectname)", "--", ref)
	if err != nil {
		return false, fmt.Errorf("reading raise provenance for %s: %w", commit, err)
	}
	for line := range strings.SplitSeq(refs, "\n") {
		name, object, ok := strings.Cut(line, " ")
		if ok && name == ref && strings.TrimSpace(object) == commit {
			return true, nil
		}
	}
	return false, nil
}

// moduleRootsAt are the directories of the go.mod files rev holds, as
// raisedModuleRoots finds them in a work tree.
func moduleRootsAt(repo *gitx.Repo, rev string) ([]string, error) {
	files, err := repo.Git("ls-tree", "-r", "-z", "--name-only", rev)
	if err != nil {
		return nil, fmt.Errorf("listing modules of %s: %w", rev, err)
	}
	var roots []string
	for name := range strings.SplitSeq(files, "\x00") {
		if isRaiseModuleFile(name) {
			roots = append(roots, filepath.ToSlash(filepath.Dir(name)))
		}
	}
	return roots, nil
}

func isRaiseModuleFile(name string) bool {
	slashed := filepath.ToSlash(name)
	return filepath.Base(name) == "go.mod" && !strings.Contains(slashed, "/vendor/") && !strings.Contains(slashed, "/testdata/")
}
