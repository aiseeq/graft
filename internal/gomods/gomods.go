// Package gomods raises configured module requirements to their latest
// published versions.
package gomods

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/envname"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

// latestTimeout bounds the lookup of the latest versions: a proxy that does
// not answer must not hold a commit.
const latestTimeout = time.Minute

// Raise raises the requirements own picks, in every go.mod of the work tree
// but under testdata and vendor, to their latest versions, then tidies the
// module. A latest version go cannot learn (offline) is a warning, the
// go.mod stays as it is; a failing go get or tidy is an error.
func Raise(ctx context.Context, repo *gitx.Repo, own func(path string) bool, log io.Writer, warning func(string, ...any)) error {
	return raise(ctx, repo, own, log, warning)
}

// RaiseForeign raises requirements other than the module itself and replaced
// modules. It runs separately so failures can roll back only this step.
func RaiseForeign(ctx context.Context, repo *gitx.Repo, own func(string) bool, log io.Writer, warning func(string, ...any)) error {
	return raiseForeign(ctx, repo, own, log, warning)
}

func raise(ctx context.Context, repo *gitx.Repo, own func(string) bool, log io.Writer, warning func(string, ...any)) error {
	goPath, err := findGo()
	if err != nil || goPath == "" {
		return err
	}
	files, err := repo.Git("ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return fmt.Errorf("listing tracked files: %w", err)
	}
	drop, err := gitx.LocalEnvVars()
	if err != nil {
		return fmt.Errorf("listing git environment variables: %w", err)
	}
	env := envWith(gitx.Without(os.Environ(), drop), "GOWORK", "off")
	for name := range strings.SplitSeq(files, "\x00") {
		if filepath.Base(name) != "go.mod" || excluded(name) {
			continue
		}
		path := filepath.Join(repo.Root, filepath.FromSlash(name))
		if own == nil {
			return fmt.Errorf("own module predicate is required")
		}
		if err := raiseFile(ctx, path, name, goPath, env, own, log, warning); err != nil {
			return err
		}
	}
	return nil
}

// raiseForeign visits the same module files as raise but selects only
// requirements outside the configured own-module prefixes.
func raiseForeign(ctx context.Context, repo *gitx.Repo, own func(string) bool, log io.Writer, warning func(string, ...any)) error {
	goPath, err := findGo()
	if err != nil || goPath == "" {
		return err
	}
	files, err := repo.Git("ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return fmt.Errorf("listing tracked files: %w", err)
	}
	drop, err := gitx.LocalEnvVars()
	if err != nil {
		return fmt.Errorf("listing git environment variables: %w", err)
	}
	env := envWith(gitx.Without(os.Environ(), drop), "GOWORK", "off")
	for name := range strings.SplitSeq(files, "\x00") {
		if filepath.Base(name) != "go.mod" || excluded(name) {
			continue
		}
		path := filepath.Join(repo.Root, filepath.FromSlash(name))
		if err := raiseForeignFile(ctx, path, name, goPath, env, own, log, warning); err != nil {
			return err
		}
	}
	return nil
}

func findGo() (string, error) {
	goPath, err := exec.LookPath("go")
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("looking up go: %w", err)
	}
	return goPath, nil
}

func excluded(name string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(name), "/") {
		if part == "testdata" || part == "vendor" {
			return true
		}
	}
	return false
}

