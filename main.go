// Command graft is a development workflow tool for git repositories: one
// commit command with a gate, version bump, content checks and push to every
// remote, the hooks that keep plain git commit out, and the project's tasks,
// services, test database, tools, event journal and deploy wrapper.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	// Release windows name their time zone; Windows has no zoneinfo of its own.
	_ "time/tzdata"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/app"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/crashlog"
	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/gocache"
	"github.com/aiseeq/graft/v2/internal/hooks"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/memorymax"
	"github.com/aiseeq/graft/v2/internal/message"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/tools"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/aiseeq/graft/v2/internal/version"
)

// buildVersion is set by the build task through -ldflags; go install builds fall
// back to the module version recorded in the binary.
var buildVersion string

// errUsage marks command line mistakes; they exit with status 2, graft
// exec's with app.ExitGraft.
var errUsage = errors.New("usage")

func main() {
	// Before anything of graft's own starts a process the reaper would wait for.
	if argv, ok := reapCall(os.Args[1:]); ok {
		os.Exit(reap(os.Args[1:], argv))
	}
	// graft exec's own failures exit as env's do, apart from the command's.
	failed := 1
	if execCall(os.Args[1:]) {
		failed = app.ExitGraft
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "graft:", err)
		os.Exit(failed)
	}
	// GRAFT_VERSION is graft's to set for the project it runs in; a value
	// inherited from an outer graft (a task that runs graft) describes
	// another project, or the same one at another moment.
	if err := os.Unsetenv(tasks.VersionEnv); err != nil {
		fmt.Fprintln(os.Stderr, "graft:", err)
		os.Exit(failed)
	}
	// A graft a step on remote_heavy's host starts runs in a copy of the
	// tree there: the daily checks belong to the graft that sent the step.
	nested := os.Getenv(stats.EnvRun) != "" || os.Getenv(tasks.HeavyOriginEnv) == "host"
	if err := stats.StartRun(); err != nil {
		fmt.Fprintln(os.Stderr, "graft:", err)
		os.Exit(failed)
	}
	// Runs only on a panic: every other way out of main is os.Exit.
	defer crashlog.Note(crashlog.Keep(), toolVersion(), os.Args[1:])
	a := &app.App{Dir: wd, ToolVersion: toolVersion(), Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Nested: nested, Executable: executable()}
	// Ctrl-C stops a lock wait or a gate command instead of leaving them
	// running behind the user's back.
	ctx, stopSignals := signal.NotifyContext(context.Background(), signalSet(os.Args[1:])...)
	stopCaller := func() {}
	pipeSignals := make(chan os.Signal, 1)
	watchCaller := callerGoneWatch(os.Args[1:])
	if watchCaller {
		signal.Notify(pipeSignals, syscall.SIGPIPE)
		defer signal.Stop(pipeSignals)
		interval, err := proc.CallerGoneInterval()
		if err != nil {
			fmt.Fprintln(os.Stderr, "graft:", err)
			os.Exit(failed)
		}
		ctx, stopCaller = proc.WatchCaller(ctx, interval)
	}
	keepOutput := context.AfterFunc(ctx, proc.DiscardUnread)
	commandStarted := time.Now()
	cpuUserStart, cpuSysStart, cpuStartErr := stats.ProcessCPU()
	code := run(ctx, a, os.Args[1:])
	interrupted := ctx.Err() != nil
	keepOutput()
	stopCaller()
	stopSignals()
	if commandWD, err := os.Getwd(); err == nil {
		wd = commandWD
	}
	if !a.ReadOnlyStats {
		writeCommandRecord(a, wd, os.Args[1:], commandStarted, cpuUserStart, cpuSysStart, cpuStartErr, interrupted, code)
	}
	if gateCommand(os.Args[1:]) {
		if path, err := stats.Path(); err == nil {
			if err := stats.RebuildOneMissingGateIndex(path, time.Now().Add(-30*24*time.Hour)); err != nil {
				writeGateIndexRecoveryWarning(os.Stderr, err)
			}
		} else {
			fmt.Fprintf(os.Stderr, "graft: warning: locating stats for gate index recovery: %v\n", err)
		}
	}
	os.Exit(code)
}

// executable is this graft's program, on Linux also after an install has
// replaced it on disk; "" when it is not known.
func executable() string {
	const self = "/proc/self/exe"
	if _, err := os.Stat(self); err == nil {
		return self
	}
	path, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "graft: its own program is not known, so the steps of a gate run in turn:", err)
		return ""
	}
	return path
}

// quietCommandLimit is how long a quietCommand may take before its success
// is worth a record.
const quietCommandLimit = time.Second

// quietCommand tells whether the arguments are of a command that programs
// call all day and whose quick successes nobody reads: help, the pre-push hook
// and queue --json, which a program polls.
func quietCommand(args []string) bool {
	return len(args) > 0 && args[0] == "help" || len(args) > 1 && (args[0] == "hook" && args[1] == "pre-push" || args[0] == "queue" && args[1] == "--json")
}

// queueCostKeys reads the --cost arguments of queue --json, the keys of
// commands as another graft escaped them.
func queueCostKeys(args []string) ([]stats.CostKey, error) {
	var keys []stats.CostKey
	for ; len(args) > 0; args = args[2:] {
		if args[0] != "--cost" || len(args) == 1 {
			return nil, usageOf("queue", "graft queue")
		}
		text, err := url.QueryUnescape(args[1])
		if err != nil {
			return nil, fmt.Errorf("queue --cost %s: %w", args[1], err)
		}
		// A key this graft does not read has no cost here, and the queue
		// is told all the same.
		key, _ := stats.ParseCostKey(text)
		keys = append(keys, key)
	}
	return keys, nil
}

// writeCommandRecord records the command that ends, but for the quick
// successes of a quietCommand.
func writeCommandRecord(a *app.App, wd string, args []string, started time.Time, cpuUser, cpuSys float64, cpuErr error, interrupted bool, exit int) {
	commandArgs := stripDirectoryArgs(args)
	if exit == 0 && !interrupted && time.Since(started) < quietCommandLimit && quietCommand(commandArgs) {
		return
	}
	path, err := stats.Path()
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: command stats not recorded: %v\n", err)
		return
	}
	root, task := wd, ""
	if len(commandArgs) > 0 && commandArgs[0] != "exec" {
		task = commandTaskCandidate(commandArgs[0])
	}
	wantTask := task
	if len(commandArgs) > 0 && commandArgs[0] == "exec" {
		wantTask = "exec"
	}
	taskRecord, matchedTask := a.LastTaskRecord(wantTask)
	wall, user, sys, interrupted, localSample, resolvedProject := commandUsage(root, taskRecord, matchedTask, started, cpuUser, cpuSys, cpuErr, interrupted)
	if matchedTask {
		root = resolvedProject
	}
	if task != "" && !matchedTask {
		task = ""
	}
	command := strings.Join(args, " ")
	rec := stats.CommandRecord(time.Now(), root, task, command, commandTop(commandArgs), os.Getenv(stats.EnvRun), wall, user, sys, exit, interrupted)
	if len(commandArgs) > 0 && commandArgs[0] == "exec" {
		argv := execCommandArgs(args)
		rec.ExecClass, rec.ExecForm = execFormWithHistory(argv)
		if matchedTask {
			rec.Repo = taskRecord.Repo
		} else if app.HostTreeWithoutGit(root) == "" {
			if repo, repoErr := gitx.Open(root); repoErr == nil {
				rec.Repo = repo.CommonDir
			}
		}
	}
	stats.NewRecorder(os.Stderr).Write(rec)
	if matchedTask && taskRecord.Steps > 0 {
		appendExecHistory(path, rec, wall, user+sys, interrupted, localSample)
	}
	warnLightCommand(a, commandArgs, rec, root, task, wall, interrupted)
}

func warnLightCommand(a *app.App, commandArgs []string, rec stats.Record, root, task string, wall float64, interrupted bool) {
	limits := userconfig.DefaultLimits
	if cfg, _, loadErr := userconfig.Load(); loadErr == nil {
		limits = cfg.Limits
	}
	// Only graft's own flags, before the --, can ask for heavy; the command
	// after it may have a --heavy of its own.
	heavyFlag := slices.Contains(graftFlags(commandArgs), "--heavy")
	markableTask := task != "" && isConfiguredTask(root, task)
	// graft exec -- graft build leaves the line to the nested graft, which
	// knows the task.
	markableExec := len(commandArgs) > 0 && commandArgs[0] == "exec" && rec.ExecForm != "" && !execRunsGraft(rec.ExecClass)
	marked := markableTask && isMarkedTask(root, task)
	awaits := awaitedMachine(root, task)
	if awaits != "" {
		wall = rec.UserS + rec.SysS // a long wait is no work here
	}
	if !heavyFlag && !underHeavyWork(os.Getenv) && (!interrupted || awaits != "") && wall > limits.Light.Seconds() && (markableExec || markableTask && !marked) {
		line := lightOverLimitLine(task, wall, limits.Light)
		if markableExec {
			line = lightExecOverLimitLine(rec.ExecClass, wall, limits.Light)
		} else if awaits != "" {
			line = awaitsOverLimitLine(task, awaits, wall, limits.Light)
		}
		stderr := io.Writer(os.Stderr)
		if a != nil && a.Stderr != nil {
			stderr = a.Stderr
		}
		fmt.Fprintln(stderr, line)
	}
}

