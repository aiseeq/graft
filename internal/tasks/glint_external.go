package tasks

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"golang.org/x/mod/modfile"
)

var glintMarkdownLink = regexp.MustCompile(`!?\[[^\]]*\]\(`)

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
	if !workOff {
		if why := glintWorkspace(root); why != "" {
			return why
		}
	}
	return r.glintMarkdown(root)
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

// glintMarkdown checks that the links of the tree's Markdown files stay
// within the host copy.
func (r *Runner) glintMarkdown(root *os.Root) string {
	err := fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && (entry.Name() == ".git" || entry.Name() == "out" || entry.Name() == "pc-out") {
			return fs.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			return nil
		}
		data, err := root.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(data)
		for _, loc := range glintMarkdownLink.FindAllStringIndex(text, -1) {
			target, ok := glintMarkdownDestination(text[loc[1]:])
			if !ok || slices.ContainsFunc(glintForeignLinks, func(prefix string) bool { return strings.HasPrefix(target, prefix) }) {
				continue
			}
			if err := r.glintLinkedFile(root, filepath.Dir(path), target); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err.Error()
	}
	return ""
}

// glintForeignLinks start the link destinations that name no file.
var glintForeignLinks = []string{"#", "//", "http://", "https://", "mailto:", "tel:", "ftp://", "data:"}

// glintLinkedFile checks that the file a Markdown link in the directory base
// names, if there is one, is in the host copy.
func (r *Runner) glintLinkedFile(root *os.Root, base, target string) error {
	target, _, _ = strings.Cut(target, "#")
	target, _, _ = strings.Cut(target, "?")
	if decoded, err := url.PathUnescape(target); err == nil {
		target = decoded
	} else {
		return fmt.Errorf("cannot verify Markdown link %s: %w", target, err)
	}
	if strings.HasPrefix(target, "/") {
		base = "."
		target = strings.TrimPrefix(target, "/")
	}
	dest := filepath.Join(base, filepath.FromSlash(target))
	if !filepath.IsLocal(dest) || glintOmittedPath(dest) {
		return fmt.Errorf("Markdown link %s is outside the host copy", target)
	}
	if _, err := root.Stat(dest); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot verify Markdown link %s: %w", target, err)
	}
	if err := glintResolvedMarkdownTarget(r.Root, dest); err != nil {
		return fmt.Errorf("cannot verify Markdown link %s: %w", target, err)
	}
	return nil
}

// glintMarkdownDestination follows the link syntax glint uses; in particular,
// parentheses within a destination do not end the link until they balance.
func glintMarkdownDestination(s string) (string, bool) {
	if strings.HasPrefix(s, "<") {
		end := strings.IndexByte(s, '>')
		if end < 0 {
			return "", false
		}
		return s[1:end], true
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				i++
			}
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return s[:i], i > 0
			}
			depth--
		case ' ', '\t', '\n':
			return s[:i], i > 0
		}
	}
	return "", false
}

func glintOmittedPath(path string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(path), "/") {
		if part == ".git" || part == "out" || part == "pc-out" {
			return true
		}
	}
	return false
}

// A link can name an omitted directory through another link even when its
// textual destination is inside the tree.
func glintResolvedMarkdownTarget(root, path string) error {
	real, err := filepath.EvalSymlinks(filepath.Join(root, path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolving Markdown target: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolving host copy root: %w", err)
	}
	rel, err := filepath.Rel(realRoot, real)
	if err != nil {
		return fmt.Errorf("relativizing Markdown target: %w", err)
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
