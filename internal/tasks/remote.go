package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// HeavyEnv set to "local" keeps this graft's heavy work here unless its
// origin is exec and this is a nested project task that may place itself.
const HeavyEnv = "GRAFT_HEAVY"

// HeavyByEnv names the graft run that set HeavyEnv=local for a child.
const HeavyByEnv = "GRAFT_HEAVY_BY"

// HeavyOriginEnv says why GRAFT_HEAVY=local was set: exec's --local lets
// nested project tasks place themselves, while a remote host must not recurse.
const HeavyOriginEnv = "GRAFT_HEAVY_ORIGIN"

// RemoteHeavySettings returns the project's setting when present, otherwise
// the user's. user is true only for the user setting, whose eligibility rules
// differ from a project's.
func RemoteHeavySettings(project *config.Config) (rh *config.RemoteHeavy, user bool, err error) {
	if project != nil && project.RemoteHeavy != nil {
		return project.RemoteHeavy, false, nil
	}
	rh, err = userconfig.RemoteHeavySettings()
	return rh, rh != nil, err
}

// LocalExecWarning returns the command label when exec --local overrides a
// configured remote_heavy for a command that commonly should use the host.
func LocalExecWarning(project *config.Config, local bool, argv []string) (string, error) {
	if !local || os.Getenv(HeavyOriginEnv) == "host" || !localWarningCommand(argv) {
		return "", nil
	}
	rh, _, err := RemoteHeavySettings(project)
	if err != nil || rh == nil {
		return "", err
	}
	return localWarningName(argv), nil
}

func localWarningCommand(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	name := filepath.Base(argv[0])
	if name == "go" && len(argv) > 1 && (argv[1] == "test" || argv[1] == "vet") {
		return true
	}
	if name == "mut" {
		return true
	}
	return name == "graft" && len(argv) > 1 && argv[1] == "test"
}

func localWarningName(argv []string) string {
	name := filepath.Base(argv[0])
	if name == "graft" && len(argv) > 1 || name == "go" && len(argv) > 1 && (argv[1] == "test" || argv[1] == "vet") {
		return name + " " + argv[1]
	}
	return name
}

func heavyLocalReason() string {
	if os.Getenv(HeavyEnv) != "local" {
		return ""
	}
	by := os.Getenv(HeavyByEnv)
	if by == "" {
		return HeavyEnv + "=local (from the caller)"
	}
	if by == os.Getenv(stats.EnvRun) {
		return HeavyEnv + "=local (--local)"
	}
	return HeavyEnv + "=local (from graft " + by + ")"
}

// remoteUpTimeout bounds remote_heavy's up: a host that takes longer to say
// it is there is not one to wait for.
const remoteUpTimeout = 30 * time.Second

// placeHeavy says whether a heavy task, or graft exec --heavy run in dir,
// runs its steps on remote_heavy's host, and says where it runs when the
// project has one; args are the arguments given to the task. here is why
// it stays on this machine when there is a host, for the stats.
func (r *Runner) placeHeavy(ctx context.Context, name string, t *config.Task, dir string, args []string) (remote bool, here string, err error) {
	rh, user, err := RemoteHeavySettings(r.Config)
	if err != nil {
		return false, "", fmt.Errorf("reading user remote_heavy: %w", err)
	}
	r.userRemote = user
	if rh == nil {
		return false, "", nil
	}
	r.remoteHeavy = rh
	stay := func(why string) (bool, string, error) {
		fmt.Fprintf(r.Stderr, "graft: %s: heavy, on this machine: %s\n", name, why)
		return false, why, nil
	}
	why, err := r.stayHere(t, dir, name != ExecTask)
	if err != nil {
		return false, "", err
	}
	if why != "" {
		return stay(why)
	}
	if why := r.userHostStays(t, dir, args); why != "" {
		return stay(why)
	}
	if rh.When == "busy" {
		if os.Getenv(AdmittedEnv) != "" || r.heavy > 0 {
			// Not said: such a task never waited here either.
			return false, WhyInsideHeavy, nil
		}
		busy, err := r.wouldWait(ctx, name)
		if err != nil {
			return false, "", err
		}
		if !busy {
			// Said: a run that the machine slows after admission shows where
			// it went and why.
			return stay(WhyNotBusy)
		}
	}
	if !r.remoteAsked {
		r.remoteAsked = true
		r.remoteDown = r.remoteUp(ctx)
	}
	if r.remoteDown != "" {
		if r.userRemote {
			fmt.Fprintf(r.Stderr, "graft: %s: %s path broken: %s, running here\n", name, rh.Host, r.remoteDown)
			if err := r.journalRemoteBroken(name, r.remoteDown); err != nil {
				return false, "", err
			}
			return false, rh.Host + " path broken: " + r.remoteDown, nil
		}
		return stay(rh.Host + " did not answer (" + r.remoteDown + ")")
	}
	if name == ExecTask {
		// The command line is the caller's: say what of its environment does
		// not travel, as a test that reads TMPDIR or a flag would differ there;
		// the user's host also keeps what the command writes.
		files := ""
		if r.userRemote {
			files = ", the files it writes stay there"
		}
		fmt.Fprintf(r.Stderr, "graft: %s: heavy, on %s (the caller's variables, TMPDIR too, stay here%s: --env NAME passes one, --local runs here, for what only this machine has)\n", name, rh.Host, files)
	} else {
		fmt.Fprintf(r.Stderr, "graft: %s: heavy, on %s\n", name, rh.Host)
	}
	return true, "", nil
}

