package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/ticketref"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// A commit pass says that a gate passed on a commit, in whatever checkout: a
// merge gates the commit it makes in a tree of its own, a module raise as well.
// graft release and an install from a clean clone ask about the commit, so they
// take it. graft gate asks about the checkout, with the files git ignores
// there, and does not.

// commitPassAge is how long a commit pass stays as a link of commitPassCovers.
const commitPassAge = 30 * 24 * time.Hour

// commitPassesDir is where the passes of commit head are: a directory of its
// own, so that a search reads no others.
func commitPassesDir(head string) (string, error) {
	dir, err := passDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "commit", head), nil
}

// readCommitPasses reads the passes of commit head; one that does not read as a
// pass is a miss.
func readCommitPasses(head string) ([]gatePassEntry, error) {
	dir, err := commitPassesDir(head)
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, fmt.Errorf("listing the passes of %s: %w", head, err)
	}
	var passes []gatePassEntry
	for _, file := range files {
		data, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue // dropped since the listing
		}
		if err != nil {
			return nil, fmt.Errorf("reading a pass of %s: %w", head, err)
		}
		if p, ok := decodeGatePass(data); ok && p.isFullGate() && p.Head == head {
			passes = append(passes, p)
		}
	}
	return passes, nil
}

// lookupCommitPass finds a pass of the commit of state that stands for a gate
// with this base: of the same tree, configuration, tools and inputs, and not
// older than a pass of a checkout may be.
func lookupCommitPass(repo *gitx.Repo, state gatePassState, base string, now time.Time) (gatePassEntry, bool, error) {
	if state.commitKey == "" {
		return gatePassEntry{}, false, nil
	}
	passes, err := readCommitPasses(state.head)
	if err != nil {
		return gatePassEntry{}, false, err
	}
	// A step that looks at what changed since the base may look at tickets.
	ticketsPass := !strings.Contains(string(state.config), tasks.GateBaseEnv)
	for _, p := range passes {
		if p.Parts[commitPart] != state.commitKey || p.Tree != state.tree || !p.fresh(now) || state.install && p.LeftFiles {
			continue
		}
		covers, err := commitPassCovers(repo, p, base, ticketsPass)
		if err != nil {
			return gatePassEntry{}, false, err
		}
		if covers {
			return p, true, nil
		}
	}
	return gatePassEntry{}, false, nil
}

// commitPassCovers reports whether the gate of p saw all that changed in its
// commit since want. It did when its base is want or before it. Else a pass of
// the base itself carries on from its own base, and so on back to want: as
// behind a version tag, what passed is not checked again. A commit of tickets
// alone, which goes to the trunk past a merge, carries on from its parent when
// ticketsPass.
func commitPassCovers(repo *gitx.Repo, p gatePassEntry, want string, ticketsPass bool) (bool, error) {
	args := []string{"rev-list", p.Head, "--not", want}
	if empty, err := emptyTree(repo); err != nil {
		return false, err
	} else if want == empty {
		args = args[:2]
	}
	out, err := repo.Git(args...)
	if err != nil {
		return false, fmt.Errorf("listing the commits a gate is to cover: %w", err)
	}
	// The base of a gate is before its commit: one that is not here is behind
	// want.
	unseen := map[string]bool{}
	for commit := range strings.FieldsSeq(out) {
		unseen[commit] = true
	}
	taken := map[string]bool{}
	for queue := []string{p.Base}; len(queue) > 0; queue = queue[1:] {
		base := queue[0]
		if !unseen[base] {
			return true, nil
		}
		if taken[base] {
			continue
		}
		taken[base] = true
		passes, err := readCommitPasses(base)
		if err != nil {
			return false, err
		}
		for _, link := range passes {
			queue = append(queue, link.Base)
		}
		if len(passes) > 0 || !ticketsPass {
			continue
		}
		parent, err := parentOfTicketCommit(repo, base)
		if err != nil {
			return false, err
		}
		if parent != "" {
			queue = append(queue, parent)
		}
	}
	return false, nil
}