// CheckLocalReplacesOutsideRoot rejects local replacements that a detached
// worktree or clone would resolve somewhere else. It visits the same go.mod
// files as Raise and compares canonical paths, including symlink targets.
func CheckLocalReplacesOutsideRoot(repo *gitx.Repo) error {
	tree, err := repo.Git("ls-tree", "-r", "-z", "HEAD")
	if err != nil {
		return fmt.Errorf("listing Go modules: %w", err)
	}
	root, err := filepath.Abs(repo.Root)
	if err != nil {
		return fmt.Errorf("resolving repository path: %w", err)
	}
	entries := make(map[string]headTreeEntry)
	for record := range strings.SplitSeq(tree, "\x00") {
		if record == "" {
			continue
		}
		meta, name, ok := strings.Cut(record, "\t")
		if !ok {
			return fmt.Errorf("parsing HEAD tree entry %q", record)
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return fmt.Errorf("parsing HEAD tree entry %q", record)
		}
		entries[name] = headTreeEntry{mode: fields[0], oid: fields[2]}
	}
	for name, entry := range entries {
		if filepath.Base(name) != "go.mod" || excluded(name) {
			continue
		}
		data, err := repo.Git("cat-file", "blob", entry.oid)
		if err != nil {
			return fmt.Errorf("reading HEAD:%s: %w", name, err)
		}
		f, err := modfile.Parse(name, []byte(data), nil)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", name, err)
		}
		for _, repl := range f.Replace {
			if repl.New.Version != "" || (!filepath.IsAbs(repl.New.Path) && !strings.HasPrefix(repl.New.Path, ".")) {
				continue
			}
			target := filepath.FromSlash(repl.New.Path)
			if !filepath.IsAbs(target) {
				target = filepath.Join(root, filepath.Dir(filepath.FromSlash(name)), target)
			}
			_, inside, err := resolveHEADPath(repo, root, target, entries)
			if err != nil {
				return fmt.Errorf("%s: resolving local replace %s => %s: %w", name, repl.Old.Path, repl.New.Path, err)
			}
			if !inside {
				return fmt.Errorf("%s: local replace %s => %s is outside the repository", name, repl.Old.Path, repl.New.Path)
			}
		}
	}
	return nil
}

type headTreeEntry struct{ mode, oid string }

// resolveHEADPath follows path components and symbolic links from HEAD's
// object tree. It deliberately never consults the worktree, which may contain
// edits or omit paths that still exist at HEAD.
func resolveHEADPath(repo *gitx.Repo, root, target string, entries map[string]headTreeEntry) (string, bool, error) {
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", false, fmt.Errorf("making replacement path absolute: %w", err)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return "", false, fmt.Errorf("checking replacement path against repository root: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false, nil
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	resolved := make([]string, 0, len(parts))
	for links := 0; ; {
		if len(parts) == 0 {
			return filepath.Join(append([]string{root}, resolved...)...), true, nil
		}
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(resolved) == 0 {
				return "", false, nil
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		resolved = append(resolved, part)
		name := strings.Join(resolved, "/")
		entry, ok := entries[name]
		if !ok || entry.mode != "120000" {
			continue
		}
		links++
		if links > 40 {
			return "", false, fmt.Errorf("too many symbolic links")
		}
		link, err := repo.Git("cat-file", "blob", entry.oid)
		if err != nil {
			return "", false, fmt.Errorf("reading HEAD symbolic link %s: %w", name, err)
		}
		if filepath.IsAbs(link) {
			linkAbs, err := filepath.Abs(link)
			if err != nil {
				return "", false, fmt.Errorf("making HEAD symbolic link target absolute: %w", err)
			}
			linkRel, err := filepath.Rel(root, linkAbs)
			if err != nil {
				return "", false, fmt.Errorf("checking HEAD symbolic link target against repository root: %w", err)
			}
			if linkRel == ".." || strings.HasPrefix(linkRel, ".."+string(filepath.Separator)) {
				return "", false, nil
			}
			resolved = nil
			parts = append(strings.Split(filepath.ToSlash(linkRel), "/"), parts...)
		} else {
			resolved = resolved[:len(resolved)-1]
			parts = append(strings.Split(path.Clean(path.Join(strings.Join(resolved, "/"), link)), "/"), parts...)
			resolved = nil
		}
	}
}

type candidate struct{ path, version string }

// selectCandidates is the requirements of a go.mod own picks, but the
// module itself and a module the go.mod replaces.
func selectCandidates(data []byte, own func(path string) bool) ([]candidate, error) {
	f, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		return nil, fmt.Errorf("parsing go.mod: %w", err)
	}
	replaced := make(map[string]bool, len(f.Replace))
	for _, r := range f.Replace {
		replaced[r.Old.Path] = true
	}
	var out []candidate
	for _, r := range f.Require {
		if r.Mod.Path == f.Module.Mod.Path || replaced[r.Mod.Path] || !own(r.Mod.Path) {
			continue
		}
		out = append(out, candidate{r.Mod.Path, r.Mod.Version})
	}
	return out, nil
}