// userHostStays is why the user's remote_heavy keeps a task without
// remote: here, "" when it may go: under when: always a step bound to this
// machine, under when: busy any but a go check.
func (r *Runner) userHostStays(t *config.Task, dir string, args []string) string {
	switch {
	case !r.userRemote || t.Remote != nil:
	case r.remoteHeavy.When != "busy":
		if why := r.userRemoteRunHere(t, args); why != "" {
			return why
		}
		// The user's host takes any heavy work first: only a step bound to
		// this machine keeps the task here.
		if t.Dir != "" {
			dir = r.taskDir(t)
		}
		if why := r.boundTask(t, dir, args); why != "" {
			return why
		}
	case !r.userRemoteEligible(t, args):
		// Overflow when busy takes only the checks that cannot differ there.
		if argv0 := r.glintMismatch(t, args); argv0 != "" {
			return r.glintStayReason(argv0)
		}
		return "only go test and go vet steps that write no file can use user remote_heavy"
	}
	return ""
}

// userRemoteRunHere is why a step or task cannot use a user's remote_heavy
// run: without {root}, only go checks whose outputs graft can observe are
// eligible. Both ordinary tasks and split-gate steps use this check.
func (r *Runner) userRemoteRunHere(t *config.Task, args []string) string {
	if r.remoteHeavy != nil && t.Remote == nil && !r.runNamesRoot() && !userRemoteGoEligible(t, args) {
		return strings.Join([]string{
			"remote_heavy.run names no {root}, so graft",
			"cannot see what the step writes on the host",
		}, " ")
	}
	return ""
}

func userRemoteGoEligible(t *config.Task, args []string) bool {
	if len(t.Run) == 0 {
		return false
	}
	for _, step := range t.Run {
		if step.Shell != "" || !goCheckNoOutput(step.Argv, args) {
			return false
		}
	}
	return true
}

func inheritedExecLocal() bool {
	by := os.Getenv(HeavyByEnv)
	return os.Getenv(HeavyEnv) == "local" && os.Getenv(HeavyOriginEnv) == "exec" && by != "" && by != os.Getenv(stats.EnvRun)
}

// Reasons a heavy task with a host stays on this machine without saying so:
// under when: busy, it would not wait here.
const (
	WhyInsideHeavy = "inside an admitted heavy task, which waits for the machine"
	WhyNotBusy     = "this machine would not make it wait"
	// The steps of a task moved to a clean clone of HEAD stay here: a
	// Runner field, not a variable, so a graft a step starts (a pilot's
	// gate) places its own tasks as it would without the clone.
	WhyClone     = "it runs in a clean clone of HEAD, which the host does not have"
	WhyGateSplit = "in a gate split by step, each step placed for itself"
	// A gate stays here whole when none of its steps may go to the host, or,
	// busy, each eligible step has a local price or is being probed here.
	WhyGateNoStepForHost = "no step of the gate may go to the host"
	WhyGateCheaperHere   = "each step of the gate that may go to the host is cheaper here or being tried here"
	// A gate is split by step only for the user's remote_heavy; a project's
	// places its heavy tasks one by one.
	WhyGateProjectHost = "the project's remote_heavy places the gate's heavy tasks, not its steps"
)

const checkWaitThreshold = time.Second

var checkMachineBusy = loadgate.BusyNow
var checkPriorityBusy = loadgate.BusyNowForPriority
var checkMachineBusyWithCores = loadgate.BusyNowWithReservesAndCores
var checkPriorityBusyWithCores = loadgate.BusyNowForPriorityWithCores

func (r *Runner) recordCheckWait(why string, started time.Time) {
	if waited := time.Since(started); waited >= checkWaitThreshold {
		r.Waited(why, waited)
	}
}

// wouldWait tells whether this machine's queue would make the heavy task wait
// now, as admit and enterHeavy decide for a task outside an admitted one
// (placeHeavy keeps those here). Both include the FIFO load queue in this
// check: a priority task the holder and the priority tickets only, as it
// queues ahead of the ordinary ones.
func (r *Runner) wouldWait(ctx context.Context, name string) (bool, error) {
	l, err := r.Load()
	if err != nil {
		return false, err
	}
	_, priority, err := loadgate.PriorityFromEnv()
	if err != nil {
		return false, err
	}
	lockPath, err := loadLock()
	if err != nil {
		return false, err
	}
	started := time.Now()
	defer r.recordCheckWait("load-check", started)
	if name == ExecTask && r.ExecCores > 0 {
		if priority {
			return checkPriorityBusyWithCores(ctx, name, r.kind(name), l, lockPath, r.ExecCores, r.Stderr)
		}
		return checkMachineBusyWithCores(ctx, name, r.kind(name), l, lockPath, true, r.ExecCores, r.Stderr)
	}
	if priority {
		return checkPriorityBusy(ctx, name, r.kind(name), l, lockPath, r.Stderr)
	}
	return checkMachineBusy(ctx, name, r.kind(name), l, lockPath, r.Stderr)
}

func (r *Runner) journalRemoteBroken(task, reason string) error {
	cache, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("locating remote failure journal: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getting current directory for remote failure journal: %w", err)
	}
	line, err := json.Marshal(struct {
		At        string `json:"at"`
		Project   string `json:"project"`
		Task      string `json:"task"`
		Host      string `json:"host"`
		Reason    string `json:"reason"`
		PID       int    `json:"pid"`
		PPID      int    `json:"ppid"`
		Cwd       string `json:"cwd"`
		ClaudePID string `json:"claude_pid"`
		Worker    string `json:"worker"`
	}{time.Now().Format(time.RFC3339), r.Root, task, r.remoteHeavy.Host, reason, os.Getpid(), os.Getppid(), cwd, os.Getenv("CLAUDE_PID"), os.Getenv("WORKER_JOB")})
	if err != nil {
		return fmt.Errorf("encoding remote failure journal entry: %w", err)
	}
	path := filepath.Join(cache, "graft", "remote-broken.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating remote failure journal: %w", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("opening remote failure journal: %w", err)
	}
	_, writeErr := f.Write(append(line, '\n'))
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return fmt.Errorf("writing remote failure journal: %w", err)
	}
	return nil
}