// parentOfTicketCommit is the parent of a commit that changes plain Markdown
// files of tickets and nothing else, "" for any other commit.
func parentOfTicketCommit(repo *gitx.Repo, commit string) (string, error) {
	parents, err := repo.Git("rev-parse", commit+"^@")
	if err != nil {
		return "", fmt.Errorf("reading the parents of %s: %w", commit, err)
	}
	parent := strings.TrimSpace(parents)
	if len(strings.Fields(parent)) != 1 {
		return "", nil
	}
	out, err := repo.Git("diff-tree", "-r", "--raw", "--no-abbrev", "--no-renames", "--ignore-submodules=none", "-z", parent, commit)
	if err != nil {
		return "", fmt.Errorf("listing the files of %s: %w", commit, err)
	}
	// :<old mode> <mode> <old id> <id> <status>, then the path.
	records := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(records)%2 != 0 {
		return "", nil // an empty commit
	}
	for i := 0; i < len(records); i += 2 {
		modes := strings.Fields(strings.TrimPrefix(records[i], ":"))
		if len(modes) < 2 || !plainOrAbsent(modes[0]) || !plainOrAbsent(modes[1]) {
			return "", nil
		}
		if file := records[i+1]; !ticketref.InStore(file) || !strings.HasSuffix(file, ".md") {
			return "", nil
		}
	}
	return parent, nil
}

// plainOrAbsent reports whether mode is of a file that is no program, link or
// submodule, or of no file at all.
func plainOrAbsent(mode string) bool { return mode == "100644" || mode == "000000" }

func storeCommitPass(state gatePassState, p gatePassEntry) error {
	dir, err := commitPassesDir(state.head)
	if err != nil {
		return err
	}
	if err := storeGatePass(dir, state.commitKey+"-"+p.Base, p); err != nil {
		return err
	}
	return sweepCommitPasses(filepath.Dir(dir), p.Time)
}

// sweepCommitPasses removes the passes of the commits last gated before
// commitPassAge.
func sweepCommitPasses(dir string, now time.Time) error {
	commits, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("listing the passes of commits: %w", err)
	}
	for _, commit := range commits {
		info, err := commit.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue // another graft sweeps too
		}
		if err != nil {
			return fmt.Errorf("listing the passes of commits: %w", err)
		}
		if now.Sub(info.ModTime()) > commitPassAge {
			if err := os.RemoveAll(filepath.Join(dir, commit.Name())); err != nil {
				return fmt.Errorf("removing old passes of commits: %w", err)
			}
		}
	}
	return nil
}

// dropCommitPasses takes back the passes of the commit of state after a gate
// that failed on the same inputs.
func dropCommitPasses(state gatePassState) error {
	if state.commitKey == "" {
		return nil
	}
	dir, err := commitPassesDir(state.head)
	if err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(dir, state.commitKey+"-*.json"))
	if err != nil {
		return fmt.Errorf("listing the passes of %s: %w", state.head, err)
	}
	for _, file := range files {
		if err := removeGatePass(dir, strings.TrimSuffix(filepath.Base(file), ".json")); err != nil {
			return err
		}
	}
	return nil
}

// recordCommitGate runs the gate of a work tree made for this run and keeps
// what it proves of the commit there.
func (a *App) recordCommitGate(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, run func() error) error {
	state, err := prepareGatePass(ctx, repo, cfg, r, r.GateBase, repo.Root)
	if err != nil {
		if !errors.Is(err, errGatePassIneligible) {
			a.passNotUsed(err)
		}
		return run()
	}
	state.commitOnly = true
	ignored, err := hasIgnoredSources(repo, cfg)
	if err != nil {
		a.passNotUsed(err)
		return a.runDropping(ctx, state, run)
	}
	return a.runAndKeep(ctx, repo, cfg, r, r.GateBase, state, ignored, run)
}
