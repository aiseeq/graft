package tasks

import (
	"cmp"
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
	"github.com/aiseeq/graft/v2/internal/gitx"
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
func (r *Runner) cached(ctx context.Context, name string, args []string) (key taskKey, hit bool, err error) {
	if key, err = r.cacheKey(ctx, name, args); err != nil {
		return taskKey{}, false, err
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return taskKey{}, false, err
	}
	e, ok, coveredBy, err := r.lookupTaskPass(ctx, dir, name, args, key)
	if err != nil {
		return key, false, err
	}
	if !ok {
		if previous, found, err := taskcache.Previous(dir, r.Root, name); err != nil {
			return key, false, err
		} else if found {
			changed := taskcache.ChangedParts(previous.Parts, key.parts)
			outermost := name
			if len(r.frames) > 0 {
				outermost = r.frames[0].task
			}
			r.write(stats.CacheMiss(name, changed), stats.Usage{}, outermost)
		}
		return key, false, nil
	}
	if coveredBy != "" {
		fmt.Fprintf(r.Stderr, "graft: %s: covered by %s, passed on this tree %s, skipped (cache; --no-cache runs it)\n", name, coveredBy, e.Time.Local().Format("2006-01-02 15:04"))
	} else {
		fmt.Fprintf(r.Stderr, "graft: %s: passed on this tree %s, skipped (cache; --no-cache runs it)\n", name, e.Time.Local().Format("2006-01-02 15:04"))
	}
	outermost := name
	if len(r.frames) > 0 {
		outermost = r.frames[0].task
	}
	use := stats.Usage{Wall: seconds(e.WallS), User: seconds(e.UserS), Sys: seconds(e.SysS)}
	record := r.recordForFrame(stats.KindCacheHit, &frame{task: name})
	r.write(record, use, outermost)
	return key, true, nil
}

// skipsByCache reports whether a pass in the cache may replace a run of the
// task here. In the clean clone of an install only a task of tests may be
// skipped: another may make what the install needs, and the clone lacks it.
func (r *Runner) skipsByCache(name string, t *config.Task) bool {
	if !t.Cache.CanSkip() || r.NoCache || r.Config.StackBuild(name) {
		return false
	}
	return r.snapshot == nil || t.Tests != ""
}

// cacheProbe checks whether a task could be skipped without reporting or
// recording a cache hit. Admission checks use it before the task starts.
func (r *Runner) cacheProbe(ctx context.Context, name string, args []string, t *config.Task) (bool, error) {
	if t == nil || !r.skipsByCache(name, t) || hasInstallInGraph(r.Config, name) {
		return false, nil
	}
	key, err := r.cacheKey(ctx, name, args)
	if err != nil {
		return false, err
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return false, err
	}
	_, hit, _, err := r.lookupTaskPass(ctx, dir, name, args, key)
	return hit, err
}

// lookupTaskPass finds the pass that lets a task be skipped: its own or, for a
// run without arguments, that of a task of its covered_by, which it names. A
// task whose last run on this tree failed runs: graft verify waits for its pass.
func (r *Runner) lookupTaskPass(ctx context.Context, dir, name string, args []string, key taskKey) (taskcache.Entry, bool, string, error) {
	e, hit, err := r.lookupPass(ctx, dir, name, key.id)
	if err != nil || hit || len(args) != 0 {
		return e, hit, "", err
	}
	t := r.Config.Tasks[name]
	if t == nil || t.Cache == nil || e.Record != nil && e.Result == stats.ResultFail {
		return e, false, "", nil
	}
	for _, covered := range t.Cache.CoveredBy {
		coveredKey, err := r.cacheKey(ctx, covered, nil)
		if err != nil {
			return taskcache.Entry{}, false, "", err
		}
		coveredEntry, hit, err := r.lookupPass(ctx, dir, covered, coveredKey.id)
		if err != nil {
			return taskcache.Entry{}, false, "", err
		}
		if hit && (coveredEntry.Record == nil || coveredEntry.Full) {
			return coveredEntry, true, covered, nil
		}
	}
	return e, false, "", nil
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// forgetPass removes the pass on this tree of a task that has just failed here
// with --no-cache: the next run without the flag would be skipped by it.
func (r *Runner) forgetPass(ctx context.Context, name string, args []string) {
	key, err := r.cacheKey(ctx, name, args)
	if err == nil {
		var dir string
		if dir, err = taskcache.Dir(); err == nil {
			err = taskcache.Forget(dir, key.id)
		}
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: its earlier pass on this tree may still be in the cache: %v\n", name, err)
	}
}

// keep stores the pass of a task run with its costs, unless what the key
// covers changed while it ran: the run then passed on something else.
func (r *Runner) keep(ctx context.Context, key taskKey, name string, args []string, use stats.Usage) {
	file, err := r.spoilingSource(name)
	if file != "" {
		r.spoiled(name, file)
		return
	}
	var after taskKey
	if err == nil {
		after, err = r.cacheKey(ctx, name, args)
	}
	if err == nil && after.id != key.id {
		fmt.Fprintf(r.Stderr, "graft: %s: passed, but %s changed while it ran: not kept in the cache\n", name, r.changedInputs(name, key, after))
		return
	}
	var dir string
	if err == nil {
		dir, err = taskcache.Dir()
	}
	if err == nil {
		err = taskcache.Store(dir, key.id, taskcache.Entry{Project: r.Root, Task: name, Time: time.Now(),
			WallS: use.Wall.Seconds(), UserS: use.User.Seconds(), SysS: use.Sys.Seconds(), Parts: after.parts})
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: passed, but the pass is not kept in the cache: %v\n", name, err)
	}
}

// lookupPass finds a pass that may stand for a run on this tree. Where a task
// installs, a pass is no more than what the clean clone would give: an ignored
// source was not in the tree of the run and is not in this one.
func (r *Runner) lookupPass(ctx context.Context, dir, name, key string) (taskcache.Entry, bool, error) {
	e, hit, err := r.findPass(ctx, dir, name, key)
	if err != nil || !hit {
		return e, false, err
	}
	if e.Record != nil && e.IgnoredSource != "" {
		return e, false, nil
	}
	file, err := r.spoilingSource(name)
	return e, err == nil && file == "", err
}

func (r *Runner) findPass(ctx context.Context, dir, name, key string) (taskcache.Entry, bool, error) {
	if r.Config.RecordsRuns(name) {
		runs, err := taskcache.Runs(dir, name, key, 1)
		if err != nil {
			return taskcache.Entry{}, false, err
		}
		if len(runs) > 0 {
			e := runs[0]
			hit := e.Result == stats.ResultPass && (!r.Config.CheckingTask(name) || e.Full)
			if hit && r.Config.StackTask(name) {
				hit, err = r.stackHit(ctx, name, e.Stack)
			}
			return e, hit, err
		}
	}
	return taskcache.Lookup(dir, key)
}

// taskKey is a task's cache key with what it was made of, to name what
// changed between two of them.
type taskKey struct {
	id    string
	parts map[string]string
	tree  *gitx.Content
	// inputs are hashes of what the config names in cache.env, cache.files and
	// cache.commands, by what a message calls each.
	inputs map[string]string
}

// changedInputs names what differs between two keys of a task: the files of
// the tree its key covers or, without them, those its cache paths leave out,
// and its other inputs, those of cache.env, cache.files and cache.commands by
// name.
func (r *Runner) changedInputs(name string, before, after taskKey) string {
	covers := r.Config.CacheIncludes(name)
	var files, others, named []string
	for _, path := range after.tree.Changed(before.tree) {
		if covers(path) {
			files = append(files, path)
		} else {
			others = append(others, path)
		}
	}
	for _, part := range taskcache.ChangedParts(before.parts, after.parts) {
		if part == "tree" {
			continue
		}
		var inputs []string
		if part == "inputs" {
			for _, input := range slices.Sorted(maps.Keys(after.inputs)) {
				// One that was not there is new to the key.
				if sum, was := before.inputs[input]; !was || sum != after.inputs[input] {
					inputs = append(inputs, input)
				}
			}
		}
		if len(inputs) == 0 {
			inputs = []string{"its " + part}
		}
		named = append(named, inputs...)
	}
	if len(files) == 0 {
		files = others
	}
	const most = 5
	if more := len(files) - most; more > 0 {
		files = append(files[:most], fmt.Sprintf("%d more", more))
	}
	if named = append(files, named...); len(named) == 0 {
		return "the tree"
	}
	return strings.Join(named, ", ")
}

func (r *Runner) cacheKey(ctx context.Context, name string, args []string) (taskKey, error) {
	tree, err := r.content()
	if err != nil {
		return taskKey{}, err
	}
	var stack string
	if r.Config.StackTask(name) {
		stack, err = r.stackLabel(ctx)
		if err != nil {
			return taskKey{}, err
		}
	}
	return r.cacheKeyOn(ctx, name, args, tree, stack)
}

func (r *Runner) content() (*gitx.Content, error) {
	repo, err := r.repo()
	if err != nil {
		return nil, err
	}
	tree, err := repo.Content()
	if err != nil {
		return nil, fmt.Errorf("reading the work tree: %w", err)
	}
	return tree, nil
}

func addTo(h hash.Hash, parts ...string) {
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s\n", len(p), p)
	}
}

// taskCacheFormat stands in the key for how graft runs a task. Raise its number
// with a change after which a pass kept by an older graft may be wrong: how a
// step, its ${…} or its place on another machine runs, how -run and -skip are
// checked, a report that was read as a pass. The version of graft itself would
// rerun every check of every project at each release.
const taskCacheFormat = "graft task cache 2"

// checkCacheFormat is taskCacheFormat for the checks of verify.full: such a
// change raises both.
const checkCacheFormat = "graft check cache 1"

// cacheKeyOn hashes the selected tree, task graph and declared inputs.
// The gate's base and message belong to the gate, outside a check's key.
func (r *Runner) cacheKeyOn(ctx context.Context, name string, args []string, tree *gitx.Content, stack string) (taskKey, error) {
	hashes := map[string]hash.Hash{"tree": sha256.New(), "definition": sha256.New(), "inputs": sha256.New(), "graft": sha256.New()}
	addDefinition := func(p ...string) { addTo(hashes["definition"], p...) }
	addInputs := func(p ...string) { addTo(hashes["inputs"], p...) }
	inputs := map[string]string{}
	addNamed := func(p ...string) {
		addInputs(p...)
		// Two of the inner tasks may name one input.
		label, sum := inputLabel(p[0], p[1]), sha256.New()
		addTo(sum, append(p, inputs[label])...)
		inputs[label] = hex.EncodeToString(sum.Sum(nil))
	}
	checking := r.Config.CheckingTask(name)
	if checking {
		addTo(hashes["graft"], checkCacheFormat, runtime.GOOS, runtime.GOARCH, name)
		v, err := json.Marshal(r.Config.Verify)
		if err != nil {
			return taskKey{}, fmt.Errorf("encoding verify configuration: %w", err)
		}
		addDefinition("verify", string(v))
	} else {
		addTo(hashes["graft"], taskCacheFormat, runtime.GOOS, runtime.GOARCH, name)
	}
	if r.Config.Installs() {
		// A pass kept without the search for ignored sources proves nothing to
		// an install: one of an older graft or from before the install step.
		addDefinition("ignored sources searched")
	}
	if stack != "" {
		addInputs("stack", stack)
	}
	addTo(hashes["inputs"], "args", fmt.Sprint(len(args)))
	addInputs(args...)
	if err := r.treeKey(tree, name, func(p ...string) { addTo(hashes["tree"], p...) }); err != nil {
		return taskKey{}, err
	}
	var reads gateReads
	seen := map[string]bool{}
	if err := r.keyDefinitions(addDefinition, addInputs, name, seen, &reads); err != nil {
		return taskKey{}, err
	}
	if base := cmp.Or(r.GateBase, os.Getenv(GateBaseEnv)); reads.base && base != "" && !checking {
		addInputs("gate base", base) // a graft a gate's step started has it in its environment
	}
	if !checking {
		if err := r.keyMessage(reads, func(message string) { addInputs("message", message) }); err != nil {
			return taskKey{}, err
		}
	}
	if err := r.keyInputs(ctx, addNamed, r.Config.Tasks[name].Cache); err != nil {
		return taskKey{}, err
	}
	if checking {
		for _, ref := range slices.Sorted(maps.Keys(seen)) {
			if ref == name {
				continue
			}
			addInputs("task inputs", ref)
			if err := r.keyInputs(ctx, addNamed, r.Config.Tasks[ref].Cache); err != nil {
				return taskKey{}, err
			}
		}
	}
	parts := make(map[string]string, len(hashes))
	h := sha256.New()
	var buf []byte
	for _, part := range taskcache.PartNames {
		buf = hashes[part].Sum(buf[:0])
		parts[part] = hex.EncodeToString(buf)
		addTo(h, part, parts[part])
	}
	return taskKey{hex.EncodeToString(h.Sum(nil)), parts, tree, inputs}, nil
}

// inputLabel is what a message calls an input of kind, one of those keyInputs
// adds: never its value, which may be a secret.
func inputLabel(kind, name string) string {
	const most = 60
	name = strings.Join(strings.Fields(name), " ")
	if text := []rune(name); len(text) > most {
		name = string(text[:most]) + "…"
	}
	switch kind {
	case "env":
		return "$" + name
	case "command":
		return "the output of `" + name + "`"
	}
	return name
}

// GateInputs adds the declared inputs of tasks reached from configured gate
// steps, including their dependencies and nested tasks.
func (r *Runner) GateInputs(ctx context.Context, add func(...string)) error {
	seen := map[string]bool{}
	var reads gateReads
	for _, step := range r.Config.Gate {
		def, err := json.Marshal(step)
		if err != nil {
			return fmt.Errorf("a gate step for the cache key: %w", err)
		}
		reads.note(def)
		for _, name := range r.stepTasks(step) {
			if err := r.keyDefinitions(func(parts ...string) {
				add(append([]string{"definition"}, parts...)...)
			}, add, name, seen, &reads); err != nil {
				return err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		add("task inputs", name)
		if err := r.keyInputs(ctx, add, r.Config.Tasks[name].Cache); err != nil {
			return err
		}
	}
	return r.keyMessage(reads, func(message string) { add("message", message) })
}

// keyDefinitions adds the task, its deps and inner tasks. Definitions and
// configuration values go to their own key parts. reads tells which values of
// the gate one of them names: only those count in the key.
func (r *Runner) keyDefinitions(addDefinition, addInputs func(...string), name string, seen map[string]bool, reads *gateReads) error {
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
	reads.note(def)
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
		if err := r.keyDefinitions(addDefinition, addInputs, d, seen, reads); err != nil {
			return err
		}
	}
	for _, s := range t.Run {
		for _, name := range r.stepTasks(s) {
			if err := r.keyDefinitions(addDefinition, addInputs, name, seen, reads); err != nil {
				return err
			}
		}
	}
	return nil
}

// stepTasks are the tasks step s runs, as its task or through graft.
func (r *Runner) stepTasks(s config.Step) []string {
	if s.Task != "" {
		return []string{s.Task}
	}
	return r.Config.GraftTasks(s)
}

// keyInputs adds the inputs from outside the tree the cache declares.
func (r *Runner) keyInputs(ctx context.Context, add func(...string), c *config.TaskCache) error {
	if c == nil {
		return nil
	}
	for _, k := range c.Env {
		v, ok := os.LookupEnv(k)
		if k == goFlagsEnv {
			// graft drops -p for the steps it gives threads, so a gate run
			// from a task inherits other flags than one run by hand; how
			// many packages build at once is no part of a result. Go takes
			// an empty GOFLAGS as none, and refuses one it cannot parse.
			if kept, err := WithoutGoP(v); err == nil {
				v, ok = kept, kept != ""
			}
		}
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
		out, err := r.inputCommand(ctx, "cache.commands", c)
		if err != nil {
			return err
		}
		add("command", c.Source, string(out))
	}
	return nil
}

func (r *Runner) inputCommand(ctx context.Context, field string, c config.Command) ([]byte, error) {
	root := cmp.Or(r.inputRoot, r.Root)
	if err := proc.RefusedCommand(root, c.Argv[0]); err != nil {
		return nil, fmt.Errorf("%s %s: %w", field, c.Source, err)
	}
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, c.Argv[0], c.Argv[1:]...)
	if err != nil {
		return nil, err
	}
	cmd.Dir = root
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", field, c.Source, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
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
	return filepath.Join(cmp.Or(r.inputRoot, r.Root), filepath.FromSlash(f)), nil
}

// gateReads says which values of the gate the JSON definitions of a task, its
// deps and inner tasks name: a step may read them.
type gateReads struct{ message, base bool }

func (g *gateReads) note(def []byte) {
	g.message = g.message || namesMessage(def)
	g.base = g.base || strings.Contains(string(def), GateBaseEnv)
}

// keyMessage adds the commit message of this run where a step may read it.
func (r *Runner) keyMessage(reads gateReads, add func(string)) error {
	path, ok := r.Extra[MessageFileEnv]
	if !ok || !reads.message {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("the commit message for the cache key: %w", err)
	}
	add(string(data))
	return nil
}

// namesMessage says whether a task's JSON definition names the commit
// message file: a step may read it.
func namesMessage(def []byte) bool {
	return strings.Contains(string(def), MessageFileEnv)
}

// treeKey uses the existing version masking for the whole-tree identity
// (empty name) and for the subset selected by the task.
func (r *Runner) treeKey(content *gitx.Content, name string, add func(...string)) error {
	includePath := r.Config.CacheIncludes(name)
	var syncTargets []version.Target
	for _, target := range version.Targets(r.Config.Version) {
		if name == "" || target.Path != r.Config.Version.File {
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
	tree := content.ID(func(path string) bool {
		if isSync[path] {
			if name == "" || includePath(path) {
				syncInTree[path] = true
			}
			return true
		}
		if path == r.Config.Version.File {
			return true
		}
		return name != "" && !includePath(path)
	})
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

func (r *Runner) wholeTree(tree *gitx.Content) (string, error) {
	h := sha256.New()
	if err := r.treeKey(tree, "", func(p ...string) { addTo(h, p...) }); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