// userRemoteEligible accepts, under when: busy, only go test and go vet
// invocations whose arguments cannot request an output file.
func (r *Runner) userRemoteEligible(t *config.Task, args []string) bool {
	if t.Remote != nil && *t.Remote {
		return true
	}
	if len(t.Run) == 0 {
		return false
	}
	for _, step := range t.Run {
		if step.Shell != "" || step.Install != nil || step.Task != "" || step.ServiceAction != "" ||
			!(goCheckNoOutput(step.Argv, args) || glintCheckNoOutput(step.Argv, args) && r.glintEligible(step.Argv, args)) {
			return false
		}
	}
	return true
}

// glintMismatch names the glint of the first glint check step whose copy on
// the host is not the one here, when that alone keeps the task here: every
// other step is a go check or a glint check that may go. Otherwise "".
func (r *Runner) glintMismatch(t *config.Task, args []string) string {
	mismatch := ""
	for _, step := range t.Run {
		if step.Shell != "" || step.Install != nil || step.Task != "" || step.ServiceAction != "" {
			return ""
		}
		switch {
		case goCheckNoOutput(step.Argv, args):
		case glintCheckNoOutput(step.Argv, args):
			if mismatch == "" && !r.glintCopy(step.Argv[0]).ok {
				mismatch = step.Argv[0]
			}
		default:
			return ""
		}
	}
	return mismatch
}

func glintCheckNoOutput(argv, args []string) bool {
	// A relative path would resolve against the step's directory, which the
	// check against install's record does not see: such a glint stays here.
	if len(argv) < 2 || (argv[0] != "glint" && !(filepath.IsAbs(argv[0]) && strings.HasSuffix(filepath.ToSlash(argv[0]), "/glint"))) || argv[1] != "check" {
		return false
	}
	for _, arg := range expandArgs(argv[2:], args) {
		if arg == "--cpuprofile" || strings.HasPrefix(arg, "--cpuprofile=") {
			return false
		}
	}
	return true
}

func expandArgs(argv, args []string) []string {
	var words []string
	for _, arg := range argv {
		switch {
		case arg == ArgsPlaceholder:
			words = append(words, args...)
		case strings.Contains(arg, ArgsPlaceholder) && len(args) == 1:
			words = append(words, strings.Replace(arg, ArgsPlaceholder, args[0], 1))
		default:
			words = append(words, arg)
		}
	}
	return words
}

// outputFlags are the go test and go vet flags that leave a file on the
// machine the step runs on (-fuzz its corpus in testdata); -mod=mod, which
// may rewrite go.mod and go.sum, keeps a step here too.
var outputFlags = []string{"-o", "-c", "-coverprofile", "-cpuprofile", "-memprofile",
	"-blockprofile", "-mutexprofile", "-trace", "-outputdir", "-fuzz"}

// goCheckNoOutput reports whether argv is go test or go vet with no flag
// that writes a file, args given in place of {args}.
func goCheckNoOutput(argv, args []string) bool {
	if len(argv) < 2 || argv[0] != "go" {
		return false
	}
	subAt := goSubcommandIndex(argv)
	if subAt < 0 || (argv[subAt] != "test" && argv[subAt] != "vet") {
		return false
	}
	words := expandArgs(argv[subAt+1:], args)
	for _, arg := range words {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, value, _ := strings.Cut(arg, "=")
		// go test passes -test.X to the test binary as -X.
		name = "-" + strings.TrimPrefix(strings.TrimLeft(name, "-"), "test.")
		if slices.Contains(outputFlags, name) || name == "-mod" && value == "mod" {
			return false
		}
	}
	return true
}

// goFixDiffNoOutput admits only the built-in go fix -diff command: go fix
// without -diff rewrites source files on the machine where it runs.
func goFixDiffNoOutput(argv []string) bool {
	if len(argv) < 2 || argv[0] != "go" {
		return false
	}
	subAt := goSubcommandIndex(argv)
	return subAt >= 0 && argv[subAt] == "fix" && len(argv[subAt+1:]) == 2 && argv[subAt+1] == "-diff" && argv[subAt+2] == "./..."
}

// stayHere is why the heavy task stays on this machine, "" when it goes to
// the host: what it needs here, a test database, a report file, .env
// values, the commit message file, or a host that does not answer.
func (r *Runner) stayHere(t *config.Task, dir string, allowInheritedExecLocal bool) (string, error) {
	// Before the environment: whatever GRAFT_HEAVY* came from outside, the
	// host has no clone.
	if r.snapshotHead != "" {
		return WhyClone, nil
	}
	if r.LocalOnly {
		return "the task must run on this machine", nil
	}
	// Before the environment too: GRAFT_HEAVY=local or not, a directory that
	// is no work tree of a project is never sent to the host.
	if why, err := r.noTreeHere(); err != nil || why != "" {
		return why, err
	}
	switch v := os.Getenv(HeavyEnv); v {
	case "":
	case "local":
		if allowInheritedExecLocal && inheritedExecLocal() {
			break
		}
		return heavyLocalReason(), nil
	default:
		return "", fmt.Errorf("%s=%q: want local, or leave it unset", HeavyEnv, v)
	}
	if why := r.taskStaysHere(t, dir); why != "" {
		return why, nil
	}
	if why, err := r.glintPackagesHere(t); err != nil || why != "" {
		return why, err
	}
	if _, ok := r.Extra[MessageFileEnv]; ok {
		def, err := json.Marshal(t)
		if err != nil {
			return "", fmt.Errorf("reading the task: %w", err)
		}
		if namesMessage(def) {
			return "the commit message file is on this machine", nil
		}
	}
	if key, err := dotenvRef(t); err != nil || key != "" {
		if err != nil {
			return "", err
		}
		return "${" + key + "} would carry a .env value to the host", nil
	}
	return "", nil
}

