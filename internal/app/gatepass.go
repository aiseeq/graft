package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/progress"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"golang.org/x/mod/modfile"
)

const gatePassAge = 12 * time.Hour

// gatePassSkew is how far ahead of the clock the time of a pass may be.
const gatePassSkew = time.Minute

// gateUse is what comes after a gate: it says which passes stand for one.
type gateUse int

const (
	gateOnDemand  gateUse = iota
	gateOfInstall         // the tree is installed from
	gateOfRelease         // the commit is tagged
)

// commitPart names, in the parts of a gate pass key, the hash that a pass of
// the same commit in another checkout has too.
const commitPart = "commit"

var errGatePassIneligible = errors.New("gate pass is not applicable")
var errGatePassRestart = errors.New("gate pass state changed while waiting for its lock")

type gatePassEntry struct {
	Schema int               `json:"schema"`
	Kind   string            `json:"kind"`
	Head   string            `json:"head"`
	Tree   string            `json:"tree"`
	Base   string            `json:"base"`
	Parts  map[string]string `json:"parts"`
	Time   time.Time         `json:"time"`
	// Findings are what the gate printed without failing; a gate the pass
	// answers prints them again.
	Findings string `json:"findings,omitempty"`
	// IgnoredSources: the tree had sources git ignores when the gate started
	// or ended, so the pass proves nothing to an install.
	IgnoredSources bool `json:"ignored_sources,omitempty"`
	// LeftFiles: files git ignores were in the checkout after the gate. A clone
	// that takes the pass lacks them.
	LeftFiles bool `json:"left_files,omitempty"`
}

func (p gatePassEntry) isFullGate() bool { return p.Schema == 1 && p.Kind == "full-gate" }

// fresh reports whether the pass still stands for a gate.
func (p gatePassEntry) fresh(now time.Time) bool {
	return now.Sub(p.Time) <= gatePassAge && !p.Time.After(now.Add(gatePassSkew))
}

// provesInstall reports whether an install may take the pass; ignored says that
// the tree it builds in has sources git ignores now.
func (p gatePassEntry) provesInstall(ignored bool) bool { return !p.IgnoredSources && !ignored }

var gatePassKeyHook func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error)

func passDir() (string, error) {
	d, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the user cache directory: %w", err)
	}
	return filepath.Join(d, "graft", "gate-pass"), nil
}

func gatePassKey(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, configBytes []byte) (string, map[string]string, error) {
	return gatePassKeyForRoot(ctx, repo, cfg, r, base, configBytes, repo.Root)
}

