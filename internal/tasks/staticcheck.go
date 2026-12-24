package tasks

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/graft/v2/internal/envx"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

const StaticcheckSource = "staticcheck -checks 'SA*' -f json <packages>"

var errStaticcheckFindings = errors.New("staticcheck found SA issues on changed lines")

type staticcheckPassKey struct {
	GoVersion    string
	GOOS         string
	GOARCH       string
	CGOEnabled   string
	GoExperiment string
	BuildTags    string
	ConfigHash   string
}

const staticcheckHint = "only staticcheck SA checks on changed lines are enforced; install with go install honnef.co/go/tools/cmd/staticcheck@latest or use graft tools"

type staticcheckDiagnostic struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Location struct {
		File string `json:"file"`
		Line int    `json:"line"`
	} `json:"location"`
}

type staticcheckPackage struct {
	ImportPath   string
	Dir          string
	GoFiles      []string
	CgoFiles     []string
	TestGoFiles  []string
	XTestGoFiles []string
	EmbedFiles   []string
	Module       *struct {
		Main  bool
		GoMod string
	}
}

func decodeGoListPackages(reader io.Reader, visit func(staticcheckPackage) error) error {
	decoder := json.NewDecoder(reader)
	for {
		var pkg staticcheckPackage
		if err := decoder.Decode(&pkg); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if err := visit(pkg); err != nil {
			return err
		}
	}
}

func packageDirWithin(root, dir string) (string, bool, error) {
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false, fmt.Errorf("resolving package root %s: %w", root, err)
	}
	canonicalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false, fmt.Errorf("resolving package directory %s: %w", dir, err)
	}
	rel, err := filepath.Rel(canonicalRoot, canonicalDir)
	if err != nil {
		return "", false, fmt.Errorf("relativizing package directory: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false, nil
	}
	return filepath.ToSlash(rel), true, nil
}

type staticcheckPackageSet struct {
	Packages []string
	Files    map[string]bool
}

type changedGoFile struct {
	paths       []string
	destination string
}

type parsedStaticcheck struct {
	diagnosticLines []string
	findings        []string
	nonSA           []string
}

// changedLines returns added or changed lines against the gate base, with staged and
// unstaged edits combined. New untracked Go files count in full.
func (r *Runner) changedLines(ctx context.Context) (map[string]map[int]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("getting changed lines: %w", err)
	}
	repo, err := r.repo()
	if err != nil {
		return nil, fmt.Errorf("opening repository for changed lines: %w", err)
	}
	changed := make(map[string]map[int]bool)
	base := r.GateBase
	if base == "" {
		base = "HEAD"
	}
	tracked, err := repo.Git("diff", "--name-status", "-z", "-M", base, "--")
	if err != nil {
		return nil, fmt.Errorf("listing changed files against %s: %w", base, err)
	}
	records, err := parseChangedGoFiles(tracked)
	if err != nil {
		return nil, err
	}
	if err := r.addTrackedChangedLines(ctx, repo, records, changed); err != nil {
		return nil, err
	}
	if err := r.addUntrackedChangedLines(repo, changed); err != nil {
		return nil, err
	}
	return changed, nil
}

func parseChangedGoFiles(output string) ([]changedGoFile, error) {
	entries := strings.Split(output, "\x00")
	var files []changedGoFile
	for i := 0; i < len(entries); {
		status := entries[i]
		i++
		if status == "" {
			continue
		}
		if i >= len(entries) || entries[i] == "" {
			return nil, fmt.Errorf("parsing changed files: %s status has no path", status)
		}
		source := entries[i]
		i++
		destination := source
		paths := []string{source}
		if isRenameOrCopy(status) {
			if i >= len(entries) || entries[i] == "" {
				return nil, fmt.Errorf("parsing changed files: incomplete %s record", status)
			}
			destination = entries[i]
			i++
			paths = append(paths, destination)
		}
		if strings.HasPrefix(status, "D") || !strings.HasSuffix(destination, ".go") {
			continue
		}
		files = append(files, changedGoFile{paths: paths, destination: destination})
	}
	return files, nil
}

func isRenameOrCopy(status string) bool {
	return strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C")
}

func (r *Runner) addTrackedChangedLines(ctx context.Context, repo *gitx.Repo, files []changedGoFile, changed map[string]map[int]bool) error {
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("getting changed lines: %w", err)
		}
		patch, err := r.changedFilePatch(repo, file.paths)
		if err != nil {
			return fmt.Errorf("getting changed lines for %s: %w", file.destination, err)
		}
		lines, err := changedHunkLines(patch)
		if err != nil {
			return fmt.Errorf("reading changed lines for %s: %w", file.destination, err)
		}
		for line := range lines {
			addChangedLine(changed, file.destination, line)
		}
	}
	return nil
}

func (r *Runner) changedFilePatch(repo *gitx.Repo, paths []string) (string, error) {
	base := r.GateBase
	if base == "" {
		base = "HEAD"
	}
	args := []string{"diff", "--no-ext-diff", "--unified=0", "-M", base, "--"}
	for _, name := range paths {
		args = append(args, ":(literal)"+name)
	}
	return repo.Git(args...)
}

func changedHunkLines(patch string) (map[int]bool, error) {
	lines := make(map[int]bool)
	for line := range strings.SplitSeq(patch, "\n") {
		if !strings.HasPrefix(line, "@@ ") {
			continue
		}
		numbers, err := parseAddedHunkRange(line)
		if err != nil {
			return nil, err
		}
		for n := numbers.start; n < numbers.start+numbers.count; n++ {
			lines[n] = true
		}
	}
	return lines, nil
}