// underHeavyWork tells whether this graft runs where a light command over
// the limit will not be refused: under a deploy, inside heavy work this
// machine admitted or queues (its steps get GRAFT_ADMITTED or GRAFT_ADMISSION,
// and GRAFT_HEAVY_SCOPE under a memory ceiling), under graft exec --heavy,
// inside the gate, whose tasks get GRAFT_GATE_BASE, or in a step of heavy work
// on the remote_heavy host, which runs with GRAFT_HEAVY_ORIGIN=host.
func underHeavyWork(getenv func(string) string) bool {
	for _, name := range []string{deploystate.Env, tasks.AdmittedEnv, tasks.AdmissionEnv, tasks.HeldScopeEnv, tasks.ExecHeavyEnv, tasks.GateBaseEnv} {
		if getenv(name) != "" {
			return true
		}
	}
	return getenv(tasks.HeavyOriginEnv) == "host"
}

// execRunsGraft tells whether the command of graft exec is graft itself.
func execRunsGraft(class string) bool {
	program, _, _ := strings.Cut(class, " ")
	return program == "graft"
}

// graftFlags are the arguments before the -- that starts the command of
// graft exec or the arguments of a task.
func graftFlags(args []string) []string {
	if i := slices.Index(args, "--"); i >= 0 {
		return args[:i]
	}
	return args
}

func stripDirectoryArgs(args []string) []string {
	for len(args) > 1 && args[0] == "-C" {
		args = args[2:]
	}
	return args
}

func commandUsage(root string, taskRecord stats.Record, matchedTask bool, started time.Time, cpuUser, cpuSys float64, cpuErr error, interrupted bool) (wall, user, sys float64, wasInterrupted, local bool, project string) {
	wall, wasInterrupted, local = time.Since(started).Seconds(), interrupted, true
	project = root
	if cpuErr == nil {
		endUser, endSys, err := stats.ProcessCPU()
		if err != nil {
			// Fall back to zero CPU and explain why the sample is incomplete.
			fmt.Fprintf(os.Stderr, "graft: command CPU not measured: %v\n", err)
		} else {
			user, sys = endUser-cpuUser, endSys-cpuSys
		}
	}
	if matchedTask {
		wall, user, sys = max(0, taskRecord.WallS-taskRecord.WaitS), taskRecord.UserS, taskRecord.SysS
		wasInterrupted, local = wasInterrupted || taskRecord.Interrupted, taskRecord.Host == ""
		project = taskRecord.Project
	}
	return
}

func appendExecHistory(path string, rec stats.Record, wall, cpu float64, interrupted, local bool) {
	if rec.ExecForm == "" || interrupted {
		return
	}
	if !local {
		cpu = 0
	}
	repo := rec.Repo
	if repo == "" {
		repo = rec.Project
	}
	if err := stats.AppendHeavySample(path, "exec", repo+"\x00"+rec.ExecClass+"\x00"+rec.ExecForm, stats.HeavySample{Time: rec.Time, OwnS: wall, CPUS: cpu, Host: !local}); err != nil {
		fmt.Fprintf(os.Stderr, "graft: exec history not recorded: %v\n", err)
	}
	if err := stats.AppendHeavySample(path, "exec", rec.ExecClass, stats.HeavySample{Time: rec.Time, OwnS: wall, CPUS: cpu, Host: !local}); err != nil {
		fmt.Fprintf(os.Stderr, "graft: exec class history not recorded: %v\n", err)
	}
}

func commandTaskCandidate(name string) string {
	// Commands dispatched by graft itself cannot be project tasks.
	if _, ok := subcommands[name]; ok {
		return ""
	}
	switch name {
	case "amend", "init", "leaks", "stats":
		return ""
	}
	return name
}

func lightOverLimitLine(command string, wall float64, limit time.Duration) string {
	return fmt.Sprintf("graft: light over the limit: %s took %.1fs without waits, above %s (user config limits.light); if this goes on, its next runs need --heavy; mark it heavy: true or split it", command, wall, limit)
}

// lightExecOverLimitLine is the line of an exec command, named by its class
// so that no argument reaches the line: graft exec has no mark in a config,
// only its --heavy flag.
func lightExecOverLimitLine(class string, wall float64, limit time.Duration) string {
	return fmt.Sprintf("graft: light over the limit: exec %s took %.1fs without waits, above %s (user config limits.light); if this goes on, its next runs need --heavy; run it as graft exec --heavy -- …", class, wall, limit)
}

// awaitsOverLimitLine is the line of a task that awaits another machine, and
// worked on this one.
func awaitsOverLimitLine(task, awaits string, cpu float64, limit time.Duration) string {
	return fmt.Sprintf("graft: %s awaits %s, but took %.1fs of CPU on this machine, above %s (user config limits.light); its next run will be refused without --heavy; move that work off this machine, or mark it heavy: true in place of awaits", task, awaits, cpu, limit)
}

// awaitedMachine is the awaits of a project's task, "" without one.
func awaitedMachine(root, task string) string {
	cfg, err := config.Load(root)
	if err == nil && cfg.Tasks[task] != nil {
		return cfg.Tasks[task].Awaits
	}
	return ""
}

func isMarkedTask(root, task string) bool {
	cfg, err := config.Load(root)
	return err == nil && cfg.Tasks[task] != nil && cfg.Tasks[task].Heavy
}

func isConfiguredTask(root, task string) bool {
	cfg, err := config.Load(root)
	return err == nil && cfg.Tasks[task] != nil
}

func execCommandArgs(args []string) []string {
	for i, arg := range args {
		if arg == "--" {
			return args[i+1:]
		}
	}
	return nil
}

func writeGateIndexRecoveryWarning(w io.Writer, err error) {
	cause := strings.ReplaceAll(err.Error(), "\n", "; ")
	fmt.Fprintf(w, "graft: warning: rebuilding a missing gate index: %s\n", cause)
}

func gateCommand(args []string) bool {
	for len(args) > 1 && args[0] == "-C" {
		args = args[2:]
	}
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "gate", "commit", "amend":
		return true
	default:
		return false
	}
}

func signalSet(args []string) []os.Signal {
	signals := []os.Signal{os.Interrupt}
	if deployCall(args) || os.Getenv(loadgate.EnvPriority) != "" {
		return signals
	}
	signals = append(signals, syscall.SIGTERM)
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	return signals
}

func callerGoneWatch(args []string) bool {
	return !deployCall(args) && os.Getenv(loadgate.EnvPriority) == ""
}

func deployCall(args []string) bool {
	for len(args) > 1 && args[0] == "-C" {
		args = args[2:]
	}
	return len(args) > 0 && args[0] == "deploy"
}

// reapCall reports graft reap -- <command>, after any -C, and the command;
// graft reap otherwise is a usage error of the reap subcommand.
func reapCall(args []string) ([]string, bool) {
	for len(args) > 1 && args[0] == "-C" {
		args = args[2:]
	}
	if len(args) > 2 && args[0] == "reap" && args[1] == "--" {
		return args[2:], true
	}
	return nil, false
}

// reap is graft reap: the command after -- runs with graft as its reaper,
// in the directory the -C before reap name, each from the one before.
func reap(args, argv []string) int {
	for ; args[0] == "-C"; args = args[2:] {
		if err := os.Chdir(args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "graft: reap: -C %q: %v\n", args[1], err)
			return app.ExitGraft
		}
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: reap: start %s: %v\n", argv[0], err)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return app.ExitNotFound
		}
		return app.ExitCannotRun
	}
	return proc.RunReaper(path, argv)
}

// reapCmd answers a graft reap without a command.
func reapCmd(context.Context, *app.App, []string) error {
	return usageOf("reap", "")
}

// execCall reports a graft exec command line, after any -C.
func execCall(args []string) bool {
	for len(args) > 1 && args[0] == "-C" {
		args = args[2:]
	}
	return len(args) > 0 && args[0] == "exec"
}

func run(ctx context.Context, a *app.App, args []string) int {
	if execCall(args) {
		// Every failure of graft exec but the command's is graft's.
		fail := func(err error) int {
			var exitCode *app.ExitCodeError
			var coded *tasks.HeavyRefusalError
			if err != nil && !errors.As(err, &exitCode) && !errors.As(err, &coded) {
				err = &app.ExitCodeError{Code: app.ExitGraft, Err: err}
			}
			return runError(a, err)
		}
		return runArgs(ctx, a, args, fail)
	}
	return runArgs(ctx, a, args, func(err error) int { return runError(a, err) })
}