// A merge prepares a key for the checkout it will advance. It can only
// publish it if recomputing the whole key there gives the same result.
func gatePassKeyForRoot(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, configBytes []byte, root string) (string, map[string]string, error) {
	if gatePassKeyHook != nil {
		return gatePassKeyHook(ctx, repo, cfg, r, base, configBytes)
	}
	head, err := repo.Git("rev-parse", "HEAD^{tree}")
	if err != nil {
		return "", nil, err
	}
	goValues, err := gateGoEnv(ctx, repo.Root, root)
	if err != nil {
		return "", nil, err
	}
	parts := map[string]string{}
	parts["tree"] = hashGatePart(strings.TrimSpace(head))
	parts["base"] = hashGatePart(base)
	parts["config"] = hashGatePart(string(configBytes))
	stableGoEnv, err := json.Marshal(goValues)
	if err != nil {
		return "", nil, fmt.Errorf("encoding stable go env: %w", err)
	}
	var envFields []string
	for _, name := range slices.Sorted(maps.Keys(cfg.GoVet.Env)) {
		envFields = append(envFields, name, cfg.GoVet.Env[name])
	}
	if goValues["CGO_ENABLED"] == "1" {
		// CC may carry arguments or a wrapper: ccache gcc.
		value, _ := goValues["CC"].(string)
		cc := append(strings.Fields(value), "--version")
		cmd := exec.CommandContext(ctx, cc[0], cc[1:]...)
		cmd.Dir = repo.Root
		v, err := cmd.Output()
		if err != nil {
			return "", nil, fmt.Errorf("%s: %w", strings.Join(cc, " "), err)
		}
		envFields = append(envFields, strings.SplitN(string(v), "\n", 2)[0])
	}
	parts["env"] = hashGatePart(append([]string{root, string(stableGoEnv)}, envFields...)...)
	toolFields := []string{r.GraftVersion}
	if cfg.Staticcheck.Enabled {
		toolFields, err = appendToolVersion(ctx, repo.Root, toolFields, "staticcheck", "-version")
		if err != nil {
			return "", nil, err
		}
	}
	// Lex is a built-in gate check activated by generated Markdown headers,
	// which are independent of the config text. Include its version for every
	// pass key so a header added in a future tree cannot reuse an old result.
	// Without lex a gate that needs it fails and keeps no pass.
	if _, err := exec.LookPath("lex"); errors.Is(err, exec.ErrNotFound) {
		toolFields = append(toolFields, "no lex")
	} else if toolFields, err = appendToolVersion(ctx, repo.Root, toolFields, "lex", "--version"); err != nil {
		return "", nil, err
	}
	if r.GraftVersion == "" {
		return "", nil, fmt.Errorf("missing graft version")
	}
	parts["tools"] = hashGatePart(toolFields...)
	parts["inputs"], err = gateInputsDigest(ctx, r)
	if err != nil {
		return "", nil, err
	}
	// The same of the commit alone: without the checkout and the base.
	goValues["GOMOD"] = ""
	if stableGoEnv, err = json.Marshal(goValues); err != nil {
		return "", nil, fmt.Errorf("encoding stable go env: %w", err)
	}
	commitEnv := hashGatePart(append([]string{string(stableGoEnv)}, envFields...)...)
	parts[commitPart] = hashGatePart(parts["tree"], parts["config"], commitEnv, parts["tools"], parts["inputs"])
	h := sha256.New()
	for _, name := range []string{"tree", "base", "config", "env", "tools", "inputs"} {
		fmt.Fprintf(h, "%d:%s\n%d:%s\n", len(name), name, len(parts[name]), parts[name])
	}
	return hex.EncodeToString(h.Sum(nil)), parts, nil
}

// gateGoEnv is the Go environment of a gate in dir as the key of root holds
// it: without what changes no verdict.
func gateGoEnv(ctx context.Context, dir, root string) (map[string]any, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go env -json: %w", err)
	}
	var values map[string]any
	if err := json.Unmarshal(out, &values); err != nil {
		return nil, fmt.Errorf("decoding go env -json: %w", err)
	}
	// Hash the complete Go environment so settings such as GOPATH cannot be
	// missed. GOGCCFLAGS and GOTMPDIR can contain per-invocation temporary
	// paths, so omit only those unstable fields.
	delete(values, "GOGCCFLAGS")
	delete(values, "GOTMPDIR")
	// How many packages build at once changes no verdict.
	if flags, ok := values["GOFLAGS"].(string); ok {
		if values["GOFLAGS"], err = tasks.WithoutGoP(flags); err != nil {
			return nil, fmt.Errorf("reading GOFLAGS: %w", err)
		}
	}
	if root != dir && values["GOMOD"] == filepath.Join(dir, "go.mod") {
		values["GOMOD"] = filepath.Join(root, "go.mod")
	}
	return values, nil
}

func hashGatePart(fields ...string) string {
	h := sha256.New()
	for _, v := range fields {
		fmt.Fprintf(h, "%d:%s\n", len(v), v)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func gateInputsDigest(ctx context.Context, r *tasks.Runner) (string, error) {
	var fields []string
	if err := r.GateInputs(ctx, func(values ...string) { fields = append(fields, values...) }); err != nil {
		return "", err
	}
	return hashGatePart(fields...), nil
}

func appendToolVersion(ctx context.Context, root string, fields []string, tool, flag string) ([]string, error) {
	cmd := exec.CommandContext(ctx, tool, flag)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", tool, flag, err)
	}
	return append(fields, strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]), nil
}

