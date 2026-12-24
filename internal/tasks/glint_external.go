package tasks

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
	hasGlint := false
	for _, step := range t.Run {
		if glintCheckNoOutput(step.Argv, nil) {
			hasGlint = true
			break
		}
	}
	if !hasGlint {
		return ""
	}
	env := glintTaskEnv(t)
	configDir, why := glintUserConfigDir(env)
	if why != "" {
		return why
	}
	if _, why := r.glintUserInputs(t); why != "" {
		return why
	}
	work := env("GOWORK")
	// With GOWORK=off neither Go nor glint loads go.work, so its modules
	// are no input.
	workOff := work == "off"
	if work != "" && work != "auto" && work != "off" {
		return "glint uses an explicit GOWORK"
	}
	if work == "" {
		goenv := env("GOENV")
		if goenv == "" {
			goenv = filepath.Join(configDir, "go", "env")
		}
		if goenv != "off" {
			data, err := os.ReadFile(goenv)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "cannot inspect GOENV"
			}
			for line := range strings.Lines(string(data)) {
				key, value, ok := strings.Cut(line, "=")
				if !ok || strings.TrimSpace(key) != "GOWORK" {
					continue
				}
				switch strings.TrimSpace(value) {
				case "", "auto":
				case "off":
					workOff = true
				default:
					return "GOENV selects an external GOWORK"
				}
			}
		}
	}
	root, err := os.OpenRoot(r.Root)
	if err != nil {
		return "cannot inspect glint inputs: " + err.Error() //nolint:fallback-return // An unknown input must keep the check here.
	}
	defer root.Close()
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
	// go.work is not read under GOWORK=off.
	if !workOff {
		if data, err := root.ReadFile("go.work"); err == nil {
			work, err := modfile.ParseWork("go.work", data, nil)
			if err != nil {
				return "cannot inspect Go workspace: " + err.Error() //nolint:fallback-return // An unparseable workspace must keep the check here.
			}
			for _, use := range work.Use {
				if !filepath.IsLocal(use.Path) && use.Path != "." {
					return "Go workspace uses a module outside the host copy"
				}
				path := filepath.Clean(use.Path)
				for path != "." {
					info, err := root.Lstat(path)
					if err != nil {
						return "cannot inspect Go workspace module: " + err.Error() //nolint:fallback-return // An unknown module must keep the check here.
					}
					if info.Mode()&os.ModeSymlink != 0 {
						return "Go workspace uses a linked module"
					}
					path = filepath.Dir(path)
				}
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "cannot inspect Go workspace"
		}
	}
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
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
			if !ok || strings.HasPrefix(target, "#") || strings.HasPrefix(target, "//") || strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "mailto:") || strings.HasPrefix(target, "tel:") || strings.HasPrefix(target, "ftp://") || strings.HasPrefix(target, "data:") {
				continue
			}
			target, _, _ = strings.Cut(target, "#")
			target, _, _ = strings.Cut(target, "?")
			if decoded, err := url.PathUnescape(target); err == nil {
				target = decoded
			} else {
				return fmt.Errorf("cannot verify Markdown link %s: %w", target, err)
			}
			base := filepath.Dir(path)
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
		}
		return nil
	})
	if err != nil {
		return err.Error()
	}
	return ""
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