// Reasons a heavy task stays here because there is no project tree to send.
const (
	WhyNoTree   = "it runs outside a git work tree, and only a project's work tree is sent to the host"
	WhyHomeTree = "its work tree is the home directory, which is never sent to the host"
	// worker pc pcTreeMaxBytes, llmark/tool/cmd/worker/pctreeguard.go:14,
	// refuses a tree whose transferred files exceed this limit.
	workerPCTreeMaxBytes int64 = 4 << 30
	workerPCTreeMaxCount       = 64 // llmark/tool/cmd/worker/pc.go:449
)

// noTreeHere is why the task stays here for the tree the host would get, ""
// when the tree may go: outside a git work tree (NoTree) the tree is the
// directory graft runs in, the home directory say, and sending it would copy
// all of it; the home directory is not sent even when it is a work tree.
func (r *Runner) noTreeHere() (string, error) {
	if r.NoTree {
		return WhyNoTree, nil
	}
	if home, err := os.UserHomeDir(); err == nil && sameDir(filepath.Clean(r.Root), filepath.Clean(home)) {
		return WhyHomeTree, nil
	}
	return "", nil
}

// sameDir reports whether a and b name one directory, through symlinks.
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// glintPackagesHere is why a task that runs glint stays on this machine for
// the packages it reads, "" when it need not: linked paths unavailable to
// the host leave glint unable to find the project's packages.
func (r *Runner) glintPackagesHere(t *config.Task) (string, error) {
	runsGlint := slices.ContainsFunc(t.Run, func(s config.Step) bool {
		return len(s.Argv) > 1 && filepath.Base(s.Argv[0]) == "glint" && s.Argv[1] == "check"
	})
	if !runsGlint {
		return "", nil
	}
	if r.remoteHeavy == nil || r.remoteHeavy.TreesEnv == "" {
		path, err := r.linkOut()
		if err != nil || path == "" {
			return "", err
		}
		return "worktree.link links out of the work tree", nil
	}
	if _, _, err := r.prepareLinkTrees(t); err != nil {
		return "worktree.link targets cannot be prepared for the host: " + err.Error(), nil
	}
	return "", nil
}

func (r *Runner) taskTreeList(t *config.Task, name string) string {
	if value, ok := r.Extra[name]; ok {
		return value
	}
	if value, ok := t.Env[name]; ok {
		if expanded, err := dotenv.Expand(value, r.lookup); err == nil {
			return expanded
		}
	}
	for _, key := range t.Keys {
		if key.Name == name {
			if values, err := KeyValues(r.lookup, []config.DotEnvKey{key}); err == nil && len(values) > 0 {
				_, value, _ := strings.Cut(values[0], "=")
				return value
			}
		}
	}
	return os.Getenv(name)
}

func (r *Runner) validateLinkTrees(targets []string, listFile string) error {
	paths := make([]string, 0, len(targets)+8)
	if strings.TrimSpace(listFile) != "" {
		data, err := os.ReadFile(strings.TrimSpace(listFile))
		if err != nil {
			return fmt.Errorf("reading caller list %s: %w", listFile, err)
		}
		paths = append(paths, strings.Split(string(data), "\n")...)
	}
	root, err := filepath.EvalSymlinks(r.Root)
	if err != nil {
		return fmt.Errorf("resolving work tree: %w", err)
	}
	seen := map[string]bool{}
	seenLines := map[string]int{}
	clean := make([]string, 0, len(paths))
	for i, line := range paths {
		if line == "" {
			continue
		}
		if strings.ContainsAny(line, "\r\n") || strings.TrimSpace(line) != line || strings.HasPrefix(strings.TrimSpace(line), "#") {
			return fmt.Errorf("line %d: caller list entry cannot be represented by worker pc", i+1)
		}
		path, err := validateTreeEntry(line, i+1, root, seen, false)
		if err != nil {
			return err
		}
		clean = append(clean, path)
		seenLines[path] = i + 1
		if len(clean) > workerPCTreeMaxCount {
			return fmt.Errorf("line %d: more than 64 entries", i+1)
		}
	}
	for _, target := range targets {
		target = filepath.Clean(target)
		line := len(clean) + 1
		if strings.ContainsAny(target, "\r\n") || strings.TrimSpace(target) != target || strings.HasPrefix(strings.TrimSpace(target), "#") {
			return fmt.Errorf("line %d: linked target cannot be represented by worker pc", line)
		}
		if seen[target] {
			return fmt.Errorf("line %d: caller list already includes linked target %s", seenLines[target], target)
		}
		path, err := validateTreeEntry(target, line, root, seen, false)
		if err != nil {
			return err
		}
		clean = append(clean, path)
		seenLines[path] = len(clean)
		if len(clean) > workerPCTreeMaxCount {
			return fmt.Errorf("line %d: more than 64 entries", len(clean))
		}
	}
	rootListed := seen[filepath.Clean(root)]
	if r.remoteHeavy != nil && r.remoteHeavy.Git && !rootListed && len(clean) >= workerPCTreeMaxCount {
		return fmt.Errorf("line %d: --git adds a 65th tree (maximum 64)", len(clean)+1)
	}
	for i, a := range clean {
		for _, b := range clean[i+1:] {
			if a == root && b == root || a == b {
				continue
			}
			if treePathsOverlap(a, b) {
				return fmt.Errorf("entries are nested: %s and %s", a, b)
			}
		}
	}
	includeGit := r.remoteHeavy != nil && r.remoteHeavy.Git || rootListed
	if err := validateWorkerPCTreeSize(root, true, includeGit); err != nil {
		return err
	}
	for _, tree := range clean {
		if tree == root {
			continue
		}
		if err := validateWorkerPCTreeSize(tree, false, false); err != nil {
			return err
		}
	}
	if err := validateWorkerPCTreeHome(root, clean); err != nil {
		return err
	}
	return nil
}