// runArgs runs the command line, its result through fail.
func runArgs(ctx context.Context, a *app.App, args []string, fail func(error) int) int {
	for len(args) > 0 && args[0] == "-C" {
		if len(args) < 2 || args[1] == "" {
			return fail(fmt.Errorf("%w: -C requires a directory", errUsage))
		}
		dir := args[1]
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(a.Dir, dir)
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return fail(fmt.Errorf("-C %q: %w", args[1], err))
		}
		info, err := os.Stat(abs)
		if err != nil {
			return fail(fmt.Errorf("-C %q: %w", abs, err))
		}
		if !info.IsDir() {
			return fail(fmt.Errorf("-C %q: not a directory", abs))
		}
		if err := os.Chdir(abs); err != nil {
			return fail(fmt.Errorf("-C %q: %w", abs, err))
		}
		wd, err := os.Getwd()
		if err != nil {
			return fail(fmt.Errorf("getting the working directory after -C %q: %w", abs, err))
		}
		a.Dir = wd
		args = args[2:]
	}
	if err := misplacedDir(a, args); err != nil {
		return fail(err)
	}
	hook := len(args) > 0 && args[0] == "hook"
	a.Rush = loadgate.NewProcessRushRun(a.Dir, hook, rushStartupCheck(args), a.Stderr)
	err := dispatch(ctx, a, args)
	if err == nil && dailyFlagsCommand(args) {
		a.DailyFlags(ctx)
		a.DailySweep(ctx)
	}
	return fail(err)
}

// rushStartupCheck reports whether the command can need a root before its
// first heavy entry. Informational commands and hooks do not read rush here.
func rushStartupCheck(args []string) bool {
	if len(args) == 0 {
		return true
	}
	switch args[0] {
	case "help", "-h", "--help", "guide", "--version", "-v", "hook":
		return false
	default:
		return true
	}
}

// dailyFlagsCommand excludes commands that are informational, manage flags
// themselves, or retain their established post-work order.
func dailyFlagsCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	cmd := args[0]
	if cmd == "-C" {
		return false
	}
	switch cmd {
	case "help", "-h", "--help", "guide", "--version", "-v", "flags", "hook", "commit", "amend", "deploy":
		return false
	case "testdb":
		// graft testdb server runs on remote_heavy's host, outside any project.
		if len(args) > 1 && args[1] == "server" {
			return false
		}
	}
	for _, arg := range args[1:] {
		if arg == "--" {
			break
		}
		if arg == "-h" || arg == "--help" {
			return false
		}
	}
	return true
}

// misplacedDir refuses -C <directory> after the command, before any --, with
// the form that works: as with git, -C goes first, and a task would otherwise
// take it among its arguments.
func misplacedDir(a *app.App, args []string) error {
	for i := 1; i+1 < len(args) && args[i] != "--"; i++ {
		if args[i] != "-C" {
			continue
		}
		dir := args[i+1]
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(a.Dir, dir)
		}
		// No such directory: -C is some flag's value, not graft's.
		info, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("-C %q: %w", dir, err)
		}
		if !info.IsDir() {
			continue
		}
		rest := append(slices.Clone(args[:i]), args[i+2:]...)
		return fmt.Errorf("%w: -C goes before the command: graft -C %s %s", errUsage, shellcmd.Quote(args[i+1]), envs.QuoteArgs(rest))
	}
	return nil
}

func runError(a *app.App, err error) int {
	var exitCode *app.ExitCodeError
	var coded *tasks.HeavyRefusalError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		fmt.Fprintln(a.Stderr, "graft:", strings.TrimPrefix(err.Error(), errUsage.Error()+": ")+" (see graft help)")
		if errors.As(err, &exitCode) {
			return exitCode.Code
		}
		return 2
	case errors.As(err, &exitCode):
		fmt.Fprintln(a.Stderr, "graft:", err)
		return exitCode.Code
	case errors.As(err, &coded):
		if marker := os.Getenv(tasks.RefusalMarkerEnv); marker != "" {
			if writeErr := os.WriteFile(marker, []byte("refused\n"), 0o600); writeErr != nil {
				fmt.Fprintln(a.Stderr, "graft: writing refusal marker:", writeErr)
			}
		}
		fmt.Fprintln(a.Stderr, "graft:", err)
		return coded.ExitCode()
	default:
		fmt.Fprintln(a.Stderr, "graft:", err)
		return 1
	}
}

// parsesItsFlags names the commands whose flag set answers -h with their
// section and flags; the others get the section from dispatch.
var parsesItsFlags = map[string]bool{
	"commit": true, "amend": true, "release": true, "version": true, "deploy": true, "flags": true, "logs": true, "stats": true,
}

// subcommands are the commands that parse their own arguments.
var subcommands = map[string]func(context.Context, *app.App, []string) error{
	"commit": commitCmd, "release": releaseCmd, "version": versionCmd, "hook": hookCmd, "flags": flagsCmd,
	"deploy": deployCmd, "worktree": worktreeCmd, "gocache": gocacheCmd, "exec": execCmd, "reap": reapCmd,
	"cancel": cancelCmd, "check": checkCmd, "gate": gateCmd, "merge": mergeCmd, tasks.GateItemCommand: gateItemCmd,
}

func cancelCmd(ctx context.Context, a *app.App, args []string) error {
	var pids []int
	for _, arg := range args {
		pid, err := strconv.Atoi(arg)
		if err != nil || pid <= 1 {
			return fmt.Errorf("%w: cancel: %q is no process id", errUsage, arg)
		}
		pids = append(pids, pid)
	}
	return a.Cancel(ctx, pids)
}

func dispatch(ctx context.Context, a *app.App, args []string) error {
	if len(args) == 0 {
		return help(a)
	}
	cmd, rest := args[0], args[1:]
	if err := readNoCacheEnv(a); err != nil {
		return err
	}
	// The stats record tasks as run under the command; runTask clears it,
	// so a task run directly names itself.
	a.Command = cmd
	if ok, err := sectionHelp(a, cmd, rest); ok {
		return err
	}
	if run, ok := subcommands[cmd]; ok {
		return run(ctx, a, rest)
	}
	switch cmd {
	case "amend":
		fs := newFlags(a, "amend")
		resetAuthor := fs.Bool("reset-author", false, "use the current Git identity as the amended commit's author")
		if err := parse(fs, rest); err != nil {
			return err
		}
		return a.Amend(ctx, *resetAuthor)
	case "init":
		if len(rest) == 1 && rest[0] == "--global" {
			return a.InitGlobal()
		}
		return noArgs(a, cmd, rest, func() error { return a.Init(ctx) })
	case "verify":
		// Projects that already have a verify task keep their shortcut.
		cfg, found, err := a.ProjectConfig()
		if err != nil {
			return err
		}
		if found && cfg.Verify == nil && cfg.Tasks["verify"] != nil {
			return taskShortcut(ctx, a, cmd, rest)
		}
		return verifyCmd(ctx, a, rest)
	case "leaks":
		if len(rest) == 0 {
			return usageOf("leaks", "")
		}
		return a.Leaks(rest)
	case "stats":
		return statsCmd(a, rest)
	default:
		return projectCmd(ctx, a, cmd, rest)
	}
}

func gateCmd(ctx context.Context, a *app.App, args []string) error {
	fs := newFlags(a, "gate")
	fs.BoolVar(&a.NoCache, "no-cache", false, "run the full gate without reusing or keeping a pass")
	if err := parse(fs, args); err != nil {
		return err
	}
	return a.Gate(ctx)
}

// gateItemCmd runs a step of the gate that started this graft, in the directory
// the gate made for it.
func gateItemCmd(ctx context.Context, a *app.App, args []string) error {
	if len(args) != 1 {
		return usageOf(tasks.GateItemCommand, "")
	}
	return a.GateItem(ctx, args[0])
}

func mergeCmd(ctx context.Context, a *app.App, args []string) error {
	fs := newFlags(a, "merge")
	o := app.MergeOptions{}
	fs.StringVar(&o.Mode, "mode", "rebase", "rebase or merge")
	fs.BoolVar(&o.NoDeps, "no-deps", false, "skip merge.deps")
	fs.StringVar(&o.NoDepsReason, "reason", "", "reason for skipping merge.deps")
	fs.StringVar(&o.Message, "m", "", "merge commit message (requires --mode merge)")
	pastLoad := fs.String("past-load", "", "pass CPU load limits with a reference to the user's authorization")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	pastLoadSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "past-load" {
			pastLoadSet = true
		}
	})
	if pastLoadSet {
		reason, err := pastLoadReason(*pastLoad)
		if err != nil {
			return err
		}
		a.PastLoad = reason
	}
	if len(pos) != 1 {
		return usageOf("merge", "")
	}
	o.Branch = pos[0]
	return a.Merge(ctx, o)
}

// readNoCacheEnv sets the app's no-cache switch from the environment, when
// the variable is set.
func readNoCacheEnv(a *app.App) error {
	v, ok := os.LookupEnv(tasks.NoCacheEnv)
	if !ok {
		return nil
	}
	noCache, err := strconv.ParseBool(v)
	if err != nil {
		return fmt.Errorf("%w: %s=%q: want true or false", errUsage, tasks.NoCacheEnv, v)
	}
	a.NoCacheEnv = noCache
	return nil
}

