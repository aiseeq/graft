package config

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/aiseeq/akit/v2/shellcmd"
	"go.yaml.in/yaml/v3"
)

// TaskCache makes a task that passed skip while nothing it depends on has
// changed: the work tree, its definition and these inputs from outside the
// tree.
type TaskCache struct {
	// Skip defaults to true. Omit the default from the serialized task
	// definition to preserve existing cache keys.
	Skip *bool `yaml:"skip" json:",omitempty"`
	// Paths are the files in the work tree the task depends on.
	Paths []string `yaml:"paths"`
	paths []*regexp.Regexp
	// Env are environment variables whose values the result depends on.
	Env []string `yaml:"env"`
	// Files are files outside the tree, or ignored by git, whose content the
	// result depends on.
	Files []string `yaml:"files"`
	// CoveredBy names full tasks whose pass can cover this task on the same tree.
	CoveredBy []string `yaml:"covered_by" json:",omitempty"`
	// Commands print what else the result depends on (a toolchain version,
	// an image id); a command that fails runs the task.
	Commands []Command `yaml:"commands"`
}

// CanSkip reports whether a cache hit may replace a run.
func (c *TaskCache) CanSkip() bool { return c != nil && (c.Skip == nil || *c.Skip) }

// CacheTree is the scalar form: the tree and the definition only.
const CacheTree = "tree"

// UnmarshalYAML accepts "tree" or a map of inputs.
func (c *TaskCache) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if node.Value != CacheTree {
			return fmt.Errorf("cache: want %q or a map of paths, skip, env, files, commands and covered_by, got %q", CacheTree, node.Value)
		}
		*c = TaskCache{}
		return nil
	}
	type plain TaskCache
	var p plain
	if err := node.Decode(&p); err != nil {
		return err
	}
	*c = TaskCache(p)
	return nil
}

// VersionFiles are the files graft commit bumps: the version file and the
// files synced with it, in mode file.
func (c *Config) VersionFiles() []string {
	if c.Version.Mode != ModeFile {
		return nil
	}
	files := []string{c.Version.File}
	for _, f := range c.Version.Sync {
		files = append(files, f.Path)
	}
	return files
}

// CacheExcludeMatches tells whether cache_exclude names path.
func (c *Config) CacheExcludeMatches(path string) bool {
	return slices.ContainsFunc(c.cacheExclude, func(re *regexp.Regexp) bool { return re.MatchString(path) })
}

func (c *Config) validateCache() error {
	for _, glob := range c.CacheExclude {
		re, err := CompileGlob(glob)
		if err != nil {
			return fmt.Errorf("cache_exclude: %w", err)
		}
		c.cacheExclude = append(c.cacheExclude, re)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Tasks)) {
		t := c.Tasks[name]
		if t.Cache == nil {
			continue
		}
		// Tasks that reach an install step always run the gate and bypass the
		// task cache, so cache side effects cannot be skipped by a hit.
		if t.Cache.CanSkip() && !c.HasInstallInGraph(name) {
			if effect := c.sideEffect(name, map[string]bool{}); effect != "" {
				return fmt.Errorf("tasks.%s.cache: %s; cache only checks that change nothing outside the work tree", name, effect)
			}
		}
		if len(t.Cache.Paths) == 0 {
			if t.Cache.Paths != nil {
				return fmt.Errorf("tasks.%s.cache.paths: must not be empty", name)
			}
		} else {
			for _, glob := range t.Cache.Paths {
				re, err := CompileGlob(glob)
				if err != nil {
					return fmt.Errorf("tasks.%s.cache.paths: %w", name, err)
				}
				t.Cache.paths = append(t.Cache.paths, re)
			}
			if err := c.validateCachePathRefs(name, name, map[string]bool{}); err != nil {
				return err
			}
		}
		for _, k := range t.Cache.Env {
			if k == "" || strings.ContainsAny(k, "=$ ") {
				return fmt.Errorf("tasks.%s.cache.env: %q is not a variable name", name, k)
			}
		}
		for _, cmd := range t.Cache.Commands {
			if len(cmd.Argv) == 0 {
				return errors.New("tasks." + name + ".cache.commands: an empty command")
			}
		}
	}
	if err := c.validateCacheCoveredBy(); err != nil {
		return err
	}
	return nil
}