type hunkRange struct{ start, count int }

func parseAddedHunkRange(line string) (hunkRange, error) {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return hunkRange{}, fmt.Errorf("invalid diff hunk header %q", line)
	}
	parts := strings.SplitN(strings.TrimPrefix(fields[2], "+"), ",", 2)
	start, err := strconv.Atoi(parts[0])
	if err != nil {
		return hunkRange{}, fmt.Errorf("invalid added line in hunk header %q: %w", line, err)
	}
	count := 1
	if len(parts) == 2 {
		count, err = strconv.Atoi(parts[1])
		if err != nil {
			return hunkRange{}, fmt.Errorf("invalid added line count in hunk header %q: %w", line, err)
		}
	}
	return hunkRange{start: start, count: count}, nil
}

func (r *Runner) addUntrackedChangedLines(repo *gitx.Repo, changed map[string]map[int]bool) error {
	untracked, err := repo.Git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return fmt.Errorf("listing untracked files: %w", err)
	}
	for name := range strings.SplitSeq(untracked, "\x00") {
		if name == "" || !strings.HasSuffix(name, ".go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(r.Root, filepath.FromSlash(name)))
		if errors.Is(err, os.ErrNotExist) {
			continue // It was removed after git listed it, so there are no lines to check.
		}
		if err != nil {
			return fmt.Errorf("reading untracked Go file %s: %w", name, err)
		}
		for line := 1; line <= sourceLineCount(data); line++ {
			addChangedLine(changed, name, line)
		}
	}
	return nil
}

func sourceLineCount(data []byte) int {
	lines := bytes.Count(data, []byte("\n"))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		lines++
	}
	return lines
}

func addChangedLine(changed map[string]map[int]bool, file string, line int) {
	if changed[file] == nil {
		changed[file] = make(map[int]bool)
	}
	changed[file][line] = true
}

func (r *Runner) checkStaticcheck(ctx context.Context, module string) error {
	return r.checkStaticcheckMode(ctx, module, false)
}

// checkStaticcheckMode keeps the forced full pass private to tests that compare
// the narrowed run with a full ./... traversal.
func (r *Runner) checkStaticcheckMode(ctx context.Context, module string, forceFull bool) error {
	plan, err := r.planStaticcheck(ctx, module, forceFull)
	if err != nil {
		return err
	}
	if plan.notice != "" {
		writeStaticcheckNotice(r, plan.notice)
	}
	if plan.skip {
		return nil
	}
	return plan.recordPass(r.checkStaticcheckOutput(ctx, module, plan.selected, plan.changed))
}

// staticcheckPlan is what a staticcheck of a module is to run over, found
// before it runs.
type staticcheckPlan struct {
	module string
	// version is the tool's version with its pass key, recorded in
	// versionPath by a full pass when record is set.
	version, versionPath string
	record               bool
	changed              map[string]map[int]bool
	selected             []string // none: the whole module
	skip                 bool     // no package to check
	notice               string
}

// recordPass records the plan's version when err is of a full pass that
// finished, and returns err with the failure to record it.
func (p *staticcheckPlan) recordPass(err error) error {
	if recordErr := recordStaticcheckVersionAfterPass(p.versionPath, p.version, p.record, err); recordErr != nil {
		return errors.Join(err, recordErr)
	}
	return err
}

func (r *Runner) planStaticcheck(ctx context.Context, module string, forceFull bool) (*staticcheckPlan, error) {
	if _, err := exec.LookPath("staticcheck"); err != nil {
		return nil, fmt.Errorf("staticcheck is not in PATH: %w; install with go install honnef.co/go/tools/cmd/staticcheck@latest or use graft tools", err)
	}
	version, versionPath, recordedVersion, err := r.staticcheckVersionState(ctx, module)
	if err != nil {
		return nil, err
	}
	changed, err := r.changedLines(ctx)
	if err != nil {
		return nil, err
	}
	configChanged, configErr := r.staticcheckConfigChanged()
	env, err := r.goVetEnv(ctx)
	if err != nil {
		return nil, err
	}
	all, listErr := r.staticcheckPackages(ctx, module, env)
	selected, fullReason := r.staticcheckRunSelection(module, changed, all, listErr, configChanged, configErr, recordedVersion, version, forceFull)
	plan := &staticcheckPlan{module: module, version: version, versionPath: versionPath, changed: changed}
	switch {
	case fullReason != "":
		plan.record = !configChanged
		plan.notice = staticcheckFullPassNotice(len(all.Packages), listErr != nil, fullReason)
	case len(selected) == 0:
		plan.skip = true
		plan.notice = fmt.Sprintf("graft: staticcheck skipped (0 of %d packages; no changed lines in module packages)", len(all.Packages))
	default:
		plan.selected = selected
		if len(selected) < len(all.Packages) {
			plan.notice = fmt.Sprintf("graft: staticcheck narrowed (%d of %d packages)", len(selected), len(all.Packages))
		}
	}
	return plan, nil
}

