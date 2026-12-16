package tasks

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/taskcache"
)

const maxReruns = 5

func (r *Runner) tryRerunPlace(name string) *loadgate.RerunPlace {
	var place *loadgate.RerunPlace
	path, err := loadLock()
	if err == nil {
		place, err = loadgate.TryRerun(path, r.kind(name))
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: cannot take rerun priority: %v, using ordinary placement\n", name, err)
	}
	return place
}

func rerunTemplate(name string, t *config.Task) *config.Rerun {
	if t.Rerun != nil {
		return t.Rerun
	}
	if t.Tests == config.TestsGo {
		for _, step := range t.Run {
			argv := step.Argv
			if step.Shell != "" {
				var err error
				argv, err = config.SplitCommand(step.Shell)
				if err != nil {
					// A compound script needs an explicit selector.
					continue
				}
			}
			if isDirectGoTest(argv) && slices.Contains(argv, config.ArgsPlaceholder) {
				return &config.Rerun{Task: name, Args: []string{"-run", "{test_re}", "{package}"}}
			}
		}
	}
	return nil
}

func rerunTitle(test taskcache.Test) string {
	title := test[2]
	switch test[0] {
	case config.TestsGo:
		title, _, _ = strings.Cut(title, "/")
	case config.TestsPlaywright:
		if rest, ok := strings.CutPrefix(title, "["); ok {
			if _, plain, ok := strings.Cut(rest, "] "); ok {
				title = plain
			}
		}
		// Playwright joins describe titles with spaces for --grep.
		title = strings.ReplaceAll(title, " › ", " ")
	}
	return title
}

type singleRun struct {
	title string
	args  []string
	tests []taskcache.Test
}

// The report counts leaves and browser projects separately. One printed
// command may cover several of them. Keep the original IDs for later reports.
func singleRuns(spec *config.Rerun, failed []taskcache.Test) ([]singleRun, int) {
	var runs []singleRun
	seen := map[string]int{}
	for _, test := range failed {
		title := rerunTitle(test)
		if title == "" {
			continue
		}
		fill := strings.NewReplacer("{package}", test[1], "{test}", title, "{test_re}", "^"+regexp.QuoteMeta(title)+"$")
		args := slices.Clone(spec.Args)
		for i, arg := range args {
			args[i] = fill.Replace(arg)
		}
		key := strings.Join(args, "\x00")
		i, ok := seen[key]
		if !ok {
			i = len(seen)
			seen[key] = i
			if i < maxReruns {
				runs = append(runs, singleRun{title: title, args: args})
			}
		}
		if i < maxReruns {
			runs[i].tests = append(runs[i].tests, test)
		}
	}
	return runs, len(seen) - len(runs)
}

type workLine struct {
	runner           *Runner
	dir, head, whole string
}

func (l workLine) includes(e taskcache.Entry) bool {
	if e.Dirty {
		return e.Project == l.runner.project()
	}
	if e.Content == l.whole {
		return true
	}
	if e.Head == "" || l.head == "" {
		return false
	}
	ok, err := l.runner.Repo.IsAncestor(e.Head, l.head)
	return err == nil && ok
}

func (l workLine) lastFailure(name string) (taskcache.Entry, error) {
	var failure taskcache.Entry
	err := taskcache.VisitRuns(l.dir, name, l.runner.recordRepo(), func(e taskcache.Entry) bool {
		if e.Result == stats.ResultFail && l.includes(e) {
			failure = e
			return false
		}
		return true
	})
	return failure, err
}

// Match argv, never a command string or a user-supplied regular expression.
// A separate rerun task may be the target of more than one check.
func (r *Runner) matchesRerun(name string, args []string) bool {
	if len(args) == 0 {
		return false
	}
	var line workLine
	for _, source := range slices.Sorted(maps.Keys(r.Config.Tasks)) {
		task := r.Config.Tasks[source]
		spec := rerunTemplate(source, task)
		if spec == nil || spec.Task != name || !r.Config.RecordsRuns(source) {
			continue
		}
		if line.runner == nil {
			var err error
			line, err = r.currentLine()
			if err != nil {
				fmt.Fprintf(r.Stderr, "graft: cannot check rerun priority: %v\n", err)
				return false
			}
		}
		failure, err := line.lastFailure(source)
		if err != nil {
			fmt.Fprintf(r.Stderr, "graft: %s: cannot read failed runs: %v\n", source, err)
			continue
		}
		if failure.Record == nil {
			continue
		}
		runs, _ := singleRuns(spec, failure.Failed)
		for _, run := range runs {
			if slices.Equal(run.args, args) {
				return true
			}
		}
	}
	return false
}

func (r *Runner) currentLine() (workLine, error) {
	dir, err := taskcache.Dir()
	if err != nil {
		return workLine{}, err
	}
	tree, err := r.content()
	if err != nil {
		return workLine{}, err
	}
	return r.lineOn(dir, tree)
}

func (r *Runner) lineOn(dir string, tree *gitx.Content) (workLine, error) {
	whole, err := r.wholeTree(tree)
	return workLine{runner: r, dir: dir, head: tree.Head, whole: whole}, err
}
