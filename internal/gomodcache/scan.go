package gomodcache

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiseeq/graft/v2/internal/gitx"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/sys/unix"
)

// needs is what the module files under the roots name.
type needs struct {
	// versions holds module@version pairs.
	versions map[string]bool
	// modules holds module paths a go.mod or go.work that did not parse
	// mentions: every cached version of such a module is kept.
	modules map[string]bool
	// toolchains holds the names of the go and toolchain directives, such
	// as go1.26.0; a language version such as go1.26 also keeps go1.26.N.
	toolchains map[string]bool
}

func (n needs) keeps(modPath, version string) bool {
	if n.versions[modPath+"@"+version] || n.modules[modPath] {
		return true
	}
	return modPath == "golang.org/toolchain" && n.keepsToolchain(version)
}

// keepsToolchain reports whether a golang.org/toolchain version, such as
// v0.0.1-go1.26.0.linux-amd64, is the toolchain a go or toolchain directive
// selects.
func (n needs) keepsToolchain(version string) bool {
	rest, ok := strings.CutPrefix(version, "v0.0.1-")
	if !ok {
		return false
	}
	i := strings.LastIndex(rest, ".")
	if i < 0 {
		return false
	}
	name := rest[:i]
	if n.toolchains[name] {
		return true
	}
	for want := range n.toolchains {
		if strings.Count(want, ".") == 1 && strings.HasPrefix(name, want+".") {
			return true
		}
	}
	return false
}

// scanner collects the needs of the module files under the roots, of the
// live worktrees of the repositories holding them and of the directories
// symbolic links under them lead to.
type scanner struct {
	cache    string
	explicit map[string]bool
	needs    needs
	seenRepo map[string]bool
	repoTop  map[string]string
	walked   []string
	pending  []string
	dirs     []string
	skipped  []string
	// bases are the roots and the worktrees found under them: a link is
	// followed only to a directory below one of them.
	bases []string
	// outside are the links, each with its target, to directories below no
	// base yet; a worktree found later may still take one in.
	outside []outsideLink
}

type outsideLink struct{ path, target string }

func newScanner(cache string) *scanner {
	return &scanner{
		cache:    cache,
		needs:    needs{versions: map[string]bool{}, modules: map[string]bool{}, toolchains: map[string]bool{}},
		explicit: map[string]bool{},
		seenRepo: map[string]bool{},
		repoTop:  map[string]string{},
	}
}

// scan walks the roots, already resolved to real directories, and reads
// the module files found.
func (s *scanner) scan(roots []string) error {
	for _, root := range roots {
		s.explicit[root] = true
	}
	s.bases = append(s.bases, roots...)
	s.pending = append(s.pending, roots...)
	for len(s.pending) > 0 {
		for len(s.pending) > 0 {
			dir := s.pending[0]
			s.pending = s.pending[1:]
			if s.covered(dir) {
				continue
			}
			s.walked = append(s.walked, dir)
			if err := s.walk(dir); err != nil {
				return err
			}
		}
		// A worktree found after a link was met may hold its target.
		rest := s.outside[:0]
		for _, link := range s.outside {
			if s.inBases(link.target) {
				s.pending = append(s.pending, link.target)
			} else {
				rest = append(rest, link)
			}
		}
		s.outside = rest
	}
	for _, link := range s.outside {
		s.skipped = append(s.skipped, fmt.Sprintf("link %s to %s outside the roots, not walked", link.path, link.target))
	}
	return s.readModuleFiles()
}

// covered reports whether a walk already made reads dir: dir lies in a
// walked tree below no directory the walk skips, or in the module cache.
func (s *scanner) covered(dir string) bool {
	if _, ok := relWithin(s.cache, dir); ok {
		return true
	}
	for _, walked := range s.walked {
		rel, ok := relWithin(walked, dir)
		if !ok {
			continue
		}
		skipped := false
		for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
			if skippedDirName(part) {
				skipped = true
				break
			}
		}
		if !skipped {
			return true
		}
	}
	return false
}

