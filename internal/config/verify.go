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

func (c *Config) validateTargetVerify(where string, t *DeployTarget) error {
	switch t.Verify {
	case "":
		if len(t.Stack.Argv) > 0 {
			return fmt.Errorf("%s.stack: requires verify: full", where)
		}
	case "full":
		if c.Verify == nil || len(c.Verify.Full) == 0 {
			return fmt.Errorf("%s.verify: requires tasks in verify.full", where)
		}
	default:
		return fmt.Errorf("%s.verify: expected full, got %q", where, t.Verify)
	}
	return nil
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
// A whole-tree task claims no paths on behalf of other tasks.
func (c *Config) CacheIncludes(name string) func(string) bool {
	paths := c.CachePaths(name)
	checking := c.CheckingTask(name)
	return func(path string) bool {
		matches := func(re *regexp.Regexp) bool { return re.MatchString(path) }
		if !checking {
			return !c.CacheExcludeMatches(path) && (len(paths) == 0 || slices.ContainsFunc(paths, matches))
		}
		v := c.Verify
		return len(paths) == 0 || slices.ContainsFunc(paths, matches) || slices.ContainsFunc(v.all, matches) ||
			!slices.ContainsFunc(v.none, matches) && !slices.ContainsFunc(v.listed, matches)
	}
}
