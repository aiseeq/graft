package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/version"
)

func emptyTree(repo *gitx.Repo) (string, error) {
	out, err := repo.Git("hash-object", "-t", "tree", "-w", "--stdin")
	if err != nil {
		return "", fmt.Errorf("creating the empty git tree: %w", err)
	}
	return strings.TrimSpace(out), nil
}

func emptyTreeWithNote(repo *gitx.Repo, note string) (string, string) {
	tree, err := emptyTree(repo)
	if err != nil {
		note += ": " + err.Error()
	}
	return tree, note
}

// gateBase chooses the history boundary for changed-only gate checks.
func gateBase(repo *gitx.Repo, cfg *config.Config, explicit string) (string, string) {
	if explicit != "" {
		return explicitGateBase(repo, explicit)
	}
	return gateBaseOf(repo, cfg, "HEAD")
}

// gateBaseOf is the base of a gate of head, a commit HEAD may have left.
func gateBaseOf(repo *gitx.Repo, cfg *config.Config, head string) (string, string) {
	shallow, err := repo.Git("rev-parse", "--is-shallow-repository")
	if err != nil {
		return noGateBase(repo, "trunk", err)
	}
	if strings.TrimSpace(shallow) == "true" {
		return emptyTreeWithNote(repo, "graft: gate: shallow clone: every file counts as changed")
	}
	if base, note, found := branchGateBase(repo, cfg, head); found {
		return base, note
	}
	if base, err := versionTagBase(repo, cfg, head); err == nil {
		return base, ""
	} else {
		return noGateBase(repo, "trunk", err)
	}
}

func explicitGateBase(repo *gitx.Repo, explicit string) (string, string) {
	kind, kindErr := repo.Git("cat-file", "-t", explicit)
	if kindErr == nil && isCommitOrTree(kind) {
		resolved, err := repo.Git("rev-parse", "--verify", explicit)
		if err == nil {
			return strings.TrimSpace(resolved), ""
		}
	}
	note := fmt.Sprintf("graft: gate: base %s is not a commit or tree here: every file counts as changed", explicit)
	return emptyTreeWithNote(repo, note)
}

func isCommitOrTree(kind string) bool {
	kind = strings.TrimSpace(kind)
	return kind == "commit" || kind == "tree"
}

func branchGateBase(repo *gitx.Repo, cfg *config.Config, head string) (string, string, bool) {
	branch, err := repo.Branch()
	if errors.Is(err, gitx.ErrDetachedHead) {
		return "", "", false
	}
	if err != nil { //nolint:error-masking // Git lookup failures select the specified empty-tree base and are reported to the caller.
		base, note := noGateBase(repo, "trunk", err)
		return base, note, true
	}
	remotes, err := repo.Remotes()
	if err != nil { //nolint:error-masking // A remote lookup failure selects the required empty-tree base and is reported in the note.
		base, note := noGateBase(repo, "trunk", err)
		return base, note, true
	}
	trunk, err := trunkRef(repo, cfg, "", remotes)
	if err != nil { //nolint:error-masking // A trunk lookup failure selects the required empty-tree base and is reported in the note.
		base, note := noGateBase(repo, "trunk", err)
		return base, note, true
	}
	trunkBranch, isBranch, err := worktreeSyncResolvedTrunkBranch(repo, trunk, remotes)
	if err != nil { //nolint:error-masking // A trunk branch resolution failure selects the required empty-tree base and is reported in the note.
		base, note := noGateBase(repo, trunk, err)
		return base, note, true
	}
	if !isBranch {
		base, note := noGateBase(repo, trunk, fmt.Errorf("trunk %s does not resolve to a branch", trunk))
		return base, note, true
	}
	if branch == trunkBranch {
		return "", "", false
	}
	mergeBase, err := repo.Git("merge-base", head, trunk)
	if err != nil { //nolint:error-masking // A failed merge-base selects the required empty-tree base and the note includes the git error.
		fallback, note := noGateBase(repo, trunk, err)
		return fallback, note, true //nolint:fallback-return // The required fallback is the empty tree, and the note preserves the git error.
	}
	return strings.TrimSpace(mergeBase), "", true
}

// versionTagBase is the commit of the highest version tag reachable from head
// and not on it: with a tag of head as the base nothing would count as changed,
// and an install right after a release would not find the release's gate pass,
// which has the tag before it as the base. Without a tag before head it is
// head: the empty tree would make every file of the project count as changed.
func versionTagBase(repo *gitx.Repo, cfg *config.Config, head string) (string, error) {
	tags, _, found, err := versionTags(repo, cfg.Version.TagPrefix, head)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("no reachable version tag")
	}
	onHead, err := repo.Git("tag", "--points-at", head)
	if err != nil {
		return "", fmt.Errorf("listing the tags of %s: %w", head, err)
	}
	headTags := strings.Fields(onHead)
	var best version.Semver
	bestName := ""
	for _, name := range tags {
		v, err := version.Parse(strings.TrimPrefix(name, cfg.Version.TagPrefix))
		if err != nil { //nolint:silent-error-handling // A malformed tag is skipped while valid reachable tags are still considered.
			continue
		}
		before, bestBefore := !slices.Contains(headTags, name), !slices.Contains(headTags, bestName)
		if bestName == "" || before && !bestBefore || before == bestBefore && best.Less(v) {
			best, bestName = v, name
		}
	}
	if bestName == "" {
		return "", errors.New("no reachable tag has a semantic version")
	}
	base, err := repo.Git("rev-parse", "--verify", bestName+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolving version tag %s: %w", bestName, err)
	}
	return strings.TrimSpace(base), nil
}

func noGateBase(repo *gitx.Repo, trunk string, cause error) (string, string) {
	if trunk == "" {
		trunk = "trunk"
	}
	message := fmt.Sprintf("graft: gate: no base in history (no merge-base with %s, no version tag)", trunk)
	if cause != nil {
		message += ": " + cause.Error()
	}
	return emptyTreeWithNote(repo, message+": every file counts as changed")
}