func (r *Runner) staticcheckRunSelection(module string, changed map[string]map[int]bool, all staticcheckPackageSet, listErr error, configChanged bool, configErr error, recordedVersion, version string, forceFull bool) ([]string, string) {
	fullReason, scanErr := r.staticcheckFullPassReason(module, listErr)
	if configErr != nil {
		fullReason = "could not determine whether staticcheck.conf changed: " + configErr.Error()
	}
	if configChanged {
		fullReason = "staticcheck.conf changed"
	}
	if scanErr != nil {
		fullReason = "could not inspect module for //line directives: " + scanErr.Error()
	}
	if recordedVersion == "" && !configChanged {
		fullReason = "no full pass recorded for this staticcheck pass key"
	} else if recordedVersion != "" && recordedVersion != version && !configChanged {
		fullReason = staticcheckPassChangeReason(recordedVersion, version)
	}
	if forceFull {
		fullReason = "forced full pass for equivalence test"
	}
	selected, err := staticcheckChangedPackages(module, changed, all)
	if err != nil {
		fullReason = "could not map changed files to packages: " + err.Error()
	}
	return selected, fullReason
}

func recordedStaticcheckVersion(record string) string {
	version, _, _ := strings.Cut(record, "\npass:")
	return version
}

func staticcheckPassChangeReason(recorded, current string) string {
	oldVersion, oldFingerprint, oldOK := strings.Cut(recorded, "\npass:")
	newVersion, newFingerprint, newOK := strings.Cut(current, "\npass:")
	if !oldOK || !newOK {
		return "staticcheck record format changed"
	}
	if oldVersion != newVersion {
		return "staticcheck version changed"
	}
	var oldKey, newKey staticcheckPassKey
	if json.Unmarshal([]byte(oldFingerprint), &oldKey) != nil || json.Unmarshal([]byte(newFingerprint), &newKey) != nil {
		return "staticcheck record format changed"
	}
	var changes []string
	if oldKey.ConfigHash != newKey.ConfigHash {
		changes = append(changes, "staticcheck.conf changed")
	}
	if oldKey.GoVersion != newKey.GoVersion || oldKey.GOOS != newKey.GOOS || oldKey.GOARCH != newKey.GOARCH || oldKey.CGOEnabled != newKey.CGOEnabled || oldKey.GoExperiment != newKey.GoExperiment {
		changes = append(changes, "Go toolchain or target changed")
	}
	if oldKey.BuildTags != newKey.BuildTags {
		changes = append(changes, "Go build tags changed")
	}
	if len(changes) == 0 {
		return "staticcheck record format changed"
	}
	return strings.Join(changes, "; ")
}

func (r *Runner) staticcheckVersionState(ctx context.Context, module string) (string, string, string, error) {
	version, err := r.staticcheckVersion(ctx)
	if err != nil {
		return "", "", "", err
	}
	fingerprint, err := r.staticcheckPassFingerprint(ctx, module)
	if err != nil {
		return "", "", "", err
	}
	version += "\npass:" + fingerprint
	versionPath, err := r.staticcheckVersionRecordPath(ctx, module)
	if err != nil {
		return "", "", "", err
	}
	recordedVersion, err := readStaticcheckVersion(versionPath)
	if err != nil {
		return "", "", "", err
	}
	return version, versionPath, recordedVersion, nil
}

// goVetEnv is the environment of a go vet step, for the commands staticcheck
// needs around it: GOFLAGS of go_vet.env go after the caller's, as for a step,
// so all of them share one build cache.
func (r *Runner) goVetEnv(ctx context.Context) ([]string, error) {
	env := os.Environ()
	for key, value := range r.Config.GoVet.Env {
		if key == goFlagsEnv {
			flags, err := resolveGoFlags(ctx, r.Root, os.Environ())
			if err != nil {
				return nil, fmt.Errorf("reading GOFLAGS go_vet.env goes after: %w", err)
			}
			value = strings.TrimSpace(flags + " " + value)
		}
		env = envx.Set(env, key, value)
	}
	return env, nil
}

func (r *Runner) staticcheckPassFingerprint(ctx context.Context, module string) (string, error) {
	env, err := r.goVetEnv(ctx)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(r.Root, filepath.FromSlash(module))
	goEnv, err := goEnvOutput(ctx, dir, env, "-json", "GOVERSION", "GOOS", "GOARCH", "CGO_ENABLED", "GOEXPERIMENT", "GOFLAGS")
	if err != nil {
		return "", fmt.Errorf("getting Go toolchain and build tags for staticcheck: %w", err)
	}
	var goEnvValues staticcheckGoEnv
	if err := json.Unmarshal(goEnv, &goEnvValues); err != nil {
		return "", fmt.Errorf("decoding Go environment for staticcheck: %w", err)
	}
	key, err := goEnvValues.passKey()
	if err != nil {
		return "", err
	}
	repo, err := r.repo()
	if err != nil {
		return "", err
	}
	files, err := repo.Git("ls-tree", "-r", "--name-only", "-z", "HEAD")
	if err != nil {
		return "", err
	}
	tracked, err := repo.Git("ls-files", "--cached", "-z")
	if err != nil {
		return "", err
	}
	untracked, err := repo.Git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	configNames := make(map[string]bool)
	for _, listing := range []string{files, tracked, untracked} {
		for name := range strings.SplitSeq(listing, "\x00") {
			if isStaticcheckConfigInScope(name, filepath.ToSlash(module)) {
				configNames[name] = true
			}
		}
	}
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(configNames)) {
		if _, err := io.WriteString(h, name+"\x00"); err != nil {
			return "", fmt.Errorf("hashing staticcheck config path %s: %w", name, err)
		}
		content, err := os.ReadFile(filepath.Join(r.Root, filepath.FromSlash(name)))
		if errors.Is(err, os.ErrNotExist) {
			content = []byte("<missing>")
		} else if err != nil {
			return "", fmt.Errorf("reading staticcheck config %s: %w", name, err)
		}
		if _, err := h.Write(content); err != nil {
			return "", fmt.Errorf("hashing staticcheck config content %s: %w", name, err)
		}
		if _, err := h.Write([]byte{0}); err != nil {
			return "", fmt.Errorf("separating staticcheck config fingerprint %s: %w", name, err)
		}
	}
	key.ConfigHash = fmt.Sprintf("%x", h.Sum(nil))
	encoded, err := json.Marshal(key)
	if err != nil {
		return "", fmt.Errorf("encoding staticcheck pass key: %w", err)
	}
	return string(encoded), nil
}

