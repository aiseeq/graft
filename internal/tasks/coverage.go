package tasks

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
	"golang.org/x/mod/modfile"
)

// Missing from a report is not evidence of deletion. Discount only names
// previously found in the sources, and never a test reported as skipped.
// Generated tests without a matching declaration keep their weight.
type testSources struct {
	files        map[string][]string
	names        map[string]map[string]bool
	root, runner string
}

func (r *Runner) testSources(name string, tree *gitx.Content) *testSources {
	task := r.Config.Tasks[name]
	s := &testSources{root: r.Root, runner: task.Tests, files: map[string][]string{}, names: map[string]map[string]bool{}}
	modules := map[string]string{}
	if task.Tests == config.TestsGo {
		for file := range tree.RegularFiles() {
			if path.Base(file) == "go.mod" {
				if b, err := os.ReadFile(filepath.Join(r.Root, file)); err == nil {
					modules[path.Dir(file)] = modfile.ModulePath(b)
				}
			}
		}
	}
	for file := range tree.RegularFiles() {
		var pkg string
		if task.Tests == config.TestsGo {
			if !strings.HasSuffix(file, "_test.go") {
				continue
			}
			pkg = sourcePackage(path.Dir(file), modules)
		} else {
			pkg = strings.TrimPrefix(file, strings.TrimSuffix(task.Dir, "/")+"/")
		}
		s.files[pkg] = append(s.files[pkg], file)
	}
	return s
}

func sourcePackage(dir string, modules map[string]string) string {
	for base := dir; ; base = path.Dir(base) {
		if module := modules[base]; module != "" {
			if base == dir {
				return module
			}
			return path.Join(module, strings.TrimPrefix(dir, base+"/"))
		}
		if base == "." {
			return dir
		}
	}
}

var goDeclaration = regexp.MustCompile(`(?m)^func[ \t]+([[:alnum:]_]+)[ \t]*\(`)
var literalTitle = regexp.MustCompile("['\"`]([^'\"`\\n]+)['\"`]")

func (s *testSources) has(pkg, title string) bool {
	if names, ok := s.names[pkg]; ok {
		return names[title]
	}
	re := literalTitle
	if s.runner == config.TestsGo {
		re = goDeclaration
	}
	names := map[string]bool{}
	for _, file := range s.files[pkg] {
		b, err := os.ReadFile(filepath.Join(s.root, file))
		if err != nil {
			return false
		}
		for _, m := range re.FindAllSubmatch(b, -1) {
			names[string(m[1])] = true
		}
	}
	s.names[pkg] = names
	return names[title]
}

func (s *testSources) title(test taskcache.Test) string {
	pkg, title := test[1], test[2]
	if s.runner == config.TestsGo {
		// Each leaf has the weight of one test. Deleting the enclosing
		// function removes all of its leaves from the baseline.
		title, _, _ = strings.Cut(title, "/")
	}
	if s.runner == config.TestsPlaywright {
		if _, rest, ok := strings.Cut(title, "] "); ok {
			title = rest
		}
		if i := strings.LastIndex(title, " › "); i >= 0 {
			title = title[i+len(" › "):]
		}
	}
	if s.runner == config.TestsJest {
		// Jest prefixes the literal name with enclosing describe blocks.
		for !s.has(pkg, title) {
			_, rest, ok := strings.Cut(title, " ")
			if !ok {
				return ""
			}
			title = rest
		}
	}
	return title
}

func (r *Runner) fullRun(name string, c *checkRun, tree *gitx.Content, history []taskcache.Entry) bool {
	if r.Config.Tasks[name].Tests == "" {
		return true
	}
	if c.filtered || c.Packages == 0 || c.Tests == 0 {
		return false
	}
	sources := r.testSources(name, tree)
	seen := map[[2]string]bool{}
	c.Declarations = map[string][]string{}
	for i, group := range [][]taskcache.Test{c.Passed, c.Flaky, c.Failed, c.Skipped} {
		for _, test := range group {
			title := sources.title(test)
			seen[[2]string{test[1], title}] = true
			if i < 2 && c.Result == stats.ResultPass && title != "" && sources.has(test[1], title) {
				c.Declarations[test[1]] = append(c.Declarations[test[1]], title)
			}
		}
	}
	var packages, tests []float64
	for _, previous := range history {
		np, nt := previous.Packages, previous.Tests
		for pkg, titles := range previous.Declarations {
			_, present := c.packages[[2]string{sources.runner, pkg}]
			if len(sources.files[pkg]) == 0 && !present {
				np--
			}
			for _, title := range titles {
				if !seen[[2]string{pkg, title}] && !sources.has(pkg, title) {
					nt--
				}
			}
		}
		packages = append(packages, float64(np))
		tests = append(tests, float64(nt))
	}
	if len(tests) == 0 {
		return true
	}
	return float64(c.Packages) >= 0.8*stats.Median(packages) && float64(c.Tests) >= 0.8*stats.Median(tests)
}