// relWithin returns path relative to parent when path is parent or below it;
// both are clean absolute paths.
func relWithin(parent, path string) (string, bool) {
	if path == parent {
		return ".", true
	}
	prefix := parent
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.CutPrefix(path, prefix)
}

func skippedDirName(name string) bool {
	return name == ".git" || name == "vendor" || name == "node_modules"
}

func isModuleFile(name string) bool {
	return name == "go.mod" || name == "go.sum" || name == "go.work" || name == "go.work.sum"
}

// walk reads one tree. A directory this user may not read is skipped with a
// line in the report when it may not be searched either: go, run by the
// owner of the module cache, cannot open a module file below it. One that
// may be searched but not listed stops the command: go can open a file
// below it by name, and the walk cannot learn those names. A --root that
// cannot be read stops the command too.
func (s *scanner) walk(root string) error {
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			below := path != root || !s.explicit[root]
			if below && errors.Is(err, fs.ErrNotExist) {
				return nil // a directory a concurrent job deleted names nothing
			}
			if below && errors.Is(err, fs.ErrPermission) {
				if unix.Access(path, unix.X_OK) == nil {
					return fmt.Errorf("directory %s can be searched but not listed: module files below it cannot be found", path)
				}
				s.skipped = append(s.skipped, "unreadable directory "+path)
				return filepath.SkipDir
			}
			return err
		}
		if d.IsDir() {
			if path != root && (skippedDirName(d.Name()) || path == s.cache) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if err := s.followLink(path); err != nil {
				return err
			}
		}
		if isModuleFile(d.Name()) {
			s.dirs = append(s.dirs, filepath.Dir(path))
			if d.Name() == "go.mod" {
				return s.addWorktrees(filepath.Dir(path))
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("scan root %s: %w", root, err)
	}
	return nil
}

// followLink queues the directory a symbolic link under a root leads to when
// that directory lies below a root or a worktree, and sets the link aside
// otherwise. Links leaving the roots lead to system trees (container layers
// under ~/.local/share link var/run to /run) whose module files no project
// builds from, and a target below a root is walked as part of it anyway; the
// covered check keeps a link cycle from being walked twice.
func (s *scanner) followLink(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // a dangling link names nothing
	}
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, unix.ELOOP) {
		s.skipped = append(s.skipped, "unresolvable link "+path)
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat link target %s: %w", path, err)
	}
	if !info.IsDir() {
		return nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve link %s: %w", path, err)
	}
	if !s.inBases(target) {
		s.outside = append(s.outside, outsideLink{path, target})
		return nil
	}
	s.pending = append(s.pending, target)
	return nil
}

// inBases reports whether dir lies in a root or a worktree found under one.
func (s *scanner) inBases(dir string) bool {
	for _, base := range s.bases {
		if _, ok := relWithin(base, dir); ok {
			return true
		}
	}
	return false
}