// projectCmd runs the commands that act on the project's tasks, services,
// test database and tools, and graft <task>.
func projectCmd(ctx context.Context, a *app.App, cmd string, rest []string) error {
	switch cmd {
	case "run":
		if len(rest) == 0 {
			return usageOf("run", "graft run")
		}
		return runTask(ctx, a, nil, rest[0], rest[1:])
	case "start", "stop", "restart":
		return serviceCmd(ctx, a, app.ServiceAction(cmd), rest)
	case "status":
		return noArgs(a, cmd, rest, func() error { return a.Status(ctx) })
	case "locks", "queue":
		if cmd == "queue" && len(rest) > 0 && rest[0] == "--json" {
			keys, err := queueCostKeys(rest[1:])
			if err != nil {
				return err
			}
			return a.QueueJSON(ctx, keys)
		}
		return noArgs(a, cmd, rest, func() error { return a.Locks(ctx) })
	case "logs":
		return logsCmd(ctx, a, rest)
	case "testdb":
		return testDBCmd(ctx, a, rest)
	case "tools":
		return toolsCmd(ctx, a, rest)
	case "guide":
		return guideCmd(a, rest)
	case "help", "-h", "--help":
		return helpCmd(a, rest)
	case "tasks":
		return noArgs(a, cmd, rest, a.Tasks)
	case "--version", "-v":
		fmt.Fprintln(a.Stdout, "graft", toolVersion())
		return nil
	default:
		return taskShortcut(ctx, a, cmd, rest)
	}
}

// taskShortcut runs graft <task> as graft run <task>.
func taskShortcut(ctx context.Context, a *app.App, name string, args []string) error {
	// The project opened to find the task runs it: nothing runs in between.
	p, ok, err := a.TaskProject(name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: unknown command or task %q", errUsage, name)
	}
	return runTask(ctx, a, p, name, args)
}

// runTask takes the task arguments after --, so a task argument is never
// mistaken for one of graft's. p is the project already open, nil to open it.
func runTask(ctx context.Context, a *app.App, p *app.Project, name string, args []string) error {
flags:
	for len(args) > 0 && args[0] != "--" {
		switch args[0] {
		case "--rerun":
			var selector string
			if len(args) > 2 || len(args) == 2 && (args[1] == "" || args[1] == "--" || args[1] == "--rerun") {
				return fmt.Errorf("%w: graft %s --rerun [TEST] takes no task arguments", errUsage, name)
			}
			if len(args) == 2 {
				selector = args[1]
			}
			a.Command = ""
			return a.Rerun(ctx, p, name, selector)
		case "--heavy":
			a.ForceHeavyTask = name
			args = args[1:]
		case "--past-load":
			usage := fmt.Errorf("%w: graft %s --past-load REASON [-- task args]", errUsage, name)
			if len(args) < 2 {
				return usage
			}
			reason, err := pastLoadReason(args[1])
			if err != nil { //nolint:silent-error-handling // Invalid values intentionally receive the standard usage message.
				return usage
			}
			a.PastLoad, args = reason, args[2:]
		case "--no-cache":
			a.NoCache, args = true, args[1:]
		default:
			break flags
		}
	}
	if len(args) > 0 {
		if args[0] != "--" {
			return misplacedArgs(a, p, name, args)
		}
		args = args[1:]
	}
	a.Command = ""
	return a.Run(ctx, p, name, args)
}

// misplacedArgs refuses args that name got without --. When name takes no
// arguments and the first of them is a task, that task was meant.
func misplacedArgs(a *app.App, p *app.Project, name string, args []string) error {
	if p == nil {
		var ok bool
		var err error
		if p, ok, err = a.TaskProject(name); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("%w: unknown task %q", errUsage, name)
		}
	}
	if p.HasTask(args[0]) && !p.TakesArgs(name) {
		meant, rest := args[0], args[1:]
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		if len(rest) > 0 {
			meant += " -- " + envs.QuoteArgs(rest)
		}
		return fmt.Errorf("%w: one task at a time, and %s takes no arguments: graft %s", errUsage, name, meant)
	}
	return fmt.Errorf("%w: task arguments go after --: graft %s -- %s", errUsage, name, envs.QuoteArgs(args))
}

func statsCmd(a *app.App, args []string) error {
	fs := newFlags(a, "stats")
	since := fs.String("since", "7d", "how far back: days (7d), or a duration such as 12h or 30m")
	until := fs.String("until", "", "end of the report window (exclusive): RFC3339 time or duration back")
	by := fs.String("by", "", "sum waits by here or profile-task, or group all task stats by repo")
	project := fs.String("project", "", "`root` of the project to report (default: the current one)")
	all := fs.Bool("all", false, "report every project")
	task := fs.String("task", "", "break this `task` down into its steps; with --tests, only its tests")
	in := fs.String("in", "", "select task records run in this `task`; requires --task")
	tests := fs.Bool("tests", false, "report tests instead of tasks: the slowest, and the flaky ones")
	maxLoad := fs.Float64("max-load", 0, "count only the runs whose 1-minute load average stayed below this `load`")
	nestedCPU := fs.Bool("nested-cpu", false, "count in a task's CPU the tasks it ran (its deps, the grafts its steps started), which also have rows of their own")
	value := fs.String("value", "", "print one timing: wall-p50, wall-p95 or wait-p95")
	minRuns := fs.Int("min-runs", 3, "minimum runs for --value")
	failures := fs.Bool("failures", false, "show recent failed tasks and steps with their captured reason")
	pcAdmissions := fs.String("pc-admissions", "", "copy of the PC admissions journal for --admissions")
	admissions := fs.Bool("admissions", false, "report this machine's heavy queue and caller waits across all projects")
	refused := fs.Bool("refused", false, "show the raw git commits the hook refused: when, where, which session")
	journal := fs.String("journal", "", "print the lines of a journal, stats or admissions, as written: one JSON object each; only --since and --until apply")
	if err := parse(fs, args); err != nil {
		return err
	}
	a.ReadOnlyStats = *admissions
	if *pcAdmissions != "" && !*admissions {
		return fmt.Errorf("%w: --pc-admissions requires --admissions", errUsage)
	}
	start, end, err := parseStatsWindow(*since, *until, visitedStatsFlags(fs).until)
	if err != nil {
		return err
	}
	if visitedStatsFlags(fs).journal {
		if !slices.Contains(app.StatsJournals, *journal) {
			return fmt.Errorf("%w: --journal: want %s", errUsage, strings.Join(app.StatsJournals, " or "))
		}
		if conflict := flagBeside(fs, "journal", "since", "until"); conflict != "" {
			return fmt.Errorf("%w: --journal cannot be combined with --%s", errUsage, conflict)
		}
		return a.Stats(app.StatsOptions{Since: start, Until: end, Journal: *journal})
	}
	if *admissions {
		if conflict := flagBeside(fs, "admissions", "pc-admissions", "since", "until", "all"); conflict != "" {
			return fmt.Errorf("%w: --admissions cannot be combined with --%s", errUsage, conflict)
		}
		return a.Stats(app.StatsOptions{Since: start, Until: end, Admissions: true, PCAdmissions: *pcAdmissions})
	}
	if err := validateStatsFlags(fs, *by, *project, *all, *task, *in, *tests, *maxLoad, *value, *minRuns, *failures, *refused); err != nil {
		return err
	}
	return a.Stats(app.StatsOptions{Since: start, Until: end, By: *by, Project: *project, All: *all, Task: *task, In: *in, Tests: *tests, MaxLoad: *maxLoad, NestedCPU: *nestedCPU, Value: *value, MinRuns: *minRuns, Failures: *failures, Refused: *refused})
}

// flagBeside names a flag given besides those allowed, "" when there is none.
func flagBeside(fs *flag.FlagSet, allowed ...string) (name string) {
	fs.Visit(func(f *flag.Flag) {
		if !slices.Contains(allowed, f.Name) {
			name = f.Name
		}
	})
	return name
}

func parseStatsWindow(since, until string, untilSet bool) (time.Time, time.Time, error) {
	now := time.Now()
	start, err := parseStatsTime(since, now)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: --since: %w", errUsage, err)
	}
	if !untilSet {
		return start, time.Time{}, nil
	}
	end, err := parseStatsTime(until, now)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: --until: %w", errUsage, err)
	}
	if !end.After(start) {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: --until must be after --since", errUsage)
	}
	return start, end, nil
}

func validateStatsFlags(fs *flag.FlagSet, by, project string, all bool, task, in string, tests bool, maxLoad float64, value string, minRuns int, failures, refused bool) error {
	set := visitedStatsFlags(fs)
	if err := validateStatsBy(by, set.by, failures, refused, tests, value, task, in, maxLoad); err != nil {
		return err
	}
	if all && project != "" {
		return fmt.Errorf("%w: --all and --project exclude each other", errUsage)
	}
	if by == "repo" && !all {
		return fmt.Errorf("%w: --by repo requires --all", errUsage)
	}
	if set.value && value == "" {
		return fmt.Errorf("%w: --value: want wall-p50, wall-p95 or wait-p95", errUsage)
	}
	if err := validateStatsValue(value, task, in, set.in, tests, minRuns, set.minRuns); err != nil {
		return err
	}
	if err := validateStatsMaxLoad(maxLoad, set.maxLoad); err != nil {
		return err
	}
	return validateStatsModes(failures, refused, tests, value != "" || maxLoad != 0, task != "" || set.in)
}