func gatePassEligible(ctx context.Context, repo *gitx.Repo) error {
	status, err := repo.Git("status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return fmt.Errorf("git status: %w", err)
	}
	if status != "" {
		return fmt.Errorf("%w: working tree is dirty", errGatePassIneligible)
	}
	hidden, err := hiddenTrackedPaths(repo)
	if err != nil {
		return fmt.Errorf("listing files hidden by index flags: %w", err)
	}
	if len(hidden) != 0 {
		return fmt.Errorf("%w: git status does not look at %s", errGatePassIneligible, displayName(hidden[0]))
	}
	if err := goEnvironmentEligible(ctx, repo); err != nil {
		return err
	}
	if err := trackedGoModulesEligible(repo); err != nil {
		return err
	}
	return trackedSymlinksEligible(repo)
}

func goEnvironmentEligible(ctx context.Context, repo *gitx.Repo) error {
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOWORK", "GOFLAGS")
	cmd.Dir = repo.Root
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go env -json GOWORK GOFLAGS: %w", err)
	}
	var goValues map[string]string
	if err := json.Unmarshal(out, &goValues); err != nil {
		return fmt.Errorf("decoding go env GOWORK GOFLAGS: %w", err)
	}
	if work := goValues["GOWORK"]; work != "" && work != "off" {
		return fmt.Errorf("%w: GOWORK is active", errGatePassIneligible)
	}
	flags := strings.FieldsSeq(goValues["GOFLAGS"])
	for flag := range flags {
		if flag == "-overlay" || strings.HasPrefix(flag, "-overlay=") || flag == "-modfile" || strings.HasPrefix(flag, "-modfile=") {
			return fmt.Errorf("%w: GOFLAGS uses -overlay or -modfile", errGatePassIneligible)
		}
	}
	return nil
}

func trackedGoModulesEligible(repo *gitx.Repo) error {
	mods, err := repo.Git("ls-files", "-z", "--", "**/go.mod", "go.mod")
	if err != nil {
		return fmt.Errorf("listing go.mod files: %w", err)
	}
	for name := range strings.SplitSeq(mods, "\x00") {
		if name == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(repo.Root, filepath.FromSlash(name)))
		if err != nil {
			return fmt.Errorf("reading %s: %w", name, err)
		}
		if err := checkLocalReplaces(repo.Root, filepath.Dir(filepath.Join(repo.Root, filepath.FromSlash(name))), string(data)); err != nil {
			return err
		}
	}
	return nil
}

func trackedSymlinksEligible(repo *gitx.Repo) error {
	links, err := repo.Git("ls-files", "-s", "-z")
	if err != nil {
		return fmt.Errorf("listing tracked files: %w", err)
	}
	root, err := filepath.EvalSymlinks(repo.Root)
	if err != nil {
		return fmt.Errorf("resolving repository root: %w", err)
	}
	return checkTrackedSymlinkTargets(root, repo.Root, links)
}

func checkTrackedSymlinkTargets(root, repoRoot, links string) error {
	for rec := range strings.SplitSeq(links, "\x00") {
		if rec == "" {
			continue
		}
		meta, name, ok := strings.Cut(rec, "\t")
		if !ok || !strings.HasPrefix(meta, "120000 ") {
			continue
		}
		target, err := os.Readlink(filepath.Join(repoRoot, filepath.FromSlash(name)))
		if err != nil {
			return fmt.Errorf("reading symlink %s: %w", name, err)
		}
		resolved := target
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(filepath.Dir(filepath.Join(root, filepath.FromSlash(name))), resolved)
		}
		resolved, err = filepath.EvalSymlinks(resolved)
		if err != nil {
			return fmt.Errorf("resolving tracked symlink %s: %w", name, err)
		}
		rel, err := filepath.Rel(root, resolved)
		if err != nil {
			return fmt.Errorf("checking tracked symlink %s: %w", name, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: tracked symlink %s points outside the repository", errGatePassIneligible, name)
		}
	}
	return nil
}

