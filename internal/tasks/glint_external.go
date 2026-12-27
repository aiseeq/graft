package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/aiseeq/akit/v2/gitroot"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"golang.org/x/mod/modfile"
)

// glintExternalInputs checks inputs glint and the Go tool can discover
// without mentioning them on the command line. Unknown input is local.
func (r *Runner) glintExternalInputs(t *config.Task) string {
	if !slices.ContainsFunc(t.Run, func(step config.Step) bool { return glintCheckNoOutput(step.Argv, nil) }) {
		return ""
	}
	env := glintTaskEnv(t)
	configDir, why := glintUserConfigDir(env)
	if why != "" {
		return why
	}
	if _, why = r.glintUserInputs(t); why != "" {
		return why
	}
	workOff, why := glintWorkOff(env, configDir)
	if why != "" {
		return why
	}
	root, err := os.OpenRoot(r.Root)
	if err != nil {
		return "cannot inspect glint inputs: " + err.Error()
	}
	defer root.Close()
	if why := r.glintGitExcludes(root); why != "" {
		return why
	}
	if why := glintConfigOutside(root, r.Root); why != "" {
		return why
	}
	if !workOff {
		if why := glintWorkspace(root); why != "" {
			return why
		}
	}
	return r.glintMarkdown(root, t)
}

// glintWorkOff reports whether GOWORK, of the environment or of the GOENV
// file, is off: neither Go nor glint loads go.work then, so its modules are
// no input.
func glintWorkOff(env func(string) string, configDir string) (off bool, why string) {
	switch env("GOWORK") {
	case "":
	case "auto":
		return false, ""
	case "off":
		return true, ""
	default:
		return false, "glint uses an explicit GOWORK"
	}
	goenv := env("GOENV")
	if goenv == "" {
		goenv = filepath.Join(configDir, "go", "env")
	}
	if goenv == "off" {
		return false, ""
	}
	data, err := os.ReadFile(goenv)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, "cannot inspect GOENV"
	}
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "GOWORK" {
			continue
		}
		switch strings.TrimSpace(value) {
		case "", "auto":
			off = false // the last line of a name counts
		case "off":
			off = true
		default:
			return false, "GOENV selects an external GOWORK"
		}
	}
	return off, ""
}

// glintConfigNames are the names glint looks for its configuration by.
var glintConfigNames = []string{".glint.yaml", "glint.yaml"}

// glintConfigOutside is why the configuration of glint is not in the host copy:
// the one at the root is a link out of the copy, or there is none and glint
// takes the nearest one above it.
func glintConfigOutside(root *os.Root, path string) string {
	for _, name := range glintConfigNames {
		if _, err := root.Stat(name); err == nil {
			if err := glintResolvedInput(path, name); err != nil {
				return "cannot inspect glint configuration: " + err.Error()
			}
			return ""
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "cannot inspect glint configuration: " + err.Error()
		}
	}
	at, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "cannot inspect glint configuration: " + err.Error()
	}
	for at != filepath.Dir(at) {
		at = filepath.Dir(at)
		for _, name := range glintConfigNames {
			above := filepath.Join(at, name)
			if _, err := os.Stat(above); err == nil {
				return "glint takes its configuration from " + above + ", outside the host copy"
			} else if !errors.Is(err, fs.ErrNotExist) {
				return "cannot inspect glint configuration: " + err.Error()
			}
		}
	}
	return ""
}

// glintGitExcludes checks that the tree's info/exclude is no link.
func (r *Runner) glintGitExcludes(root *os.Root) string {
	info, err := root.Lstat(".git/info/exclude")
	if errors.Is(err, syscall.ENOTDIR) {
		// A linked worktree: .git is a file, and the excludes live in the
		// common Git directory.
		// --git-path with --path-format=absolute resolves the link itself,
		// so the common directory is asked for and joined here.
		var dir string
		if dir, err = gitx.InOther(r.Root, nil, "rev-parse", "--git-common-dir"); err == nil {
			dir = strings.TrimSpace(dir)
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(r.Root, dir)
			}
			info, err = os.Lstat(filepath.Join(dir, "info", "exclude"))
		}
	}
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "Git excludes are a link"
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "cannot inspect Git excludes"
	}
	return ""
}

// glintWorkspace checks that every module go.work uses is in the tree.
func glintWorkspace(root *os.Root) string {
	data, err := root.ReadFile("go.work")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "cannot inspect Go workspace"
	}
	work, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		return "cannot inspect Go workspace: " + err.Error()
	}
	for _, use := range work.Use {
		if !filepath.IsLocal(use.Path) && use.Path != "." {
			return "Go workspace uses a module outside the host copy"
		}
		if why := glintWorkspaceUse(root, use.Path); why != "" {
			return why
		}
	}
	return ""
}