// staticcheckGoEnv is the Go environment a staticcheck answers for, as go env
// -json tells it.
type staticcheckGoEnv struct {
	GoVersion    string `json:"GOVERSION"`
	GOOS         string `json:"GOOS"`
	GOARCH       string `json:"GOARCH"`
	CGOEnabled   string `json:"CGO_ENABLED"`
	GoExperiment string `json:"GOEXPERIMENT"`
	GOFLAGS      string `json:"GOFLAGS"`
}

// passKey is the pass key of the environment, without the configuration.
func (e *staticcheckGoEnv) passKey() (staticcheckPassKey, error) {
	flags, err := splitGoFlags(e.GOFLAGS)
	if err != nil {
		return staticcheckPassKey{}, fmt.Errorf("parsing Go build tags for staticcheck: %w", err)
	}
	tags, err := staticcheckBuildTags(flags)
	if err != nil {
		return staticcheckPassKey{}, err
	}
	return staticcheckPassKey{GoVersion: e.GoVersion, GOOS: e.GOOS, GOARCH: e.GOARCH, CGOEnabled: e.CGOEnabled, GoExperiment: e.GoExperiment, BuildTags: tags}, nil
}

// staticcheckBuildTags are the build tags GOFLAGS sets: those of the last
// -tags, as go takes it, and the ones of -race, -msan and -asan.
func staticcheckBuildTags(flags []string) (string, error) {
	tags, sanitizers := "", map[string]bool{}
	for i := 0; i < len(flags); i++ {
		name, value, joined := strings.Cut(strings.TrimLeft(flags[i], "-"), "=")
		switch name {
		case "tags":
			if !joined {
				if i++; i == len(flags) {
					return "", errors.New("parsing Go build tags for staticcheck: -tags has no value")
				}
				value = flags[i]
			}
			tags = value
		case "race", "msan", "asan":
			on, err := true, error(nil)
			if joined {
				on, err = strconv.ParseBool(value)
			}
			if err != nil {
				return "", fmt.Errorf("parsing Go build tags for staticcheck: -%s: %w", name, err)
			}
			sanitizers[name] = on
		}
	}
	for _, name := range []string{"race", "msan", "asan"} {
		if sanitizers[name] {
			tags = strings.TrimPrefix(tags+","+name, ",")
		}
	}
	return tags, nil
}

func isStaticcheckConfigInScope(name, module string) bool {
	if name == "" || filepath.Base(filepath.FromSlash(name)) != "staticcheck.conf" {
		return false
	}
	name = path.Clean(name)
	module = path.Clean(module)
	if module == "." {
		return true
	}
	return name == module || strings.HasPrefix(name, module+"/") || strings.HasPrefix(module, name[:len(name)-len("staticcheck.conf")])
}

func recordStaticcheckVersionAfterPass(path, version string, fullPass bool, runErr error) error {
	if !fullPass || runErr != nil && !errors.Is(runErr, errStaticcheckFindings) {
		return nil
	}
	if err := writeStaticcheckVersion(path, version); err != nil {
		return fmt.Errorf("recording staticcheck version: %w", err)
	}
	return nil
}

func (r *Runner) staticcheckVersion(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "staticcheck", "-version")
	cmd.Dir = r.Root
	output, err := cmd.CombinedOutput()
	version := strings.TrimSpace(string(output))
	if err != nil {
		if version != "" {
			return "", fmt.Errorf("running staticcheck -version: %w: %s", err, version)
		}
		return "", fmt.Errorf("running staticcheck -version: %w", err)
	}
	if version == "" {
		return "", errors.New("running staticcheck -version: empty version output")
	}
	return version, nil
}

func (r *Runner) staticcheckVersionRecordPath(ctx context.Context, module string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-common-dir")
	cmd.Dir = r.Root
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("finding git common directory for staticcheck version: %w", err)
	}
	commonDir := strings.TrimSpace(string(output))
	if commonDir == "" {
		return "", errors.New("finding git common directory for staticcheck version: empty path")
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(r.Root, commonDir)
	}
	key := sha256.Sum256([]byte(filepath.ToSlash(filepath.Clean(module))))
	return filepath.Join(commonDir, "staticcheck-version-"+fmt.Sprintf("%x", key)+".txt"), nil
}

