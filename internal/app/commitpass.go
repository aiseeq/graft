package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	for _, p := range passes {
		if p.Parts[commitPart] != state.commitKey || p.Tree != state.tree || !p.fresh(now) || state.install && p.LeftFiles {
			continue
		}
		covers, err := commitPassCovers(repo, p.Base, base)
		if err != nil {
			return gatePassEntry{}, false, err
		}
		if covers {
			return p, true, nil
		}
	}
	return gatePassEntry{}, false, nil
}

// commitPassCovers reports whether a gate that looked at what changed since
// from saw all that changed since want. It did when from is want or before it.
// Else a pass of from itself carries on from its own base, and so on back to
// want: as behind a version tag, what passed is not checked again.
func commitPassCovers(repo *gitx.Repo, from, want string) (bool, error) {
	empty, err := emptyTree(repo)
	if err != nil {
		return false, err
	}
	seen := map[string]bool{}
	for queue := []string{from}; len(queue) > 0; queue = queue[1:] {
		base := queue[0]
		if base == want || base == empty {
			return true, nil
		}
		if seen[base] {
			continue
		}
		seen[base] = true
		if want != empty {
			_, err := repo.Git("merge-base", "--is-ancestor", base, want)
			if err == nil {
				return true, nil
			}
			if gitx.ExitCode(err) != 1 {
				return false, fmt.Errorf("comparing the bases of gates: %w", err)
			}
		}
		passes, err := readCommitPasses(base)
		if err != nil {
			return false, err
		}
		for _, p := range passes {
			queue = append(queue, p.Base)
		}
	}
	return false, nil
}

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
			a.passNotKept(err)
		}
		return run()
	}
	state.commitOnly = true
	ignored, err := hasIgnoredSources(repo, cfg)
	if err != nil {
		a.passNotKept(err)
		return run()
	}
	return a.runAndKeep(ctx, repo, cfg, r, r.GateBase, state, ignored, run)
}
