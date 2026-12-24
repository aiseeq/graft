package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

var errNoReachableVersionTag = errors.New("no reachable version tag")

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
		if errors.Is(err, errNoReachableVersionTag) {
			base, unread, passErr := gatePassBase(repo, head)
			note := fmt.Sprintf("graft: gate: no version tag; using %s, the last commit with a passed gate", base)
			if base == "" {
				base, note = noGateBase(repo, "trunk", errors.Join(err, passErr))
			}
			notes := []string{note}
			for _, record := range unread {
				notes = append(notes, "graft: gate: the record of a passed gate "+record)
			}
			return base, strings.Join(notes, "\n")
		}
		return noGateBase(repo, "trunk", err)
	}
}

// gatePassBase finds the nearest commit before head that passed gates cover:
// one with a pass against the empty tree, or against a commit so covered. The
// records of every repository share a directory, so a record counts only for a
// commit of this history with its tree. head itself is never the base: a pass
// on it must not change the base its record has. No such commit is "". The
// records that were not read come beside the base.
func gatePassBase(repo *gitx.Repo, head string) (string, []string, error) {
	passes, unread, err := fullGatePasses()
	if err != nil || len(passes) == 0 {
		return "", unread, err
	}
	base, err := passedBase(repo, head, passes)
	return base, unread, err
}

// passedBase is the commit gatePassBase looks for, by the passes read.
func passedBase(repo *gitx.Repo, head string, passes map[string][]gatePassEntry) (string, error) {
	// A parent comes after all its children.
	out, err := repo.Git("log", "--date-order", "--format=%H %T %P", head)
	if err != nil {
		return "", err
	}
	history := strings.Split(strings.TrimSpace(out), "\n")
	empty, err := repo.Git("hash-object", "-t", "tree", "--stdin")
	if err != nil {
		return "", err
	}
	empty = strings.TrimSpace(empty)

	tree, parents, covered := map[string]string{}, map[string][]string{}, map[string]bool{}
	for _, line := range slices.Backward(history) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return "", fmt.Errorf("reading the history: %q", line)
		}
		id := fields[0]
		tree[id], parents[id] = fields[1], fields[2:]
		covered[id] = slices.ContainsFunc(passes[id], func(p gatePassEntry) bool {
			return p.Tree == tree[id] && (p.Base == empty || covered[p.Base] && descends(parents, id, p.Base))
		})
	}
	headTree := strings.Fields(history[0])[1]
	for _, line := range history {
		id := strings.Fields(line)[0]
		// head is no base, nor is a commit with its tree: the key of the pass
		// that tree has would change.
		if covered[id] && tree[id] != headTree {
			return id, nil
		}
	}
	return "", nil
}

// fullGatePasses reads the passes of full gates by the commit they are for.
// Their config may differ from the present one: as behind a version tag, what
// passed is not checked again under a later rule. A record that does not read
// as one stops nothing: unread names it and says why.
func fullGatePasses() (passes map[string][]gatePassEntry, unread []string, err error) {
	dir, err := passDir()
	if err != nil {
		return nil, nil, err
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, nil, fmt.Errorf("listing the gate passes: %w", err)
	}
	passes = map[string][]gatePassEntry{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue // removed since the listing
		}
		if err != nil {
			unread = append(unread, fmt.Sprintf("%s is not used: %v", file, err))
			continue
		}
		p, ok := decodeGatePass(data)
		switch {
		case ok && p.Schema == 1 && p.Kind == "full-gate":
			passes[p.Head] = append(passes[p.Head], p)
		case !ok && !ofAnotherSchema(data):
			unread = append(unread, file+" is not used: it is broken")
		}
	}
	return passes, unread, nil
}

// ofAnotherSchema reports whether data is a record as another graft writes it:
// it has fields of its own and is not broken.
func ofAnotherSchema(data []byte) bool {
	var record struct {
		Schema int `json:"schema"`
	}
	return json.Unmarshal(data, &record) == nil && record.Schema > 1
}

// descends reports whether base is an ancestor of id.
func descends(parents map[string][]string, id, base string) bool {
	seen := map[string]bool{}
	for next := []string{id}; len(next) > 0; next = next[1:] {
		if next[0] == base {
			return true
		}
		if !seen[next[0]] {
			seen[next[0]] = true
			next = append(next, parents[next[0]]...)
		}
	}
	return false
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
		return "", errNoReachableVersionTag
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