// verifyNames reports whether verify lists the task in any of its fields.
func (c *Config) verifyNames(name string) bool {
	return c.Verify != nil && (c.CheckingTask(name) || c.StackTask(name) || c.StackBuild(name) || slices.Contains(c.Verify.Subsets, name))
}

func (c *Config) validateCacheCoveredBy() error {
	for _, name := range slices.Sorted(maps.Keys(c.Tasks)) {
		t := c.Tasks[name]
		if t.Cache == nil {
			continue
		}
		if len(t.Cache.CoveredBy) == 0 {
			continue
		}
		if !t.Cache.CanSkip() {
			return fmt.Errorf("tasks.%s.cache.covered_by: %s has skip: false and always runs", name, name)
		}
		if t.Remote != nil && !*t.Remote {
			return fmt.Errorf("tasks.%s.cache.covered_by: %s has remote: false and must run on this machine itself", name, name)
		}
		if c.verifyNames(name) {
			return fmt.Errorf("tasks.%s.cache.covered_by: verify needs a run of %s itself, remove covered_by or take the task out of verify", name, name)
		}
		for _, covered := range t.Cache.CoveredBy {
			full := c.Tasks[covered]
			if full == nil {
				return fmt.Errorf("tasks.%s.cache.covered_by: unknown task %q", name, covered)
			}
			if full.Cache == nil || !full.Cache.CanSkip() {
				return fmt.Errorf("tasks.%s.cache.covered_by: task %s must have cache with skipping enabled", name, covered)
			}
			if full.Args == ArgsRequired {
				return fmt.Errorf("tasks.%s.cache.covered_by: task %s needs arguments, and only a run without them covers", name, covered)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Tasks)) {
		t := c.Tasks[name]
		if t.Cache == nil {
			continue
		}
		for _, covered := range t.Cache.CoveredBy {
			if full := c.Tasks[covered]; full.Cache != nil && len(full.Cache.CoveredBy) > 0 {
				return fmt.Errorf("tasks.%s.cache.covered_by: task %s also has covered_by; covered tasks cannot have coverage", name, covered)
			}
		}
	}
	return nil
}

// TaskGraphMatches reports whether a task or any task it starts matches.
func (c *Config) TaskGraphMatches(name string, match func(*Task) bool) bool {
	if t := c.Tasks[name]; t != nil && match(t) {
		return true
	}
	for _, ref := range c.StartedBy(name) {
		if t := c.Tasks[ref]; t != nil && match(t) {
			return true
		}
	}
	return false
}

// HasInstallInGraph reports whether a task or any task it starts installs files.
func (c *Config) HasInstallInGraph(name string) bool {
	return c.TaskGraphMatches(name, func(t *Task) bool {
		return slices.ContainsFunc(t.Run, func(s Step) bool { return s.Install != nil })
	})
}

func (c *Config) validateCachePathRefs(root, name string, seen map[string]bool) error {
	if seen[name] {
		return nil
	}
	seen[name] = true
	for _, ref := range c.Tasks[name].Refs() {
		dep := c.Tasks[ref]
		if dep.Cache == nil || len(dep.Cache.Paths) == 0 {
			return fmt.Errorf("tasks.%s.cache: task %s has no cache.paths; its input is the whole tree", root, ref)
		}
		if err := c.validateCachePathRefs(root, ref, seen); err != nil {
			return err
		}
	}
	return nil
}

// CachePaths returns the compiled paths of a task and its deps and inner tasks.
func (c *Config) CachePaths(name string) []*regexp.Regexp {
	t := c.Tasks[name]
	if t == nil || t.Cache == nil || len(t.Cache.Paths) == 0 {
		return nil
	}
	var paths []*regexp.Regexp
	seen := map[string]bool{}
	var visit func(string)
	visit = func(n string) {
		if seen[n] {
			return
		}
		seen[n] = true
		t := c.Tasks[n]
		if t == nil {
			return
		}
		if t.Cache != nil {
			paths = append(paths, t.Cache.paths...)
		}
		for _, ref := range t.Refs() {
			visit(ref)
		}
	}
	visit(name)
	return paths
}

// sideEffects are commands that act outside the work tree: their tasks must
// run every time.
var sideEffects = map[string][]string{
	"graft":  {"deploy", "release", "commit", "amend", "start", "stop", "restart", "testdb"},
	"git":    {"push", "commit", "tag", "merge", "rebase", "reset"},
	"docker": {"push"},
}

// sideEffect names what in task name, its deps or its inner tasks acts
// outside the work tree, or "" when nothing does that graft can see.
func (c *Config) sideEffect(name string, seen map[string]bool) string {
	if seen[name] {
		return ""
	}
	seen[name] = true
	t := c.Tasks[name]
	// A hit returns before the deps and steps: the confirmed run would
	// silently not happen.
	if t.Confirm != "" {
		return fmt.Sprintf("task %s has confirm, whose run a cache hit would skip", name)
	}
	for _, d := range t.Deps {
		if e := c.sideEffect(d, seen); e != "" {
			return e
		}
	}
	for _, s := range t.Run {
		switch {
		case s.Install != nil:
			return fmt.Sprintf("task %s installs files outside the work tree", name)
		case s.ServiceAction != "":
			return fmt.Sprintf("task %s acts on services", name)
		case s.Task != "":
			if e := c.sideEffect(s.Task, seen); e != "" {
				return e
			}
			continue
		}
		words := s.Argv
		if s.Shell != "" {
			words = strings.Fields(s.Shell)
		}
		for i := 0; i+1 < len(words); i++ {
			// Calls cannot see a git command inside an invoked script.
			if slices.Contains(sideEffects[words[i]], words[i+1]) {
				return fmt.Sprintf("task %s runs %s %s", name, words[i], words[i+1])
			}
		}
		if action := commandSideEffect(s.Shell, s.Argv); action != "" {
			return fmt.Sprintf("task %s runs %s", name, action)
		}
		for _, inner := range c.GraftTasks(s) {
			if e := c.sideEffect(inner, seen); e != "" {
				return fmt.Sprintf("task %s runs graft %s: %s", name, inner, e)
			}
		}
	}
	return ""
}

func commandSideEffect(shell string, argv []string) string {
	calls, err := shellcmd.Calls(shell)
	if err != nil { //nolint:silent-error-handling // The neighbouring-word scan remains authoritative for unreadable shell text.
		return ""
	}
	if shell == "" && len(argv) > 0 {
		calls = append(calls, shellcmd.Call{Name: filepath.Base(argv[0]), Args: argv[1:]})
	}
	for i := range calls {
		call := &calls[i]
		index := 0
		if call.Name == "git" {
			index = shellcmd.GitSubcommand(call.Args)
		}
		if index < len(call.Args) && slices.Contains(sideEffects[call.Name], call.Args[index]) {
			return fmt.Sprintf("%s %s", call.Name, call.Args[index])
		}
	}
	return ""
}

// GraftTasks are the tasks step s runs through graft <task> and graft run
// <task>, graft exec -- graft <task> too: they belong to the step as a dep does.
func (c *Config) GraftTasks(s Step) []string {
	words := shellWords(s.Shell)
	for i, arg := range s.Argv {
		if i > 0 && s.Argv[i-1] == "-c" {
			words = append(words, shellWords(arg)...)
		} else {
			words = append(words, arg)
		}
	}
	var names []string
	for i, word := range words {
		if word != "graft" {
			continue
		}
		rest := words[i+1:]
		for len(rest) > 0 && (rest[0] == "run" || strings.HasPrefix(rest[0], "-")) {
			rest = rest[1:]
		}
		if len(rest) == 0 || c.Tasks[rest[0]] == nil {
			continue
		}
		names = append(names, rest[0])
		if picked := c.Tasks[rest[0]].WithArgs; picked != "" && len(rest) > 1 {
			names = append(names, picked)
		}
	}
	return names
}

// shellWords are the words of script without what parts and groups commands.
func shellWords(script string) []string {
	return strings.FieldsFunc(script, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(";&|()`", r) })
}