func checkLocalReplaces(root, dir, data string) error {
	parsed, err := modfile.Parse(filepath.Join(dir, "go.mod"), []byte(data), nil)
	if err != nil {
		return fmt.Errorf("parsing go.mod in %s: %w", dir, err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolving repository root: %w", err)
	}
	for _, replacement := range parsed.Replace {
		if replacement.New.Version != "" || (!filepath.IsAbs(replacement.New.Path) && !strings.HasPrefix(replacement.New.Path, ".")) {
			continue
		}
		resolved := replacement.New.Path
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(dir, filepath.FromSlash(resolved))
		}
		resolved, err = filepath.EvalSymlinks(resolved)
		if err != nil {
			return fmt.Errorf("resolving replace target %s: %w", replacement.New.Path, err)
		}
		rel, err := filepath.Rel(root, resolved)
		if err != nil {
			return fmt.Errorf("checking replace target %s: %w", replacement.New.Path, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: replace target %s is outside the repository", errGatePassIneligible, replacement.New.Path)
		}
	}
	return nil
}

func lookupGatePass(dir, key, tree, base string, now time.Time) (gatePassEntry, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, key+".json"))
	if os.IsNotExist(err) {
		return gatePassEntry{}, false, nil
	}
	if err != nil {
		return gatePassEntry{}, false, fmt.Errorf("reading gate pass: %w", err)
	}
	p, valid := decodeGatePass(data)
	if !valid {
		return gatePassEntry{}, false, nil
	}
	if !p.isFullGate() || p.Tree != tree || p.Base != base || !p.fresh(now) {
		return gatePassEntry{}, false, nil
	}
	return p, true, nil
}

// decodeGatePass reads a record; one that is broken or lacks a part of a pass
// is a miss.
func decodeGatePass(data []byte) (gatePassEntry, bool) {
	var p gatePassEntry
	if err := json.Unmarshal(data, &p); err != nil { //nolint:error-masked-as-false-bool // A malformed pass record is a cache miss by contract.
		return gatePassEntry{}, false
	}
	return p, p.Head != "" && p.Tree != "" && p.Base != "" && !p.Time.IsZero()
}

func storeGatePass(dir, key string, p gatePassEntry) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating gate pass directory: %w", err)
	}
	b, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encoding gate pass: %w", err)
	}
	if err := atomicfile.WriteSync(filepath.Join(dir, key+".json"), b, 0o600); err != nil {
		return fmt.Errorf("writing gate pass: %w", err)
	}
	return nil
}

type gatePassState struct {
	root                 string // the checkout the keys name, see gatePassKeyForRoot
	key, dir, head, tree string
	config               []byte
	parts                map[string]string // of the key
	install              bool              // the pass is for an install from this tree
	// commitKey is the part commitPart of the key; ofCommit says that a pass of
	// the commit will do, commitOnly that the checkout goes after this run.
	commitKey            string
	ofCommit, commitOnly bool
}

// Only a clean checkout can use its commit as a content key. A build
// directory or a ticket journal need not be present in a disposable
// worktree, but an ignored source can change the program being checked.
// An unclean checkout gives an empty head and no error.
func cleanGateHead(repo *gitx.Repo, cfg *config.Config) (string, error) {
	dirty, err := repo.ChangedFilesIncludingSubmodules()
	if err != nil {
		return "", fmt.Errorf("listing changed files: %w", err)
	}
	if len(dirty) != 0 {
		return "", nil
	}
	return cleanGateHeadAfterStatus(repo, cfg)
}