func raiseFile(ctx context.Context, path, display, goPath string, env []string, own func(string) bool, log io.Writer, warning func(string, ...any)) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading %s: %w", display, err)
	}
	candidates, err := selectCandidates(data, own)
	if err != nil {
		return fmt.Errorf("%s: %w", display, err)
	}
	if len(candidates) == 0 {
		return nil
	}
	latest, err := latestVersions(ctx, filepath.Dir(path), goPath, env, candidates)
	if err != nil {
		return fmt.Errorf("%s: %w", display, err)
	}
	for _, c := range candidates {
		if m := latest[c.path]; m.Version == "" {
			if m.Err == "" {
				m.Err = "go list -m gave no version"
			}
			reason, _, _ := strings.Cut(strings.TrimSpace(m.Err), "\n")
			warning("%s: %s: the latest version is unknown: %s", display, c.path, reason)
		}
	}
	var upgraded []candidate
	args := []string{"get"}
	for _, c := range candidates {
		v := latest[c.path].Version
		if v != "" && semver.Compare(v, c.version) > 0 {
			upgraded = append(upgraded, candidate{c.path, c.version})
			args = append(args, c.path+"@"+v)
		}
	}
	if len(upgraded) == 0 {
		return nil
	}
	out, stderr, err := execx.Run(ctx, filepath.Dir(path), goPath, env, args...)
	if err != nil {
		return goFailure(display, "go get", stderr, out, err)
	}
	fmt.Fprintf(log, "graft: %s: raised modules: %s\n", display, formatRaisedModules(upgraded, latest))
	out, stderr, err = execx.Run(ctx, filepath.Dir(path), goPath, env, "mod", "tidy")
	if err != nil {
		return goFailure(display, "go mod tidy", stderr, out, err)
	}
	_, statErr := os.Stat(filepath.Join(filepath.Dir(path), "vendor", "modules.txt"))
	if statErr == nil {
		out, stderr, err = execx.Run(ctx, filepath.Dir(path), goPath, env, "mod", "vendor")
		if err != nil {
			return goFailure(display, "go mod vendor", stderr, out, err)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("checking %s vendor/modules.txt: %w", display, statErr)
	}
	return nil
}

func raiseForeignFile(ctx context.Context, path, display, goPath string, env []string, own func(string) bool, log io.Writer, warning func(string, ...any)) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading %s: %w", display, err)
	}
	candidates, err := selectCandidates(data, func(path string) bool { return !own(path) })
	if err != nil {
		return fmt.Errorf("%s: %w", display, err)
	}
	if len(candidates) == 0 {
		return nil
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "vendor", "modules.txt")); err == nil {
		warning("%s: foreign Go module raises skipped because vendor/modules.txt is present", display)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking %s vendor/modules.txt: %w", display, err)
	}
	snapshot, err := snapshotForeignFiles(path, display, data)
	if err != nil {
		return err
	}
	latest, err := latestVersions(ctx, filepath.Dir(path), goPath, env, candidates)
	if err != nil {
		if restoreErr := restoreForeignFiles(path, display, snapshot); restoreErr != nil {
			return restoreErr
		}
		return fmt.Errorf("%s: %w", display, err)
	}
	upgraded, args := foreignUpgradeArgs(candidates, latest, display, warning)
	if len(upgraded) == 0 {
		if err := restoreForeignFiles(path, display, snapshot); err != nil {
			return err
		}
		return nil
	}
	if err := applyForeignUpgrades(ctx, path, display, goPath, env, args, upgraded, snapshot, log, warning); err != nil {
		return err
	}
	return nil
}

func foreignUpgradeArgs(candidates []candidate, latest map[string]LatestModule, display string, warning func(string, ...any)) ([]candidate, []string) {
	var upgraded []candidate
	args := []string{"get"}
	for _, c := range candidates {
		m := latest[c.path]
		if m.Version == "" {
			reason := m.Err
			if reason == "" {
				reason = "go list -m gave no version"
			}
			warning("%s: %s: foreign module latest version is unknown: %s", display, c.path, lastOutputLine(reason))
			continue
		}
		if !foreignUpgrade(c.version, m.Version) {
			continue
		}
		upgraded = append(upgraded, c)
		args = append(args, c.path+"@"+m.Version)
	}
	return upgraded, args
}

