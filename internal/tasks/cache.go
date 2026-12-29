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
	"github.com/aiseeq/graft/v2/internal/progress"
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
		progress.Printf(r.Stderr, "graft: %s: covered by %s, passed on this tree %s, skipped (cache; --no-cache runs it)\n", name, coveredBy, e.Time.Local().Format("2006-01-02 15:04"))
	} else {
		progress.Printf(r.Stderr, "graft: %s: passed on this tree %s, skipped (cache; --no-cache runs it)\n", name, e.Time.Local().Format("2006-01-02 15:04"))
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
	if t == nil || !r.skipsByCache(name, t) || r.Config.HasInstallInGraph(name) {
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
// run without arguments, that of a task of its covered_by, which it names
// (keepCovered). A task whose last run with this key failed runs until it
// passes itself.
func (r *Runner) lookupTaskPass(ctx context.Context, dir, name string, args []string, key taskKey) (taskcache.Entry, bool, string, error) {
	e, hit, err := r.lookupPass(ctx, dir, name, key.id)
	if err != nil || hit || len(args) != 0 {
		return e, hit, "", err
	}
	t := r.Config.Tasks[name]
	if t == nil || t.Cache == nil || e.Record != nil && e.Result == stats.ResultFail {
		return e, false, "", nil
	}
	if len(t.Cache.CoveredBy) == 0 {
		return e, false, "", nil
	}
	if _, failed, err := taskcache.Lookup(dir, ownFailure(key.id)); err != nil || failed {
		return e, false, "", err
	}
	cover, hit, err := taskcache.Lookup(dir, coverOf(key.id))
	if err != nil || !hit || !slices.Contains(t.Cache.CoveredBy, cover.CoveredBy) {
		return e, false, "", err
	}
	// An input only the full task has may have changed since: a pass of the
	// quick task itself would outlive that too.
	file, err := r.spoilingSource(name)
	if err != nil || file != "" {
		return e, false, "", err
	}
	return cover, true, cover.CoveredBy, nil
}

// keepResult keeps the result runErr of the finished frame f and reports
// whether it is now a pass of the task. key is that of the task before it ran.
func (r *Runner) keepResult(ctx context.Context, f *frame, key taskKey, args []string, use stats.Usage, runErr error) (kept bool) {
	t := r.task(f.task)
	switch {
	case f.cut && runErr == nil: // Neither passed nor failed: nothing to record or to keep.
	case f.check != nil:
		kept = r.finishCheck(ctx, f, args, use, runErr)
	case r.Config.RecordsRuns(f.task): // Without a check the run does not count.
	case runErr == nil && key.id != "":
		kept = r.keep(ctx, key, f.task, args, use)
	case r.NoCache && runErr != nil && ctx.Err() == nil && t.Cache.CanSkip():
		r.forgetPass(ctx, f.task, args)
	}
	failed := runErr != nil || f.check != nil && f.check.Result == stats.ResultFail
	// What a rerun repeats is known from the run before it.
	if failed && f.unrecorded != nil && f.rerun == nil && ctx.Err() == nil && r.Config.RecordsRuns(f.task) {
		r.noteUnrecorded(f.task, f.unrecorded)
	}
	return kept
}

// keepCoverage keeps what the finished run of f tells of tasks with covered_by;
// kept says that it is now a pass of its own task.
func (r *Runner) keepCoverage(ctx context.Context, f *frame, before coverage, kept bool, runErr error) {
	if f.cut || ctx.Err() != nil {
		return
	}
	// The report may tell of a failure the command hid.
	failed := runErr != nil || f.check != nil && f.check.Result == stats.ResultFail
	var err error
	switch own, covers := before.own[f.task]; {
	case failed:
		err = r.keepFailure(ctx, f.task, before)
	case !kept || !before.whole:
	case covers:
		err = forgetFailure(own)
	default:
		err = r.keepCovered(ctx, f.task, before)
	}
	if err != nil {
		r.coverFailed(f.task, err)
	}
}

// cacheEntry is what the cache keeps of task name, as of now.
func (r *Runner) cacheEntry(name string) taskcache.Entry {
	return taskcache.Entry{Project: r.project(), Task: name, Time: time.Now()}
}

// coverOf and ownFailure name what the cache has of a task with covered_by
// beside its passes: the pass of its full task, and that its own last run failed.
func coverOf(key string) string    { return "cover-" + key }
func ownFailure(key string) string { return "failed-" + key }

// coverage is what a run of a task may tell of tasks with covered_by: their
// keys from before it, by their names.
type coverage struct {
	whole   bool              // it runs the whole task
	covered map[string]string // the tasks its pass covers
	own     map[string]string // the tasks its failure is a failure of
}

// coverageOf is the coverage of a run of task name, a whole one or a part.
func (r *Runner) coverageOf(ctx context.Context, name string, whole bool) coverage {
	return coverage{
		whole: whole,
		covered: r.coverKeys(ctx, func(quick string, t *config.Task) bool {
			return whole && slices.Contains(t.Cache.CoveredBy, name) && !r.readsGate(quick) && !r.readsGate(name)
		}),
		own: r.coverKeys(ctx, func(quick string, _ *config.Task) bool { return r.sameChoice(name, quick) }),
	}
}

// coverKeys are the keys of the tasks with covered_by that match accepts.
func (r *Runner) coverKeys(ctx context.Context, match func(quick string, t *config.Task) bool) map[string]string {
	keys := map[string]string{}
	for _, quick := range slices.Sorted(maps.Keys(r.Config.Tasks)) {
		t := r.Config.Tasks[quick]
		if t == nil || t.Cache == nil || len(t.Cache.CoveredBy) == 0 || !match(quick, t) {
			continue
		}
		key, err := r.cacheKey(ctx, quick, nil)
		if err != nil {
			r.coverFailed(quick, err)
			continue
		}
		keys[quick] = key.id
	}
	return keys
}

func (r *Runner) coverFailed(quick string, err error) {
	fmt.Fprintf(r.Stderr, "graft: %s: covered_by: not kept in the cache: %v\n", quick, err)
}

// readsGate reports whether the task names the base or the message of the gate:
// it judges a change then, and its pass is of that change alone.
func (r *Runner) readsGate(name string) bool {
	var reads gateReads
	nothing := func(...string) {}
	err := r.keyDefinitions(nothing, nothing, name, map[string]bool{}, &reads)
	return err != nil || reads.base || reads.message
}

// sameChoice reports whether the tasks are one: itself, or a choice by
// arguments and what it chooses from.
func (r *Runner) sameChoice(a, b string) bool {
	// Several choices may have one plain task.
	plains := func(task string) []string {
		all := []string{task}
		for _, name := range slices.Sorted(maps.Keys(r.Config.Tasks)) {
			if t := r.Config.Tasks[name]; t != nil && t.WithArgs != "" && (name == task || t.WithArgs == task) {
				all = append(all, t.Plain)
			}
		}
		return all
	}
	of := plains(b)
	return slices.ContainsFunc(plains(a), func(name string) bool { return slices.Contains(of, name) })
}

// keepCovered keeps the pass of task name for the tasks it covers, under their
// keys: a change of anything such a task depends on undoes it, also of what the
// full one does not read. It is not kept for a task whose inputs changed since
// before, that last failed itself, or whose own pass would not count here.
func (r *Runner) keepCovered(ctx context.Context, name string, before coverage) error {
	if len(before.covered) == 0 {
		return nil
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return err
	}
	after := r.coverageOf(ctx, name, true)
	for _, quick := range slices.Sorted(maps.Keys(before.covered)) {
		key := before.covered[quick]
		if now, ok := after.covered[quick]; !ok || now != key {
			continue
		}
		_, failed, err := taskcache.Lookup(dir, ownFailure(key))
		if err != nil {
			return err
		}
		spoiling, err := r.spoilingSource(quick)
		if err != nil {
			return err
		}
		if failed || spoiling != "" {
			continue
		}
		e := r.cacheEntry(quick)
		e.CoveredBy = name
		if err := taskcache.Store(dir, coverOf(key), e); err != nil {
			return err
		}
	}
	return nil
}

// keepFailure keeps that the tasks with covered_by a run belongs to failed, in
// whole or in a part its arguments chose, as they were before and after it. For
// the tasks the run would have covered, no earlier pass of a full task counts.
func (r *Runner) keepFailure(ctx context.Context, name string, before coverage) error {
	if len(before.own) == 0 && len(before.covered) == 0 {
		return nil
	}
	dir, err := taskcache.Dir()
	if err != nil {
		return err
	}
	after := r.coverageOf(ctx, name, before.whole)
	for _, keys := range []map[string]string{before.covered, after.covered} {
		for _, key := range keys {
			if err := taskcache.Forget(dir, coverOf(key)); err != nil {
				return err
			}
		}
	}
	for _, keys := range []map[string]string{before.own, after.own} {
		for quick, key := range keys {
			if err := taskcache.Store(dir, ownFailure(key), r.cacheEntry(quick)); err != nil {
				return err
			}
		}
	}
	return nil
}

// forgetFailure ends the failure of a task that passed as a whole.
func forgetFailure(key string) error {
	dir, err := taskcache.Dir()
	if err != nil {
		return err
	}
	return taskcache.Forget(dir, ownFailure(key))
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
// covers changed while it ran: the run then passed on something else. It
// reports whether the pass is kept.
func (r *Runner) keep(ctx context.Context, key taskKey, name string, args []string, use stats.Usage) (kept bool) {
	file, err := r.spoilingSource(name)
	if file != "" {
		r.spoiled(name, file)
		return false
	}
	var after taskKey
	if err == nil {
		after, err = r.cacheKey(ctx, name, args)
	}
	if err == nil && after.id != key.id {
		fmt.Fprintf(r.Stderr, "graft: %s: passed, but %s changed while it ran: not kept in the cache\n", name, r.changedInputs(name, key, after))
		return false
	}
	var dir string
	if err == nil {
		dir, err = taskcache.Dir()
	}
	if err == nil {
		e := r.cacheEntry(name)
		e.WallS, e.UserS, e.SysS, e.Parts = use.Wall.Seconds(), use.User.Seconds(), use.Sys.Seconds(), after.parts
		err = taskcache.Store(dir, key.id, e)
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: passed, but the pass is not kept in the cache: %v\n", name, err)
	}
	return err == nil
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
			inputs = changedInputNames(before.inputs, after.inputs)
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

func changedInputNames(before, after map[string]string) []string {
	var changed []string
	for _, input := range slices.Sorted(maps.Keys(before)) {
		if sum, exists := after[input]; !exists || sum != before[input] {
			changed = append(changed, input)
		}
	}
	for _, input := range slices.Sorted(maps.Keys(after)) {
		if _, exists := before[input]; !exists {
			changed = append(changed, input)
		}
	}
	return changed
}

func inputFingerprints(inputs map[string]string) map[string]string {
	fingerprints := make(map[string]string, len(inputs))
	for name, sum := range inputs {
		if len(sum) > 12 {
			sum = sum[:12]
		}
		fingerprints[name] = sum
	}
	return fingerprints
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
	for _, ref := range slices.Sorted(maps.Keys(seen)) {
		// A key without such inputs stays as it was: its passes still count.
		if c := r.Config.Tasks[ref].Cache; ref == name || !checking && (c == nil || len(c.Env)+len(c.Files)+len(c.Commands) == 0) {
			continue
		}
		addInputs("task inputs", ref)
		if err := r.keyInputs(ctx, addNamed, r.Config.Tasks[ref].Cache); err != nil {
			return taskKey{}, err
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