// addWorktrees queues the live worktrees of the repository holding dir. The
// repository is the nearest directory with a .git entry; git runs without
// the variables a hook sets, and its failure stops the command.
func (s *scanner) addWorktrees(dir string) error {
	top := s.findRepoTop(dir)
	if top == "" || s.seenRepo[top] {
		return nil
	}
	s.seenRepo[top] = true
	out, err := gitx.InOther(top, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return fmt.Errorf("list worktrees of %s: %w", top, err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		worktree, ok := strings.CutPrefix(line, "worktree ")
		if !ok {
			continue
		}
		s.seenRepo[worktree] = true
		if !dirExists(worktree) {
			continue // a prunable worktree
		}
		if real, err := filepath.EvalSymlinks(worktree); err == nil {
			worktree = real
		}
		s.bases = append(s.bases, worktree)
		s.pending = append(s.pending, worktree)
	}
	return nil
}

func (s *scanner) findRepoTop(dir string) string {
	var visited []string
	top := ""
	for current := dir; ; {
		if known, ok := s.repoTop[current]; ok {
			top = known
			break
		}
		visited = append(visited, current)
		if _, err := os.Lstat(filepath.Join(current, ".git")); err == nil {
			top = current
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	for _, v := range visited {
		s.repoTop[v] = top
	}
	return top
}

// readModuleFiles reads the module files of every directory found. A file
// this user may not read is skipped with a line in the report: go run by the
// same user cannot read it either. A go.mod or go.work that does not parse
// keeps every module it mentions.
func (s *scanner) readModuleFiles() error {
	seen := map[string]bool{}
	for i := 0; i < len(s.dirs); i++ {
		dir := s.dirs[i]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		for _, name := range []string{"go.mod", "go.work"} {
			if err := s.readModFile(dir, name); err != nil {
				return err
			}
		}
		for _, name := range []string{"go.sum", "go.work.sum"} {
			if err := s.readSumFile(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *scanner) readModFile(dir, name string) error {
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
		return nil
	}
	if errors.Is(err, fs.ErrPermission) {
		s.skipped = append(s.skipped, "unreadable "+path)
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if name == "go.mod" {
		f, err := modfile.Parse(path, data, nil)
		if err != nil {
			s.keepMentioned(dir, data, false)
			s.skipped = append(s.skipped, fmt.Sprintf("unparsed %s, every module it mentions kept: %v", path, err))
			return nil
		}
		for _, req := range f.Require {
			s.needs.versions[req.Mod.Path+"@"+req.Mod.Version] = true
		}
		for _, replace := range f.Replace {
			if replace.New.Version != "" {
				s.needs.versions[replace.New.Path+"@"+replace.New.Version] = true
			}
		}
		s.addToolchains(f.Go, f.Toolchain)
		return nil
	}
	f, err := modfile.ParseWork(path, data, nil)
	if err != nil {
		s.keepMentioned(dir, data, true)
		s.skipped = append(s.skipped, fmt.Sprintf("unparsed %s, every module and directory it mentions kept: %v", path, err))
		return nil
	}
	for _, use := range f.Use {
		moduleDir := use.Path
		if !filepath.IsAbs(moduleDir) {
			moduleDir = filepath.Join(dir, moduleDir)
		}
		s.dirs = append(s.dirs, filepath.Clean(moduleDir))
	}
	for _, replace := range f.Replace {
		if replace.New.Version != "" {
			s.needs.versions[replace.New.Path+"@"+replace.New.Version] = true
		}
	}
	s.addToolchains(f.Go, f.Toolchain)
	return nil
}

func (s *scanner) addToolchains(goLine *modfile.Go, toolchain *modfile.Toolchain) {
	if goLine != nil && goLine.Version != "" {
		s.needs.toolchains["go"+goLine.Version] = true
	}
	if toolchain != nil && toolchain.Name != "" {
		s.needs.toolchains[toolchain.Name] = true
	}
}

// keepMentioned keeps, from a module file that did not parse, every word
// that is a module path (all its versions), every go version and toolchain
// name, and for a go.work every directory a word names.
func (s *scanner) keepMentioned(dir string, data []byte, work bool) {
	words := strings.FieldsFunc(string(data), func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '(' || r == ')' || r == '"' || r == '`' || r == '='
	})
	for _, word := range words {
		word = strings.TrimSuffix(strings.TrimPrefix(word, ">"), ",")
		if word == "" || strings.HasPrefix(word, "//") {
			continue
		}
		if module.CheckPath(word) == nil {
			s.needs.modules[word] = true
		}
		if strings.HasPrefix(word, "go1") {
			s.needs.toolchains[word] = true
		} else if word[0] >= '0' && word[0] <= '9' {
			s.needs.toolchains["go"+word] = true
		}
		if work {
			candidate := word
			if !filepath.IsAbs(candidate) {
				candidate = filepath.Join(dir, candidate)
			}
			if candidate = filepath.Clean(candidate); candidate != dir && dirExists(candidate) {
				s.dirs = append(s.dirs, candidate)
			}
		}
	}
}

func (s *scanner) readSumFile(path string) error {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
		return nil
	}
	if errors.Is(err, fs.ErrPermission) {
		s.skipped = append(s.skipped, "unreadable "+path)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		version := strings.TrimSuffix(fields[1], "/go.mod")
		s.needs.versions[fields[0]+"@"+version] = true
	}
	if err := errors.Join(scanner.Err(), file.Close()); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}