type foreignSnapshot struct {
	goMod, goSum           []byte
	goSumExists            bool
	goDirective, toolchain string
}

func snapshotForeignFiles(path, display string, data []byte) (foreignSnapshot, error) {
	sumPath := filepath.Join(filepath.Dir(path), "go.sum")
	sumData, sumErr := os.ReadFile(sumPath)
	sumExists := sumErr == nil
	if sumErr != nil && !errors.Is(sumErr, os.ErrNotExist) {
		return foreignSnapshot{}, fmt.Errorf("reading %s go.sum: %w", display, sumErr)
	}
	goDirective, toolchain, err := goDirectives(data)
	if err != nil {
		return foreignSnapshot{}, fmt.Errorf("%s: %w", display, err)
	}
	return foreignSnapshot{goMod: data, goSum: sumData, goSumExists: sumExists, goDirective: goDirective, toolchain: toolchain}, nil
}

func applyForeignUpgrades(ctx context.Context, path, display, goPath string, env, args []string, upgraded []candidate, snapshot foreignSnapshot, log io.Writer, warning func(string, ...any)) error {
	rollback := func() error {
		return restoreForeignFiles(path, display, snapshot)
	}
	out, stderr, runErr := runForeignGet(ctx, path, goPath, env, args)
	if runErr == nil {
		out, stderr, runErr = execx.Run(ctx, filepath.Dir(path), goPath, env, "mod", "tidy")
	}
	if runErr != nil {
		reason := lastOutputLine(joinOutput(stderr, out, runErr))
		if err := rollback(); err != nil {
			return err
		}
		warning("%s: foreign modules %s were rolled back: %s", display, candidateNames(upgraded), reason)
		return nil
	}
	changedFile, err := readRaisedForeignMod(path, display, rollback)
	if err != nil {
		return err
	}
	newGo, newToolchain := modfileDirectives(changedFile)
	if newGo != snapshot.goDirective || newToolchain != snapshot.toolchain {
		if err := rollback(); err != nil {
			return err
		}
		warning("%s: foreign modules %s were rolled back because go/toolchain directive changed", display, candidateNames(upgraded))
		return nil
	}
	beforeFile, err := modfile.Parse(path, snapshot.goMod, nil)
	if err != nil {
		return errors.Join(fmt.Errorf("parsing original %s after foreign raise: %w", display, err), rollback())
	}
	actualVersions := make(map[string]string, len(changedFile.Require))
	for _, req := range changedFile.Require {
		actualVersions[req.Mod.Path] = req.Mod.Version
	}
	if downgraded := foreignDowngrade(beforeFile, actualVersions); downgraded != "" {
		if err := rollback(); err != nil {
			return err
		}
		warning("%s: foreign modules %s were rolled back because module %s was downgraded", display, candidateNames(upgraded), downgraded)
		return nil
	}
	raised := make([]candidate, 0, len(upgraded))
	actualLatest := make(map[string]LatestModule, len(upgraded))
	for _, c := range upgraded {
		if version := actualVersions[c.path]; version != "" && semver.Compare(version, c.version) > 0 {
			raised = append(raised, c)
			actualLatest[c.path] = LatestModule{Version: version}
		}
	}
	if len(raised) != 0 {
		fmt.Fprintf(log, "graft: %s: raised foreign modules: %s\n", display, formatRaisedModules(raised, actualLatest))
	}
	return nil
}

func runForeignGet(ctx context.Context, path, goPath string, env, args []string) (string, string, error) {
	remaining := goGetPins(args)
	command := append([]string(nil), args...)
	var out, stderr string
	var runErr error
	for len(remaining) > 0 {
		out, stderr, runErr = execx.Run(ctx, filepath.Dir(path), goPath, env, command...)
		if runErr == nil {
			return out, stderr, nil
		}
		conflict, ok := foreignVersionConflict(joinOutput(stderr, out, runErr), remaining)
		if !ok {
			return out, stderr, runErr
		}
		remaining = removeForeignPin(remaining, conflict)
		command = removeGoGetPin(command, conflict)
	}
	return out, stderr, runErr
}

