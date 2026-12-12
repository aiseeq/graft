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
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"golang.org/x/mod/modfile"
)

const gatePassAge = 12 * time.Hour

var errGatePassIneligible = errors.New("gate pass is not applicable")
var errGatePassRestart = errors.New("gate pass state changed while waiting for its lock")

type gatePassEntry struct {
	Schema int               `json:"schema"`
	Kind   string            `json:"kind"`
	Head   string            `json:"head"`
	Tree   string            `json:"tree"`
	Base   string            `json:"base"`
	Parts  map[string]string `json:"parts"`
	Passed bool              `json:"passed"`
	Time   time.Time         `json:"time"`
}

var gatePassKeyHook func(context.Context, *gitx.Repo, *config.Config, *tasks.Runner, string, []byte) (string, map[string]string, error)
var gatePassAfterLookupHook func()

func passDir() (string, error) {
	d, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the user cache directory: %w", err)
	}
	return filepath.Join(d, "graft", "gate-pass"), nil
}

func gatePassKey(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, configBytes []byte) (string, map[string]string, error) {
	if gatePassKeyHook != nil {
		return gatePassKeyHook(ctx, repo, cfg, r, base, configBytes)
	}
	tree, err := repo.WorkTreeID()
	if err != nil {
		return "", nil, err
	}
	goEnvCmd := exec.CommandContext(ctx, "go", "env", "-json")
	goEnvCmd.Dir = repo.Root
	goEnv, err := goEnvCmd.Output()
	if err != nil {
		return "", nil, fmt.Errorf("go env -json: %w", err)
	}
	parts := map[string]string{}
	hashPart := func(fields ...string) string {
		h := sha256.New()
		for _, v := range fields {
			fmt.Fprintf(h, "%d:%s\n", len(v), v)
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	parts["tree"] = tree
	parts["base"] = hashPart(base)
	parts["config"] = hashPart(string(configBytes))
	var goValues map[string]any
	if err := json.Unmarshal(goEnv, &goValues); err != nil {
		return "", nil, fmt.Errorf("decoding go env -json: %w", err)
	}
	// Hash the complete Go environment so settings such as GOPATH cannot be
	// missed. GOGCCFLAGS and GOTMPDIR can contain per-invocation temporary
	// paths, so omit only those unstable fields.
	delete(goValues, "GOGCCFLAGS")
	delete(goValues, "GOTMPDIR")
	delete(goValues, "GOMOD")
	delete(goValues, "GOWORK")
	if flags, ok := goValues["GOFLAGS"].(string); ok {
		goValues["GOFLAGS"] = normalizeGoFlags(flags)
	}
	stableGoEnv, err := json.Marshal(goValues)
	if err != nil {
		return "", nil, fmt.Errorf("encoding stable go env: %w", err)
	}
	envFields := []string{string(stableGoEnv)}
	for _, name := range slices.Sorted(maps.Keys(cfg.GoVet.Env)) {
		envFields = append(envFields, name, cfg.GoVet.Env[name])
	}
	if goValues["CGO_ENABLED"] == "1" {
		cc := exec.CommandContext(ctx, "go", "env", "CC")
		cc.Dir = repo.Root
		out, err := cc.Output()
		if err != nil {
			return "", nil, fmt.Errorf("go env CC: %w", err)
		}
		cmd := exec.CommandContext(ctx, strings.TrimSpace(string(out)), "--version")
		cmd.Dir = repo.Root
		v, err := cmd.Output()
		if err != nil {
			return "", nil, fmt.Errorf("%s --version: %w", strings.TrimSpace(string(out)), err)
		}
		envFields = append(envFields, strings.SplitN(string(v), "\n", 2)[0])
	}
	parts["env"] = hashPart(envFields...)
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
	toolFields, err = appendToolVersion(ctx, repo.Root, toolFields, "lex", "--version")
	if err != nil {
		return "", nil, err
	}
	for _, name := range gateExecutableNames(cfg) {
		path := name
		var err error
		if !filepath.IsAbs(path) {
			path, err = exec.LookPath(name)
		}
		if err != nil {
			return "", nil, fmt.Errorf("finding gate executable %s: %w", name, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", nil, fmt.Errorf("stat gate executable %s: %w", name, err)
		}
		toolFields = append(toolFields, name, path, strconv.FormatInt(info.Size(), 10), strconv.FormatInt(info.ModTime().UnixNano(), 10))
	}
	if len(toolFields) == 0 || toolFields[0] == "" {
		return "", nil, fmt.Errorf("missing graft version")
	}
	parts["tools"] = hashPart(toolFields...)
	inputFields := []string{}
	if err := r.GateInputs(ctx, func(fields ...string) { inputFields = append(inputFields, fields...) }); err != nil {
		return "", nil, err
	}
	parts["inputs"] = hashPart(inputFields...)
	h := sha256.New()
	for _, name := range []string{"tree", "base", "config", "env", "tools", "inputs"} {
		fmt.Fprintf(h, "%d:%s\n%d:%s\n", len(name), name, len(parts[name]), parts[name])
	}
	return hex.EncodeToString(h.Sum(nil)), parts, nil
}

func gateExecutableNames(cfg *config.Config) []string {
	seen := map[string]bool{}
	visited := map[string]bool{}
	var names []string
	var visitTask func(string)
	var visit func([]config.Step)
	visitTask = func(taskName string) {
		if taskName == "" || visited[taskName] {
			return
		}
		visited[taskName] = true
		if task, ok := cfg.Tasks[taskName]; ok && task != nil {
			visit(task.Run)
			for _, dep := range task.Deps {
				visitTask(dep)
			}
		}
	}
	visit = func(steps []config.Step) {
		for _, step := range steps {
			if len(step.Argv) > 0 && !seen[step.Argv[0]] {
				seen[step.Argv[0]] = true
				names = append(names, step.Argv[0])
			}
			visitTask(step.Task)
		}
	}
	visit(cfg.Gate)
	return names
}

func normalizeGoFlags(flags string) string {
	fields := strings.Fields(flags)
	kept := fields[:0]
	for i := 0; i < len(fields); i++ {
		if strings.HasPrefix(fields[i], "-p=") {
			continue
		}
		if fields[i] == "-p" && i+1 < len(fields) {
			i++
			continue
		}
		kept = append(kept, fields[i])
	}
	return strings.Join(kept, " ")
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

func gatePassEligible(ctx context.Context, repo *gitx.Repo, cfg *config.Config) error {
	hasGo, err := hasGoInputs(repo)
	if err != nil {
		return err
	}
	hasModules, err := hasGoModules(repo)
	if err != nil {
		return err
	}
	if err := goEnvironmentEligible(ctx, repo, hasGo); err != nil {
		return err
	}
	if hasGo || hasModules {
		if err := trackedGoModulesEligible(repo); err != nil {
			return err
		}
	}
	for _, check := range []func(*gitx.Repo) error{workTreeLinksEligible, indexFlagsEligible, filtersEligible} {
		if err := check(repo); err != nil {
			return err
		}
	}
	ignored, err := passGit(repo, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
	if err != nil {
		return fmt.Errorf("listing ignored files: %w", err)
	}
	for name := range strings.SplitSeq(ignored, "\x00") {
		if name == "" {
			continue
		}
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
		if slices.Contains(cfg.Checks.IgnoredSources.Extensions, ext) {
			return fmt.Errorf("%w: ignored source %s", errGatePassIneligible, name)
		}
	}
	return nil
}

func hasGoInputs(repo *gitx.Repo) (bool, error) {
	paths, err := passGit(repo, "ls-files", "-z", "--cached", "--others", "--", "*.go", "**/*.go", "go.work", "**/go.work")
	if err != nil {
		return false, fmt.Errorf("listing Go sources and workspaces: %w", err)
	}
	return paths != "", nil
}

func hasGoModules(repo *gitx.Repo) (bool, error) {
	paths, err := passGit(repo, "ls-files", "-z", "--cached", "--others", "--", "go.mod", "**/go.mod")
	if err != nil {
		return false, fmt.Errorf("listing Go modules: %w", err)
	}
	for name := range strings.SplitSeq(paths, "\x00") {
		if name == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(repo.Root, filepath.FromSlash(name))); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, fmt.Errorf("checking Go module %s: %w", name, err)
		}
	}
	return false, nil
}

func indexFlagsEligible(repo *gitx.Repo) error {
	out, err := passGit(repo, "ls-files", "-v", "-z")
	if err != nil {
		return fmt.Errorf("listing index flags: %w", err)
	}
	for rec := range strings.SplitSeq(out, "\x00") {
		if len(rec) > 1 && (rec[0] == 'S' || rec[0] >= 'a' && rec[0] <= 'z') {
			return fmt.Errorf("%w: index has skip-worktree or assume-unchanged entries", errGatePassIneligible)
		}
	}
	sparse, err := passGit(repo, "config", "--bool", "--get", "core.sparseCheckout")
	if err == nil && strings.TrimSpace(sparse) == "true" {
		return fmt.Errorf("%w: sparse checkout is active", errGatePassIneligible)
	}
	if err != nil && gitx.ExitCode(err) != 1 {
		return fmt.Errorf("reading sparse checkout setting: %w", err)
	}
	return nil
}

func workTreeLinksEligible(repo *gitx.Repo) error {
	entries, err := repo.WorkTreeEntries()
	if err != nil {
		return fmt.Errorf("listing work tree entries: %w", err)
	}
	return linksEligible(repo, entries)
}

func gitlinksEligible(repo *gitx.Repo) error {
	entries, err := repo.WorkTreeEntries()
	if err != nil {
		return fmt.Errorf("listing work tree entries: %w", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry, "160000 ") {
			return fmt.Errorf("%w: gitlink is present", errGatePassIneligible)
		}
	}
	return nil
}

func linksEligible(repo *gitx.Repo, entries map[string]string) error {
	for _, entry := range entries {
		if strings.HasPrefix(entry, "160000 ") {
			return fmt.Errorf("%w: gitlink is present", errGatePassIneligible)
		}
	}
	root, err := filepath.EvalSymlinks(repo.Root)
	if err != nil {
		return fmt.Errorf("resolving repository root: %w", err)
	}
	for name, entry := range entries {
		if strings.HasPrefix(entry, "120000 ") {
			if err := checkWorkTreeSymlink(root, repo.Root, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func trackedSymlinksEligible(repo *gitx.Repo) error {
	entries, err := repo.WorkTreeEntries()
	if err != nil {
		return fmt.Errorf("listing work tree entries: %w", err)
	}
	root, err := filepath.EvalSymlinks(repo.Root)
	if err != nil {
		return fmt.Errorf("resolving repository root: %w", err)
	}
	for name, entry := range entries {
		if strings.HasPrefix(entry, "120000 ") {
			if err := checkWorkTreeSymlink(root, repo.Root, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func filtersEligible(repo *gitx.Repo) error {
	paths, err := passGit(repo, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return fmt.Errorf("listing files for attributes: %w", err)
	}
	if paths == "" {
		return nil
	}
	out, err := gitx.InOther(repo.Root, strings.NewReader(paths), "check-attr", "-z", "--stdin", "filter", "ident")
	if err != nil {
		return fmt.Errorf("checking clean filters: %w", err)
	}
	fields := strings.Split(out, "\x00")
	for i := 2; i < len(fields); i += 3 {
		if fields[i] != "" && fields[i] != "unspecified" && fields[i] != "unset" {
			return fmt.Errorf("%w: filter or ident attribute is configured", errGatePassIneligible)
		}
	}
	return nil
}

func passGit(repo *gitx.Repo, args ...string) (string, error) {
	return gitx.InOtherStrict(repo.Root, args...)
}

func goEnvironmentEligible(ctx context.Context, repo *gitx.Repo, requireRootModule bool) error {
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOMOD", "GOWORK", "GOFLAGS")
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
	rootMod := filepath.Join(repo.Root, "go.mod")
	moduleFile := goValues["GOMOD"]
	if moduleFile == "" || moduleFile == os.DevNull {
		if requireRootModule {
			return fmt.Errorf("%w: repository has no root go.mod", errGatePassIneligible)
		}
	} else {
		rootModAbs, err := filepath.Abs(rootMod)
		if err != nil {
			return fmt.Errorf("resolving repository go.mod: %w", err)
		}
		moduleFileAbs, err := filepath.Abs(moduleFile)
		if err != nil {
			return fmt.Errorf("resolving active go.mod: %w", err)
		}
		if requireRootModule && filepath.Clean(rootModAbs) != filepath.Clean(moduleFileAbs) {
			return fmt.Errorf("%w: Go packages inherit a go.mod outside the repository", errGatePassIneligible)
		}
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
	mods, err := passGit(repo, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "**/go.mod", "go.mod")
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

func checkWorkTreeSymlink(root, repoRoot, name string) error {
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
		return fmt.Errorf("resolving symlink %s: %w", name, err)
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return fmt.Errorf("checking symlink %s: %w", name, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: symlink %s points outside the repository", errGatePassIneligible, name)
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
	if p.Schema != 2 || p.Kind != "full-gate" || !p.Passed || p.Tree != tree || p.Base != base || p.Time.IsZero() || now.Sub(p.Time) > gatePassAge || p.Time.After(now.Add(time.Minute)) {
		return gatePassEntry{}, false, nil
	}
	return p, true, nil
}

func decodeGatePass(data []byte) (gatePassEntry, bool) {
	if !json.Valid(data) {
		return gatePassEntry{}, false
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil { //nolint:error-masked-as-false-bool // A malformed pass record is a cache miss by contract.
		return gatePassEntry{}, false
	}
	fields, ok := raw.(map[string]any)
	if !ok {
		return gatePassEntry{}, false
	}
	passed, _ := fields["passed"].(bool)
	schema, ok := fields["schema"].(float64)
	if !ok {
		return gatePassEntry{}, false
	}
	kind, kindOK := fields["kind"].(string)
	head, headOK := fields["head"].(string)
	tree, treeOK := fields["tree"].(string)
	base, baseOK := fields["base"].(string)
	timestamp, timeOK := fields["time"].(string)
	if !kindOK || !headOK || !treeOK || !baseOK || !timeOK {
		return gatePassEntry{}, false
	}
	parsedTime, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil { //nolint:error-masked-as-false-bool // A pass with an invalid timestamp is an expired/malformed cache miss.
		return gatePassEntry{}, false
	}
	parts := map[string]string{}
	if rawParts, exists := fields["parts"]; exists {
		values, ok := rawParts.(map[string]any)
		if !ok {
			return gatePassEntry{}, false
		}
		for name, value := range values {
			part, ok := value.(string)
			if !ok {
				return gatePassEntry{}, false
			}
			parts[name] = part
		}
	}
	return gatePassEntry{Schema: int(schema), Kind: kind, Head: head, Tree: tree, Base: base, Parts: parts, Time: parsedTime, Passed: passed}, true
}

func storeGatePass(dir, key string, p gatePassEntry) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating gate pass directory: %w", err)
	}
	b, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encoding gate pass: %w", err)
	}
	f, err := os.CreateTemp(dir, key+".*.tmp")
	if err != nil {
		return fmt.Errorf("creating temporary gate pass: %w", err)
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("writing temporary gate pass: %w", err)
	}
	if err := os.Rename(name, filepath.Join(dir, key+".json")); err != nil {
		return fmt.Errorf("installing gate pass: %w", err)
	}
	return nil
}

type gatePassState struct {
	key, dir, head, tree string
	config               []byte
}

func (a *App) cachedGate(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, run func() error) error {
	state, err := prepareGatePass(ctx, repo, cfg, r, base)
	if err != nil {
		if !errors.Is(err, errGatePassIneligible) {
			a.passNotUsed(err)
			a.recordGatePass(repo, "miss")
		} else {
			a.recordGatePass(repo, "ineligible:"+ineligibleReason(err))
		}
		return run()
	}
	lk, err := lock.Acquire(ctx, filepath.Join(state.dir, state.key+".lock"), cfg.Lock.Timeout, "graft gate pass", a.Stderr)
	if err != nil {
		a.passNotUsed(err)
		started := time.Now()
		runErr := run()
		if runErr != nil {
			a.markGatePassFailure(state, base, started)
		}
		return runErr
	}
	defer lk.Release()
	return a.runWithGatePass(ctx, repo, cfg, r, base, state, run)
}

func prepareGatePass(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string) (gatePassState, error) {
	if err := gatePassEligible(ctx, repo, cfg); err != nil {
		return gatePassState{}, err
	}
	configBytes, err := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
	if err != nil {
		return gatePassState{}, fmt.Errorf("reading .graft.yaml: %w", err)
	}
	key, parts, err := gatePassKey(ctx, repo, cfg, r, base, configBytes)
	if err != nil {
		return gatePassState{}, fmt.Errorf("calculating gate pass key: %w", err)
	}
	dir, err := passDir()
	if err != nil {
		return gatePassState{}, err
	}
	head, _ := passGit(repo, "rev-parse", "HEAD")
	return gatePassState{key: key, dir: dir, head: strings.TrimSpace(head), tree: parts["tree"], config: configBytes}, nil
}

func (a *App) runWithGatePass(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, state gatePassState, run func() error) error {
	if !a.NoCache && !a.NoCacheEnv {
		p, ok, err := lookupGatePass(state.dir, state.key, state.tree, base, time.Now())
		if err != nil {
			a.passNotUsed(err)
			return run()
		}
		if ok {
			if gatePassAfterLookupHook != nil {
				gatePassAfterLookupHook()
			}
			if err := gatePassEligible(ctx, repo, cfg); err != nil {
				if !errors.Is(err, errGatePassIneligible) {
					a.passNotUsed(err)
				}
				return run()
			}
			configBytes, err := os.ReadFile(filepath.Join(repo.Root, ".graft.yaml"))
			if err != nil {
				a.passNotUsed(fmt.Errorf("reading final .graft.yaml: %w", err))
				return run()
			}
			key, parts, err := gatePassKey(ctx, repo, cfg, r, base, configBytes)
			if err != nil {
				a.passNotUsed(fmt.Errorf("rechecking gate pass key: %w", err))
				return run()
			}
			if key != state.key || parts["tree"] != state.tree || string(configBytes) != string(state.config) {
				return errGatePassRestart
			}
			markerLock, err := lock.Acquire(ctx, gatePassMarkerLockPath(state.dir, state.key), 0, "graft gate pass marker", a.Stderr)
			if err != nil {
				a.passNotUsed(fmt.Errorf("locking gate pass marker for hit: %w", err))
				return run()
			}
			latest, stillHit, readErr := lookupGatePass(state.dir, state.key, state.tree, base, time.Now())
			if readErr == nil && stillHit && latest.Time.Equal(p.Time) {
				a.writeGatePassHit(repo, latest)
				markerLock.Release()
				return nil
			}
			markerLock.Release()
			if readErr != nil {
				a.passNotUsed(readErr)
			}
			a.recordGatePass(repo, "miss")
			return run()
		}
		a.recordGatePass(repo, "miss")
	}
	if err := removeGatePass(state.dir, state.key); err != nil {
		a.passNotUsed(err)
		return run()
	}
	started := time.Now()
	if err := run(); err != nil {
		a.markGatePassFailure(state, base, started)
		return err
	}
	if r.GateUsedTaskCache() || a.NoCache || a.NoCacheEnv {
		return nil
	}
	a.keepGatePass(ctx, repo, cfg, r, base, state, started)
	return nil
}

func (a *App) markGatePassFailure(state gatePassState, base string, started time.Time) {
	failedAt := time.Now()
	p := gatePassEntry{Schema: 2, Kind: "full-gate", Tree: state.tree, Base: base, Parts: map[string]string{}, Time: failedAt, Passed: false}
	lk, err := lock.Acquire(context.Background(), gatePassMarkerLockPath(state.dir, state.key), 0, "graft gate pass marker", os.Stderr)
	if err != nil {
		a.passNotKept(fmt.Errorf("locking gate pass marker: %w", err))
		return
	}
	defer lk.Release()
	if data, err := os.ReadFile(filepath.Join(state.dir, state.key+".json")); err == nil {
		if previous, valid := decodeGatePass(data); valid && !previous.Passed && previous.Time.After(failedAt) {
			return
		}
	}
	if err := storeGatePass(state.dir, state.key, p); err != nil {
		a.passNotKept(err)
	}
}

func gatePassMarkerLockPath(dir, key string) string {
	return filepath.Join(dir, key+".marker.lock")
}

func removeGatePass(dir, key string) error {
	if err := os.Remove(filepath.Join(dir, key+".json")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing old gate pass: %w", err)
	}
	return nil
}

func (a *App) writeGatePassHit(repo *gitx.Repo, p gatePassEntry) {
	fmt.Fprintf(a.Stderr, "graft: gate: passed on this tree %s, skipped (cache; --no-cache runs it)\n", p.Time.Local().Format("2006-01-02 15:04"))
	if a.stats != nil {
		a.stats.Write(stats.CacheHitRecord(time.Now(), repo.Root))
	}
}

func (a *App) recordGatePass(repo *gitx.Repo, pass string) {
	if a.stats == nil {
		return
	}
	rec := stats.NewRecord(stats.KindCacheMiss)
	rec.Task = stats.GateTask
	rec.Project = repo.Root
	rec.Pass = pass
	rec.Time = time.Now()
	a.stats.Write(rec)
}

func ineligibleReason(err error) string {
	message := strings.TrimSpace(strings.TrimPrefix(err.Error(), errGatePassIneligible.Error()+":"))
	if message == "" {
		return "unknown"
	}
	return strings.Fields(message)[0]
}

func (a *App) keepGatePass(ctx context.Context, repo *gitx.Repo, cfg *config.Config, r *tasks.Runner, base string, state gatePassState, started time.Time) {
	if err := gatePassEligible(ctx, repo, cfg); err != nil {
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
	key, parts, err := gatePassKey(ctx, repo, cfg, r, base, configBytes)
	if err != nil {
		a.passNotKept(fmt.Errorf("rechecking final gate pass key: %w", err))
		return
	}
	if key != state.key {
		return
	}
	lk, err := lock.Acquire(ctx, gatePassMarkerLockPath(state.dir, state.key), 0, "graft gate pass marker", a.Stderr)
	if err != nil {
		a.passNotKept(fmt.Errorf("locking gate pass marker: %w", err))
		return
	}
	defer lk.Release()
	if old, err := os.ReadFile(filepath.Join(state.dir, state.key+".json")); err == nil {
		if prev, valid := decodeGatePass(old); valid && !prev.Passed && prev.Time.After(started) {
			return
		}
	}
	p := gatePassEntry{Schema: 2, Kind: "full-gate", Head: state.head, Tree: state.tree, Base: base, Parts: parts, Time: time.Now(), Passed: true}
	if err := storeGatePass(state.dir, state.key, p); err != nil {
		a.passNotKept(err)
	}
}

func (a *App) passNotUsed(err error) {
	fmt.Fprintf(a.Stderr, "graft: gate: pass not used: %v\n", err)
}

func (a *App) passNotKept(err error) {
	fmt.Fprintf(a.Stderr, "graft: gate: passed, but the pass is not kept: %v\n", err)
}
