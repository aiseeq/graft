package main

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/aiseeq/graft/v2/internal/app"
	"github.com/aiseeq/graft/v2/internal/config"
)

// command is one entry of graft help. applies decides whether the project's
// config makes it usable; outside a project every command is shown.
type command struct {
	name    string
	syntax  func(cfg *config.Config) []string
	summary func(cfg *config.Config) string
	applies func(cfg *config.Config) bool
	// details is what graft <command> -h adds to the summary.
	details string
}

func fixed(lines ...string) func(*config.Config) []string {
	return func(*config.Config) []string { return lines }
}

func text(s string) func(*config.Config) string {
	return func(*config.Config) string { return s }
}

var commands = []command{
	{name: "commit", syntax: func(c *config.Config) []string { return []string{app.CommitSyntax(c)} }, summary: app.CommitSummary, details: "A light commit runs content checks without the gate; run graft gate for the full gate. --no-deps and --reason are accepted with a notice because graft commit no longer runs merge.deps."},
	{name: "amend", syntax: fixed("graft amend [--reset-author]"), summary: text("stage all, check, fold into the last unpushed commit"), details: "An amend runs content checks without the gate; run graft gate for the full gate. --reset-author makes Git set the amended commit's author to the current configured identity and permits an author-only amend on a clean tree."},
	{name: "release", syntax: releaseSyntax, summary: text("tag the pushed HEAD with the version, after pushing its branch, and push the tag"),
		applies: func(c *config.Config) bool { return c.Version.Mode != config.ModeNone }},
	{name: "version", syntax: fixed("graft version [--describe]", "graft version bump [--minor|--major]"), summary: text("print the project version; --describe: the build identity, for stamping binaries; bump: raise it in the files without committing (version mode file)")},
	{name: "init", syntax: fixed("graft init", "graft init --global"), summary: text("install the git hooks and pinned tools; --global: install the leak pre-push hook for all repositories")},
	{name: "verify", syntax: fixed("graft verify [--full]", "graft verify <task>…"), summary: text("show checking tasks and missing runs on this tree, with --full for the exact tree; with task names fail unless each of them has passed on its inputs as they are now, and print what to run"), details: "It starts none of the tasks."},
	{name: "check", syntax: fixed("graft check [--secrets | --ignored-sources]"), summary: text("check staged changes and new ignore rules; --secrets or --ignored-sources: audit just that check, even without .graft.yaml")},
	{name: "leaks", syntax: fixed("graft leaks (--all | <revision>…)"), summary: text("scan commits for the private names and terms of the user config (leaks)")},
	{name: "gate", syntax: fixed("graft gate [--no-cache]"), summary: text("run the gate (go vet ./... in every Go module first; go_vet.enabled: false or go_vet.exclude skips it)"), details: "What gofmt -l and go fix -diff (go_fix.enabled) would change is printed and does not fail the gate; a file that does not parse or a package that does not compile does."},
	{name: "merge", syntax: fixed("graft merge [--mode rebase|merge] [--no-deps [--reason TEXT]] [-m MESSAGE] [--past-load REASON] <branch>"), summary: text("check a candidate merge into the trunk in a temporary worktree, push to every remote when configured and fast-forward the local trunk"), details: "Without remotes, runs the same checks and fast-forwards the local trunk without pushing. Conflicts limited to version.file and one module's go.mod/go.sum are resolved only for recognized version and module raises; unrelated module-file changes and other conflicts are refused. Runs merge.deps after the gate and content checks. --no-deps skips merge.deps and prints that, with the --reason when given. The repository lock stays held through the checks. merge.after_timeout reports when an after task runs longer than its limit; it does not cancel the task. The source branch is not changed."},
	{name: "hook", syntax: fixed("graft hook (pre-commit|global-pre-commit|post-merge)", "graft hook pre-push <remote> <url>"), summary: text("entry point of the installed hooks")},
	{name: "flags", syntax: fixed(
		"graft flags [status] [--env E]",
		"graft flags show <id> [--env E]",
		"graft flags ack <id> [--reason R] [--env E]",
		"graft flags mute <id> [--reason R] [--match S] [--in subject|body|key] [--all-envs] [--env E]",
	), summary: text("review the project's event journal: status, show, ack, mute"),
		applies: func(c *config.Config) bool { return c.Flags != nil }},
	{name: "deploy", syntax: fixed(
		"graft deploy [--no-cache] [--redeploy] [--take-back --reason TEXT] [--unapproved] [--past-freeze REASON] [--past-load REASON] [--glint-ticket KEY] <target> [-- script args]",
		"graft deploy freeze <target> [Jira version] [--no-cache]",
		"graft deploy thaw <target> [--reason REASON] [--no-cache]",
		"graft deploy status <target> [--no-cache] [-- args]",
		"graft deploy logs <target> [--lines N] [--grep RE] [--no-cache] [-- args]",
		"graft deploy check <target> [--no-cache]",
		"graft deploy versions [--no-cache]",
		"graft deploy sweep <target> [--apply] [--no-cache]",
		"graft deploy handover <target> [KEY...] [--glint-ticket KEY] [--no-cache]",
		"graft deploy check-head [--no-cache]",
	), summary: text("run the project's deploy script between graft's checks; status, logs, what a deploy would refuse, the versions the targets run, the items git and the target contradict, the items held for their comment"),
		details: "freeze <target> <Jira version> cuts the configured release branch and records the active freeze; without a version it shows the freeze. The required target accepts that branch and items in the frozen version; --past-freeze REASON records an exceptional deploy, and hotfix deploys are journaled. freeze.advisory tasks warn and are recorded on the frozen branch during deploy, merge and file-mode release. A successful deploy of the frozen branch to the release target ends the freeze; thaw <target> [--reason REASON] ends it manually. Without a terminal, fingerprint confirmation waits until success, cancellation, 10 refused requests or a non-retryable refusal and reports the wait every 10 minutes. Heavy deploy tasks wait for their load admission as long as it takes and neither fail for the wait nor start over the limit; deploy.load_wait.budget only measures the wait, and each task says once when it is spent. deploy.load_wait.then is ignored with a warning; the deploy passes GRAFT_LOAD_THEN=fail to the older releases the script starts and warns of another value.",
		applies: func(c *config.Config) bool { return c.Deploy != nil }},
	{name: "run", syntax: fixed("graft <task> [--heavy] [--past-load REASON] [-- args]", "graft run <task> [--heavy] [--no-cache] [--past-load REASON] [-- args]", "graft <task> [--heavy] [--no-cache] --rerun [TEST]", "graft run <task> [--heavy] [--no-cache] --rerun [TEST]"), summary: text("run a task with its deps"),
		details: "--rerun repeats up to five failed tests one at a time. TEST selects one of the names shown by graft verify. Only arguments generated from the failure qualify for rerun priority.\nAn unmarked task that is heavy by history refuses before its steps unless run with --heavy; that refusal exits 75, and so does a light task when a failed step contains a refusal from a nested graft, including with keep_going; a step’s own exit 75 is an ordinary failure. Where the refusal marker under TMPDIR cannot be created, a warning (refusal marker unavailable) is printed once, and a nested refusal then exits 1 as an ordinary failure. A nested refusal may follow other work, so repeat with --heavy only when repeating the command is safe, as for checks. An {install: paths} step waits for other deployments started by graft on this machine, naming their project and target and reporting again every lock.timeout while they remain active; a top-level deployment whose own process asks a person to confirm its target is named in one line and not waited for, and once confirmed it waits for an install already replacing files; a task's or a nested deployment's confirmation is waited for. Lock waits also report the holder and elapsed time every lock.timeout; they end when the lock is released or the command is cancelled.",
		applies: func(c *config.Config) bool { return len(c.Tasks) > 0 }},
	{name: "tasks", syntax: fixed("graft tasks"), summary: text("list every task, building blocks included"),
		applies: func(c *config.Config) bool { return len(c.Tasks) > 0 }},
	{name: "start", syntax: fixed("graft start|stop|restart [service]", "graft logs <service> [--lines N] [-f]"), summary: text("start services through systemd --user; stop, restart, logs"),
		applies: func(c *config.Config) bool { return len(c.Services) > 0 }},
	{name: "exec", syntax: fixed(execSyntax),
		summary: text("run a command that is not a task, recorded in the stats as exec; --heavy: queue for the machine as heavy tasks do, {threads} and GRAFT_THREADS from load.threads"),
		details: "--local: with --heavy, keep this command on this machine for something only this machine has, though remote_heavy is configured. Under the user's remote_heavy a heavy command goes to its host first unless it is bound to this machine (a container, a service, a file it writes or an outside path it cannot send, see README, remote_heavy). Graft parses shell text, follows sourced files, the scripts a shell starts in any form (options, env, timeout, sh -c, cd) and the recipes of a Makefile up to eight levels without cycles, and reads script files passed to Python, Node, Perl and Ruby; a step whose shell script it cannot read (a name only the run knows, a pipe) stays here and says which. A program in a variable, an array or a substitution is taken for a wrapper: each value the text gives it and the script after it are read. A file sourced by a variable's name does not keep the step, nor does what an alias or a launcher unknown to it starts: README lists what is let go.\n" +
			"The user's remote_heavy can send named regular input files outside the tree through WORKER_PC_TREES. The host mounts them read-only at the same paths and checks SHA-256 before running the step. A mismatch runs it here. Limits are 64 MiB per file, 128 MiB and 64 files per step. Directories, links, ELF programs, private names, overlapping entries and explicit outputs stay here. Named Go -overlay replacements must qualify too. With outside files the host checks nearby paths before releasing output. A change, a failed check or a nonzero step exit triggers a local retry, except on interruption and when the only outside files belong to a Go -overlay.\n" +
			"remote_heavy.git defaults to false. References to git or .git in inspected text keep a step here. A host Git found through PATH triggers a local retry and a versioned stats record if it exits 128 with 'not a git repository' and its repository location is inside the copy. When GIT_DIR is set, the check uses GIT_DIR and, if set, GIT_WORK_TREE, without considering the working directory; otherwise it uses the working directory after -C and GIT_WORK_TREE. The memory lasts 15 days from the host run, and a run here does not extend it. Direct reads of .git, absolute Git paths and a file sourced or a program named by a variable may give different results on the host. Set remote_heavy.git: true when run carries the tree's Git metadata. For example, use run: [scripts/remote.sh, run, --with-git, --tree, '{root}', --] if the script supports that flag. With git: true, Git text checks and Git memory are disabled, and the step uses the host's Git on PATH; host write detection ignores index and index.lock in every Git directory inside the copied tree, nested repositories included, while other Git metadata writes trigger a local retry; a .git file naming a Git directory outside the tree leaves that directory's writes unseen.\n" +
			"The host run needs remote_heavy.run to name {root} so its wrapper detects changed, new, and deleted tree paths (without it only go test and go vet without output files go); the step that wrote paths runs again here, and only later task steps continue here, while earlier steps are not repeated. Later runs stay here for 3 days by a memory key in stats made from project, task and the complete unfilled step text (shell script or argv); the key stores its hash. For exec --heavy it uses project and the complete command text. Older stats without a key use their recorded step text. This memory does not override explicit remote: true. --local needs no reason. Before queuing, you may see a suggested command without --local. It can leave log handling here by placing the heavy call inside bash -c or moving a single redirect to the caller. A script that cannot travel may go as text. The requested command still runs here. Nested calls with GRAFT_HEAVY_BY and mut --group get no suggestion. A nested project task still follows its own remote_heavy rule; set remote: false when it needs this machine's data. On a remote_heavy host, nested grafts keep heavy work there.\n" +
			"A heavy task prints graft: <task>: heavy when it starts; history may add its median and p90 without waits. The admission line follows when it enters the queue. A heavy command prints graft: <name>: heavy, admitted after <seconds>s at each start, with three decimal places; an immediate or inherited admission prints 0.000s. With remote_heavy, the host prints the line.\n" +
			"--env: with --heavy, a variable of the caller's that remote_heavy's host gets too (GRAFT_PASS_ENV, for the grafts the command starts too): the host gets the task's env, the threads and GOOS, GOARCH, GOFLAGS, CGO_ENABLED, GOEXPERIMENT, not the caller's other variables, so FOO=1 graft exec --heavy -- go test does not see FOO there; pass it with --env FOO, or use --local only when the command needs something this machine has that the host does not.\n" +
			"The heavy-task queue spaces admissions by load.interval (default 5s) and averages runnable tasks over load.settle (default 10s).\n" +
			"--cores: accepted with --heavy for compatibility (a number above 0). It has no effect on placement or admission.\n\n" +
			"--memory-max: with --heavy, set the memory ceiling as a size such as 12G or a percentage of RAM; the default is 34% of RAM. A graft the command starts gets it too, the larger of it and the graft's own holding; a larger ceiling of an enclosing heavy scope stays.\n\n" +
			"Exit status: the command's, 128 and the signal for one a signal ended; on remote_heavy's host, the one its run gives. Without --heavy the command's own 75 exits 1: 75 stays a refusal.\n" +
			"   75  heavy work refused because this command's history requires --heavy, or a nested refusal by a started command (1 where the refusal marker under TMPDIR cannot be created)\n" +
			"  125  graft itself: a usage error, -C, the config, the queue, remote_heavy's run that does not start, an interrupt that ended the command, a command that exited 0 while the kernel killed processes of its heavy scope at a memory limit\n" +
			"  126  the command was found but not started\n" +
			"  127  the command was not found\n" +
			"126 and 127 come with the line graft: exec: start <command>: …, which a command exiting 126 or 127 itself has not."},
	{name: "cancel", syntax: fixed("graft cancel [<pid>...]"),
		summary: text("list the waiting and running commands you started with graft, or stop those with the given pids as Ctrl-C would"),
		details: "Yours are the runs of the same agent session (CLAUDE_CODE_SESSION_ID); outside a session, those from the same terminal or parent process. A run of anybody else is left alone and its owner named, and a deploy, a run inside one and a run that has one inside stop only in their own terminal. A release past its gate finishes its tag and push all the same, so its run is only reported as ended, not whether the work was done. A stopped run ends its processes in order (SIGINT, 45 s for the cleanup, SIGTERM, 10 s, SIGKILL) and gives its place in the queue up; graft cancel returns once it ended."},
	{name: "reap", syntax: fixed("graft reap -- <command> [args]"),
		summary: text("run a command as its processes' reaper (Linux): a process it leaves behind becomes graft's child, not the session manager's, so its kill \"$PPID\" ends this command, not the session; the local commands of tasks and graft exec run so already"),
		details: "SIGTERM goes on to the command; SIGINT, SIGQUIT and SIGHUP do not, a terminal sends them to the command's process group itself. Once the command ended, the processes left in its session get SIGTERM after 0.5 s, SIGKILL 2 s later, or at once after a SIGTERM to graft; those that left it (setsid, daemons) stay and are not waited for. Killed with SIGKILL, graft takes the command along.\n\n" +
			"Exit status: the command's; a command a signal ended ends graft with the same signal.\n" +
			"  2    a usage error\n" +
			"  125  graft itself: not Linux, no subreaper\n" +
			"  126  the command was found but not started\n" +
			"  127  the command was not found"},
	{name: "stats", syntax: fixed("graft stats [--admissions [--pc-admissions <file>] | --journal <stats|admissions> | --failures | --refused | --tests | --value wall-p50|wall-p95|wait-p95 [--min-runs N] | --by here|profile-task|repo] [--since 7d] [--until <time>] [--project <root>|--all] [--task <name> [--in <task>]] [--max-load N] [--nested-cpu]"),
		summary: text("resource use recorded for tasks: runs, wall and CPU time, peak memory, failures; --failures: recent failed steps and their reasons; --refused: the raw git commits the hook refused; --tests: the slowest tests, the skipped and the flaky ones"),
		details: "--admissions reports the shared heavy queue, latest admission measurements and caller waits across all projects, filtered only by --since and --until. --pc-admissions reads a local copy of the PC admission journal to locate host waits. --journal prints the journal lines of the period as written, one JSON object each, oldest first; it goes only with --since and --until. --failures lists failed runs newest first with time, project tree, task, step, exit code and the captured reason; filter it with --task, --since, --until, --project or --all, and --in <task> with --task. --until ends the [since, until) window; since and until take an age such as 7d or 12h, or an RFC3339 time. --by here|profile-task sums task waits and counts waited and total runs; nested records with parent are shown separately as already included in parents. --by repo with --all combines task records from copies sharing a repository profile. The heavy mark and awaits lines under the task table are shown for one project."},
	{name: "status", syntax: fixed("graft status"), summary: text("show services, the test database and held locks")},
	{name: "locks", syntax: fixed("graft locks"), summary: text("show lock holders and the load queue head's profile, runnable mean, LA1, admission interval, wait and reason")},
	{name: "queue", syntax: fixed("graft queue [--json [--cost <key>]...]"), summary: text("the same as graft locks; --json: for programs, the pid of every ticket and rush wait and whether it is alive; --cost: the expected cost here of the command with that key")},
	{name: "testdb", syntax: fixed(app.TestDBUsage()), summary: text("manage the disposable test PostgreSQL in docker"),
		applies: func(c *config.Config) bool { return c.TestDB != nil }},
	{name: "tools", syntax: fixed("graft tools [install]", "graft tools install-dir"), summary: text("check the pinned tools; install installs the failing ones; install-dir prints the binary installation directory"),
		applies: func(c *config.Config) bool { return len(c.Tools) > 0 }},
	{name: "worktree", syntax: fixed("graft worktree add [--trunk <ref>] <branch> [<base>]", "graft worktree archive [--trunk <ref>] [--name <slug>] [--reason <text>] <branch>", "graft worktree archive --list [<RE>]", "graft worktree check [--trunk <ref>] [--json [--merged]] <path>", "graft worktree clean [--apply] [--trunk <ref>] [--min-age 1h] [--in <directory>]...", "graft worktree stale [--here] [--uncommitted 3h] [--unmerged 24h] [--trunk <ref>] [--in <directory>]...", "graft worktree sync [--trunk <ref>] [--push]"),
		summary: text("a worktree under the user's cache, with go.work's neighbours linked; remove the worktrees and branches whose work is in the trunk by content; move this worktree's work onto the fresh trunk, uncommitted changes kept uncommitted")},
	{name: "gocache", syntax: fixed("graft gocache trim [--older 25h] [--apply] [--max-wait 2h] [--free-below SIZE] [--batch-sync fs|none]"),
		summary: text("remove the entries of the Go build cache unused for longer than --older, where go keeps them five days; without --apply only report; --max-wait limits waiting for a calm machine; --free-below skips the cache walk while filesystem free space meets the threshold; --batch-sync chooses fs or none after each batch")},
	{name: "guide", syntax: fixed("graft guide [section]"), summary: text("print the agent guide or one section")},
	{name: "help", syntax: fixed("graft help [--json|<command>]", "graft <command> -h", "graft --version"), summary: text("this text; one command's part of it; the version of graft itself")},
}

