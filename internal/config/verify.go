package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// Verify describes the tasks that together check the tree.
type Verify struct {
	Full              []string `yaml:"full"`
	Subsets           []string `yaml:"subsets"`
	All               []string `yaml:"all"`
	None              []string `yaml:"none"`
	Stack             Stack    `yaml:"stack"`
	all, none, listed []*regexp.Regexp
}

// Stack describes the running system shared by the worktrees.
type Stack struct {
	ID    Command  `yaml:"id"`
	Check Command  `yaml:"check"`
	Tasks []string `yaml:"tasks"`
	Build []string `yaml:"build"`
}

func (c *Config) validateVerify() error {
	v := c.Verify
	if v == nil {
		return nil
	}
	if len(v.Stack.Tasks) > 0 {
		if len(v.Stack.ID.Argv) == 0 {
			return errors.New("verify.stack.tasks requires verify.stack.id")
		}
		if len(v.Stack.Check.Argv) == 0 {
			return errors.New("verify.stack.tasks requires verify.stack.check")
		}
	}
	for _, group := range []struct {
		field string
		names []string
	}{
		{"full", v.Full}, {"subsets", v.Subsets}, {"stack.tasks", v.Stack.Tasks}, {"stack.build", v.Stack.Build},
	} {
		seen := map[string]bool{}
		for _, name := range group.names {
			if c.Tasks[name] == nil {
				return fmt.Errorf("verify.%s: unknown task %q", group.field, name)
			}
			if seen[name] {
				return fmt.Errorf("verify.%s: duplicate task %q", group.field, name)
			}
			seen[name] = true
		}
	}
	for _, name := range v.Stack.Tasks {
		if slices.Contains(v.Stack.Build, name) {
			return fmt.Errorf("verify.stack: %s cannot both build and test the stack", name)
		}
	}
	for _, name := range v.Full {
		if slices.Contains(v.Subsets, name) {
			return fmt.Errorf("verify: %s is in both full and subsets", name)
		}
		// The pass of name does not tell on which stack that task ran, its own does.
		for _, ref := range c.StartedBy(name) {
			if c.StackTask(ref) && !slices.Contains(v.Full, ref) {
				return fmt.Errorf("verify.full: %s starts %s of verify.stack.tasks: add %s to verify.full too", name, ref, ref)
			}
		}
		v.listed = append(v.listed, c.CachePaths(name)...)
	}
	for _, g := range []struct {
		field    string
		globs    []string
		compiled *[]*regexp.Regexp
	}{
		{"all", v.All, &v.all}, {"none", v.None, &v.none},
	} {
		for _, glob := range g.globs {
			re, err := CompileGlob(glob)
			if err != nil {
				return fmt.Errorf("verify.%s: %w", g.field, err)
			}
			*g.compiled = append(*g.compiled, re)
		}
	}
	return nil
}

// VerifyFull is the value of verify of a deploy target or an install task that
// requires a passing full run of every task in verify.full.
const VerifyFull = "full"

// Installs reports whether a task installs files.
func (c *Config) Installs() bool {
	for _, t := range c.Tasks {
		if slices.ContainsFunc(t.Run, func(s Step) bool { return s.Install != nil }) {
			return true
		}
	}
	return false
}

func (c *Config) validateVerifyFull(where, value string) error {
	if value != "" && value != VerifyFull {
		return fmt.Errorf("%s.verify: only full is supported, got %q", where, value)
	}
	if value == VerifyFull && (c.Verify == nil || len(c.Verify.Full) == 0) {
		return fmt.Errorf("%s.verify: full requires verify.full in .graft.yaml", where)
	}
	return nil
}

// StartedBy are the deps and inner tasks of task name, theirs included.
func (c *Config) StartedBy(name string) []string {
	seen := map[string]bool{name: true}
	var refs []string
	var visit func(t *Task)
	visit = func(t *Task) {
		next := slices.Clone(t.Deps)
		for _, s := range t.Run {
			if s.Task != "" {
				next = append(next, s.Task)
			} else {
				next = append(next, c.GraftTasks(s)...)
			}
		}
		for _, ref := range next {
			if !seen[ref] && c.Tasks[ref] != nil {
				seen[ref] = true
				refs = append(refs, ref)
				visit(c.Tasks[ref])
			}
		}
	}
	if t := c.Tasks[name]; t != nil {
		visit(t)
	}
	return refs
}

// CheckingTask uses a version-independent cache key.
func (c *Config) CheckingTask(name string) bool {
	return c != nil && c.Verify != nil && slices.Contains(c.Verify.Full, name)
}

// RecordsRuns includes cached test tasks even before a project adopts verify.
func (c *Config) RecordsRuns(name string) bool {
	t := c.Tasks[name]
	return c.CheckingTask(name) || t != nil && t.Cache != nil && (t.Tests != "" || !t.Cache.CanSkip() || c.StackTask(name))
}

func (c *Config) StackTask(name string) bool {
	return c != nil && c.Verify != nil && slices.Contains(c.Verify.Stack.Tasks, name)
}

func (c *Config) StackBuild(name string) bool {
	return c != nil && c.Verify != nil && slices.Contains(c.Verify.Stack.Build, name)
}

// CacheIncludes adds common and unclaimed files to every checking task.
// A whole-tree task claims no paths on behalf of other tasks and has all but
// the unclaimed files of verify.none.
func (c *Config) CacheIncludes(name string) func(string) bool {
	paths := c.CachePaths(name)
	checking := c.CheckingTask(name)
	return func(path string) bool {
		matches := func(re *regexp.Regexp) bool { return re.MatchString(path) }
		if !checking {
			return !c.CacheExcludeMatches(path) && (len(paths) == 0 || slices.ContainsFunc(paths, matches))
		}
		v := c.Verify
		if slices.ContainsFunc(paths, matches) || slices.ContainsFunc(v.all, matches) {
			return true
		}
		if slices.ContainsFunc(v.listed, matches) {
			return len(paths) == 0
		}
		return !slices.ContainsFunc(v.none, matches)
	}
}