func removeForeignPin(pins []candidate, remove candidate) []candidate {
	for i, pin := range pins {
		if pin == remove {
			return append(pins[:i], pins[i+1:]...)
		}
	}
	return pins
}

func readRaisedForeignMod(path, display string, rollback func() error) (*modfile.File, error) {
	changed, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("reading raised %s: %w", display, err), rollback())
	}
	f, err := modfile.Parse(path, changed, nil)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("parsing %s after foreign raise: %w", display, err), rollback())
	}
	return f, nil
}

func foreignDowngrade(before *modfile.File, actualVersions map[string]string) string {
	for _, req := range before.Require {
		if version, ok := actualVersions[req.Mod.Path]; ok && semver.Compare(version, req.Mod.Version) < 0 {
			return req.Mod.Path
		}
	}
	return ""
}

var foreignConflictPattern = regexp.MustCompile(`^go: \S+@\S+ (?:indirectly )?requires (\S+)@([^\s,]+), not (\S+)@([^\s]+)$`)

func foreignVersionConflict(output string, pins []candidate) (candidate, bool) {
	for line := range strings.SplitSeq(output, "\n") {
		match := foreignConflictPattern.FindStringSubmatch(line)
		if len(match) != 5 || match[1] != match[3] {
			continue
		}
		for _, pin := range pins {
			if pin.path == match[3] && pin.version == match[4] {
				return pin, true
			}
		}
	}
	return candidate{}, false
}

func removeGoGetPin(args []string, pin candidate) []string {
	out := make([]string, 0, len(args)-1)
	for _, arg := range args {
		path, version, found := strings.Cut(arg, "@")
		if found && path == pin.path && version == pin.version {
			continue
		}
		out = append(out, arg)
	}
	return out
}

func goGetPins(args []string) []candidate {
	pins := make([]candidate, 0, len(args)-1)
	for _, arg := range args {
		path, version, found := strings.Cut(arg, "@")
		if found {
			pins = append(pins, candidate{path: path, version: version})
		}
	}
	return pins
}

func modfileDirectives(f *modfile.File) (string, string) {
	toolchain := ""
	if f.Toolchain != nil {
		toolchain = f.Toolchain.Name
	}
	goVersion := ""
	if f.Go != nil {
		goVersion = f.Go.Version
	}
	return goVersion, toolchain
}

// restoreForeignFiles puts both files back as the snapshot has them, each
// whatever became of the other.
func restoreForeignFiles(path, display string, snapshot foreignSnapshot) error {
	sumPath := filepath.Join(filepath.Dir(path), "go.sum")
	modErr := restoreForeignFile(path, display, snapshot.goMod)
	if snapshot.goSumExists {
		return errors.Join(modErr, restoreForeignFile(sumPath, display+" go.sum", snapshot.goSum))
	}
	if err := os.Remove(sumPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(modErr, fmt.Errorf("removing raised %s go.sum: %w", display, err))
	}
	return modErr
}

// restoreForeignFile leaves a file that already reads as data unwritten: it
// may be read only.
func restoreForeignFile(path, display string, data []byte) error {
	current, err := os.ReadFile(path)
	if err == nil && bytes.Equal(current, data) {
		return nil
	}
	if err := os.WriteFile(path, data, 0o666); err != nil {
		return fmt.Errorf("restoring %s: %w", display, err)
	}
	return nil
}

// ForeignUpgrade reports whether the foreign raise would move a requirement
// from current to latest: a higher version in the same major, not
// +incompatible, and not from a release to a pseudo-version.
func ForeignUpgrade(current, latest string) bool {
	return foreignUpgrade(current, latest)
}

func foreignUpgrade(current, latest string) bool {
	return semver.IsValid(current) && semver.IsValid(latest) &&
		semver.Compare(latest, current) > 0 &&
		semver.Major(latest) == semver.Major(current) &&
		!strings.Contains(latest, "+incompatible") &&
		(module.IsPseudoVersion(current) || !module.IsPseudoVersion(latest))
}