func cleanGateHeadAfterStatus(repo *gitx.Repo, cfg *config.Config) (string, error) {
	hidden, err := hiddenTrackedPaths(repo)
	if err != nil {
		return "", fmt.Errorf("listing files hidden by index flags: %w", err)
	}
	if len(hidden) != 0 {
		return "", nil
	}
	ignored, err := hasIgnoredSources(repo, cfg)
	if err != nil || ignored {
		return "", err
	}
	return headCommit(repo)
}

func headCommit(repo *gitx.Repo) (string, error) {
	head, err := repo.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolving HEAD: %w", err)
	}
	return strings.TrimSpace(head), nil
}

// hasIgnoredSources reports whether the work tree has sources git ignores.
func hasIgnoredSources(repo *gitx.Repo, cfg *config.Config) (bool, error) {
	files, err := repo.IgnoredSources(cfg.Checks.IgnoredSources.Extensions)
	return len(files) > 0, err
}

// ticketPath reports whether path is a ticket or a folder of tickets: the open
// ones and the closed ones tk moved to the archive.
func ticketPath(path string) bool {
	for _, dir := range []string{"docs/tasks", "docs/tasks-archive"} {
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}

func gateStatsHead(repo *gitx.Repo, cfg *config.Config) (string, error) {
	dirty, err := repo.ChangedFilesIncludingSubmodules()
	if err != nil {
		return "", fmt.Errorf("listing changed files: %w", err)
	}
	for _, path := range dirty {
		if !ticketPath(path) {
			return "", nil
		}
	}
	head, err := cleanGateHeadAfterStatus(repo, cfg)
	if err != nil {
		return "", err
	}
	return head, nil
}

// leftIgnoredFiles reports whether a gate left files git ignores in the clean
// checkout it ran in: a task after it may read them.
func leftIgnoredFiles(repo *gitx.Repo) (bool, error) {
	files, err := repo.GitStrict("ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return false, fmt.Errorf("listing the gate's outputs: %w", err)
	}
	return files != "", nil
}

func hiddenTrackedPaths(repo *gitx.Repo) ([]string, error) {
	entries, err := repo.Git("ls-files", "-v", "-z")
	if err != nil {
		return nil, err
	}
	return hiddenEntries(entries), nil
}

// hiddenEntries takes from git ls-files -v -z the files git status omits: S is
// skip-worktree, a small letter assume-unchanged, s both.
func hiddenEntries(listing string) []string {
	var hidden []string
	for entry := range strings.SplitSeq(listing, "\x00") {
		if len(entry) > 2 && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
			hidden = append(hidden, entry[2:])
		}
	}
	return hidden
}

func (a *App) cachedGate(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, use gateUse, run func() error) error {
	state, err := prepareGatePass(ctx, repo, cfg, r, base, repo.Root)
	if err != nil {
		if !errors.Is(err, errGatePassIneligible) {
			a.passNotUsed(err)
		}
		return run()
	}
	state.install = use == gateOfInstall
	state.ofCommit = use == gateOfRelease
	lk, err := lock.Acquire(ctx, filepath.Join(state.dir, state.key+".lock"), cfg.Lock.Timeout, "graft gate pass", a.Stderr)
	if err != nil {
		a.passNotUsed(err)
		return a.runDropping(ctx, state, run)
	}
	defer lk.Release()
	if err := validateGatePassState(ctx, repo, cfg, r, base, state); err != nil {
		if errors.Is(err, errGatePassRestart) {
			return err
		}
		a.passNotUsed(err)
		return a.runDropping(ctx, state, run)
	}
	return a.runWithGatePass(ctx, repo, cfg, r, base, state, run)
}

