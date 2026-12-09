package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/aiseeq/graft/v2/internal/version"
)

// NoCacheEnv set to 1 runs every task as if it had no cache, in graft
// processes started by the run too.
const NoCacheEnv = "GRAFT_NO_CACHE"

// cached looks the task up in the cache: a hit is reported and recorded.
// The key is returned to keep the pass of a run; an error means the task
// runs without the cache.
func (r *Runner) cached(ctx context.Context, name string, args []string) (key string, hit bool, err error) {
	var parts map[string]string
	if key, parts, err = r.cacheKey(ctx, name, args); err != nil {
		return "", false, err
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return "", false, err
	}
	e, ok, err := taskcache.Lookup(dir, key)
	if err != nil {
		return key, false, err
	}
	if !ok {
		if previous, found, err := taskcache.Previous(dir, r.Root, name); err != nil {
			return key, false, err
		} else if found {
			changed := taskcache.ChangedParts(previous.Parts, parts)
			outermost := name
			if len(r.frames) > 0 {
				outermost = r.frames[0].task
			}
			r.write(stats.CacheMiss(name, changed), stats.Usage{}, outermost)
		}
		return key, false, nil
	}
	fmt.Fprintf(r.Stderr, "graft: %s: passed on this tree %s, skipped (cache; --no-cache runs it)\n", name, e.Time.Local().Format("2006-01-02 15:04"))
	outermost := name
	if len(r.frames) > 0 {
		outermost = r.frames[0].task
	}
	use := stats.Usage{Wall: seconds(e.WallS), User: seconds(e.UserS), Sys: seconds(e.SysS)}
	record := r.recordForFrame(stats.KindCacheHit, &frame{task: name})
	r.write(record, use, outermost)
	return key, true, nil
}

// cacheProbe checks whether a task could be skipped without reporting or
// recording a cache hit. Admission checks use it before the task starts.
func (r *Runner) cacheProbe(ctx context.Context, name string, args []string, t *config.Task) (bool, error) {
	if t == nil || t.Cache == nil || r.NoCache || hasInstallInGraph(r.Config, name) {
		return false, nil
	}
	key, _, err := r.cacheKey(ctx, name, args)
	if err != nil {
		return false, err
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return false, err
	}
	_, hit, err := taskcache.Lookup(dir, key)
	return hit, err
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// keep stores the pass of a task run with its costs, unless what the key
// covers changed while it ran: the run then passed on something else.
func (r *Runner) keep(ctx context.Context, key, name string, args []string, use stats.Usage) {
	after, parts, err := r.cacheKey(ctx, name, args)
	if err == nil && after != key {
		fmt.Fprintf(r.Stderr, "graft: %s: passed, but the tree or its inputs changed while it ran: not kept in the cache\n", name)
		return
	}
	var dir string
	if err == nil {
		dir, err = taskcache.Dir()
	}
	if err == nil {
		err = taskcache.Store(dir, key, taskcache.Entry{Project: r.Root, Task: name, Time: time.Now(),
			WallS: use.Wall.Seconds(), UserS: use.User.Seconds(), SysS: use.Sys.Seconds(), Parts: parts})
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: passed, but the pass is not kept in the cache: %v\n", name, err)
	}
}

// cacheKey is the hash of everything the result of the task depends on: the
// work tree without cache_exclude, the version file and normalised sync files,
// the definition of the task with its deps and inner tasks, the values of
// their env and .env keys, the commit message in the gate when they name its
// file, the arguments, the cache inputs, and this graft. GRAFT_VERSION is left
// out: it changes with every commit.
func (r *Runner) cacheKey(ctx context.Context, name string, args []string) (string, map[string]string, error) {
	hashes := map[string]hash.Hash{"tree": sha256.New(), "definition": sha256.New(), "inputs": sha256.New(), "graft": sha256.New()}
	addTo := func(h hash.Hash, parts ...string) {
		for _, p := range parts {
			fmt.Fprintf(h, "%d:%s\n", len(p), p)
		}
	}
	addDefinition := func(p ...string) { addTo(hashes["definition"], p...) }
	addInputs := func(p ...string) { addTo(hashes["inputs"], p...) }
	if r.GateBase != "" {
		addInputs("gate base", r.GateBase)
	}
	addTo(hashes["graft"], "graft task cache 1", r.GraftVersion, runtime.GOOS, runtime.GOARCH, name)
	addTo(hashes["inputs"], "args", fmt.Sprint(len(args)))
	addInputs(args...)
	if err := r.treeKey(name, func(p ...string) { addTo(hashes["tree"], p...) }); err != nil {
		return "", nil, err
	}
	readsMessage := false
	if err := r.keyDefinitions(addDefinition, addInputs, name, map[string]bool{}, &readsMessage); err != nil {
		return "", nil, err
	}
	if path, ok := r.Extra[MessageFileEnv]; ok && readsMessage {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", nil, fmt.Errorf("the commit message for the cache key: %w", err)
		}
		addInputs("message", string(data))
	}
	if err := r.keyInputs(ctx, addInputs, r.Config.Tasks[name].Cache); err != nil {
		return "", nil, err
	}
	parts := make(map[string]string, len(hashes))
	h := sha256.New()
	var buf []byte
	for _, part := range taskcache.PartNames {
		buf = hashes[part].Sum(buf[:0])
		parts[part] = hex.EncodeToString(buf)
		addTo(h, part, parts[part])
	}
	return hex.EncodeToString(h.Sum(nil)), parts, nil
}