func goDirectives(data []byte) (string, string, error) {
	f, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		return "", "", fmt.Errorf("parsing go.mod directives: %w", err)
	}
	toolchain := ""
	if f.Toolchain != nil {
		toolchain = f.Toolchain.Name
	}
	goVersion := ""
	if f.Go != nil {
		goVersion = f.Go.Version
	}
	return goVersion, toolchain, nil
}

func lastOutputLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) == 0 || lines[len(lines)-1] == "" {
		return "unknown error"
	}
	return lines[len(lines)-1]
}

func candidateNames(candidates []candidate) string {
	names := make([]string, len(candidates))
	for i, c := range candidates {
		names[i] = c.path
	}
	return strings.Join(names, ", ")
}

func formatRaisedModules(upgraded []candidate, latest map[string]LatestModule) string {
	changes := make([]string, 0, len(upgraded))
	for _, c := range upgraded {
		changes = append(changes, fmt.Sprintf("%s %s -> %s", c.path, c.version, latest[c.path].Version))
	}
	return strings.Join(changes, ", ")
}

// LatestModule is what go list -m -e says of a module@latest query.
type LatestModule struct {
	Version string
	Err     string
}

// LatestVersions asks go for the latest version of each module in one query.
// A module go cannot resolve has Err set; command and decoding failures are
// returned to the caller.
func LatestVersions(ctx context.Context, dir string, modules []string) (map[string]LatestModule, error) {
	goPath, err := exec.LookPath("go")
	if err != nil {
		return nil, fmt.Errorf("looking up go: %w", err)
	}
	candidates := make([]candidate, len(modules))
	for i, module := range modules {
		candidates[i] = candidate{path: module}
	}
	latest, err := latestVersions(ctx, dir, goPath, envWith(os.Environ(), "GOWORK", "off"), candidates)
	if err != nil {
		return nil, err
	}
	return latest, nil
}

// latestVersions asks go for the latest version of every candidate in one
// go list, with -e so that a module go cannot look up leaves its error
// instead of failing the others. A go list that fails outright (offline
// under GOFLAGS=-mod=mod, a timeout) gives every candidate its error.
func latestVersions(ctx context.Context, dir, goPath string, env []string, candidates []candidate) (map[string]LatestModule, error) {
	ctx, cancel := context.WithTimeout(ctx, latestTimeout)
	defer cancel()
	args := []string{"list", "-mod=mod", "-m", "-e", "-json"}
	for _, c := range candidates {
		args = append(args, c.path+"@latest")
	}
	out, stderr, err := execx.Run(ctx, dir, goPath, env, args...)
	latest := make(map[string]LatestModule, len(candidates))
	if err != nil {
		msg := joinOutput(stderr, out, err)
		for _, c := range candidates {
			latest[c.path] = LatestModule{Err: msg}
		}
		return latest, nil
	}
	dec := json.NewDecoder(strings.NewReader(out))
	for {
		var m struct {
			Path, Version string
			Error         *struct{ Err string }
		}
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decoding go list output: %w", err)
		}
		lm := LatestModule{Version: m.Version}
		if m.Error != nil {
			lm = LatestModule{Err: m.Error.Err}
		}
		latest[m.Path] = lm
	}
	return latest, nil
}

func joinOutput(stderr, stdout string, err error) string {
	var output []string
	if s := strings.TrimSpace(stderr); s != "" {
		output = append(output, s)
	}
	if s := strings.TrimSpace(stdout); s != "" {
		output = append(output, s)
	}
	if len(output) == 0 {
		return err.Error()
	}
	return strings.Join(output, "\n")
}

func goFailure(display, command, stderr, stdout string, err error) error {
	return fmt.Errorf("%s: %s failed: %w\n%s", display, command, err, strings.TrimSpace(joinOutput(stderr, stdout, err)))
}

func envWith(env []string, key, value string) []string {
	return envWithForOS(env, key, value, runtime.GOOS)
}

func envWithForOS(env []string, key, value, goos string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		same := envname.Same(goos, name, key)
		if goos == runtime.GOOS {
			same = gitx.SameEnvName(name, key)
		}
		if !same {
			out = append(out, entry)
		}
	}
	return append(out, key+"="+value)
}