func validateWorkerPCTreeSize(root string, excludeWorkerRootDirs, includeGit bool) error {
	var total int64
	add := func(info os.FileInfo) error {
		if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			total += info.Size()
			if total > workerPCTreeMaxBytes {
				return fmt.Errorf("tree %s exceeds worker pc's %d GiB transfer limit", root, workerPCTreeMaxBytes>>30)
			}
		}
		return nil
	}
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("checking tree size %s: %w", root, err)
	}
	if !info.IsDir() {
		return add(info)
	}
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if excludeWorkerRootDirs && path != root && filepath.Dir(path) == root {
			switch filepath.Base(path) {
			case "out", "pc-out":
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			case ".git":
				if !includeGit {
					if info.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
		}
		return add(info)
	})
}

func validateTreeEntry(line string, number int, root string, seen map[string]bool, allowRoot bool) (string, error) {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "~") || !filepath.IsAbs(line) {
		return "", fmt.Errorf("line %d: requires an absolute path without ~: %q", number, line)
	}
	path := filepath.Clean(line)
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("line %d %s: %w", number, path, err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return "", fmt.Errorf("line %d %s: requires a directory or regular file", number, path)
	}
	if seen[path] {
		return "", fmt.Errorf("line %d: duplicate %s", number, path)
	}
	seen[path] = true
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", fmt.Errorf("checking line %d against work tree: %w", number, err)
	}
	if rel == "." && allowRoot {
		seen[path] = true
		return path, nil
	}
	if rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("line %d %s intersects the work tree", number, path)
	}
	if treePathsOverlap(root, path) {
		return "", fmt.Errorf("line %d %s intersects the work tree", number, path)
	}
	return path, nil
}

func validateWorkerPCTreeHome(root string, trees []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("checking worker pc $HOME: %w", err)
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return fmt.Errorf("checking worker pc $HOME: %w", err)
	}
	paths := append([]string{root}, trees...)
	seen := map[string]bool{}
	for _, path := range paths {
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("checking worker pc tree %s: %w", path, err)
		}
		if seen[path] {
			continue
		}
		seen[path] = true
		rel, err := filepath.Rel(path, home)
		if err != nil {
			return fmt.Errorf("checking worker pc $HOME against %s: %w", path, err)
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return fmt.Errorf("tree %s includes $HOME (%s), which worker pc refuses", path, home)
		}
	}
	return nil
}

func treePathsOverlap(a, b string) bool {
	within := func(root, path string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
	}
	return within(a, b) || within(b, a)
}

func (r *Runner) writeLinkTreesFile(targets []string, callerList string) (string, error) {
	r.linkTreesMu.Lock()
	defer r.linkTreesMu.Unlock()
	lines := make([]string, 0)
	seen := map[string]bool{}
	if current := strings.TrimSpace(callerList); current != "" {
		data, err := os.ReadFile(current)
		if err != nil {
			return "", fmt.Errorf("reading caller list %s: %w", current, err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !seen[line] {
				seen[line] = true
				lines = append(lines, line)
			}
		}
	}
	for _, target := range targets {
		if !seen[target] {
			seen[target] = true
			lines = append(lines, target)
		}
	}
	dir, err := os.MkdirTemp("", "graft-run-trees-")
	if err != nil {
		return "", fmt.Errorf("creating remote tree list directory: %w", err)
	}
	file := filepath.Join(dir, "trees.txt")
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		if cleanupErr := os.RemoveAll(dir); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("removing incomplete remote tree list: %w", cleanupErr))
		}
		return "", fmt.Errorf("writing remote tree list: %w", err)
	}
	r.linkTreesTemps = append(r.linkTreesTemps, dir)
	return file, nil
}

func (r *Runner) cleanupLinkTreesFiles() error {
	r.linkTreesMu.Lock()
	defer r.linkTreesMu.Unlock()
	var errs []error
	for _, dir := range r.linkTreesTemps {
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("removing remote tree list directory %s: %w", dir, err))
		}
	}
	r.linkTreesTemps = nil
	r.linkTreesPlans = nil
	return errors.Join(errs...)
}

type linkTreesScope struct {
	dirs  map[string]bool
	plans map[*config.Task]linkTreesPlan
}

func (r *Runner) linkTreesScope() linkTreesScope {
	r.linkTreesMu.Lock()
	defer r.linkTreesMu.Unlock()
	scope := linkTreesScope{dirs: make(map[string]bool, len(r.linkTreesTemps)), plans: make(map[*config.Task]linkTreesPlan, len(r.linkTreesPlans))}
	for _, dir := range r.linkTreesTemps {
		scope.dirs[dir] = true
	}
	for task, plan := range r.linkTreesPlans {
		scope.plans[task] = plan
	}
	return scope
}