type statsFlagPresence struct {
	value, minRuns, in, by, maxLoad, until, journal bool
}

func visitedStatsFlags(fs *flag.FlagSet) (set statsFlagPresence) {
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "value":
			set.value = true
		case "min-runs":
			set.minRuns = true
		case "in":
			set.in = true
		case "by":
			set.by = true
		case "max-load":
			set.maxLoad = true
		case "until":
			set.until = true
		case "journal":
			set.journal = true
		}
	})
	return set
}

func validateStatsBy(by string, set, failures, refused, tests bool, value, task, in string, maxLoad float64) error {
	if set && by != "here" && by != "profile-task" && by != "repo" {
		return fmt.Errorf("%w: unknown --by %q (want here, profile-task or repo)", errUsage, by)
	}
	if by != "" && (failures || refused || tests || value != "" || task != "" || in != "" || maxLoad != 0) {
		return fmt.Errorf("%w: --by cannot be combined with report mode flags", errUsage)
	}
	return nil
}

func validateStatsMaxLoad(maxLoad float64, set bool) error {
	if set && (maxLoad <= 0 || math.IsNaN(maxLoad) || math.IsInf(maxLoad, 0)) {
		return fmt.Errorf("%w: --max-load: want a positive load, got %v", errUsage, maxLoad)
	}
	return nil
}

// parseStatsTime accepts the duration forms used by --since and absolute
// RFC3339 timestamps. Durations are measured back from now.
func parseStatsTime(s string, now time.Time) (time.Time, error) {
	if d, err := parseAge(s); err == nil {
		return now.Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is neither an age (7d, 12h) nor an RFC3339 time", s)
}

// validateStatsModes refuses the reports that exclude each other: timing says
// --value or --max-load is set, tasks that --task or --in is.
func validateStatsModes(failures, refused, tests, timing, tasks bool) error {
	if failures && (tests || timing) {
		return fmt.Errorf("%w: --failures cannot be used with --tests, --value or --max-load", errUsage)
	}
	if refused && (failures || tests || timing || tasks) {
		return fmt.Errorf("%w: --refused cannot be used with --failures, --tests, --value, --max-load, --task or --in", errUsage)
	}
	return nil
}

func validateStatsValue(value, task, in string, inSet, tests bool, minRuns int, minRunsSet bool) error {
	if value != "" && value != "wall-p50" && value != "wall-p95" && value != "wait-p95" {
		return fmt.Errorf("%w: unknown --value %q (want wall-p50, wall-p95 or wait-p95)", errUsage, value)
	}
	if value == "" && minRunsSet {
		return fmt.Errorf("%w: --min-runs requires --value", errUsage)
	}
	if value != "" && minRuns < 1 {
		return fmt.Errorf("%w: --min-runs must be positive", errUsage)
	}
	if (value == "wall-p50" || value == "wall-p95") && task == "" {
		return fmt.Errorf("%w: --task is required for --value %s", errUsage, value)
	}
	if value != "" && tests {
		return fmt.Errorf("%w: --value and --tests exclude each other", errUsage)
	}
	if inSet {
		return validateStatsIn(value, task, in, tests)
	}
	return nil
}

// validateStatsIn checks --in against the flags it goes with.
func validateStatsIn(value, task, in string, tests bool) error {
	if in == "" {
		return fmt.Errorf("%w: --in: want a task or deploy", errUsage)
	}
	if task == "" {
		return fmt.Errorf("%w: --in requires --task", errUsage)
	}
	if tests {
		return fmt.Errorf("%w: --tests cannot be used with --in", errUsage)
	}
	if value == "wait-p95" {
		return fmt.Errorf("%w: --value wait-p95 cannot be used with --in", errUsage)
	}
	return nil
}

// parseAge reads a positive age: whole days (7d) or a Go duration (12h).
func parseAge(s string) (time.Duration, error) {
	var d time.Duration
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, fmt.Errorf("%q is not a number of days", s)
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, fmt.Errorf("%q is neither days (7d) nor a duration (12h)", s)
		}
	}
	if d <= 0 {
		return 0, fmt.Errorf("%q is not positive", s)
	}
	return d, nil
}

func serviceCmd(ctx context.Context, a *app.App, action app.ServiceAction, args []string) error {
	if len(args) > 1 {
		return usageOf("start", "graft start|stop|restart")
	}
	name := ""
	if len(args) == 1 {
		name = args[0]
	}
	return a.Service(ctx, action, name)
}

func logsCmd(ctx context.Context, a *app.App, args []string) error {
	fs := newFlags(a, "logs")
	lines := fs.Int("lines", 100, "how many of the last lines to show")
	follow := fs.Bool("f", false, "go on printing new lines until Ctrl-C")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *lines <= 0 {
		return usageOf("start", "graft logs")
	}
	return a.ServiceLogs(ctx, pos[0], *lines, *follow)
}

func testDBCmd(ctx context.Context, a *app.App, args []string) error {
	if len(args) != 1 {
		return usageOf("testdb", "")
	}
	if args[0] == "server" {
		// remote_heavy.test_db on the host: the server part of test_db on stdin.
		return a.TestDBServer(ctx, a.Stdin)
	}
	err := a.TestDB(ctx, args[0])
	if errors.Is(err, app.ErrUnknownTestDBAction) {
		return usageOf("testdb", "")
	}
	return err
}

// gocacheCmd trims the Go build cache.
func gocacheCmd(ctx context.Context, a *app.App, args []string) error {
	usage := usageOf("gocache", "")
	if len(args) == 0 {
		return usage
	}
	if args[0] != "trim" {
		return usage
	}
	fs := newFlags(a, "gocache trim")
	apply := fs.Bool("apply", false, "remove; without it only report")
	older := fs.Duration("older", 25*time.Hour, "remove the entries unused for longer than this")
	maxWait := fs.Duration("max-wait", 4*time.Hour, "stop waiting for a quiet machine after this long")
	freeBelow := fs.String("free-below", "", "trim only when filesystem free space is below this size (binary K/M/G)")
	batchSync := fs.String("batch-sync", "none", "sync after each batch: fs or none")
	pos, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usage
	}
	// go refreshes an entry's mtime only once an hour: an age below that
	// would take entries in use.
	if *older <= gocache.MarkInterval {
		return fmt.Errorf("%w: --older %s: want more than %s, how seldom go marks an entry used", errUsage, *older, gocache.MarkInterval)
	}
	if *maxWait < 0 {
		return fmt.Errorf("%w: --max-wait %s: want zero or more", errUsage, *maxWait)
	}
	var freeBelowBytes int64
	freeBelowSet, batchSyncSet := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "free-below":
			freeBelowSet = true
		case "batch-sync":
			batchSyncSet = true
		}
	})
	syncSource := "--batch-sync"
	if !batchSyncSet {
		if value := os.Getenv("GRAFT_GOCACHE_BATCH_SYNC"); value != "" {
			*batchSync = value
			syncSource = "GRAFT_GOCACHE_BATCH_SYNC"
		}
	}
	if *batchSync != "fs" && *batchSync != "none" {
		return fmt.Errorf("%w: %s %q: want fs or none", errUsage, syncSource, *batchSync)
	}
	if freeBelowSet {
		var percent int
		freeBelowBytes, percent, err = memorymax.Parse(*freeBelow)
		if err != nil || percent != 0 || freeBelowBytes <= 0 {
			return fmt.Errorf("%w: --free-below %q: want a size above zero such as 80G (binary K, M, G)", errUsage, *freeBelow)
		}
	}
	return a.GocacheTrim(ctx, *older, *apply, *maxWait, freeBelowBytes, *batchSync)
}

func verifyCmd(ctx context.Context, a *app.App, args []string) error {
	fs := newFlags(a, "verify")
	full := fs.Bool("full", false, "require full runs on the exact tree in this report")
	if recordFlags(fs) {
		return errFlagRecorded
	}
	if err := fs.Parse(args); err != nil {
		return parseError(fs, err)
	}
	if fs.NArg() == 0 {
		return a.Verify(ctx, *full)
	}
	if *full {
		return usageOf("verify", "")
	}
	return a.VerifyTasks(ctx, fs.Args())
}

func checkCmd(ctx context.Context, a *app.App, args []string) error {
	fs := newFlags(a, "check")
	secrets := fs.Bool("secrets", false, "scan the staged text for secrets only; works without .graft.yaml")
	ignored := fs.Bool("ignored-sources", false, "audit all ignored sources; works without .graft.yaml")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *secrets && *ignored {
		return usageOf("check", "")
	}
	if *secrets {
		return a.CheckSecrets()
	}
	if *ignored {
		return a.CheckIgnoredSources()
	}
	return a.Check(ctx)
}

