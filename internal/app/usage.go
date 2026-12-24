package app

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// ProjectConfig loads the config of the project in the current directory.
// found is false outside a project (no repository or no .graft.yaml), where
// graft still answers help.
func (a *App) ProjectConfig() (cfg *config.Config, found bool, err error) {
	_, cfg, found, err = a.openProject()
	return cfg, found, err
}

// openProject is open with no project, outside a repository or without a
// config, not an error: found is false then.
func (a *App) openProject() (repo *gitx.Repo, cfg *config.Config, found bool, err error) {
	repo, cfg, err = a.open()
	if errors.Is(err, gitx.ErrNotRepo) || errors.Is(err, config.ErrNotFound) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	return repo, cfg, true, nil
}

// bumps reports whether graft commit bumps the version; without a project
// every option is shown.
func bumps(cfg *config.Config) bool {
	return cfg == nil || cfg.Version.Mode == config.ModeFile
}

// CommitSyntax is the graft commit command line the project allows.
func CommitSyntax(cfg *config.Config) string {
	if bumps(cfg) {
		return "graft commit [--minor|--major] [--allow-empty] (-m <msg>... | -F <file> | -F -) [--no-deps [--reason TEXT]] [--no-cache] [--past-load REASON]"
	}
	return "graft commit (-m <msg>... | -F <file> | -F -) [--no-deps [--reason TEXT]] [--no-cache] [--past-load REASON]"
}

// CommitSummary says what graft commit does in the project.
func CommitSummary(cfg *config.Config) string {
	steps := []string{}
	if bumps(cfg) {
		steps = append(steps, "bump the version")
	}
	steps = append(steps, "stage all", "check")
	switch {
	case cfg == nil:
		steps = append(steps, "commit with the work item key from the branch name")
	case cfg.Ticket != nil:
		steps = append(steps, "commit with the work item key from the branch name")
	default:
		steps = append(steps, "commit")
	}
	if cfg != nil && len(cfg.Push.Remotes) > 0 {
		steps = append(steps, "push to "+strings.Join(cfg.Push.Remotes, ", "))
	} else {
		steps = append(steps, "push to every remote")
	}
	return strings.Join(steps, ", ")
}

// commitHowTo is the pre-commit hook's answer to a plain git commit.
func commitHowTo(cfg *config.Config) string {
	var b strings.Builder
	b.WriteString("plain git commit is not used in this repository; commit with graft:\n")
	line := func(cmd, what string) { fmt.Fprintf(&b, "  %-38s %s\n", cmd, what) }
	if bumps(cfg) {
		line(`graft commit -m "fix: ..."`, "patch version")
		line(`graft commit --minor -m "feat: ..."`, "minor version")
		line(`graft commit --major -m "feat!: ..."`, "major version")
		line(`graft commit --allow-empty -m "chore: link ..."`, "empty link commit without a version bump")
	} else {
		line(`graft commit -m "fix: ..."`, "commit")
		line(`graft commit --allow-empty -m "chore: link ..."`, "empty link commit")
	}
	line("graft amend", "fold the work tree into the last, unpushed commit")
	b.WriteString("graft commit: " + CommitSummary(cfg) + "\n")
	b.WriteString("in a copy made to try something out: git remote remove <name> for each of its remotes, then graft commit pushes nothing")
	return b.String()
}

// ProjectHelp lists described or confirmed tasks and the project's services.
func (a *App) ProjectHelp(cfg *config.Config) error {
	var b strings.Builder
	if len(cfg.Services) > 0 || cfg.TestDB != nil {
		b.WriteString("graft: service start_timeout and test_db ready_timeout set how often a long readiness wait is reported; a live process or container is awaited until ready, and only its exit or context cancellation fails the wait.\n")
	}
	var goTests []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Tasks)) {
		t := cfg.Tasks[name]
		if t.Tests == config.TestsGo && !t.Heavy {
			goTests = append(goTests, name)
		}
	}
	if len(goTests) > 0 {
		fmt.Fprintf(&b, "\ngraft: tasks %s use tests: go without heavy: true; add heavy: true%s to wait for the machine and get the Go test environment\n", strings.Join(goTests, ", "), inPlaceOfAwaits(cfg, goTests))
	}
	if names := tasksWithUnskippableHeavyDep(cfg); len(names) > 0 {
		fmt.Fprintf(&b, "\ngraft: tasks %s always run a heavy dependency that cannot be skipped; add heavy: true to the task%s\n", strings.Join(names, ", "), inPlaceOfAwaits(cfg, names))
	}
	if len(cfg.Tasks) > 0 {
		var rows [][2]string
		for _, name := range slices.Sorted(maps.Keys(cfg.Tasks)) {
			// A confirmed task must be visible even without a description.
			if t := cfg.Tasks[name]; t.Desc != "" || t.Confirm == "sudo" {
				desc := t.Desc
				if t.Confirm == "sudo" {
					desc += " [changes prod; asks for confirmation]"
				}
				rows = append(rows, [2]string{taskSyntax(name, t), desc})
			}
		}
		b.WriteString("\nTasks (graft <task> [-- args]; graft tasks lists all):\n")
		writeRows(&b, "  ", rows)
	}
	if len(cfg.Services) > 0 {
		var rows [][2]string
		for _, name := range slices.Sorted(maps.Keys(cfg.Services)) {
			s := cfg.Services[name]
			desc := s.Desc
			if s.SystemdUnit != "" {
				desc = strings.TrimSpace(desc + " [systemd --user " + s.SystemdUnit + "]")
			}
			rows = append(rows, [2]string{name, desc})
		}
		b.WriteString("\nServices (graft start|stop|restart [service]; graft status; graft logs <service> [-f]):\n")
		writeRows(&b, "  ", rows)
	}
	_, err := io.WriteString(a.Stdout, b.String())
	return err
}