func (r *Runner) cleanupLinkTreesSince(scope linkTreesScope) error {
	r.linkTreesMu.Lock()
	defer r.linkTreesMu.Unlock()
	var errs []error
	kept := r.linkTreesTemps[:0]
	for _, dir := range r.linkTreesTemps {
		if scope.dirs[dir] {
			kept = append(kept, dir)
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("removing remote tree list directory %s: %w", dir, err))
		}
	}
	r.linkTreesTemps = kept
	r.linkTreesPlans = scope.plans
	return errors.Join(errs...)
}

func envWith(env []string, name, value string) []string {
	result := make([]string, 0, len(env)+1)
	prefix := name + "="
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			result = append(result, item)
		}
	}
	return append(result, prefix+value)
}

func envWithout(env []string, name string) []string {
	if name == "" {
		return env
	}
	prefix := name + "="
	result := make([]string, 0, len(env))
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			result = append(result, item)
		}
	}
	return result
}

// linkOutTrees resolves every existing file or directory targeted by a
// worktree.link path outside the work tree.
func (r *Runner) linkOutTrees() ([]string, error) {
	var targets []string
	seen := map[string]bool{}
	root, err := filepath.EvalSymlinks(r.Root)
	if err != nil {
		return nil, fmt.Errorf("resolving work tree: %w", err)
	}
	for _, group := range r.Config.Worktree.Link {
		for _, path := range group.Paths {
			linkPath := filepath.Join(r.Root, filepath.FromSlash(path))
			info, err := os.Lstat(linkPath)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("examining worktree.link %s: %w", path, err)
			}
			if info.Mode()&os.ModeSymlink == 0 {
				continue
			}
			target, err := filepath.EvalSymlinks(linkPath)
			if err != nil {
				return nil, fmt.Errorf("resolving worktree.link %s: %w", path, err)
			}
			chain, err := linkTargetChain(linkPath)
			if err != nil {
				return nil, fmt.Errorf("resolving worktree.link %s chain: %w", path, err)
			}
			for _, item := range chain[:max(0, len(chain)-1)] {
				relItem, err := filepath.Rel(root, item)
				if err != nil {
					return nil, fmt.Errorf("checking worktree.link %s chain item %s: %w", path, item, err)
				}
				if relItem == ".." || strings.HasPrefix(relItem, ".."+string(filepath.Separator)) || filepath.IsAbs(relItem) {
					return nil, fmt.Errorf("worktree.link %s chain has an external alias %s, which is not a regular file or directory entry", path, item)
				}
			}
			rel, err := filepath.Rel(root, target)
			if err != nil {
				return nil, fmt.Errorf("checking worktree.link %s target: %w", path, err)
			}
			if rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			target, err = filepath.Abs(target)
			if err != nil {
				return nil, fmt.Errorf("resolving worktree.link %s: %w", path, err)
			}
			info, err = os.Stat(target)
			if err != nil {
				return nil, fmt.Errorf("checking worktree.link %s target: %w", path, err)
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				return nil, fmt.Errorf("worktree.link %s target is not a file or directory", path)
			}
			for _, tree := range append(chain, target) {
				tree, err = filepath.Abs(tree)
				if err != nil {
					return nil, fmt.Errorf("resolving worktree.link target %s: %w", tree, err)
				}
				if !seen[tree] {
					seen[tree] = true
					targets = append(targets, tree)
				}
			}
		}
	}
	return targets, nil
}

func linkTargetChain(link string) ([]string, error) {
	info, err := os.Lstat(link)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("examining worktree.link %s: %w", link, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil, nil
	}
	value, err := os.Readlink(link)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", link, err)
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(filepath.Dir(link), value)
	}
	current, err := filepath.Abs(value)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", value, err)
	}
	var chain []string
	for range 64 {
		chain = append(chain, current)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("resolving symlink target %s: %w", current, err)
		}
		if err != nil {
			return nil, fmt.Errorf("examining symlink target %s: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return chain, nil
		}
		value, err := os.Readlink(current)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", current, err)
		}
		if !filepath.IsAbs(value) {
			value = filepath.Join(filepath.Dir(current), value)
		}
		current, err = filepath.Abs(value)
		if err != nil {
			return nil, fmt.Errorf("resolving %s: %w", value, err)
		}
	}
	return nil, errors.New("symlink chain exceeds 64 links")
}

// linkOut is the first path of worktree.link that cannot be carried to the
// host as a link, "" when none does.
func (r *Runner) linkOut() (string, error) {
	for _, group := range r.Config.Worktree.Link {
		for _, path := range group.Paths {
			out, err := linksOutOf(r.Root, filepath.Join(r.Root, filepath.FromSlash(path)))
			if err != nil {
				return "", fmt.Errorf("reading worktree.link %s: %w", path, err)
			}
			if out {
				return path, nil
			}
		}
	}
	return "", nil
}

// linksOutOf reports whether path is a symbolic link that cannot be carried
// to the host: an absolute one keeps naming this machine's path, one relative
// to a place outside root leaves the tree.
func linksOutOf(root, path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("examining the path: %w", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return false, nil
	}
	target, err := os.Readlink(path)
	if err != nil {
		return false, fmt.Errorf("reading the link: %w", err)
	}
	if filepath.IsAbs(target) {
		_, err := filepath.EvalSymlinks(target)
		if err != nil {
			return errors.Is(err, os.ErrNotExist), linkResolutionError(target, err)
		}
		// An absolute link names this machine's work tree even when its target
		// happens to be inside it; the remote copy has a different path.
		return true, nil
	}
	root = filepath.Clean(root)
	target = filepath.Join(filepath.Dir(path), target)
	return target != root && !strings.HasPrefix(target, root+string(filepath.Separator)), nil
}