func worktreeCmd(ctx context.Context, a *app.App, args []string) error {
	usage := usageOf("worktree", "")
	if len(args) == 0 {
		return usage
	}
	switch args[0] {
	case "sync":
		return worktreeSyncCmd(ctx, a, args[1:], usage)
	case "stale":
		return worktreeStaleCmd(ctx, a, args[1:], usage)
	case "add":
		return worktreeAddCmd(ctx, a, args[1:], usage)
	case "check":
		return worktreeCheckCmd(a, args[1:], usage)
	case "archive":
		return worktreeArchiveCmd(ctx, a, args[1:], usage)
	case "clean":
		return worktreeCleanCmd(ctx, a, args[1:], usage)
	}
	return usage
}

func worktreeArchiveCmd(ctx context.Context, a *app.App, args []string, usage error) error {
	fs := newFlags(a, "worktree archive")
	o := app.WorktreeArchiveOptions{}
	fs.StringVar(&o.Name, "name", "", "the slug of the archive tag and of the local draft (default: the branch name)")
	fs.StringVar(&o.Reason, "reason", "", "why the branch was rejected")
	fs.StringVar(&o.Trunk, "trunk", "", "the trunk ref used to protect the trunk branch and check worktree data")
	fs.BoolVar(&o.List, "list", false, "list archive tags and local drafts with their reasons")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if o.List {
		if len(pos) > 1 {
			return usage
		}
		if len(pos) == 1 {
			o.Match = pos[0]
		}
	} else {
		if len(pos) != 1 {
			return usage
		}
		o.Branch = pos[0]
	}
	return a.WorktreeArchive(ctx, o)
}

func worktreeSyncCmd(ctx context.Context, a *app.App, args []string, usage error) error {
	fs := newFlags(a, "worktree sync")
	o := app.WorktreeSyncOptions{}
	fs.StringVar(&o.Trunk, "trunk", "", "the ref to sync onto (default: the HEAD branch of the deploy remote or of the only remote)")
	fs.BoolVar(&o.Push, "push", false, "push this branch to its upstream with force-with-lease after syncing")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usage
	}
	return a.WorktreeSync(ctx, o)
}

func worktreeAddCmd(ctx context.Context, a *app.App, args []string, usage error) error {
	fs := newFlags(a, "worktree add")
	o := app.WorktreeAddOptions{}
	fs.StringVar(&o.Trunk, "trunk", "", "the ref to create the branch from")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 || (o.Trunk != "" && len(pos) == 2) {
		return usage
	}
	o.Branch = pos[0]
	if len(pos) == 2 {
		o.Base = pos[1]
	}
	return a.WorktreeAdd(ctx, o)
}

func worktreeCheckCmd(a *app.App, args []string, usage error) error {
	fs := newFlags(a, "worktree check")
	o := app.WorktreeCheckOptions{}
	fs.StringVar(&o.Trunk, "trunk", "", "the ref whose rules apply (default: the HEAD branch of the deploy remote or of the only remote)")
	fs.BoolVar(&o.JSON, "json", false, "print the answer as one JSON object")
	fs.BoolVar(&o.Merged, "merged", false, "with --json, say too whether the commits of HEAD are in the trunk")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if o.Merged && !o.JSON {
		return fmt.Errorf("%w: worktree check: --merged needs --json", errUsage)
	}
	if len(pos) != 1 || pos[0] == "" {
		return usage
	}
	o.Path = pos[0]
	return a.WorktreeCheck(o)
}

func worktreeCleanCmd(ctx context.Context, a *app.App, args []string, usage error) error {
	fs := newFlags(a, "worktree clean")
	o := app.WorktreeCleanOptions{}
	fs.BoolVar(&o.Apply, "apply", false, "remove; without it only report")
	fs.StringVar(&o.Trunk, "trunk", "", "the ref work must be in (default: the HEAD branch of the deploy remote or of the only remote)")
	fs.DurationVar(&o.MinAge, "min-age", time.Hour, "leave alone a worktree or branch used more recently")
	fs.Var((*stringListFlag)(&o.In), "in", "clean repositories in the immediate subdirectories (repeatable)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usage
	}
	if len(o.In) != 0 && o.Trunk != "" {
		return fmt.Errorf("%w: --trunk cannot be used with --in: each repository has its own trunk", errUsage)
	}
	return a.WorktreeClean(ctx, o)
}

func worktreeStaleCmd(ctx context.Context, a *app.App, args []string, usage error) error {
	fs := newFlags(a, "worktree stale")
	o := app.WorktreeStaleOptions{}
	fs.BoolVar(&o.Here, "here", false, "check only the current Git worktree")
	fs.DurationVar(&o.Uncommitted, "uncommitted", 0, "report changed files at least this old")
	fs.DurationVar(&o.Unmerged, "unmerged", 0, "report commits not merged into the local trunk at least this old")
	fs.StringVar(&o.Trunk, "trunk", "", "the local ref to check unmerged work against")
	fs.Var((*stringListFlag)(&o.In), "in", "also scan worktree catalogs (repeatable)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usage
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "uncommitted":
			o.UncommittedSet = true
		case "unmerged":
			o.UnmergedSet = true
		}
	})
	if (!o.UncommittedSet && !o.UnmergedSet) || o.Uncommitted < 0 || o.Unmerged < 0 {
		return usage
	}
	return a.WorktreeStale(ctx, o)
}

type stringListFlag []string

func (s *stringListFlag) String() string         { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(value string) error { *s = append(*s, value); return nil }

// pastLoadReason is the reason --past-load was given; the line of the passed
// limit names a blank one. A reason that starts with - is another flag.
func pastLoadReason(reason string) (string, error) {
	if strings.HasPrefix(reason, "-") {
		return "", fmt.Errorf("%w: --past-load requires REASON", errUsage)
	}
	if strings.TrimSpace(reason) == "" {
		return config.NoReason, nil
	}
	return reason, nil
}

// execSyntax is graft exec's usage, in its error and in graft help.
const execSyntax = "graft exec [--heavy [--past-load REASON] [--local] [--test-db] [--env <name>]... [--cores <n>] [--memory-max <value>]] -- <command> [args]"

// execCmd is graft exec; its own failures, usage too, exit app.ExitGraft
// (run).
func execCmd(ctx context.Context, a *app.App, args []string) error {
	var opts app.ExecOptions
	var local bool
	var pass []string
	given := args
	args, err := parseExecArgs(args, &opts, &local, &pass)
	if err != nil {
		return err
	}
	opts.Again = execAgain(given[:len(given)-len(args)])
	// graft runs a test_db step on remote_heavy's host without --heavy: the
	// host's run has admitted it.
	lightTestDB := opts.TestDB && os.Getenv(tasks.HeavyOriginEnv) != "host"
	if len(args) < 2 || (!opts.Heavy && (local || lightTestDB || opts.Cores > 0 || opts.MemoryMax != "" || len(pass) > 0)) {
		return execUsage()
	}
	if err := exportExecEnv(pass, local); err != nil {
		return err
	}
	opts.Class, opts.Form = execFormWithHistory(args[1:])
	if opts.Heavy {
		opts.Check = func() error { return missingGoWorkNeighbour(a.Dir, args[1:]) }
	}
	return a.Exec(ctx, args[1:], opts)
}

// execAgain is graft exec with flags but --local, for a command that is to run
// on remote_heavy's host: "" when the caller's environment keeps it here.
func execAgain(flags []string) string {
	if os.Getenv(tasks.HeavyEnv) != "" {
		return ""
	}
	flags = slices.DeleteFunc(slices.Clone(flags), func(flag string) bool { return flag == "--local" })
	return "graft exec " + envs.QuoteArgs(flags)
}

func parseExecArgs(args []string, opts *app.ExecOptions, local *bool, pass *[]string) ([]string, error) {
	for len(args) > 0 && args[0] != "--" {
		consumed, err := parseExecFlag(args, opts, local, pass)
		if err != nil {
			return nil, err
		}
		args = args[consumed:]
	}
	return args, nil
}

func execUsage() error { return fmt.Errorf("%w: %s", errUsage, execSyntax) }

func parseExecFlag(args []string, opts *app.ExecOptions, local *bool, pass *[]string) (int, error) {
	usage := execUsage()
	switch args[0] {
	case "--heavy":
		opts.Heavy = true
	case "--local":
		*local = true
	case "--test-db":
		opts.TestDB = true
	default:
		return parseExecValueFlag(args, opts, pass, usage)
	}
	return 1, nil
}

func parseExecValueFlag(args []string, opts *app.ExecOptions, pass *[]string, usage error) (int, error) {
	switch args[0] {
	case "--past-load":
		if len(args) < 2 {
			return 0, usage
		}
		reason, err := pastLoadReason(args[1])
		if err != nil { //nolint:silent-error-handling // Invalid values intentionally receive the standard usage message.
			return 0, usage
		}
		opts.PastLoad = reason
	case "--env":
		if len(args) < 2 {
			return 0, usage
		}
		if args[1] == "" || strings.ContainsAny(args[1], "=,") {
			return 0, fmt.Errorf("%w: exec --env %q: want the name of a variable", errUsage, args[1])
		}
		*pass = append(*pass, args[1])
	case "--cores":
		if len(args) < 2 {
			return 0, usage
		}
		cores, err := parseExecCores(args[1])
		if err != nil {
			return 0, err
		}
		opts.Cores = cores
	case "--memory-max":
		if len(args) < 2 {
			return 0, usage
		}
		if _, _, err := memorymax.Parse(args[1]); err != nil {
			return 0, fmt.Errorf("%w: exec --memory-max %q: %w", errUsage, args[1], err)
		}
		opts.MemoryMax = args[1]
	default:
		return 0, usage
	}
	return 2, nil
}

func parseExecCores(value string) (float64, error) {
	cores, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(cores) || math.IsInf(cores, 0) || cores <= 0 {
		return 0, fmt.Errorf("%w: exec --cores %q: want a number of cores above 0", errUsage, value)
	}
	return cores, nil
}

// exportExecEnv hands graft exec's --env names and --local to the grafts the
// command starts, through the environment it inherits.
func exportExecEnv(pass []string, local bool) error {
	if len(pass) > 0 {
		// The host gets them, for the grafts the command starts too.
		if prev := os.Getenv(tasks.PassEnvEnv); prev != "" {
			pass = append([]string{prev}, pass...)
		}
		if err := os.Setenv(tasks.PassEnvEnv, strings.Join(pass, ",")); err != nil {
			return fmt.Errorf("exec --env: %w", err)
		}
	}
	if local {
		// The command stays here; a project task it starts places itself.
		if err := os.Setenv(tasks.HeavyEnv, "local"); err != nil {
			return fmt.Errorf("exec --local: %w", err)
		}
		if err := os.Setenv(tasks.HeavyByEnv, os.Getenv(stats.EnvRun)); err != nil {
			return fmt.Errorf("exec --local: %w", err)
		}
		if os.Getenv(tasks.HeavyOriginEnv) != "host" {
			if err := os.Setenv(tasks.HeavyOriginEnv, "exec"); err != nil {
				return fmt.Errorf("exec --local: %w", err)
			}
		}
	}
	return nil
}

func toolsCmd(ctx context.Context, a *app.App, args []string) error {
	switch {
	case len(args) == 0:
		return a.Tools(ctx, false)
	case len(args) == 1 && args[0] == "install":
		return a.Tools(ctx, true)
	case len(args) == 1 && args[0] == "install-dir":
		dir, err := tools.InstallDir(ctx)
		if err != nil {
			return err
		}
		dir, err = filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("resolving install directory: %w", err)
		}
		fmt.Fprintln(a.Stdout, dir)
		return nil
	default:
		return usageOf("tools", "")
	}
}