func releaseSyntax(_ *config.Config) []string {
	return []string{"graft release [--patch|--minor|--major|--version X.Y.Z]"}
}

// helpCmd prints graft help, or with a command's name its section.
func helpCmd(a *app.App, args []string) error {
	switch {
	case len(args) > 0 && args[0] == "--json":
		if len(args) > 1 {
			return fmt.Errorf("%w: help --json: unexpected argument %q", errUsage, args[1])
		}
		return helpJSON(a)
	case len(args) == 0:
		return help(a)
	case len(args) == 1 && !strings.HasPrefix(args[0], "-"):
		var b strings.Builder
		if err := writeSection(&b, a, args[0]); err != nil {
			return err
		}
		fmt.Fprint(a.Stdout, b.String())
		return nil
	default:
		return noArgs(a, "help", args, func() error { return help(a) })
	}
}

// sectionOf finds the entry of graft help for a command, or for the
// subcommand name a flag set carries ("worktree add").
func sectionOf(name string) (command, bool) {
	root, _, _ := strings.Cut(name, " ")
	switch root {
	case "stop", "restart", "logs":
		root = "start"
	case "-h", "--help":
		root = "help"
	}
	for _, c := range commands {
		if c.name == root {
			return c, true
		}
	}
	return command{}, false
}