func prepareGatePass(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base, root string) (gatePassState, error) {
	if err := gatePassEligible(ctx, repo); err != nil {
		return gatePassState{}, err
	}
	configBytes, err := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if err != nil {
		return gatePassState{}, fmt.Errorf("reading .graft.yaml: %w", err)
	}
	head, err := repo.Git("rev-parse", "HEAD")
	if err != nil {
		return gatePassState{}, fmt.Errorf("reading HEAD: %w", err)
	}
	key, parts, err := gatePassKeyForRoot(ctx, repo, cfg, r, base, configBytes, root)
	if err != nil {
		return gatePassState{}, fmt.Errorf("calculating gate pass key: %w", err)
	}
	dir, err := passDir()
	if err != nil {
		return gatePassState{}, err
	}
	tree, err := repo.Git("rev-parse", "HEAD^{tree}")
	if err != nil {
		return gatePassState{}, fmt.Errorf("reading HEAD tree: %w", err)
	}
	return gatePassState{root: root, key: key, dir: dir, head: strings.TrimSpace(head), tree: strings.TrimSpace(tree), config: configBytes, parts: parts, commitKey: parts[commitPart]}, nil
}

func validateGatePassState(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, state gatePassState) error {
	if err := gatePassEligible(ctx, repo); err != nil {
		if errors.Is(err, errGatePassIneligible) {
			return errGatePassRestart
		}
		return fmt.Errorf("checking pass eligibility: %w", err)
	}
	head, err := repo.Git("rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("checking HEAD: %w", err)
	}
	configBytes, err := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if err != nil {
		return fmt.Errorf("checking .graft.yaml: %w", err)
	}
	key, _, err := gatePassKeyForRoot(ctx, repo, cfg, r, base, configBytes, state.root)
	if err != nil {
		return fmt.Errorf("rechecking gate pass key: %w", err)
	}
	currentBase, _ := gateBase(repo, cfg, "")
	if strings.TrimSpace(head) != state.head || string(configBytes) != string(state.config) || key != state.key || currentBase != base {
		return errGatePassRestart
	}
	return nil
}

func (a *App) runWithGatePass(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, state gatePassState, run func() error) error {
	var p gatePassEntry
	var ok bool
	var err error
	if !a.NoCache && !a.NoCacheEnv {
		if p, ok, err = lookupGatePass(state.dir, state.key, state.tree, base, time.Now()); err != nil {
			a.passNotUsed(err)
			return a.runDropping(ctx, state, run)
		}
	}
	if ok && !state.install {
		a.writeGatePassHit(state.root, p, state.head)
		return nil
	}
	ignored, err := hasIgnoredSources(repo, cfg)
	if err != nil {
		a.passNotUsed(err)
		return a.runDropping(ctx, state, run)
	}
	if ok && p.provesInstall(ignored) {
		a.writeGatePassHit(state.root, p, state.head)
		return nil
	}
	if state.ofCommit && !a.NoCache && !a.NoCacheEnv {
		if p, ok, err = lookupCommitPass(repo, state, base, time.Now()); err != nil {
			a.passNotUsed(err)
			return a.runDropping(ctx, state, run)
		}
		if ok {
			a.writeGatePassHit(state.root, p, state.head)
			return nil
		}
	}
	if err := removeGatePass(state.dir, state.key); err != nil {
		a.passNotUsed(err)
		return a.runDropping(ctx, state, run)
	}
	return a.runAndKeep(ctx, repo, cfg, r, base, state, ignored, run)
}

// runAndKeep runs the gate and keeps its pass; ignored says that the tree has
// sources git ignores.
func (a *App) runAndKeep(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, state gatePassState, ignored bool, run func() error) error {
	if err := a.runDropping(ctx, state, run); err != nil {
		return err
	}
	if a.NoCache || a.NoCacheEnv {
		return nil
	}
	a.keepGatePass(ctx, repo, cfg, r, base, state, r.GateFindings(), ignored)
	return nil
}

// runDropping runs the gate and takes the passes of the commit back when it is
// red.
func (a *App) runDropping(ctx context.Context, state gatePassState, run func() error) error {
	err := run()
	a.dropAfterRed(ctx, state, err)
	return err
}