func readStaticcheckVersion(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading staticcheck version record: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

func writeStaticcheckVersion(path, version string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".staticcheck-version-*")
	if err != nil {
		return fmt.Errorf("creating temporary file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.WriteString(tmp, version+"\n"); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing version: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temporary file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("renaming temporary file: %w", err)
	}
	return nil
}

func (r *Runner) staticcheckConfigChanged() (bool, error) {
	repo, err := r.repo()
	if err != nil {
		return false, err
	}
	changed, err := repo.Git("diff", "--name-only", "--no-renames", "-z", "HEAD", "--")
	if err != nil {
		return false, fmt.Errorf("listing changed files against HEAD: %w", err)
	}
	for name := range strings.SplitSeq(changed, "\x00") {
		if filepath.Base(filepath.FromSlash(name)) == "staticcheck.conf" {
			return true, nil
		}
	}
	untracked, err := repo.Git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return false, fmt.Errorf("listing untracked files: %w", err)
	}
	for name := range strings.SplitSeq(untracked, "\x00") {
		if filepath.Base(filepath.FromSlash(name)) == "staticcheck.conf" {
			return true, nil
		}
	}
	return false, nil
}

func (r *Runner) staticcheckFullPassReason(module string, listErr error) (string, error) {
	if !r.Config.GoVet.IsEnabled() {
		return "built-in go vet is disabled", nil
	}
	if vetSkipped(module, r.Config.GoVet.Exclude) {
		return "module is excluded from go vet", nil
	}
	containsDirective, err := hasStaticcheckLineDirective(filepath.Join(r.Root, filepath.FromSlash(module)))
	if err != nil {
		return "", err
	}
	if containsDirective {
		return "module contains a //line directive", nil
	}
	if listErr != nil {
		return "could not determine package set: " + listErr.Error(), nil
	}
	return "", nil
}

func staticcheckFullPassNotice(packageCount int, countUnknown bool, reason string) string {
	if countUnknown {
		return "graft: staticcheck full pass (package count unavailable): " + reason
	}
	return fmt.Sprintf("graft: staticcheck full pass (%d of %d packages): %s", packageCount, packageCount, reason)
}

func staticcheckChangedPackages(module string, changed map[string]map[int]bool, all staticcheckPackageSet) ([]string, error) {
	var selected []string
	files := slices.Sorted(maps.Keys(changed))
	for _, pkg := range all.Packages {
		for _, file := range files {
			rel, err := filepath.Rel(filepath.FromSlash(module), filepath.FromSlash(file))
			if err != nil {
				return nil, fmt.Errorf("relativizing changed path %s: %w", file, err)
			}
			if filepath.ToSlash(filepath.Dir(rel)) == pkg && all.Files[filepath.ToSlash(rel)] {
				selected = append(selected, pkg)
				break
			}
		}
	}
	return selected, nil
}

func (r *Runner) checkStaticcheckOutput(ctx context.Context, module string, selected []string, changed map[string]map[int]bool) error {
	output, stderr, runErr := r.runStaticcheck(ctx, module, true, selected)
	parsed, untranslated, files, externalPaths, err := r.parseInitialStaticcheckOutput(ctx, module, output, changed, runErr, stderr)
	if err != nil {
		return err
	}
	if untranslated {
		writeStaticcheckNotice(r, staticcheckRerunNotice)
		output, stderr, runErr = r.runStaticcheck(ctx, module, false, selected)
		parsed, untranslated, err = parseStaticcheckOutput(output, module, r.Root, files, changed, externalPaths)
		if err != nil {
			return err
		}
		if untranslated {
			writeStaticcheckNotice(r, staticcheckRerunUntranslatedError)
			return errors.New(staticcheckRerunUntranslatedError)
		}
	}
	exitCode, fail := staticcheckFailure(runErr, len(output), parsed)
	if !fail {
		return nil
	}
	r.printStaticcheckFailure(parsed, runErr != nil, stderr)
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr) == "" && len(parsed.nonSA) == 0 && len(parsed.findings) > 0 {
			return errStaticcheckFindings
		}
		return fmt.Errorf("running staticcheck (exit %d): %w", exitCode, runErr)
	}
	return errStaticcheckFindings
}

func (r *Runner) parseInitialStaticcheckOutput(ctx context.Context, module string, output []byte, changed map[string]map[int]bool, runErr error, stderr string) (parsedStaticcheck, bool, map[string]bool, []string, error) {
	dir := filepath.Join(r.Root, filepath.FromSlash(module))
	var externalPaths []string
	var parsed parsedStaticcheck
	var untranslated bool
	var files map[string]bool
	var err error
	if len(changed) > 0 {
		foreignAbsolute, foreignErr := staticcheckHasForeignAbsolutePath(output, module, r.Root)
		if foreignErr != nil {
			return parsedStaticcheck{}, false, nil, nil, foreignErr
		}
		if foreignAbsolute {
			externalPaths, err = r.staticcheckExternalPaths(ctx, dir)
		}
		if err != nil {
			return parsedStaticcheck{}, false, nil, nil, staticcheckWithListingError(err, runErr, stderr)
		}
		parsed, untranslated, err = parseStaticcheckOutput(output, module, r.Root, nil, changed, externalPaths)
		if err != nil {
			return parsedStaticcheck{}, false, nil, nil, err
		}
		if untranslated {
			files, err = r.staticcheckModuleFiles(ctx, module)
			if err != nil {
				return parsedStaticcheck{}, false, nil, nil, staticcheckWithListingError(err, runErr, stderr)
			}
			parsed, untranslated, err = parseStaticcheckOutput(output, module, r.Root, files, changed, externalPaths)
			if err != nil {
				return parsedStaticcheck{}, false, nil, nil, err
			}
		}
	} else {
		parsed, _, err = parseStaticcheckOutput(output, module, r.Root, nil, changed, nil)
		if err != nil {
			return parsedStaticcheck{}, false, nil, nil, err
		}
	}
	return parsed, untranslated, files, externalPaths, nil
}