// GateInputs adds the declared inputs of tasks reached from configured gate
// steps, including their dependencies and nested tasks.
func (r *Runner) GateInputs(ctx context.Context, add func(...string)) error {
	seen := map[string]bool{}
	for _, step := range r.Config.Gate {
		if step.Task == "" {
			continue
		}
		readsMessage := false
		if err := r.keyDefinitions(func(parts ...string) {
			add(append([]string{"definition"}, parts...)...)
		}, add, step.Task, seen, &readsMessage); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		add("task inputs", name)
		if err := r.keyInputs(ctx, add, r.Config.Tasks[name].Cache); err != nil {
			return err
		}
	}
	return nil
}

// keyDefinitions adds the task, its deps and inner tasks. Definitions and
// configuration values go to their own key parts. readsMessage is set when
// one names the commit message file: only then does the message count.
func (r *Runner) keyDefinitions(addDefinition, addInputs func(...string), name string, seen map[string]bool, readsMessage *bool) error {
	if seen[name] {
		return nil
	}
	seen[name] = true
	t := r.Config.Tasks[name]
	def, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("task %s for the cache key: %w", name, err)
	}
	addDefinition("task", name, string(def))
	if namesMessage(def) {
		*readsMessage = true
	}
	for _, k := range slices.Sorted(maps.Keys(t.Env)) {
		v, err := dotenv.Expand(t.Env[k], r.lookup)
		if err != nil {
			return fmt.Errorf("task %s: env %s: %w", name, k, err)
		}
		addInputs("env", k, v)
	}
	values, err := KeyValues(r.lookup, t.Keys)
	if err != nil {
		return fmt.Errorf("task %s: %w", name, err)
	}
	addInputs(values...)
	if t.TestDB {
		db, err := json.Marshal(r.Config.TestDB)
		if err != nil {
			return fmt.Errorf("test_db for the cache key: %w", err)
		}
		addDefinition("test_db", string(db))
	}
	for _, d := range t.Deps {
		if err := r.keyDefinitions(addDefinition, addInputs, d, seen, readsMessage); err != nil {
			return err
		}
	}
	for _, s := range t.Run {
		if s.Task != "" {
			if err := r.keyDefinitions(addDefinition, addInputs, s.Task, seen, readsMessage); err != nil {
				return err
			}
		}
	}
	return nil
}

