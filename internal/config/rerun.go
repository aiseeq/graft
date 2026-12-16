package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var rerunField = regexp.MustCompile(`\{[a-zA-Z_][a-zA-Z_0-9]*\}`)

func (s Step) rerunWords() []string {
	if s.Shell == "" {
		return s.Argv
	}
	if words, err := SplitCommand(s.Shell); err == nil {
		return words
	}
	// A compound shell step can still have a literal -run {args}.
	words := strings.Fields(s.Shell)
	for i, word := range words {
		words[i] = strings.Trim(word, "'\";")
	}
	return words
}

func (c *Config) validateRerun(name string, spec *Rerun) error {
	where := "tasks." + name
	target := c.Tasks[spec.Task]
	if target == nil {
		return fmt.Errorf("%s.rerun: unknown task %q", where, spec.Task)
	}
	if !target.TakesArgs() {
		return fmt.Errorf("%s.rerun: task %s needs {args} in a step", where, spec.Task)
	}
	if spec.Task != name && !c.RecordsRuns(spec.Task) {
		return fmt.Errorf("%s.rerun.task: %s must record runs, add it to verify.full or configure cache and tests", where, spec.Task)
	}
	selectsTest := false
	for _, arg := range spec.Args {
		for _, field := range rerunField.FindAllString(arg, -1) {
			switch field {
			case "{test}", "{test_re}":
				selectsTest = true
			case "{package}":
			default:
				return fmt.Errorf("%s.rerun: unknown placeholder %s", where, field)
			}
		}
	}
	if !selectsTest {
		return fmt.Errorf("%s.rerun.args: need {test} or {test_re} to select a test", where)
	}
	if err := target.checkRerunArgs(spec.Args); err != nil {
		return fmt.Errorf("%s.rerun.args: %w", where, err)
	}
	return nil
}

// goBoolFlags are the go test and build flags that take no separate value;
// any other flag written without = takes the next word as its value.
var goBoolFlags = []string{
	"a", "asan", "benchmem", "cover", "failfast", "fullpath", "i", "json",
	"linkshared", "msan", "n", "race", "short", "trimpath", "v", "work", "x",
}

// GoPackages returns the indexes of the words go test reads as packages:
// those that are neither flags nor flag values, up to -args, which hands
// the rest to the test binary. go test at the start of a step and {args}
// are not packages either.
func GoPackages(words []string) []int {
	var pkgs []int
	value := false
	for i, w := range words {
		switch {
		case value:
			value = false
		case w == "-args" || w == "--args":
			return pkgs
		case strings.HasPrefix(w, "-"):
			name := strings.TrimLeft(w, "-")
			value = !strings.Contains(name, "=") && !slices.Contains(goBoolFlags, name)
		case w == ArgsPlaceholder:
		case i < 2 && (w == "go" || w == "test"):
		default:
			pkgs = append(pkgs, i)
		}
	}
	return pkgs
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
		if len(argv) >= 2 && argv[0] == "go" && argv[1] == "test" && slices.Contains(argv, ArgsPlaceholder) {
			return &Rerun{Task: name, Args: []string{"-run", "{test_re}", "{package}"}}
		}
	}
	return nil
}

func (t *Task) selector(flag string) bool {
	switch t.Tests {
	case TestsGo:
		return flag == "-run" || flag == "-test.run"
	case TestsPlaywright:
		return flag == "--grep" || flag == "-g"
	case TestsJest:
		return flag == "--testNamePattern" || flag == "-t"
	}
	return false
}

// Check the command after substituting the template. A selector can be
// split across a step and its {args}, or written as a single word.
func (t *Task) checkRerunSelectors(words []string) error {
	found := false
	for i := 0; i < len(words); i++ {
		word := words[i]
		flag, value, inline := strings.Cut(word, "=")
		if len(word) > 2 && (word[:2] == "-t" || word[:2] == "-g") && t.selector(word[:2]) {
			flag, value, inline = word[:2], strings.TrimPrefix(word[2:], "="), true
		}
		if !t.selector(flag) {
			if strings.Contains(word, "{test}") || strings.Contains(word, "{test_re}") || flag == "-skip" || flag == "--grep-invert" {
				return fmt.Errorf("%s: use {test_re} only as the value of a %s test selector", strings.Join(words[max(0, i-1):i+1], " "), t.Tests)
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

func (t *Task) checkRerunArgs(args []string) error {
	packages := strings.Count(strings.Join(args, "\x00"), "{package}")
	if packages > 1 {
		return fmt.Errorf("use {package} only once")
	}
	for _, step := range t.Run {
		words := step.rerunWords()
		if strings.Count(strings.Join(words, "\x00"), ArgsPlaceholder) > 1 {
			return fmt.Errorf("pass {args} only once per step")
		}
		for i, word := range words {
			if !strings.Contains(word, ArgsPlaceholder) {
				continue
			}
			filled := args
			if word != ArgsPlaceholder {
				if len(args) != 1 {
					return fmt.Errorf("%s can take only one argument, use a separate {args} word", word)
				}
				filled = []string{strings.ReplaceAll(word, ArgsPlaceholder, args[0])}
			}
			command := slices.Concat(words[:i], filled, words[i+1:])
			if err := t.checkRerunSelectors(command); err != nil {
				return err
			}
			if packages == 1 {
				if extra := fixedRerunPath(command); extra != "" {
					return fmt.Errorf("remove the fixed package or path %q from the step or template when using {package}", extra)
				}
			}
		}
	}
	return nil
}

func fixedRerunPath(words []string) string {
	for i := 0; i+1 < len(words); i++ {
		if words[i] == "go" && words[i+1] == "test" {
			return fixedGoPackage(words[i:])
		}
	}
	// Wrapper scripts may compute paths dynamically. Check visible file
	// arguments, leaving the interpreter's own script path alone.
	direct := false
	for i, word := range words {
		if word == "jest" || word == "test" && i > 0 && words[i-1] == "playwright" {
			direct = true
			continue
		}
		if i == 0 || strings.HasPrefix(word, "-") || strings.Contains(word, "=") || strings.Contains(word, "{package}") || word == "{test_re}" {
			continue
		}
		switch words[i-1] {
		case "sh", "bash", "node", "python", "python3", "--config", "-c", "--reporter", "--workers", "--project", "--timeout", "--retries", "--maxWorkers":
			continue
		}
		if direct || strings.ContainsAny(word, "/.") {
			return word
		}
	}
	return ""
}

func fixedGoPackage(command []string) string {
	for _, pos := range GoPackages(command) {
		if command[pos] != "{package}" {
			return command[pos]
		}
	}
	for _, word := range command {
		if word == "-args" || word == "--args" || word == "--" {
			return word
		}
	}
	return ""
}