// inPlaceOfAwaits ends the advice to mark tasks heavy where one of them awaits
// another machine: the two fields together are a config error.
func inPlaceOfAwaits(cfg *config.Config, names []string) string {
	if slices.ContainsFunc(names, func(name string) bool { return cfg.Tasks[name].Awaits != "" }) {
		return " in place of awaits"
	}
	return ""
}

func tasksWithUnskippableHeavyDep(cfg *config.Config) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Tasks)) {
		if cfg.Tasks[name] == nil || cfg.Tasks[name].Heavy || cfg.Tasks[name].Cache.CanSkip() && !taskGraphInstalls(cfg, name, map[string]bool{}) {
			continue
		}
		seen := map[string]bool{name: true}
		var walk func(string) bool
		walk = func(parent string) bool {
			t := cfg.Tasks[parent]
			if t == nil {
				return false
			}
			for _, depName := range t.Refs() {
				if seen[depName] {
					continue
				}
				seen[depName] = true
				dep := cfg.Tasks[depName]
				if dep == nil {
					continue
				}
				installs := taskGraphInstalls(cfg, depName, map[string]bool{})
				if dep.Heavy && (!dep.Cache.CanSkip() || installs) {
					return true
				}
				// A cached intermediate can skip its whole subtree on a hit.
				if dep.Cache.CanSkip() && !installs {
					continue
				}
				if walk(depName) {
					return true
				}
			}
			return false
		}
		if walk(name) {
			names = append(names, name)
		}
	}
	return names
}

func taskGraphInstalls(cfg *config.Config, name string, seen map[string]bool) bool {
	if seen[name] {
		return false
	}
	seen[name] = true
	t := cfg.Tasks[name]
	if t == nil {
		return false
	}
	for _, step := range t.Run {
		if step.Install != nil || step.Task != "" && taskGraphInstalls(cfg, step.Task, seen) {
			return true
		}
	}
	for _, dep := range t.Deps {
		if taskGraphInstalls(cfg, dep, seen) {
			return true
		}
	}
	return false
}

// nameColumn caps the width of the name column: one long task syntax must not
// push every description to the right edge.
const nameColumn = 24

// writeRows prints name and description columns. A name wider than the
// column gets its description on the next line.
func writeRows(b *strings.Builder, indent string, rows [][2]string) {
	width := 0
	for _, r := range rows {
		if n := len(r[0]); n <= nameColumn {
			width = max(width, n)
		}
	}
	for _, r := range rows {
		switch {
		case r[1] == "":
			fmt.Fprintf(b, "%s%s\n", indent, r[0])
		case len(r[0]) <= width:
			fmt.Fprintf(b, "%s%-*s  %s\n", indent, width, r[0], r[1])
		default:
			fmt.Fprintf(b, "%s%s\n%s%*s  %s\n", indent, r[0], indent, width, "", r[1])
		}
	}
}

// taskSyntax is the task's command line: name, and what it takes after --.
// A usage that already brackets its optional parts is not bracketed again.
func taskSyntax(name string, t *config.Task) string {
	switch {
	case !t.TakesArgs():
		return name
	case t.Args == config.ArgsRequired, strings.HasPrefix(t.Usage, "["):
		return name + " -- " + t.UsageText()
	default:
		return name + " [-- " + t.UsageText() + "]"
	}
}

// Tasks lists every task with its deps, building blocks included.
func (a *App) Tasks() error {
	_, cfg, err := a.open()
	if err != nil {
		return err
	}
	if len(cfg.Tasks) == 0 {
		a.printf("no tasks in .graft.yaml")
		return nil
	}
	var rows [][2]string
	for _, name := range slices.Sorted(maps.Keys(cfg.Tasks)) {
		t := cfg.Tasks[name]
		line := t.Desc
		if len(t.Deps) > 0 {
			line = strings.TrimSpace(line + " (deps: " + strings.Join(t.Deps, ", ") + ")")
		}
		rows = append(rows, [2]string{taskSyntax(name, t), line})
	}
	var b strings.Builder
	writeRows(&b, "", rows)
	_, err = io.WriteString(a.Stdout, b.String())
	return err
}