// keyInputs adds the inputs from outside the tree the cache declares.
func (r *Runner) keyInputs(ctx context.Context, add func(...string), c *config.TaskCache) error {
	if c == nil {
		return nil
	}
	for _, k := range c.Env {
		v, ok := os.LookupEnv(k)
		add("env", k, fmt.Sprint(ok), v)
	}
	for _, f := range c.Files {
		path, err := r.inputPath(f)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			add("file", f, "absent")
		case err != nil:
			return fmt.Errorf("cache.files %s: %w", f, err)
		default:
			add("file", f, string(data))
		}
	}
	for _, c := range c.Commands {
		// A command that may not start here leaves the task uncached:
		// starting it would only raise an SELinux alert.
		if err := proc.RefusedCommand(r.Root, c.Argv[0]); err != nil {
			return fmt.Errorf("cache.commands %s: %w", c.Source, err)
		}
		cmd, err := execx.CommandContext(ctx, execx.ShortGrace, c.Argv[0], c.Argv[1:]...)
		if err != nil {
			return err
		}
		cmd.Dir = r.Root
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("cache.commands %s: %w: %s", c.Source, err, strings.TrimSpace(stderr.String()))
		}
		add("command", c.Source, string(out))
	}
	return nil
}

// inputPath is a cache.files entry made absolute: ~/ is the home directory,
// a relative path is under the work tree.
func (r *Runner) inputPath(f string) (string, error) {
	if strings.HasPrefix(f, "~/") {
		return userconfig.ExpandHome(f)
	}
	if filepath.IsAbs(f) {
		return f, nil
	}
	return filepath.Join(r.Root, filepath.FromSlash(f)), nil
}

// namesMessage says whether a task's JSON definition names the commit
// message file: a step may read it.
func namesMessage(def []byte) bool {
	return strings.Contains(string(def), MessageFileEnv)
}

// treeKey adds the work tree to a task's cache key: its content as git would
// commit it, less cache_exclude, the version file and what the task's
// cache.paths leave out, and every sync file the tree holds with its version
// fields masked.
func (r *Runner) treeKey(name string, add func(parts ...string)) error {
	repo, err := r.repo()
	if err != nil {
		return err
	}
	paths := r.Config.CachePaths(name)
	includePath := func(path string) bool {
		if len(paths) == 0 {
			return true
		}
		for _, re := range paths {
			if re.MatchString(path) {
				return true
			}
		}
		return false
	}
	var syncTargets []version.Target
	for _, target := range version.Targets(r.Config.Version) {
		if target.Path != r.Config.Version.File {
			syncTargets = append(syncTargets, target)
		}
	}
	isSync := make(map[string]bool, len(syncTargets))
	for _, target := range syncTargets {
		isSync[target.Path] = true
	}
	// A sync file the key's tree would hold counts below by its content
	// less the version, which graft commit bumps.
	syncInTree := map[string]bool{}
	tree, err := repo.ContentID(func(path string) bool {
		if isSync[path] {
			if !r.Config.CacheExcludeMatches(path) && includePath(path) {
				syncInTree[path] = true
			}
			return true
		}
		if r.Config.CacheExcluded(path) {
			return true
		}
		return !includePath(path)
	})
	if err != nil {
		return fmt.Errorf("reading the work tree: %w", err)
	}
	add(tree)
	// Several targets may share a file (package-lock.json keeps the version
	// twice): every target masks the same buffer, as Write bumps it, and the
	// file counts once with all its version fields masked.
	normalized := map[string][]byte{}
	var syncOrder []string
	for _, target := range syncTargets {
		if !syncInTree[target.Path] {
			continue
		}
		content, ok := normalized[target.Path]
		if !ok {
			read, err := os.ReadFile(filepath.Join(r.Root, filepath.FromSlash(target.Path)))
			if err != nil {
				return fmt.Errorf("cache key: %w", err)
			}
			content = read
			syncOrder = append(syncOrder, target.Path)
		}
		masked, err := target.Replace(content, "__GRAFT_CACHE_VERSION__")
		if err != nil {
			return fmt.Errorf("cache key: %w", err)
		}
		normalized[target.Path] = masked
	}
	for _, path := range syncOrder {
		add("version.sync", path, string(normalized[path]))
	}
	return nil
}