// usageOf builds a usage error from the syntax printed by graft help. When a
// section has several forms, prefix selects one form; an empty prefix joins
// all forms in their help order.
func usageOf(section, prefix string) error {
	c, ok := sectionOf(section)
	if !ok {
		return fmt.Errorf("unknown help section %q", section)
	}
	lines := c.syntax(nil)
	if prefix != "" {
		for _, line := range lines {
			if strings.HasPrefix(line, prefix) {
				return fmt.Errorf("%w: %s", errUsage, line)
			}
		}
		return fmt.Errorf("help section %q has no syntax beginning with %q", section, prefix)
	}
	return fmt.Errorf("%w: %s", errUsage, strings.Join(lines, " | "))
}

// writeSection writes a command's section of graft help: its syntax, the
// summary and the details.
func writeSection(w io.Writer, a *app.App, name string) error {
	c, ok := sectionOf(name)
	if !ok {
		return fmt.Errorf("%w: no command %q", errUsage, name)
	}
	cfg, _, err := a.ProjectConfig()
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("Usage:\n")
	for _, line := range c.syntax(cfg) {
		b.WriteString("  " + line + "\n")
	}
	b.WriteString("\n" + c.summary(cfg) + "\n")
	if c.details != "" {
		b.WriteString("\n" + c.details + "\n")
	}
	_, err = io.WriteString(w, b.String())
	return err
}

// help prints the commands that apply to the project in the current
// directory, then its tasks and services.
func help(a *app.App) error {
	cfg, found, err := a.ProjectConfig()
	if err != nil {
		return err
	}
	var shown []command
	for _, c := range commands {
		if !found || c.applies == nil || c.applies(cfg) {
			shown = append(shown, c)
		}
	}
	var b strings.Builder
	b.WriteString("graft - the development workflow of a git repository, as .graft.yaml describes\n\nUsage:\n  graft [-C <directory> ...] <command>\n")
	b.WriteString("  -C changes the working directory; repeated relative paths start from the previous directory.\n\n")
	for _, c := range shown {
		for _, line := range c.syntax(cfg) {
			b.WriteString("  " + line + "\n")
		}
	}
	b.WriteString("\nCommands:\n")
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, c := range shown {
		fmt.Fprintf(w, "  %s\t%s\n", c.name, c.summary(cfg))
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("formatting the command list: %w", err)
	}
	if !found {
		b.WriteString("\nOutside a project every command is listed; in one, only those its .graft.yaml uses.\n")
	}
	fmt.Fprint(a.Stdout, b.String())
	if !found {
		return nil
	}
	return a.ProjectHelp(cfg)
}