// dropAfterRed takes the passes of the commit back when its gate ended with
// err: a cancelled gate and one to begin again say nothing about the commit.
func (a *App) dropAfterRed(ctx context.Context, state gatePassState, err error) {
	if err == nil || ctx.Err() != nil || errors.Is(err, errGatePassRestart) {
		return
	}
	if err := dropCommitPasses(state); err != nil {
		a.passNotUsed(err)
	}
}

func removeGatePass(dir, key string) error {
	if err := os.Remove(filepath.Join(dir, key+".json")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing old gate pass: %w", err)
	}
	return nil
}

func (a *App) writeGatePassHit(project string, p gatePassEntry, head string) {
	progress.Printf(a.Stderr, "graft: gate: passed on this tree %s, skipped (cache; --no-cache runs it)\n", p.Time.Local().Format("2006-01-02 15:04"))
	if p.Findings != "" {
		fmt.Fprint(a.Stdout, p.Findings)
	}
	if a.stats != nil {
		a.stats.Write(stats.CacheHitRecord(time.Now(), project, head))
	}
}

// keepGatePass stores the pass of a gate; ignored says that the tree had sources
// git ignores when it started.
func (a *App) keepGatePass(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, state gatePassState, findings string, ignored bool) {
	status, err := repo.Git("status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		a.passNotKept(fmt.Errorf("checking final working tree: %w", err))
		return
	}
	if status != "" {
		return
	}
	head, err := repo.Git("rev-parse", "HEAD")
	if err != nil {
		a.passNotKept(fmt.Errorf("checking final HEAD: %w", err))
		return
	}
	if strings.TrimSpace(head) != state.head {
		return
	}
	configBytes, err := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if err != nil {
		a.passNotKept(fmt.Errorf("reading final .graft.yaml: %w", err))
		return
	}
	if string(configBytes) != string(state.config) {
		return
	}
	key, parts, err := gatePassKeyForRoot(ctx, repo, cfg, r, base, configBytes, state.root)
	if err != nil {
		a.passNotKept(fmt.Errorf("rechecking final gate pass key: %w", err))
		return
	}
	if key != state.key {
		a.passNotKept(fmt.Errorf("%s changed while it ran", changedGateParts(state.parts, parts)))
		return
	}
	now, err := hasIgnoredSources(repo, cfg)
	if err != nil {
		a.passNotKept(err)
		return
	}
	p := gatePassEntry{Schema: 1, Kind: "full-gate", Head: state.head, Tree: state.tree, Base: base, Parts: parts, Time: time.Now(), Findings: findings, IgnoredSources: ignored || now}
	if p.LeftFiles, err = leftIgnoredFiles(repo); err != nil {
		a.passNotKept(err)
		return
	}
	if state.commitKey != "" && !p.IgnoredSources {
		if err := storeCommitPass(state, p); err != nil {
			a.passNotKept(err)
		}
	}
	// The next clone would lack what this gate generated.
	if state.commitOnly || repo.Root != state.root && p.LeftFiles {
		return
	}
	if err := storeGatePass(state.dir, state.key, p); err != nil {
		a.passNotKept(err)
	}
}

func (a *App) passNotUsed(err error) {
	fmt.Fprintf(a.Stderr, "graft: gate: pass not used: %v\n", err)
}

// changedGateParts names what differs between the keys of a gate at its start
// and at its end.
func changedGateParts(before, after map[string]string) string {
	names := map[string]string{"tools": "the version of a tool", "env": "the environment of Go", "inputs": "an input of a task"}
	var changed []string
	for _, part := range slices.Sorted(maps.Keys(after)) {
		if old, had := before[part]; part == commitPart || had && old == after[part] {
			continue
		}
		name := names[part]
		if name == "" {
			name = "the " + part
		}
		changed = append(changed, name)
	}
	return strings.Join(changed, ", ")
}

func (a *App) passNotKept(err error) {
	fmt.Fprintf(a.Stderr, "graft: gate: passed, but the pass is not kept: %v\n", err)
}