func (r *Runner) noteTestSelection(runner string, words []string, cmd *exec.Cmd) {
	f := r.frames[len(r.frames)-1]
	if f.check == nil || runner == "" || f.check.filtered {
		return
	}
	filtered, err := testSelection(runner, words, cmd, f.remote)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: cannot determine test selection from GOFLAGS: %v. Treating this run as filtered.\n", f.task, err)
		filtered = true
	}
	f.check.filtered = filtered
}

// Selection makes a run partial even if it matches the usual test count.
// Inspect the expanded step and the environment the runner receives.
func testSelection(runner string, words []string, cmd *exec.Cmd, remote bool) (bool, error) {
	if selectionFlags(runner, words) {
		return true, nil
	}
	if len(words) >= 3 && words[1] == "-c" {
		shell := filepath.Base(words[0])
		if (shell == "sh" || shell == "bash") && selectionFlags(runner, strings.Fields(words[2])) {
			return true, nil
		}
	}
	env := cmd.Env
	if remote {
		// remoteCmd passes variables as arguments to env on the host.
		env = cmd.Args
	}
	if runner == config.TestsGo {
		var flags string
		if remote {
			flags = lookupEnvValue(env, goFlagsEnv)
		} else {
			var err error
			flags, err = goFlags(env, cmd.Dir)
			if err != nil {
				return false, err
			}
		}
		args, err := splitGoFlags(flags)
		return selectionFlags(runner, args), err
	}
	prefix := strings.ToUpper(runner) + "_"
	for _, name := range []string{"ARGS", "FLAGS", "OPTIONS"} {
		if selectionFlags(runner, strings.Fields(lookupEnvValue(env, prefix+name))) {
			return true, nil
		}
	}
	selectors := []string{"GREP", "GREP_INVERT", "SHARD", "PROJECT"}
	if runner == config.TestsJest {
		selectors = []string{"TEST_NAME_PATTERN", "TEST_PATH_PATTERN", "TEST_PATH_PATTERNS", "SHARD"}
	}
	for _, name := range selectors {
		if lookupEnvValue(env, prefix+name) != "" {
			return true, nil
		}
	}
	return false, nil
}

func selectionFlags(runner string, words []string) bool {
	for _, word := range words {
		word = strings.Trim(word, "'\"")
		if runner == config.TestsGo {
			word = strings.Trim(strings.TrimPrefix(word, "GOFLAGS="), "'\"")
		}
		if !strings.HasPrefix(word, "-") {
			continue
		}
		name, value, _ := strings.Cut(word, "=")
		if runner == config.TestsGo {
			switch strings.TrimPrefix(strings.TrimLeft(name, "-"), "test.") {
			case "run", "skip", "list", "fuzz":
				return true
			case "short":
				if value != "false" && value != "0" {
					return true
				}
			}
			continue
		}
		// Accept both camelCase and dashed spellings in web runner flags.
		switch strings.ToLower(strings.ReplaceAll(name, "-", "")) {
		case "g", "grep", "grepinvert", "shard", "onlychanged", "k",
			"t", "testnamepattern", "testpathpattern", "testpathpatterns", "testpathignorepatterns",
			"testmatch", "testregex", "runtestsbypath", "findrelatedtests", "filter",
			"o", "changedsince", "changedfileswithancestor", "lastcommit", "f", "onlyfailures",
			"selectprojects", "ignoreprojects", "project", "lastfailed", "testlist", "testlistinvert":
			return true
		}
	}
	return false
}