func linkResolutionError(target string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("resolving absolute link target %s: %w", target, err)
}

// taskStaysHere is why the task's own settings keep it on this machine, ""
// when they do not.
func (r *Runner) taskStaysHere(t *config.Task, dir string) string {
	switch {
	case t.Remote != nil && !*t.Remote:
		return "the task has remote: false"
	case t.TestDB:
		return "the task uses the test database"
	case reportFile(t):
		return "the " + t.Tests + " report is a file on this machine"
	case len(t.Keys) > 0:
		return "the task takes .env keys"
	case t.Dir != "" && r.taskDir(t) != filepath.Clean(r.Root) && !r.runNamesRoot():
		return "the task runs in " + t.Dir + ", not the work tree root, and remote_heavy.run names no " + config.RootPlaceholder
	case dir != r.Root && !r.runNamesRoot():
		return "it runs in a subdirectory, not the work tree root, and remote_heavy.run names no " + config.RootPlaceholder
	case t.Cache != nil && len(t.Cache.Files) > 0:
		return "the task reads " + t.Cache.Files[0] + " (cache.files), which the host does not have"
	}
	return ""
}

// dotenvRef is the first ${KEY} of the task's env and argv that is no
// variable of graft's own, "" when there is none.
func dotenvRef(t *config.Task) (string, error) {
	var refs []string
	for _, k := range slices.Sorted(maps.Keys(t.Env)) {
		keys, err := dotenv.Refs(t.Env[k])
		if err != nil {
			return "", err
		}
		refs = append(refs, keys...)
	}
	for _, s := range t.Run {
		for _, a := range s.Argv {
			keys, err := dotenv.ShellRefs(a)
			if err != nil {
				return "", err
			}
			refs = append(refs, keys...)
		}
	}
	for _, key := range refs {
		if _, own := t.Env[key]; !own && key != VersionEnv {
			return key, nil
		}
	}
	return "", nil
}

// remoteUp runs remote_heavy's up and returns why the host is not there,
// "" when it is.
func (r *Runner) remoteUp(ctx context.Context) string {
	started := time.Now()
	defer r.recordCheckWait("host-check", started)
	up := r.remoteHeavy.Up
	ctx, cancel := context.WithTimeout(ctx, remoteUpTimeout)
	defer cancel()
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, up[0], up[1:]...)
	if err != nil {
		return fmt.Sprintf("%s: %v", strings.Join(up, " "), err)
	}
	cmd.Dir = r.Root
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	if err == nil {
		return ""
	}
	if line, _, _ := strings.Cut(strings.TrimSpace(out.String()), "\n"); line != "" {
		return line
	}
	return fmt.Sprintf("%s: %v", strings.Join(up, " "), err)
}

// runNamesRoot says whether remote_heavy's run takes the work tree root as
// {root}, so it can start from the task's directory.
func (r *Runner) runNamesRoot() bool {
	return slices.ContainsFunc(r.remoteHeavy.Run, func(w string) bool { return strings.Contains(w, config.RootPlaceholder) })
}

func (r *Runner) hostHasGit() bool {
	return r.remoteHeavy != nil && r.remoteHeavy.Git
}

// PassEnvEnv names, comma-separated, the caller's variables a step on
// remote_heavy's host gets besides the task's env: graft exec --env sets it,
// for the grafts the command starts too.
const PassEnvEnv = "GRAFT_PASS_ENV"

// hostEnv are the caller's variables every step on the host gets: they
// choose what the go command builds and checks, the host's result is wrong
// without them, and they hold no secret.
var hostEnv = []string{"GOOS", "GOARCH", "GOFLAGS", "CGO_ENABLED", "GOEXPERIMENT"}