func writeStaticcheckNotice(r *Runner, message string) {
	writer := r.Stderr
	if writer == nil {
		writer = os.Stderr
	}
	fmt.Fprintln(writer, message)
}

func hasStaticcheckLineDirective(dir string) (bool, error) {
	found := false
	err := filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name != dir {
				if _, err := os.Stat(filepath.Join(name, "go.mod")); err == nil {
					return filepath.SkipDir
				} else if !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("checking nested module at %s: %w", name, err)
				}
			}
			return nil
		}
		if found || !strings.HasSuffix(name, ".go") {
			return nil
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return fmt.Errorf("reading %s: %w", name, err)
		}
		found = hasLineDirective(data)
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("scanning Go files for //line directives: %w", err)
	}
	return found, nil
}

// hasLineDirective reports whether a comment of the Go source is a line
// directive; its text in a string or within a comment is not one. Source that
// does not scan counts as having it.
func hasLineDirective(source []byte) bool {
	// Nothing to scan, the case of nearly every file.
	if !bytes.Contains(source, []byte("//line ")) && !bytes.Contains(source, []byte("/*line ")) {
		return false
	}
	var s scanner.Scanner
	file := token.NewFileSet().AddFile("", -1, len(source))
	s.Init(file, source, nil, scanner.ScanComments)
	for {
		_, tok, text := s.Scan()
		if tok == token.EOF {
			return s.ErrorCount > 0
		}
		if tok == token.COMMENT && (strings.HasPrefix(text, "//line ") || strings.HasPrefix(text, "/*line ")) {
			return true
		}
	}
}

func staticcheckHasForeignAbsolutePath(output []byte, module, root string) (bool, error) {
	moduleDir := filepath.Join(root, filepath.FromSlash(module))
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		diagnostic, err := decodeStaticcheckDiagnostic(scanner.Bytes())
		if err != nil {
			return false, err
		}
		if !filepath.IsAbs(diagnostic.Location.File) {
			continue
		}
		if _, own, err := staticcheckLocalModuleFile(diagnostic.Location.File, moduleDir); err != nil {
			return false, err
		} else if !own {
			return true, nil
		}
	}
	return false, scanner.Err()
}

func staticcheckWithListingError(listErr, runErr error, stderr string) error {
	if runErr == nil {
		return listErr
	}
	if detail := strings.TrimSpace(stderr); detail != "" {
		return fmt.Errorf("%w (staticcheck also failed: %v; stderr: %s)", listErr, runErr, detail)
	}
	return fmt.Errorf("%w (staticcheck also failed: %v)", listErr, runErr)
}

const staticcheckRerunNotice = "graft: staticcheck reported a path outside this module's file list; rerun without -trimpath for this tree's paths"
const staticcheckRerunUntranslatedError = "staticcheck still reported an untranslated path after rerunning with -trimpath=false"

// staticcheckPackageArgs names packages on the command line, all of the
// module for none.
func staticcheckPackageArgs(packages []string) []string {
	if len(packages) == 0 {
		return []string{"./..."}
	}
	args := make([]string, 0, len(packages))
	for _, pkg := range packages {
		if pkg != "." {
			pkg = "./" + filepath.ToSlash(pkg)
		}
		args = append(args, pkg)
	}
	return args
}

