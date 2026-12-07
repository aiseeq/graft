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
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"golang.org/x/mod/modfile"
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
	var disallowed []string
	for _, name := range files {
		if !allowedRaisedPath(name) {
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
	if _, err := w.GitInput(strings.NewReader(body), markerEnv, "commit", "-m", "build(deps): raise modules"); err != nil {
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

func allowedRaisedPath(name string) bool {
	return name == "go.mod" || name == "go.sum" || name == "go.work.sum" || name == "package.json" || name == "package-lock.json" || strings.HasPrefix(filepath.ToSlash(name), "vendor/")
}

func checkLocalGoReplaces(repo *gitx.Repo) error {
	files, err := repo.Git("ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return fmt.Errorf("listing Go modules: %w", err)
	}
	root, err := filepath.Abs(repo.Root)
	if err != nil {
		return err
	}
	for name := range strings.SplitSeq(files, "\x00") {
		if filepath.Base(name) != "go.mod" {
			continue
		}
		path := filepath.Join(repo.Root, filepath.FromSlash(name))
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", name, err)
		}
		f, err := modfile.Parse(name, data, nil)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", name, err)
		}
		for _, repl := range f.Replace {
			local := repl.New.Version == "" && (filepath.IsAbs(repl.New.Path) || strings.HasPrefix(repl.New.Path, "."))
			if !local {
				continue
			}
			resolved, err := filepath.Abs(filepath.Join(filepath.Dir(path), filepath.FromSlash(repl.New.Path)))
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("%s: local replace %s => %s is outside the repository", name, repl.Old.Path, repl.New.Path)
			}
		}
	}
	return nil
}