// heldOutput keeps what the flag package prints until parsing is over: its
// usage is wanted for -h, not after every mistake, which gets one line.
type heldOutput struct {
	bytes.Buffer
	w io.Writer
	// err is why the usage could not be written.
	err error
}

// newFlags makes a command's flag set, whose -h prints the command's
// section of graft help and then its flags.
func newFlags(a *app.App, name string) *flag.FlagSet {
	fs := flag.NewFlagSet("graft "+name, flag.ContinueOnError)
	out := &heldOutput{w: a.Stdout}
	fs.SetOutput(out)
	fs.Usage = func() {
		var b strings.Builder
		if out.err = writeSection(&b, a, name); out.err != nil {
			return
		}
		flags := 0
		fs.VisitAll(func(*flag.Flag) { flags++ })
		if flags > 0 {
			b.WriteString("\nFlags:\n")
		}
		if _, out.err = out.WriteString(b.String()); out.err == nil {
			fs.PrintDefaults()
		}
	}
	return fs
}

// sectionHelp answers graft <command> -h for a command that parses no
// flags of its own; false when args ask for something else or the
// command's flag set answers.
func sectionHelp(a *app.App, cmd string, args []string) (bool, error) {
	if parsesItsFlags[cmd] || len(args) != 1 || (args[0] != "-h" && args[0] != "--help") {
		return false, nil
	}
	if _, ok := sectionOf(cmd); !ok {
		return false, nil
	}
	var b strings.Builder
	if err := writeSection(&b, a, cmd); err != nil {
		return true, err
	}
	fmt.Fprint(a.Stdout, b.String())
	return true, nil
}

// parseError turns a flag parse error into graft's: -h shows the held
// usage, anything else is a usage error.
func parseError(fs *flag.FlagSet, err error) error {
	if errors.Is(err, flag.ErrHelp) {
		if out, ok := fs.Output().(*heldOutput); ok {
			if out.err != nil {
				return out.err
			}
			if _, werr := out.WriteTo(out.w); werr != nil {
				return fmt.Errorf("print the usage: %w", werr)
			}
		}
		return err
	}
	return fmt.Errorf("%w: %w", errUsage, err)
}

func parse(fs *flag.FlagSet, args []string) error {
	if recordFlags(fs) {
		return errFlagRecorded
	}
	if err := fs.Parse(args); err != nil {
		return parseError(fs, err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%w: %s: unexpected argument %q", errUsage, fs.Name(), fs.Arg(0))
	}
	return nil
}

func noArgs(a *app.App, name string, args []string, fn func() error) error {
	if err := parse(newFlags(a, name), args); err != nil {
		return err
	}
	return fn()
}

// multiFlag collects a repeatable string flag.
type multiFlag []string

// String joins the collected values.
func (m *multiFlag) String() string { return strings.Join(*m, "\n\n") }

// Set adds one value.
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func levelFlags(fs *flag.FlagSet) func() (version.Level, error) {
	minor := fs.Bool("minor", false, "bump the minor version")
	major := fs.Bool("major", false, "bump the major version")
	return func() (version.Level, error) {
		switch {
		case *minor && *major:
			return version.Patch, fmt.Errorf("%w: --minor and --major exclude each other", errUsage)
		case *minor:
			return version.Minor, nil
		case *major:
			return version.Major, nil
		default:
			return version.Patch, nil
		}
	}
}

func commitCmd(ctx context.Context, a *app.App, args []string) error {
	fs := newFlags(a, "commit")
	var parts multiFlag
	fs.Var(&parts, "m", "commit message paragraph (repeatable)")
	file := fs.String("F", "", "read the commit message from a file, - for stdin")
	noDeps := fs.Bool("no-deps", false, "skip merge.deps on trunk")
	allowEmpty := fs.Bool("allow-empty", false, "make an empty commit without a version bump")
	noDepsReason := fs.String("reason", "", "reason for skipping merge.deps")
	pastLoad := fs.String("past-load", "", "pass CPU load limits with a reference to the user's authorization")
	level := levelFlags(fs)
	fs.BoolVar(&a.NoCache, "no-cache", false, "run the gate's tasks again, without the cache, even if they passed on this tree")
	if err := parse(fs, args); err != nil {
		return err
	}
	pastLoadSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "past-load" {
			pastLoadSet = true
		}
	})
	if pastLoadSet {
		reason, err := pastLoadReason(*pastLoad)
		if err != nil {
			return err
		}
		a.PastLoad = reason
	}
	lvl, err := level()
	if err != nil {
		return err
	}
	return a.Commit(ctx, app.CommitOptions{
		Message: message.Source{Parts: parts, File: *file, Stdin: a.Stdin},
		Level:   lvl, AllowEmpty: *allowEmpty, NoDeps: *noDeps, NoDepsReason: *noDepsReason,
	})
}

func releaseCmd(ctx context.Context, a *app.App, args []string) error {
	fs := newFlags(a, "release")
	exact := fs.String("version", "", "release exactly this X.Y.Z (git-tag mode)")
	level := levelFlags(fs)
	patch := fs.Bool("patch", false, "bump the patch version (file mode); no effect in git-tag mode")
	if err := parse(fs, args); err != nil {
		return err
	}
	lvl, err := level()
	if err != nil {
		return err
	}
	if *patch && lvl != version.Patch {
		return fmt.Errorf("%w: --patch excludes --minor and --major", errUsage)
	}
	if *patch && *exact != "" {
		return fmt.Errorf("%w: --patch and --version exclude each other", errUsage)
	}
	return a.Release(ctx, app.ReleaseOptions{Level: lvl, Version: *exact, Patch: *patch})
}

func versionCmd(ctx context.Context, a *app.App, args []string) error {
	if len(args) > 0 && args[0] == "bump" {
		fs := newFlags(a, "version bump")
		level := levelFlags(fs)
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		lvl, err := level()
		if err != nil {
			return err
		}
		return a.BumpVersion(ctx, lvl)
	}
	fs := newFlags(a, "version")
	describe := fs.Bool("describe", false, "print the build identity: works without tags, marks uncommitted changes")
	if err := parse(fs, args); err != nil {
		return err
	}
	return a.Version(*describe)
}

func hookCmd(ctx context.Context, a *app.App, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: hook needs a name: %s", errUsage, strings.Join(hooks.Names, " or "))
	}
	// Git passes hook-specific arguments (post-merge gets the squash flag);
	// graft decides from the repository state instead, and takes only the
	// message file of prepare-commit-msg.
	switch args[0] {
	case hooks.PreCommit:
		return a.HookPreCommit(ctx)
	case "global-pre-commit":
		return a.HookGlobalPreCommit(ctx)
	case hooks.PrepareCommitMsg:
		if len(args) < 2 {
			return fmt.Errorf("%w: hook %s needs the message file git passes", errUsage, hooks.PrepareCommitMsg)
		}
		return a.HookPrepareCommitMsg(args[1])
	case hooks.PostMerge:
		return a.HookPostMerge()
	case "pre-push":
		if len(args) != 3 {
			return usageOf("hook", "graft hook pre-push")
		}
		return a.HookPrePush(ctx, args[1], args[2])
	default:
		return fmt.Errorf("%w: unknown hook %q", errUsage, args[0])
	}
}