func (r *Runner) runStaticcheck(ctx context.Context, module string, trim bool, packages []string) ([]byte, string, error) {
	args := append([]string{"-checks", "SA*", "-f", "json"}, staticcheckPackageArgs(packages)...)
	cmd := exec.CommandContext(ctx, "staticcheck", args...)
	cmd.Dir = filepath.Join(r.Root, filepath.FromSlash(module))
	env, err := r.goVetEnv(ctx)
	if err != nil {
		return nil, "", err
	}
	cmd.Env = env
	if trim {
		// GOFLAGS as go resolves it, env or GOENV file: setting it in env
		// replaces the file's value, so the resolved text is what goes on.
		flagsText, err := resolveGoFlags(ctx, cmd.Dir, cmd.Env)
		if err != nil {
			return nil, "", fmt.Errorf("staticcheck -trimpath: reading GOFLAGS: %w", err)
		}
		flags, err := splitGoFlags(flagsText)
		if err != nil {
			return nil, "", fmt.Errorf("staticcheck -trimpath: parsing GOFLAGS: %w", err)
		}
		if argv := addTrimPath([]string{"go", "vet"}, flags, []string{"vet"}); len(argv) > 2 {
			cmd.Env = envx.Set(cmd.Env, "GOFLAGS", strings.TrimSpace(flagsText+" -trimpath"))
		}
	} else {
		flagsText, err := resolveGoFlags(ctx, cmd.Dir, cmd.Env)
		if err != nil {
			return nil, "", fmt.Errorf("staticcheck retry: reading GOFLAGS: %w", err)
		}
		cmd.Env = envx.Set(cmd.Env, "GOFLAGS", strings.TrimSpace(flagsText+" -trimpath=false"))
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	r.stopLocalCommand(cmd, true)
	err = cmd.Run()
	return bytes.Clone(stdout.Bytes()), stderr.String(), err
}

// staticcheckPackages are the packages of the module as go list sees them in
// env.
func (r *Runner) staticcheckPackages(ctx context.Context, module string, env []string) (staticcheckPackageSet, error) {
	dir := filepath.Join(r.Root, filepath.FromSlash(module))
	cmd := exec.CommandContext(ctx, "go", "list", "-json", "./...")
	cmd.Dir, cmd.Env = dir, env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	r.stopLocalCommandWithin(cmd, true, readOnlyStopGrace)
	if err := cmd.Run(); err != nil {
		return staticcheckPackageSet{}, fmt.Errorf("listing staticcheck packages: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	set := staticcheckPackageSet{Files: make(map[string]bool)}
	seen := make(map[string]bool)
	err := decodeGoListPackages(bytes.NewReader(stdout.Bytes()), func(pkg staticcheckPackage) error {
		if pkg.Module == nil || !pkg.Module.Main {
			return nil
		}
		relDir, within, err := packageDirWithin(dir, pkg.Dir)
		if err != nil {
			return fmt.Errorf("relativizing package directory %s: %w", pkg.Dir, err)
		}
		if !within {
			return nil
		}
		if !seen[relDir] {
			seen[relDir] = true
			set.Packages = append(set.Packages, relDir)
		}
		for _, name := range slices.Concat(pkg.GoFiles, pkg.CgoFiles, pkg.TestGoFiles, pkg.XTestGoFiles) {
			file := filepath.ToSlash(filepath.Join(relDir, name))
			set.Files[file] = true
		}
		return nil
	})
	if err != nil {
		return staticcheckPackageSet{}, fmt.Errorf("reading staticcheck packages: %w", err)
	}
	slices.Sort(set.Packages)
	return set, nil
}

func (r *Runner) staticcheckModuleFiles(ctx context.Context, module string) (map[string]bool, error) {
	dir := filepath.Join(r.Root, filepath.FromSlash(module))
	env, err := r.goVetEnv(ctx)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "go", "list", "-e", "-test", "-json", "./...")
	cmd.Dir, cmd.Env = dir, env
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	r.stopLocalCommandWithin(cmd, true, readOnlyStopGrace)
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("listing staticcheck module files: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	files := make(map[string]bool)
	decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	for {
		var pkg staticcheckPackage
		if err := decoder.Decode(&pkg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("reading staticcheck module file list: %w", err)
		}
		if pkg.Module == nil || !pkg.Module.Main {
			continue
		}
		for _, name := range slices.Concat(pkg.GoFiles, pkg.CgoFiles, pkg.TestGoFiles, pkg.XTestGoFiles) {
			full := filepath.Clean(filepath.Join(pkg.Dir, name))
			rel, err := filepath.Rel(dir, full)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				files[filepath.ToSlash(rel)] = true
			}
		}
	}
	return files, nil
}

func (r *Runner) staticcheckExternalPaths(ctx context.Context, dir string) ([]string, error) {
	env, err := r.goVetEnv(ctx)
	if err != nil {
		return nil, err
	}
	out, err := goEnvOutput(ctx, dir, env, "GOROOT", "GOMODCACHE")
	if err != nil {
		return nil, fmt.Errorf("getting go env GOROOT and GOMODCACHE for staticcheck: %w", err)
	}
	values := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(values) != 2 {
		return nil, fmt.Errorf("getting go env GOROOT and GOMODCACHE for staticcheck: expected two lines, got %q", out)
	}
	return values, nil
}

func parseStaticcheckOutput(output []byte, module, root string, moduleFiles map[string]bool, changed map[string]map[int]bool, externalPaths []string) (parsedStaticcheck, bool, error) {
	var parsed parsedStaticcheck
	untranslated := false
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		diagnostic, err := decodeStaticcheckDiagnostic(scanner.Bytes())
		if err != nil {
			return parsedStaticcheck{}, false, err
		}
		line, file, own, candidates, err := staticcheckDiagnosticLine(diagnostic, module, root, moduleFiles, externalPaths)
		if err != nil {
			return parsedStaticcheck{}, false, err
		}
		if strings.HasSuffix(strings.ToLower(diagnostic.Location.File), ".go") && !own && !isExternalGoPath(diagnostic.Location.File, externalPaths) {
			untranslated = true
		}
		parsed.diagnosticLines = append(parsed.diagnosticLines, line)
		if strings.HasPrefix(diagnostic.Code, "SA") {
			changedLine := own && changed[file][diagnostic.Location.Line]
			for _, candidate := range candidates {
				changedLine = changedLine || changed[candidate][diagnostic.Location.Line]
			}
			if changedLine {
				parsed.findings = append(parsed.findings, line)
			}
		} else {
			parsed.nonSA = append(parsed.nonSA, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return parsedStaticcheck{}, false, fmt.Errorf("reading staticcheck output: %w", err)
	}
	return parsed, untranslated, nil
}

func decodeStaticcheckDiagnostic(data []byte) (staticcheckDiagnostic, error) {
	var diagnostic staticcheckDiagnostic
	if err := json.Unmarshal(data, &diagnostic); err != nil {
		return staticcheckDiagnostic{}, fmt.Errorf("reading staticcheck JSON: %w", err)
	}
	return diagnostic, nil
}

func staticcheckDiagnosticLine(d staticcheckDiagnostic, module, root string, moduleFiles map[string]bool, externalPaths []string) (string, string, bool, []string, error) {
	file := filepath.ToSlash(d.Location.File)
	own := false
	var candidates []string
	if d.Location.File != "" {
		moduleDir := filepath.Join(root, filepath.FromSlash(module))
		if rel, isModuleFile, err := staticcheckLocalModuleFile(d.Location.File, moduleDir); err != nil {
			return "", "", false, nil, err
		} else if isModuleFile {
			file, own = path.Clean(path.Join(module, filepath.ToSlash(rel))), true
			candidates = []string{file}
		} else if len(moduleFiles) > 0 && !isExternalGoPath(d.Location.File, externalPaths) {
			matches := staticcheckPathCandidates(d.Location.File, module, moduleFiles, externalPaths)
			file, own = translatedStaticcheckFile(d.Location.File, module, matches)
			candidates = staticcheckModulePaths(module, matches)
		} else {
			file = filepath.ToSlash(filepath.Clean(filepath.FromSlash(file)))
		}
	}
	line := d.Code + ": " + d.Message
	if d.Location.File != "" && d.Location.Line > 0 {
		line = fmt.Sprintf("%s:%d: %s %s", file, d.Location.Line, d.Code, d.Message)
	}
	return line, file, own, candidates, nil
}

func staticcheckLocalModuleFile(name, moduleDir string) (string, bool, error) {
	rel := name
	if filepath.IsAbs(name) {
		var err error
		rel, err = filepath.Rel(moduleDir, name)
		if err != nil {
			return "", false, fmt.Errorf("relativizing staticcheck path %q to module directory %s: %w", name, moduleDir, err)
		}
	}
	rel = filepath.Clean(rel)
	if rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || !strings.HasSuffix(rel, ".go") {
		return "", false, nil
	}
	dirs := strings.Split(filepath.ToSlash(filepath.Dir(rel)), "/")
	dir := moduleDir
	for _, part := range dirs {
		if part == "." || part == "" {
			continue
		}
		if strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") || part == "testdata" {
			return "", false, nil
		}
		dir = filepath.Join(dir, part)
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return "", false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false, fmt.Errorf("checking for nested go.mod in %s: %w", dir, err)
		}
	}
	return rel, true, nil
}

func translatedStaticcheckFile(diagnosticPath, module string, candidates []string) (string, bool) {
	if len(candidates) == 0 {
		return filepath.ToSlash(diagnosticPath), false
	}
	return path.Clean(path.Join(module, candidates[0])), true
}

func staticcheckModulePaths(module string, files []string) []string {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, path.Clean(path.Join(module, file)))
	}
	return paths
}