// passedEnv lists hostEnv and the names in PassEnvEnv.
func passedEnv() []string {
	names := slices.Clone(hostEnv)
	for name := range strings.SplitSeq(os.Getenv(PassEnvEnv), ",") {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// appendPassedEnv appends the caller's passedEnv the task's vars do not set,
// but GOFLAGS, which remoteCmd sends itself.
func appendPassedEnv(words []string, vars map[string]string, wrapped bool, host string) []string {
	return appendPassedEnvExcept(words, vars, wrapped, host, "")
}

func appendPassedEnvExcept(words []string, vars map[string]string, wrapped bool, host, excluded string) []string {
	for _, k := range passedEnv() {
		if k == excluded {
			continue
		}
		v, set := os.LookupEnv(k)
		if !set {
			continue
		}
		if _, own := vars[k]; !own && k != goFlagsEnv {
			words = append(words, k+"="+v)
			if k == "TMPDIR" && wrapped {
				words = append(words, "GRAFT_TMPDIR_PASSED=yes", "GRAFT_REMOTE_HOST="+host)
			}
		}
	}
	return words
}

// remoteStopGrace is how long a step on remote_heavy's host has after
// SIGTERM to take its work off the host before it is killed.
const remoteStopGrace = 30 * time.Second

// remoteCmd is cmd run on remote_heavy's host: its run with env and the
// command appended, from the work tree root, or from cmd's directory when
// run names {root}. The variables graft sets, and the caller's passedEnv,
// go as env K=V, since the host does not get this machine's environment
// (the task's own value wins), and GRAFT_HEAVY=local keeps a
// graft the step starts there from sending its heavy work on again. A
// cancelled step is asked to stop first: killed, run could not clear the
// host.
func (r *Runner) remoteCmd(ctx context.Context, cmd *exec.Cmd, t *config.Task, vars map[string]string, threads string) *exec.Cmd {
	linkTreesFile := ""
	linkTreesName := ""
	if glintCheckNoOutput(cmd.Args, nil) {
		if plan, ok := r.linkTreesPlan(t); ok {
			linkTreesFile, linkTreesName = plan.file, plan.name
		}
	}
	hostVars := maps.Clone(vars)
	if r.remoteHeavy != nil {
		delete(hostVars, r.remoteHeavy.TreesEnv)
	}
	words := make([]string, 0, len(r.remoteHeavy.Run)+len(vars)+len(cmd.Args)+4)
	for _, w := range r.remoteHeavy.Run {
		words = append(words, strings.ReplaceAll(w, config.RootPlaceholder, r.Root))
	}
	if r.wrapsHostWrites(t) || r.wrapsHostGit(t) {
		words = append(words, "sh", "-c", `host_tmpdir=${TMPDIR:-}; export GRAFT_HOST_TMPDIR="$host_tmpdir"; exec "$@"`, "graft-host-env")
	}
	words = append(words, "env", HeavyEnv+"=local", HeavyByEnv+"="+os.Getenv(stats.EnvRun))
	// GOFLAGS goes as the task's, else the caller's (an empty one of the
	// task is none, as go has it), -p included: graft adds none, the host's
	// threads come as GOMAXPROCS. None sent, the host's go env file holds.
	flags, ownFlags := hostVars[goFlagsEnv]
	if !ownFlags || strings.TrimSpace(flags) == "" {
		flags = os.Getenv(goFlagsEnv)
	}
	excludedEnv := ""
	if r.remoteHeavy != nil {
		excludedEnv = r.remoteHeavy.TreesEnv
	}
	words = appendPassedEnvExcept(words, hostVars, r.wrapsHostWrites(t) || r.wrapsHostGit(t), r.remoteHeavy.Host, excludedEnv)
	for _, k := range slices.Sorted(maps.Keys(hostVars)) {
		if k != goFlagsEnv {
			words = append(words, k+"="+hostVars[k])
		}
	}
	if flags != "" {
		words = append(words, goFlagsEnv+"="+flags)
	}
	if threads != "" {
		words = append(words, ThreadsEnv+"="+threads)
		if _, set := vars["GOMAXPROCS"]; !set {
			words = append(words, "GOMAXPROCS="+threads)
		}
	}
	// Host provenance wins over --env, task env and every forwarded variable.
	words = append(words, HeavyOriginEnv+"=host")
	remote := r.hostCommand(ctx, words, cmd, t)
	remote.Dir, remote.Env = r.Root, cmd.Env
	if r.remoteHeavy != nil {
		remote.Env = envWithout(remote.Env, r.remoteHeavy.TreesEnv)
	}
	if linkTreesName != "" {
		remote.Env = envWith(remote.Env, linkTreesName, linkTreesFile)
	}
	if r.runNamesRoot() {
		remote.Dir = cmd.Dir
	}
	proc.StopOnCancel(remote, remoteStopGrace, func(err error) {
		fmt.Fprintf(r.Stderr, "graft: stopping %s on %s: %v\n", strings.Join(cmd.Args, " "), r.remoteHeavy.Host, err)
	})
	return remote
}

type linkTreesPlan struct {
	file string
	name string
}

func (r *Runner) prepareLinkTrees(t *config.Task) (string, string, error) {
	r.linkTreesMu.Lock()
	delete(r.linkTreesPlans, t)
	r.linkTreesMu.Unlock()
	if r.remoteHeavy == nil || r.remoteHeavy.TreesEnv == "" {
		return "", "", nil
	}
	targets, err := r.linkOutTrees()
	if err != nil {
		return "", "", err
	}
	if len(targets) == 0 {
		return "", "", nil
	}
	list := r.taskTreeList(t, r.remoteHeavy.TreesEnv)
	if strings.TrimSpace(list) != "" && !filepath.IsAbs(strings.TrimSpace(list)) {
		base := r.Root
		if r.runNamesRoot() {
			base = r.taskDir(t)
		}
		list = filepath.Join(base, strings.TrimSpace(list))
	}
	if err := r.validateLinkTrees(targets, list); err != nil {
		return "", "", err
	}
	file, err := r.writeLinkTreesFile(targets, list)
	if err != nil {
		return "", "", err
	}
	r.linkTreesMu.Lock()
	if r.linkTreesPlans == nil {
		r.linkTreesPlans = make(map[*config.Task]linkTreesPlan)
	}
	r.linkTreesPlans[t] = linkTreesPlan{file: file, name: r.remoteHeavy.TreesEnv}
	r.linkTreesMu.Unlock()
	return file, r.remoteHeavy.TreesEnv, nil
}

func (r *Runner) linkTreesPlan(t *config.Task) (linkTreesPlan, bool) {
	r.linkTreesMu.Lock()
	defer r.linkTreesMu.Unlock()
	plan, ok := r.linkTreesPlans[t]
	return plan, ok
}

// hostOf is the host the frame's steps run on, "" for this machine.
func (r *Runner) hostOf(f *frame) string {
	if !f.remote {
		return ""
	}
	return r.remoteHeavy.Host
}

// hostArgs is the command line a step runs on the host. A glint check whose
// copy install recorded there names that copy by its path: the host's PATH
// may find another glint first.
func (r *Runner) hostArgs(cmd *exec.Cmd) []string {
	if !glintCheckNoOutput(cmd.Args, nil) || !r.glintCopy(cmd.Args[0]).ok {
		return cmd.Args
	}
	abs, err := filepath.Abs(cmd.Path)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: resolving glint path %s: %v; the host finds glint by its PATH\n", cmd.Path, err)
		return cmd.Args
	}
	return append([]string{abs}, cmd.Args[1:]...)
}
