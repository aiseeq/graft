package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/proc"
)

var rerunField = regexp.MustCompile(`\{[a-zA-Z_][a-zA-Z_0-9]*\}`)

func (c *Config) validateRerun(name string, spec *Rerun) error {
	where := "tasks." + name
	target := c.Tasks[spec.Task]
	if target == nil {
		return fmt.Errorf("%s.rerun: unknown task %q", where, spec.Task)
	}
	if target.WithArgs != "" {
		return fmt.Errorf("%s.rerun: name an ordinary task instead of alias %q", where, spec.Task)
	}
	if !target.TakesArgs() {
		return fmt.Errorf("%s.rerun: task %s needs {args} in a step", where, spec.Task)
	}
	if spec.Task != name && !c.RecordsRuns(spec.Task) {
		return fmt.Errorf("%s.rerun.task: %s must record runs, add it to verify.full or configure cache and tests", where, spec.Task)
	}
	for _, arg := range spec.Args {
		for _, field := range rerunField.FindAllString(arg, -1) {
			switch field {
			case "{test_re}", "{package}":
			default:
				return fmt.Errorf("%s.rerun: unknown placeholder %s", where, field)
			}
		}
	}
	if err := target.checkRerunSelectors(spec.Args); err != nil {
		return fmt.Errorf("%s.rerun.args: %w", where, err)
	}
	return nil
}

// RerunTemplate is shared by validation, verify and execution. Only a
// direct Go test command has an implicit selector.
func (t *Task) RerunTemplate(name string) *Rerun {
	if t.Rerun != nil || t.Tests != TestsGo {
		return t.Rerun
	}
	for _, step := range t.Run {
		argv := step.Argv
		if step.Shell != "" {
			// Only simple shell commands can use the Go default.
			words, err := SplitCommand(step.Shell)
			if err == nil {
				argv = words
			}
		}
		if len(argv) == 0 || argv[0] != "go" || !slices.Contains(argv, ArgsPlaceholder) {
			continue
		}
		if at, _ := proc.GoSubcommand(argv); at > 0 && argv[at] == "test" {
			return &Rerun{Task: name, Args: []string{"-run", "{test_re}", "{package}"}}
		}
	}
	return nil
}

var rerunSelectors = map[string][]string{
	TestsGo:         {"-run", "-test.run"},
	TestsPlaywright: {"--grep", "-g"},
	TestsJest:       {"--testNamePattern", "-t"},
}

// Validate only the template. A step can change the actual selection,
// so admission for the next rerun depends on the observed tests.
func (t *Task) checkRerunSelectors(words []string) error {
	selectors := rerunSelectors[t.Tests]
	found := false
	for i := 0; i < len(words); i++ {
		word := words[i]
		flag, value, inline := strings.Cut(word, "=")
		if len(word) > 2 && (word[:2] == "-t" || word[:2] == "-g") && slices.Contains(selectors, word[:2]) {
			flag, value, inline = word[:2], strings.TrimPrefix(word[2:], "="), true
		}
		if !slices.Contains(selectors, flag) {
			if strings.Contains(word, "{test_re}") || strings.HasPrefix(word, "-") {
				return fmt.Errorf("%s: use {test_re} only as the value of a %s test selector (%s)", strings.Join(words[max(0, i-1):i+1], " "), t.Tests, strings.Join(selectors, " or "))
			}
			continue
		}
		if !inline && i+1 < len(words) {
			i++
			value = words[i]
		}
		if found || value != "{test_re}" {
			return fmt.Errorf("%s takes a regular expression and requires exactly one {test_re}", flag)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("use {test_re} as the value of a %s test selector", t.Tests)
	}
	return nil
}