func staticcheckPathCandidates(diagnosticPath, module string, moduleFiles map[string]bool, externalPaths []string) []string {
	if isExternalGoPath(diagnosticPath, externalPaths) {
		return nil
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(diagnosticPath)))
	parts := strings.Split(strings.Trim(clean, "/"), "/")
	best := 0
	var matches []string
	for candidate := range moduleFiles {
		candidateParts := strings.Split(candidate, "/")
		common := 0
		for i, j := len(parts)-1, len(candidateParts)-1; i >= 0 && j >= 0 && parts[i] == candidateParts[j]; i, j = i-1, j-1 {
			common++
		}
		if !strings.Contains(candidate, "/") {
			rootSuffix := path.Join(module, candidate)
			if module == "." {
				rootSuffix = candidate
			}
			if pathHasSuffix(clean, rootSuffix) {
				common = len(strings.Split(rootSuffix, "/"))
			} else {
				continue
			}
		} else if common < 2 {
			continue
		}
		if common > best {
			best, matches = common, []string{candidate}
		} else if common > 0 && common == best {
			matches = append(matches, candidate)
		}
	}
	slices.Sort(matches)
	return matches
}

func pathHasSuffix(name, suffix string) bool {
	name = "/" + strings.Trim(name, "/") + "/"
	suffix = "/" + strings.Trim(suffix, "/") + "/"
	return strings.HasSuffix(name, suffix)
}

func isExternalGoPath(name string, prefixes []string) bool {
	if !filepath.IsAbs(name) {
		return false
	}
	clean := filepath.Clean(name)
	for _, prefix := range prefixes {
		if prefix != "" && (clean == prefix || strings.HasPrefix(clean, prefix+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

func staticcheckFailure(runErr error, outputBytes int, parsed parsedStaticcheck) (int, bool) {
	fail := len(parsed.findings) > 0
	if runErr == nil {
		return 0, fail
	}
	code := -1
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		code = exitErr.ExitCode()
	}
	if code != 1 || outputBytes == 0 || len(parsed.diagnosticLines) == 0 || len(parsed.nonSA) > 0 {
		fail = true
	}
	return code, fail
}

func (r *Runner) printStaticcheckFailure(parsed parsedStaticcheck, commandFailed bool, stderr string) {
	lines := append([]string(nil), parsed.findings...)
	if commandFailed {
		lines = append(lines, parsed.nonSA...)
		if detail := strings.TrimSpace(stderr); detail != "" {
			lines = append(lines, detail)
		}
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)
	if len(lines) > 0 {
		fmt.Fprintln(r.Stdout, strings.Join(lines, "\n"))
	}
}