func toolVersion() string {
	if buildVersion != "" {
		return buildVersion
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}

// parseInterspersed parses flags wherever they appear among positional
// arguments, which the flag package alone stops at.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	if recordFlags(fs) {
		return nil, errFlagRecorded
	}
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, parseError(fs, err)
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func flagsCmd(ctx context.Context, a *app.App, args []string) error {
	fs := newFlags(a, "flags")
	var o app.FlagsOptions
	fs.StringVar(&o.Env, "env", "", "environment (default: flags.default_env)")
	fs.StringVar(&o.Reason, "reason", "", "why the event is closed (ack, mute)")
	fs.StringVar(&o.Match, "match", "", "mute: the part of the subject (or of --in) the rule matches (default: all of it, * for the whole class)")
	fs.StringVar(&o.In, "in", "subject", "mute: the field --match is part of: subject, body or key")
	fs.BoolVar(&o.AllEnvs, "all-envs", false, "mute: write the rule for every environment")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	o.Command = "status"
	if len(pos) > 0 {
		o.Command = pos[0]
		pos = pos[1:]
	}
	switch o.Command {
	case "status":
		if len(pos) != 0 {
			return fmt.Errorf("%w: flags status takes no arguments", errUsage)
		}
	case "show", "ack", "mute":
		if len(pos) != 1 {
			return fmt.Errorf("%w: flags %s takes one event id or prefix", errUsage, o.Command)
		}
		o.ID = pos[0]
	default:
		return fmt.Errorf("%w: unknown flags command %q (status, show, ack, mute)", errUsage, o.Command)
	}
	if (o.Match != "" || o.AllEnvs || o.In != "subject") && o.Command != "mute" {
		return fmt.Errorf("%w: --match, --in and --all-envs apply to mute only", errUsage)
	}
	return a.Flags(ctx, o)
}

// deployFlagsMisplaced tells whether flags reach a subcommand that does not
// take them: script args check-head, check and versions, log flags anything but logs, deploy
// flags any subcommand.
func deployFlagsMisplaced(sub string, scriptArgs, logFlags, deployFlags bool) bool {
	return scriptArgs && (sub == "check-head" || sub == "check" || sub == "versions") || logFlags && sub != "logs" || deployFlags && isDeploySubcommand(sub)
}

func deployCmd(ctx context.Context, a *app.App, args []string) error {
	// Everything after -- belongs to the deploy script.
	var scriptArgs []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, scriptArgs = args[:i], args[i+1:]
	}
	fs := newFlags(a, "deploy")
	lines := fs.Int("lines", 200, "logs: how many lines")
	grep := fs.String("grep", "", "logs: keep lines matching this regexp")
	redeploy := fs.Bool("redeploy", false, "allow redeploy only when HEAD is the commit the target already runs")
	takeBack := fs.Bool("take-back", false, "allow taking back deployed commits with --reason")
	unapproved := fs.Bool("unapproved", false, "collect approved_release results without refusing the deploy")
	pastFreeze := fs.String("past-freeze", "", "deploy through an acceptance freeze with a reason")
	pastLoad := fs.String("past-load", "", "pass CPU load limits with a reference to the user's authorization")
	reason := fs.String("reason", "", "thaw: why the freeze ended")
	apply := fs.Bool("apply", false, "sweep: move the items, not only list them")
	glintTicket := fs.String("glint-ticket", "", "deploy, handover: the item that takes the glint findings of the deployed commit, at a release acceptance")
	fs.BoolVar(&a.NoCache, "no-cache", false, "run the deps again, without the cache, even if they passed on this tree")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	pastLoadSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "past-load" {
			pastLoadSet = true
		}
	})
	if pastLoadSet {
		if *pastLoad, err = pastLoadReason(*pastLoad); err != nil {
			return err
		}
	}
	return runDeployCommand(ctx, a, deployCommandArgs{
		pos: pos, scriptArgs: scriptArgs,
		lines: *lines, grep: *grep, redeploy: *redeploy, unapproved: *unapproved,
		pastFreeze: *pastFreeze, pastLoad: *pastLoad, reason: *reason, takeBack: *takeBack, apply: *apply, glintTicket: *glintTicket,
	})
}

type deployCommandArgs struct {
	pos, scriptArgs                           []string
	lines                                     int
	grep                                      string
	redeploy, unapproved, apply               bool
	takeBack                                  bool
	pastFreeze, pastLoad, reason, glintTicket string
}

func runDeployCommand(ctx context.Context, a *app.App, args deployCommandArgs) error {
	pos, scriptArgs := args.pos, args.scriptArgs
	usage := usageOf("deploy", "")
	if len(pos) == 0 {
		return usage
	}
	if deployCommandFlagsInvalid(pos[0], args) {
		return usage
	}
	if args.reason != "" && pos[0] != "thaw" && !args.takeBack {
		return usage
	}
	if args.takeBack && (pos[0] == "thaw" || pos[0] == "freeze" || isDeploySubcommand(pos[0])) {
		return usage
	}
	if run := trackerDeployCmd(ctx, a, args); run != nil {
		return run()
	}
	if run := readOnlyDeployCmd(ctx, a, pos, scriptArgs); run != nil {
		return run()
	}
	if pos[0] == "freeze" && len(pos) >= 2 && len(pos) <= 3 && args.scriptArgs == nil {
		return a.DeployFreeze(ctx, pos[1], strings.Join(pos[2:], " "))
	}
	if pos[0] == "thaw" && len(pos) == 2 && args.scriptArgs == nil {
		return a.DeployThaw(pos[1], args.reason)
	}
	return runDeployTarget(ctx, a, args, usage)
}

func deployCommandFlagsInvalid(sub string, args deployCommandArgs) bool {
	logFlags := args.lines != 200 || args.grep != ""
	return deployFlagsMisplaced(sub, args.scriptArgs != nil, logFlags, args.redeploy || args.unapproved || args.pastFreeze != "" || args.pastLoad != "" || args.takeBack) || args.apply && sub != "sweep" ||
		args.glintTicket != "" && isDeploySubcommand(sub) && sub != "handover"
}

func runDeployTarget(ctx context.Context, a *app.App, args deployCommandArgs, usage error) error {
	pos, scriptArgs := args.pos, args.scriptArgs
	switch {
	case pos[0] == "logs" && len(pos) == 2:
		if args.lines <= 0 {
			return fmt.Errorf("%w: --lines must be positive", errUsage)
		}
		return a.DeployLogs(ctx, pos[1], args.lines, args.grep, scriptArgs)
	case !isDeploySubcommand(pos[0]) && len(pos) == 1:
		if args.takeBack && strings.TrimSpace(args.reason) == "" {
			return errors.New("--take-back requires --reason TEXT")
		}
		if args.reason != "" && !args.takeBack {
			return errors.New("--reason requires --take-back")
		}
		return a.Deploy(ctx, app.DeployOptions{Target: pos[0], Args: scriptArgs, Redeploy: args.redeploy, TakeBack: args.takeBack, TakeBackReason: args.reason, Unapproved: args.unapproved, GlintTicket: args.glintTicket, PastFreeze: args.pastFreeze, PastLoad: args.pastLoad})
	default:
		return usage
	}
}

// trackerDeployCmd is the graft deploy subcommand of pos that moves tracker
// items, sweep or handover, nil for any other; neither takes script args.
func trackerDeployCmd(ctx context.Context, a *app.App, args deployCommandArgs) func() error {
	if len(args.pos) < 2 || args.scriptArgs != nil {
		return nil
	}
	switch args.pos[0] {
	case "sweep":
		if len(args.pos) != 2 {
			return nil
		}
		return func() error { return a.DeploySweep(ctx, args.pos[1], args.apply) }
	case "handover":
		return func() error { return a.DeployHandover(ctx, args.pos[1], args.glintTicket, args.pos[2:]...) }
	}
	return nil
}

// readOnlyDeployCmd is the read-only graft deploy subcommand of pos, nil
// for any other.
func readOnlyDeployCmd(ctx context.Context, a *app.App, pos, scriptArgs []string) func() error {
	switch {
	case pos[0] == "check-head" && len(pos) == 1:
		return a.DeployCheckHead
	case pos[0] == "status" && len(pos) == 2:
		return func() error { return a.DeployStatus(ctx, pos[1], scriptArgs) }
	case pos[0] == "check" && len(pos) == 2:
		return func() error { return a.DeployCheck(ctx, pos[1]) }
	case pos[0] == "versions" && len(pos) == 1:
		return func() error { return a.DeployVersions(ctx) }
	}
	return nil
}

func isDeploySubcommand(s string) bool {
	return slices.Contains(config.DeploySubcommands, s)
}