// glintMarkdown checks that the tree's Markdown files, and what their links
// name, are in the host copy.
func (r *Runner) glintMarkdown(root *os.Root, t *config.Task) string {
	documents := false
	err := fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && glintOmittedPath(entry.Name()) {
			return fs.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			return nil
		}
		// A document can itself be a link out of the copy.
		if _, err := root.Stat(path); err != nil {
			return fmt.Errorf("cannot inspect Markdown file: %w", err)
		}
		if err := glintResolvedInput(r.Root, path); err != nil {
			return fmt.Errorf("cannot inspect Markdown file %s: %w", path, err)
		}
		documents = true
		return nil
	})
	if err != nil {
		return err.Error()
	}
	if !documents {
		return ""
	}
	var asked []string
	for _, step := range t.Run {
		if !glintCheckNoOutput(step.Argv, nil) || slices.Contains(asked, step.Argv[0]) {
			continue
		}
		asked = append(asked, step.Argv[0])
		if err := r.glintLinksInCopy(root, step.Argv[0]); err != nil {
			return err.Error()
		}
	}
	return ""
}

// glintLinksInCopy checks the files that the links of the Markdown files
// name.
func (r *Runner) glintLinksInCopy(root *os.Root, glint string) error {
	// glint answers with absolute paths below the root it has resolved.
	dir, err := filepath.EvalSymlinks(r.Root)
	if err != nil {
		return fmt.Errorf("resolving host copy root: %w", err)
	}
	links, err := glintListLinks(dir, glint)
	if err != nil {
		return fmt.Errorf("cannot list Markdown links: %w", err)
	}
	for _, link := range links {
		if document, err := filepath.Rel(dir, link.Document); err != nil {
			return fmt.Errorf("cannot verify Markdown file %s: %w", link.Document, err)
		} else if glintOmittedPath(document) {
			continue // the host copy does not have the document either
		}
		if err := r.glintLinkedFile(root, dir, link.Target); err != nil {
			return err
		}
	}
	return nil
}

type glintLink struct{ Document, Target string }

// glintListLinks is what glint md-links prints for dir: the links of its
// Markdown files as the rule md-broken-link reads them.
func glintListLinks(dir, glint string) ([]glintLink, error) {
	env, err := gitroot.CleanLocalEnv(os.Environ())
	if err != nil {
		return nil, fmt.Errorf("listing git environment variables: %w", err)
	}
	//nolint:context-first // The placement of a step has no caller context; the command ends by itself.
	stdout, stderr, err := execx.Run(context.Background(), dir, glint, env, "md-links", ".")
	if err != nil {
		return nil, fmt.Errorf("glint md-links: %w: %s", err, strings.TrimSpace(stderr))
	}
	var links []glintLink
	if err := json.Unmarshal([]byte(stdout), &links); err != nil {
		return nil, fmt.Errorf("glint md-links: %w", err)
	}
	return links, nil
}

// glintLinkedFile checks that the file a Markdown link names, if there is
// one, is in the host copy of dir.
func (r *Runner) glintLinkedFile(root *os.Root, dir, target string) error {
	dest, err := filepath.Rel(dir, target)
	if err != nil {
		return fmt.Errorf("cannot verify Markdown link %s: %w", target, err)
	}
	if !filepath.IsLocal(dest) || glintOmittedPath(dest) {
		return fmt.Errorf("Markdown link %s is outside the host copy", target)
	}
	if _, err := root.Stat(dest); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot verify Markdown link %s: %w", target, err)
	}
	if err := glintResolvedInput(r.Root, dest); err != nil {
		return fmt.Errorf("cannot verify Markdown link %s: %w", target, err)
	}
	return nil
}

func glintOmittedPath(path string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(path), "/") {
		if part == ".git" || part == "out" || part == "pc-out" {
			return true
		}
	}
	return false
}

// glintResolvedInput checks where path leads: through a link it can end in an
// omitted directory, or outside, even when its own name is inside the tree.
func glintResolvedInput(root, path string) error {
	real, err := filepath.EvalSymlinks(filepath.Join(root, path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolving glint input: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolving host copy root: %w", err)
	}
	rel, err := filepath.Rel(realRoot, real)
	if err != nil {
		return fmt.Errorf("relativizing glint input: %w", err)
	}
	if !filepath.IsLocal(rel) || glintOmittedPath(rel) {
		return fmt.Errorf("target is outside the host copy")
	}
	return nil
}

func glintWorkspaceUse(root *os.Root, use string) string {
	for path := filepath.Clean(use); path != "."; path = filepath.Dir(path) {
		info, err := root.Lstat(path)
		if err != nil {
			return "cannot inspect Go workspace module: " + err.Error()
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "Go workspace uses a linked module"
		}
	}
	return ""
}
