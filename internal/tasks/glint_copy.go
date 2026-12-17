package tasks

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/modfile"
)

// Check the whole source tree once per offer. Arguments alone cannot tell
// which packages, linked files and configuration a check will load. No
// result is reused across offers: untracked files and parents can change.
func glintCopyTree(dir string, gitMetadata bool) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve glint tree: %w", err)
	}
	root, err := os.OpenRoot(real)
	if err != nil {
		return fmt.Errorf("open glint tree: %w", err)
	}
	defer root.Close()
	if !gitMetadata {
		if err := glintWithoutGit(root); err != nil {
			return err
		}
	}
	var manifests []string
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Worker omits these root entries. A broad check can read
		// output directories even when no argument mentions them.
		switch path {
		case ".git":
			if entry.Type()&fs.ModeSymlink != 0 {
				return errors.New("the Git directory is a link")
			}
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		case "out", "pc-out":
			return fmt.Errorf("%s is excluded from the host copy", path)
		}
		if entry.Name() == ".git" {
			return fmt.Errorf("cannot verify nested Git metadata at %s", path)
		}
		if !gitMetadata {
			// glint uses the repository root for ignore rules, and
			// checks the index before skipping build directories.
			switch entry.Name() {
			case ".gitignore", "bin", "build", "dist", "out":
				return fmt.Errorf("glint needs Git metadata for %s", path)
			}
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			if err := glintCopyLink(root, path); err != nil {
				return err
			}
		} else if !entry.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		switch entry.Name() {
		case "tsconfig.json", "package.json":
			// TypeScript programs can reach other trees via includes,
			// project references and scripts.
			return fmt.Errorf("cannot verify TypeScript inputs of %s", path)
		case "go.mod", "go.work", ".glint.yaml", "glint.yaml":
			manifests = append(manifests, path)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("inspect glint tree: %w", err)
	}
	if err := glintParentInputs(real, manifests); err != nil {
		return err
	}
	// Validate links before opening even the first manifest.
	for _, path := range manifests {
		if err := glintManifest(root, path); err != nil {
			return fmt.Errorf("glint input %s: %w", path, err)
		}
	}
	return nil
}

// Check components before cleaning: a preceding link can turn a reference
// to a nested .git into a reference to the omitted root .git.
func glintExcluded(path string) bool {
	for part := range strings.SplitSeq(path, "/") {
		switch part {
		case ".git", "out", "pc-out":
			return true
		}
	}
	return false
}

func glintCopyLink(root *os.Root, path string) error {
	target, err := root.Readlink(path)
	if err != nil {
		return fmt.Errorf("read link %s: %w", path, err)
	}
	if filepath.IsAbs(target) || glintExcluded(target) || !filepath.IsLocal(filepath.Join(filepath.Dir(path), target)) {
		return fmt.Errorf("%s links outside the host copy", path)
	}
	// Root.Stat resolves the chain, including .. after another link.
	// A dangling relative link inside the copy is dangling on both sides.
	if _, err := root.Stat(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("resolve link %s in the host copy: %w", path, err)
	}
	return nil
}

func glintParentInputs(root string, manifests []string) error {
	var names []string
	if !slices.Contains(manifests, ".glint.yaml") && !slices.Contains(manifests, "glint.yaml") {
		names = append(names, ".glint.yaml", "glint.yaml")
	}
	for _, name := range []string{"go.work", "go.mod"} {
		if !slices.Contains(manifests, name) {
			names = append(names, name)
		}
	}
	for dir := filepath.Dir(root); ; dir = filepath.Dir(dir) {
		for _, name := range names {
			if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("cannot rule out %s above the work tree", name)
			}
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// Config paths are relative to the file that names them, as are local
// module replacements and workspace entries.
func glintReference(from, path string) (string, error) {
	rel := filepath.Join(filepath.Dir(from), path)
	if filepath.IsAbs(path) || !filepath.IsLocal(rel) || glintExcluded(path) {
		return "", fmt.Errorf("%s names %s outside the host copy", from, path)
	}
	return rel, nil
}

func glintReadManifest(root *os.Root, path string) ([]byte, error) {
	info, err := root.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, fmt.Errorf("cannot verify %s as a small regular file", path)
	}
	data, err := root.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

func glintManifest(root *os.Root, path string) error {
	name := filepath.Base(path)
	if name != "go.mod" && name != "go.work" {
		return glintConfigChain(root, path)
	}
	data, err := glintReadManifest(root, path)
	if err != nil {
		return err
	}
	var dirs []string
	var replacements []*modfile.Replace
	if name == "go.work" {
		work, err := modfile.ParseWork(path, data, nil)
		if err != nil {
			return fmt.Errorf("parse workspace: %w", err)
		}
		for _, use := range work.Use {
			dirs = append(dirs, use.Path)
		}
		replacements = work.Replace
	} else {
		mod, err := modfile.Parse(path, data, nil)
		if err != nil {
			return fmt.Errorf("parse module: %w", err)
		}
		replacements = mod.Replace
	}
	for _, replace := range replacements {
		if replace.New.Version == "" {
			dirs = append(dirs, replace.New.Path)
		}
	}
	for _, dir := range dirs {
		rel, err := glintReference(path, dir)
		if err != nil {
			return err
		}
		if _, err := root.Stat(filepath.Join(rel, "go.mod")); err != nil {
			return fmt.Errorf("check local module %s: %w", dir, err)
		}
	}
	return nil
}

func glintConfigChain(root *os.Root, path string) error {
	// glint supports at most 16 files including the starting config.
	for range 16 {
		data, err := glintReadManifest(root, path)
		if err != nil {
			return err
		}
		var cfg glintCopyConfig
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		if !cfg.localInputs() {
			return fmt.Errorf("cannot verify extra glint inputs in %s", path)
		}
		if cfg.Extends == "" {
			return nil
		}
		path, err = glintReference(path, cfg.Extends)
		if err != nil {
			return err
		}
	}
	return errors.New("glint config chain is cyclic or too long")
}

// A non-default skip list can expose the omitted .git directory. Rule
// settings can name arbitrary files, including peer roots and policy files.
type glintCopyConfig struct {
	Extends  string
	Settings struct {
		SkipDirs []string `yaml:"skip_dirs"`
	}
	Categories map[string]struct {
		Settings map[string]yaml.Node
		Rules    map[string]struct {
			Settings map[string]yaml.Node
		}
	}
}

func (cfg glintCopyConfig) localInputs() bool {
	if skip := cfg.Settings.SkipDirs; len(skip) > 0 && !slices.Contains(skip, ".git") {
		return false
	}
	for _, category := range cfg.Categories {
		if len(category.Settings) > 0 {
			return false
		}
		for _, rule := range category.Rules {
			if len(rule.Settings) > 0 {
				return false
			}
		}
	}
	return true
}

// A plain transfer omits Git metadata. glint reads info/exclude directly,
// including through a linked worktree's gitdir and commondir.
func glintWithoutGit(root *os.Root) error {
	info, err := root.Lstat(".git")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check Git metadata: %w", err)
	}
	if !info.IsDir() {
		return errors.New("glint needs Git metadata from outside the work tree")
	}
	if _, err := root.Lstat(".git/commondir"); !errors.Is(err, fs.ErrNotExist) {
		return errors.New("cannot verify shared Git excludes")
	}
	data, err := glintReadManifest(root, ".git/info/exclude")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(data)) {
		if !strings.HasPrefix(line, "#") && strings.TrimSpace(line) != "" {
			return errors.New("glint reads Git excludes missing from the host copy")
		}
	}
	return nil
}
