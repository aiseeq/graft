package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/gomods"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// raiseModulesBeforeGate builds a dependency update as a commit in a detached
// worktree, gates it, then fast-forwards the caller's checkout to that commit.
func (a *App) raiseModulesBeforeGate(ctx context.Context, repo *gitx.Repo, cfg *config.Config, alreadyLocked bool) error {
	if err := a.raiseModules(ctx, repo, cfg, alreadyLocked); err != nil {
		if ctx.Err() != nil {
			return err
		}
		fmt.Fprintf(a.Stderr, "graft: modules not raised: %v\n", err)
	}
	return nil
}

func (a *App) raiseModules(ctx context.Context, repo *gitx.Repo, cfg *config.Config, alreadyLocked bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	settings, err := userconfig.ModulesSettings()
	if err != nil {
		return err
	}
	if len(settings.Latest) == 0 && !settings.ForeignGo {
		return nil
	}
	if held, err := modulesHoldEnabled(); err != nil {
		return err
	} else if held {
		return errors.New("held by GRAFT_MODULES_HOLD")
	}
	clean, err := repo.IsClean()
	if err != nil {
		return fmt.Errorf("checking clean tree: %w", err)
	}
	if !clean {
		return errors.New("the tree is not clean")
	}
	branch, err := repo.Branch()
	if err != nil && !errors.Is(err, gitx.ErrDetachedHead) {
		return fmt.Errorf("reading branch: %w", err)
	}
	if err := checkLocalGoReplaces(repo); err != nil {
		return err
	}
	h, err := repo.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("reading HEAD: %w", err)
	}
	h = strings.TrimSpace(h)
	tmp, err := os.MkdirTemp("", "graft-raise-*")
	if err != nil {
		return fmt.Errorf("creating temporary directory: %w", err)
	}
	wtPath := filepath.Join(tmp, "worktree")
	added := false
	defer func() {
		if added {
			if _, e := repo.Git("worktree", "remove", "--force", wtPath); e != nil {
				fmt.Fprintf(a.Stderr, "graft: %s not removed: %v\n", wtPath, e)
			}
		}
		if e := os.RemoveAll(tmp); e != nil {
			fmt.Fprintf(a.Stderr, "graft: %s not removed: %v\n", tmp, e)
		}
	}()
	if _, err := repo.Git("worktree", "add", "--detach", "--quiet", wtPath, h); err != nil {
		return fmt.Errorf("creating temporary worktree: %w", err)
	}
	added = true
	w, err := gitx.Open(wtPath)
	if err != nil {
		return fmt.Errorf("opening temporary worktree: %w", err)
	}
	if err := a.raiseOwnModules(ctx, w, cfg, branch); err != nil {
		return err
	}
	files, err := w.ChangedFiles()
	if err != nil {
		return fmt.Errorf("listing raised files: %w", err)
	}
	if len(files) == 0 {
		return nil
	}
	slices.Sort(files)
	moduleRoots, err := raisedModuleRoots(w)
	if err != nil {
		return err
	}
	var disallowed []string
	for _, name := range files {
		if !allowedRaisedPath(name, moduleRoots) {
			disallowed = append(disallowed, name)
		}
	}
	if len(disallowed) > 0 {
		return fmt.Errorf("raise changed unexpected files: %s", strings.Join(disallowed, ", "))
	}
	args := append([]string{"add", "--"}, files...)
	if _, err := w.Git(args...); err != nil {
		return fmt.Errorf("staging raised files: %w", err)
	}
	body := "build(deps): raise modules\n\n" + strings.Join(files, "\n")
	if _, err := w.GitInput(strings.NewReader(body), markerEnv, "commit", "-F", "-"); err != nil {
		return fmt.Errorf("committing raised modules: %w", err)
	}
	r, err := w.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("reading raise commit: %w", err)
	}
	r = strings.TrimSpace(r)
	internal := a.runner(w, cfg)
	waited, err := internal.WaitGateRush(ctx)
	if err != nil {
		return err
	}
	if waited {
		w, err = gitx.Open(wtPath)
		if err != nil {
			return err
		}
		internal = a.runner(w, cfg)
	}
	if err := internal.Gate(ctx); err != nil {
		return fmt.Errorf("build(deps) %s fails the gate: %w", r, err)
	}
	advance := func() error {
		current, err := repo.Git("rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return fmt.Errorf("reading HEAD: %w", err)
		}
		clean, err := repo.IsClean()
		if err != nil {
			return fmt.Errorf("checking clean tree: %w", err)
		}
		if strings.TrimSpace(current) != h || !clean {
			return errors.New("the tree changed during the raise")
		}
		if _, err := repo.GitEnv(markerEnv, "merge", "--ff-only", "--no-overwrite-ignore", r); err != nil {
			return fmt.Errorf("advancing to raised modules: %w", err)
		}
		return nil
	}
	if alreadyLocked {
		return advance()
	}
	return a.withLock(ctx, repoLock(repo), cfg, "dependency update", advance)
}

func raisedModuleRoots(repo *gitx.Repo) ([]string, error) {
	files, err := repo.Git("ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("listing raised modules: %w", err)
	}
	var roots []string
	for name := range strings.SplitSeq(files, "\x00") {
		if filepath.Base(name) == "go.mod" && !strings.Contains(filepath.ToSlash(name), "/vendor/") && !strings.Contains(filepath.ToSlash(name), "/testdata/") {
			roots = append(roots, filepath.ToSlash(filepath.Dir(name)))
		}
	}
	return roots, nil
}

func allowedRaisedPath(name string, moduleRoots []string) bool {
	name = filepath.ToSlash(name)
	if name == "go.work.sum" {
		return true
	}
	for _, root := range moduleRoots {
		prefix := ""
		if root != "." {
			prefix = strings.TrimSuffix(root, "/") + "/"
		}
		rel := strings.TrimPrefix(name, prefix)
		if rel == name && prefix != "" {
			continue
		}
		if rel == "go.mod" || rel == "go.sum" || rel == "package.json" || rel == "package-lock.json" {
			return true
		}
		if strings.HasPrefix(rel, "vendor/") {
			return true
		}
	}
	return false
}

func checkLocalGoReplaces(repo *gitx.Repo) error {
	return gomods.CheckLocalReplacesOutsideRoot(repo)
}
