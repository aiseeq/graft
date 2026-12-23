package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/graft/v2/internal/checks"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"

	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testdb"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"golang.org/x/mod/modfile"
)

var gitWord = regexp.MustCompile(`(?i)\bgit\b`)

func (r *Runner) shouldRunGit(argv []string, t *config.Task) bool {
	if r.NoTree || r.remoteHeavy == nil || len(r.remoteHeavy.RunGit) == 0 || r.hostHasGit() {
		return false
	}
	if r.retryingHostGit || gitWord.MatchString(strings.Join(argv, " ")) || shellGit.MatchString(strings.Join(argv, " ")) {
		return true
	}
	step := config.Step{Argv: argv, Source: strings.Join(argv, " ")}
	legacyStep := step
	if len(r.frames) > 0 && r.frames[len(r.frames)-1].hostWroteKey != "" {
		step = config.Step{}
	}
	if why := r.hostWroteBefore(step, t); strings.HasPrefix(why, WhyHostGit) {
		return true
	}
	// Each new -run or -timeout is a new text; running the tests twice to find
	// out about Git again costs more than sending the metadata.
	if r.hostGitGoTest && len(r.frames) > 0 && r.frames[len(r.frames)-1].task == ExecTask && isDirectGoTest(argv) {
		return true
	}
	key := r.hostWroteKey(step, t)
	if len(r.frames) > 0 && r.frames[len(r.frames)-1].hostWroteKey != "" {
		key = r.frames[len(r.frames)-1].hostWroteKey
	}
	legacy := r.stepTextHostWroteMemoryKey(legacyStep, r.hostWroteTaskName(t))
	return r.hostGitMemory[key] != "" || r.hostGitMemory[legacy] != ""
}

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
	stayBound := func(why string) (bool, string, error) {
		remote, here, err := stay(why)
		r.hintScriptText(t, dir)
		return remote, here, err
	}
	if r.Config.StackTask(name) || r.Config.StackBuild(name) {
		return stay(stackHere)
	}
	why, err := r.stayHere(t, dir, name != ExecTask)
	if err != nil {
		return false, "", err
	}
	if why != "" {
		return stayBound(why)
	}
	if why := r.userHostStays(t, dir, args); why != "" {
		return stayBound(why)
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
	// A stop during the check says nothing about the host.
	if err := ctx.Err(); err != nil {
		r.remoteAsked, r.remoteDown = false, ""
		return false, "", err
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
	if why := r.hostTestDBDown(ctx, t); why != "" {
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		return stay(why)
	}
	if name == ExecTask {
		// The command line is the caller's: say what of its environment does
		// not travel, as a test that reads TMPDIR or a flag would differ there;
		// the user's host also keeps what the command writes.
		files := ""
		if r.userRemote {
			files = ", the files it writes stay there"
		}
		if r.NoTree {
			files += ", only this directory is sent"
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
	WhyGateSplit   = "in a gate split by step, each step placed for itself"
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
	var attempt stats.Placement
	if len(r.frames) > 0 {
		p := &r.frames[len(r.frames)-1].placement
		if p.last.Attempt == 0 {
			p.last.Next() // the host probe failed before dispatch
		}
		attempt = p.last
	}
	line, err := json.Marshal(struct {
		stats.Placement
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
	}{attempt, time.Now().Format(time.RFC3339), r.project(), task, r.remoteHeavy.Host, reason, os.Getpid(), os.Getppid(), cwd, os.Getenv("CLAUDE_PID"), stats.WorkerJob()})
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
// the host: what it needs here, a test database, a playwright report, .env
// values, the commit message file, or a host that does not answer.
func (r *Runner) stayHere(t *config.Task, dir string, allowInheritedExecLocal bool) (string, error) {
	if r.LocalOnly {
		return "the task must run on this machine", nil
	}
	// Before the environment: GRAFT_HEAVY=local or not, a directory that
	// is no work tree of a project is never sent to the host.
	if why, err := r.noTreeHere(t, dir); err != nil || why != "" {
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
	return r.needsHere(t, dir)
}

// needsHere is stayHere for what the task itself needs, whatever the
// environment says.
func (r *Runner) needsHere(t *config.Task, dir string) (string, error) {
	if why := r.taskStaysHere(t, dir); why != "" {
		return why, nil
	}
	if why, err := r.glintPackagesHere(t); err != nil || why != "" {
		return why, err
	}
	if why := r.glintExternalInputs(t); why != "" {
		return why, nil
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
	WhyNoTree    = "it runs outside a git work tree, and only a project's work tree is sent to the host"
	WhyNoTreeGit = "it used Git on the host, but its tree has no Git repository"
	WhyHomeTree  = "its work tree is the home directory, which is never sent to the host"
)

// noTreeHere is why the task stays here for the tree the host would get, ""
// when the tree may go: outside a git work tree (NoTree) the tree is the
// directory graft runs in, the home directory say, and sending it would copy
// all of it; the home directory is not sent even when it is a work tree.
func (r *Runner) noTreeHere(t *config.Task, dir string) (string, error) {
	if r.NoTree {
		if root, ok := outsideGoModuleRoot(t, dir); ok {
			r.Root = root
			return "", nil
		}
		return WhyNoTree, nil
	}
	if home, err := os.UserHomeDir(); err == nil && sameDir(filepath.Clean(r.Root), filepath.Clean(home)) {
		return WhyHomeTree, nil
	}
	return "", nil
}

var (
	outsideGoMaxBytes   int64 = 256 << 20
	outsideGoMaxEntries       = 20_000
)

// outsideGoModuleRoot permits only a self-contained Go module, the user's own
// and not the home directory or one above it, to use remote_heavy when there
// is no Git tree. It returns the canonical cwd, which is the only tree sent to
// the host.
func outsideGoModuleRoot(t *config.Task, dir string) (string, bool) {
	if t == nil || len(t.Run) != 1 {
		return "", false
	}
	argv := t.Run[0].Argv
	if len(argv) < 2 || argv[0] != "go" {
		return "", false
	}
	subAt := outsideGoSubcommandIndex(argv)
	if subAt < 0 || argv[subAt] != "test" && argv[subAt] != "vet" {
		return "", false
	}
	if gowork, set := os.LookupEnv("GOWORK"); set && gowork != "off" {
		return "", false
	}
	if strings.Contains(os.Getenv("GOFLAGS"), "-modfile") {
		return "", false
	}
	if outsideGoLeadsOut(argv[subAt+1:]) {
		return "", false
	}

	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		//nolint:error-masked-as-false-bool // A cwd that cannot be canonicalized is not eligible for host transfer.
		return "", false
	}
	if !outsideGoOwnDir(root) {
		return "", false
	}

	modPath := filepath.Join(root, "go.mod")
	data, err := os.ReadFile(modPath)
	if err != nil {
		//nolint:error-masked-as-false-bool // A missing or unreadable go.mod makes the directory ineligible.
		return "", false
	}
	mod, err := modfile.Parse(modPath, data, nil)
	if err != nil {
		//nolint:error-masked-as-false-bool // An invalid go.mod cannot authorize host transfer.
		return "", false
	}
	for _, replace := range mod.Replace {
		if modfile.IsDirectoryPath(replace.New.Path) {
			return "", false
		}
	}

	for current := root; ; current = filepath.Dir(current) {
		if _, err := os.Lstat(filepath.Join(current, "go.work")); err == nil || !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		next := filepath.Dir(current)
		if next == current {
			break
		}
	}
	if !outsideGoTreeSafe(root, argv[subAt] == "test") {
		return "", false
	}
	return root, true
}

// outsideGoOwnDir reports whether root belongs to the user and holds no home
// directory: sending the home directory once copied 33 GB to the host.
func outsideGoOwnDir(root string) bool {
	info, err := os.Stat(root)
	if err != nil {
		//nolint:error-masked-as-false-bool // An unreadable directory cannot be sent.
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		//nolint:error-masked-as-false-bool // An unresolved HOME cannot authorize sending a tree.
		return false
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		//nolint:error-masked-as-false-bool // An unresolved HOME cannot authorize sending a tree.
		return false
	}
	return !outsideGoContains(root, home)
}

func outsideGoContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// outsideGoLeadsOut reports whether the words after go test or go vet name a
// directory or go.mod other than the ones sent: -C, -modfile, a package above.
func outsideGoLeadsOut(args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool {
		if arg == ".." || strings.HasPrefix(arg, "../") {
			return true
		}
		flag, dash := strings.CutPrefix(arg, "-")
		flag, _, _ = strings.Cut(strings.TrimPrefix(flag, "-"), "=")
		return dash && (flag == "C" || flag == "modfile")
	})
}

// outsideGoKeeps reports whether an entry of a tree outside git may hold keys.
// No .gitignore keeps them from the host there.
func outsideGoKeeps(name string, dir bool) bool {
	name = strings.ToLower(name)
	if checks.SecretFilename(name) || slices.ContainsFunc(outsideGoKeyNames, func(pattern string) bool {
		ok, err := filepath.Match(pattern, name)
		return ok && err == nil
	}) {
		return true
	}
	// A script named just so is mostly the place where the values are set.
	if stem, ok := strings.CutSuffix(name, filepath.Ext(name)); !dir && ok && slices.Contains([]string{".py", ".sh"}, filepath.Ext(name)) {
		return slices.Contains([]string{"secret", "credential", "token", "password", "passwd"}, strings.TrimSuffix(stem, "s"))
	}
	// A package, a source or a page about secrets holds none: secretmask/,
	// secret.go, credentials.md, check_secrets.sh.
	return !dir && !slices.Contains(outsideGoSources, filepath.Ext(name)) &&
		slices.ContainsFunc([]string{"secret", "credential", "token", "passw"}, func(word string) bool { return strings.Contains(name, word) })
}

// outsideGoSources are the extensions of sources and pages: one named after
// secrets is about them.
var outsideGoSources = []string{".go", ".md", ".sh", ".py", ".js", ".jsx", ".ts", ".tsx", ".css", ".html", ".sql", ".proto", ".tmpl"}

// outsideGoKeyNames are the names, beyond the ones a commit is checked for,
// under which tools keep keys, passwords and tokens.
var outsideGoKeyNames = []string{
	".git", "*.env", "*.env.local", ".env-*", "env.local", ".envrc",
	"id_dsa*", "id_ecdsa*", "*.jks", "*.keystore", "*.p8", "*.ppk", "*.kdbx", "*.kdb", "*.gpg", "*.asc",
	".netrc", ".npmrc", ".pypirc", ".pgpass", ".htpasswd", ".docker", ".aws", "credentials", ".ssh", ".gnupg", ".kube",
	"kubeconfig*", "*.kubeconfig", "*service*account*.json", "*.tfstate", "*.tfstate.*", "*.tfvars",
}

func outsideGoTreeSafe(root string, runsTests bool) bool {
	entries := 0
	var total int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		entries++
		if entries > outsideGoMaxEntries {
			return errors.New("outside Go tree has too many entries")
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if filepath.Dir(rel) == "." && (entry.Name() == "out" || entry.Name() == "pc-out") {
			return errors.New("outside Go tree contains an excluded root entry")
		}
		if outsideGoKeeps(entry.Name(), entry.IsDir()) {
			return errors.New("outside Go tree may contain keys")
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return outsideGoLinkInside(root, path)
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("outside Go tree contains a non-regular entry")
		}
		total += info.Size()
		if total > outsideGoMaxBytes {
			return errors.New("outside Go tree is too large")
		}
		if runsTests && filepath.Ext(rel) == ".go" && !strings.HasPrefix(rel, "vendor"+string(filepath.Separator)) {
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if file := outsideGoNamesFile(root, path, src); file != "" {
				return fmt.Errorf("outside Go tree names %s, which the host does not have", file)
			}
		}
		return nil
	})
	return err == nil
}

func outsideGoSubcommandIndex(argv []string) int {
	for i := 1; i < len(argv); i++ {
		// -C runs go in another directory than the one sent to the host.
		if argv[i] == "-C" || strings.HasPrefix(argv[i], "-C=") {
			return -1
		}
		if strings.HasPrefix(argv[i], "-") {
			continue
		}
		return i
	}
	return -1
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
// the packages it reads, "" when it need not: a path of worktree.link that is
// a link out of the work tree reaches the host as a link to nothing, and
// glint there would report the project's packages as not installed.
func (r *Runner) glintPackagesHere(t *config.Task) (string, error) {
	runsGlint := slices.ContainsFunc(t.Run, func(s config.Step) bool {
		return len(s.Argv) > 1 && filepath.Base(s.Argv[0]) == "glint" && s.Argv[1] == "check"
	})
	if !runsGlint {
		return "", nil
	}
	path, err := r.linkOut()
	if err != nil || path == "" {
		return "", err
	}
	return path + " links out of the work tree, and glint on the host would not have it", nil
}

// linkOut is the first path of worktree.link that links out of the work
// tree, "" when none does.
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

// linksOutOf reports whether path is a symbolic link that does not lead into
// the tree wherever it is carried: an absolute one keeps naming this
// machine's path, one relative to a place outside root leaves the tree.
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
		return true, nil
	}
	root = filepath.Clean(root)
	target = filepath.Join(filepath.Dir(path), target)
	return target != root && !strings.HasPrefix(target, root+string(filepath.Separator)), nil
}

// taskStaysHere is why the task's own settings keep it on this machine, ""
// when they do not.
func (r *Runner) taskStaysHere(t *config.Task, dir string) string {
	if t.Remote != nil && !*t.Remote {
		return "the task has remote: false"
	}
	if why := r.testDBHere(t); why != "" {
		return why
	}
	switch {
	case t.Tests == config.TestsPlaywright:
		// It needs the stack of this machine; jest's report comes back.
		return "the " + t.Tests + " report is a file on this machine"
	case len(t.Keys) > 0:
		return "the task takes .env keys"
	case t.Dir != "" && r.taskDir(t) != filepath.Clean(r.Root) && !r.runNamesRoot():
		return "the task runs in " + t.Dir + ", not the work tree root, and remote_heavy.run names no " + config.RootPlaceholder
	case dir != r.Root && !r.runNamesRoot():
		return "it runs in a subdirectory, not the work tree root, and remote_heavy.run names no " + config.RootPlaceholder
	}
	return r.cacheFilesHere(t)
}

// TreeRootEnv carries the work tree root to a graft a test_db step on
// remote_heavy's host runs under: the tree there may have no Git metadata
// to find it by, and its .graft.yaml names the test database.
const TreeRootEnv = "GRAFT_TREE_ROOT"

// testDBHere is why the task's test database keeps it here, "" when it uses
// none or it may be on the host: test_db does not say remote: false,
// remote_heavy names the command that brings its server up there (test_db),
// run carries the tree with its .graft.yaml ({root}) for the graft there
// that migrates it.
func (r *Runner) testDBHere(t *config.Task) string {
	const why = "the task uses the test database"
	switch {
	case !t.TestDB:
		return ""
	case r.Config.TestDB != nil && r.Config.TestDB.Remote != nil && !*r.Config.TestDB.Remote:
		return why + ", and test_db has remote: false"
	case r.remoteHeavy == nil || len(r.remoteHeavy.TestDB) == 0:
		return why
	case !r.runNamesRoot():
		return why + ", and remote_heavy.run names no " + config.RootPlaceholder + " to carry its .graft.yaml to the host"
	}
	return ""
}

// TestDBPortEnv carries to the graft a test_db step on remote_heavy's host
// runs under the port of the server remote_heavy.test_db brought up there,
// at the host's 127.0.0.1, outside run's sandbox: that graft asks no docker,
// it migrates the server and gives the step its DSN.
const TestDBPortEnv = "GRAFT_TESTDB_PORT"

// hostDB is what remote_heavy.test_db answered: the port of the server, or
// why it did not bring one up.
type hostDB struct {
	asked bool
	port  int
	down  string
}

// hostTestDBDown brings the test database server of a test_db task up on
// remote_heavy's host, once per run, and returns why the task stays here
// when that failed, "" when it is up or the task has none. The command gets
// the server part of test_db as JSON on stdin, the password out of the
// process list, and prints the port; what it writes to stderr is shown.
func (r *Runner) hostTestDBDown(ctx context.Context, t *config.Task) string {
	if !t.TestDB || r.remoteHeavy == nil || len(r.remoteHeavy.TestDB) == 0 || r.Config.TestDB == nil {
		return ""
	}
	if !r.hostDB.asked {
		r.hostDB.asked = true
		r.hostDB.port, r.hostDB.down = r.bringHostTestDB(ctx)
	}
	if r.hostDB.down == "" {
		return ""
	}
	r.hostDB.asked = ctx.Err() == nil
	return r.remoteHeavy.Host + " did not bring the test database up (" + r.hostDB.down + ")"
}

// hostTestDBPull is what bringHostTestDB leaves the host, besides
// ready_timeout, to pull the image the first time: a postgres image is
// 120-180 MB compressed, three minutes at 1 MB/s, with room to unpack it and
// create the container.
var hostTestDBPull = 5 * time.Minute

// bringHostTestDB runs remote_heavy.test_db for at most ready_timeout, which
// a server here is expected to be ready in, and hostTestDBPull: a command
// that hangs, as an ssh whose host went away does, is stopped and the task
// stays here. What it started on the host may go on there. A child the
// command left with its output open does not hold the run either: the port
// printed before the command exited counts.
func (r *Runner) bringHostTestDB(ctx context.Context) (int, string) {
	command := r.remoteHeavy.TestDB
	limit := r.Config.TestDB.ReadyTimeout + hostTestDBPull
	limitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	spec, err := json.Marshal(testdb.ServerOf(r.Config.TestDB))
	if err != nil {
		return 0, err.Error()
	}
	cmd, err := execx.CommandContext(limitCtx, execx.ShortGrace, command[0], command[1:]...)
	if err != nil {
		return 0, fmt.Sprintf("%s: %v", strings.Join(command, " "), err)
	}
	cmd.Dir = r.Root
	cmd.WaitDelay = time.Second
	var out, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(spec), &out, io.MultiWriter(r.Stderr, &stderr)
	// ErrWaitDelay: the command exited 0 and only its output stayed open.
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		if limitCtx.Err() != nil && ctx.Err() == nil {
			return 0, fmt.Sprintf("%s did not finish in %s", strings.Join(command, " "), limit)
		}
		if line := lastLine(stderr.String()); line != "" {
			return 0, line
		}
		return 0, fmt.Sprintf("%s: %v", strings.Join(command, " "), err)
	}
	port, err := strconv.Atoi(lastLine(out.String()))
	if err != nil {
		return 0, fmt.Sprintf("%s printed no port: %v", strings.Join(command, " "), err)
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Sprintf("%s printed no port: %d", strings.Join(command, " "), port)
	}
	return port, ""
}

// hostTestDB says the running task's steps go to the host with test_db: a
// graft there migrates the server remote_heavy.test_db brought up and gives
// them its DSN.
func (r *Runner) hostTestDB(t *config.Task) bool {
	return t.TestDB && len(r.frames) > 0 && r.frames[len(r.frames)-1].remote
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
		if _, own := t.Env[key]; !own && key != VersionEnv && (key != config.TestReportEnv || !reportFile(t)) {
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
	return r.commandNamesRoot(r.remoteHeavy.Run)
}

func (r *Runner) commandNamesRoot(command []string) bool {
	return slices.ContainsFunc(command, func(w string) bool { return strings.Contains(w, config.RootPlaceholder) })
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
		if name = strings.TrimSpace(name); name != "" && name != loadgate.EnvQueueFirst && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// runOwnEnv are the names a value by name could not reach the step under:
// the host's own TMPDIR and HOME, GOFLAGS remoteCmd sends itself, and those
// graft or its host wrapper set in run's environment.
var runOwnEnv = []string{"TMPDIR", "HOME", goFlagsEnv, placementEnv, continuesEnv, costEnv, pcTreesEnv, "host_tmpdir", "GRAFT_HOST_TMPDIR"}

// envByFlag are the caller's variables of PassEnvEnv that run takes by the
// name in its {env} words: the caller chose them, and a value may be a
// secret no command line should show. hostEnv holds none; TMPDIR and HOME
// are the host's own, the wrapper there reads the caller's TMPDIR.
func envByFlag(command []string, vars map[string]string) []string {
	if !config.CommandNamesEnv(command) {
		return nil
	}
	var names []string
	for _, k := range passedEnv() {
		_, own := vars[k]
		_, set := os.LookupEnv(k)
		if set && !own && !slices.Contains(hostEnv, k) && !slices.Contains(runOwnEnv, k) {
			names = append(names, k)
		}
	}
	return names
}

// appendPassedEnv appends the caller's passedEnv the task's vars do not set,
// but GOFLAGS, which remoteCmd sends itself, and those run takes by name.
func appendPassedEnv(words []string, vars map[string]string, wrapped bool, host string, byFlag []string) []string {
	for _, k := range passedEnv() {
		v, set := os.LookupEnv(k)
		if !set || slices.Contains(byFlag, k) {
			continue
		}
		if _, own := vars[k]; !own && k != goFlagsEnv && k != placementEnv && k != continuesEnv && k != costEnv {
			words = append(words, k+"="+v)
			if k == "TMPDIR" && wrapped {
				words = append(words, "GRAFT_TMPDIR_PASSED=yes", "GRAFT_REMOTE_HOST="+host)
			}
		}
	}
	return words
}

// remoteCmd is cmd run on remote_heavy's host: its run with env and the
// command appended, from the work tree root, or from cmd's directory when
// run names {root}. The variables graft sets, and the caller's passedEnv,
// go as env K=V, since the host does not get this machine's environment
// (the task's own value wins), and GRAFT_HEAVY=local keeps a
// graft the step starts there from sending its heavy work on again. A
// cancelled step is asked to stop first: killed, run could not clear the
// host.
func (r *Runner) remoteCmd(ctx context.Context, cmd *exec.Cmd, t *config.Task, vars map[string]string, threads string) *exec.Cmd {
	command := r.remoteHeavy.Run
	gitMetadata := r.hostHasGit()
	var runGit bool
	if r.goChecks != nil {
		// Asked of each check: their directories may be named git.
		runGit = r.goChecks.git || r.retryingHostGit
	} else {
		runGit = r.shouldRunGit(cmd.Args, t)
	}
	if runGit {
		command = r.remoteHeavy.RunGit
		gitMetadata = true
	}
	key := r.workerKey()
	flagged := envByFlag(command, vars)
	words := make([]string, 0, len(command)+len(vars)+len(cmd.Args)+len(flagged)+5)
	statusPath, _, statusErr := newRemoteStatusPath(command)
	if statusErr != nil {
		remote := exec.CommandContext(ctx, "/graft-status-path-unavailable")
		remote.Err = statusErr
		remote.Dir, remote.Env = cmd.Dir, cmd.Env
		if r.remoteStatusPaths == nil {
			r.remoteStatusPaths = make(map[*exec.Cmd]string)
		}
		r.remoteStatusPaths[remote] = ""
		return remote
	}
	var first string
	if config.CommandNamesFirst(command) {
		first = loadgate.RushQueueFirst(r.project(), r.Stderr)
		if first == "" {
			// A deploy's step queues first on the host as it does here.
			first = os.Getenv(loadgate.EnvPriority)
		}
	}
	for _, w := range command {
		if strings.Contains(w, config.FirstPlaceholder) {
			if first == "" {
				continue
			}
			w = strings.ReplaceAll(w, config.FirstPlaceholder, first)
		}
		w = strings.ReplaceAll(w, config.ControlPlaceholder, "3")
		w = strings.ReplaceAll(w, config.RootPlaceholder, r.Root)
		if statusPath != "" {
			w = strings.ReplaceAll(w, config.StatusPlaceholder, statusPath)
		}
		if strings.Contains(w, config.EnvPlaceholder) {
			for _, name := range flagged {
				words = append(words, strings.ReplaceAll(w, config.EnvPlaceholder, name))
			}
			continue
		}
		words = append(words, w)
	}
	wrapWrites := r.wrapsHostWritesCommand(t, command)
	if wrapWrites || r.wrapsHostGit(t) {
		words = append(words, "sh", "-c", hostEnvScript, "graft-host-env")
	}
	// The PC admission reads the staged prefix before either env runs.
	// Remove the transport key before invoking any payload or wrapper.
	words = append(words, "env", key)
	if job := stats.WorkerJob(); job != "" {
		words = append(words, "env", stats.EnvWorkerJob+"="+job)
	}
	if continues := r.continuedStep(); continues != "" {
		words = append(words, "env", continuesEnv+"="+continues)
	}
	if n := len(r.frames); n > 0 {
		words = append(words, "env", costEnv+"="+stats.NewCostKey(r.profile(r.frames[n-1]), cmd.Args).String())
	}
	words = append(words, "env", "-u", placementEnv, "-u", continuesEnv, "-u", costEnv, HeavyEnv+"=local", HeavyByEnv+"="+os.Getenv(stats.EnvRun))
	// Send the same explicit GOFLAGS as a local step with threads.
	// Without host threads keep the task's value or the caller's environment.
	flags := vars[goFlagsEnv]
	if threads != "" {
		flags = lookupEnvValue(cmd.Env, goFlagsEnv)
	} else if strings.TrimSpace(flags) == "" {
		flags = os.Getenv(goFlagsEnv)
	}
	words = appendPassedEnv(words, vars, wrapWrites || r.wrapsHostGit(t), r.remoteHeavy.Host, flagged)
	// A local GOWORK=off or auto overrides GOENV. Preserve that choice on
	// the host, where the user's Go configuration may differ.
	if glintCheckNoOutput(cmd.Args, nil) {
		if _, set := vars["GOWORK"]; !set {
			if work := os.Getenv("GOWORK"); work == "off" || work == "auto" {
				words = append(words, "GOWORK="+work)
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		if k != goFlagsEnv && k != placementEnv && k != continuesEnv && k != costEnv {
			words = append(words, k+"="+vars[k])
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
	if t != nil && t.TestDB {
		words = append(words, TreeRootEnv+"="+r.Root)
		if r.hostDB.port != 0 {
			words = append(words, TestDBPortEnv+"="+strconv.Itoa(r.hostDB.port))
		}
	}
	controlled := config.CommandNamesControl(command)
	hostCtx := ctx
	var control *workerControl
	if controlled {
		// Let the coordinator send its reply before forwarding parent
		// cancellation to StopOnCancel, even when the reply is CANCEL.
		// The coordinator owns the cancel func through the control record.
		control = &workerControl{repeat: func() *exec.Cmd {
			next := r.remoteCmd(ctx, cmd, t, vars, threads)
			next.Stdin, next.Stdout, next.Stderr = r.Stdin, r.Stdout, r.Stderr
			return next
		}}
		hostCtx, control.stopWorker = context.WithCancel(context.WithoutCancel(ctx))
	}
	// glint reads its user configuration and the tickets_dir it names:
	// worker pc sends them as WORKER_PC_TREES entries, and the host wrapper
	// checks it got the same before glint starts.
	var glintArgs, glintTrees []string
	if glintCheckNoOutput(cmd.Args, nil) {
		in, why := r.glintUserInputs(t)
		glintArgs, glintTrees = in.hostArgs(why), in.trees()
		if why != "" {
			glintTrees = nil
		}
	}
	remote := r.hostCommand(hostCtx, words, cmd, t, gitMetadata, wrapWrites, glintArgs)
	if controlled {
		if r.remoteControls == nil {
			r.remoteControls = make(map[*exec.Cmd]*workerControl)
		}
		r.remoteControls[remote] = control
	}
	if statusPath != "" || controlled {
		if r.remoteStatusPaths == nil {
			r.remoteStatusPaths = make(map[*exec.Cmd]string)
		}
		r.remoteStatusPaths[remote] = statusPath
	}
	if n := len(r.frames); n > 0 {
		if r.remoteStepIDs == nil {
			r.remoteStepIDs = make(map[*exec.Cmd]string)
		}
		r.remoteStepIDs[remote] = r.frames[n-1].placement.last.StepID
	}
	remote.Dir, remote.Env = r.Root, append(cmd.Environ(), key)
	for _, name := range flagged {
		// The name as given: FOO and foo are two variables here.
		remote.Env = append(slices.DeleteFunc(remote.Env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") }), name+"="+os.Getenv(name))
	}
	if r.commandNamesRoot(command) {
		remote.Dir = cmd.Dir
	}
	if len(glintTrees) > 0 {
		env, err := addPCTrees(remote.Env, remote.Dir, glintTrees)
		if err != nil {
			// Without the entries the host lacks the configuration, and its
			// wrapper hands the step back.
			fmt.Fprintf(r.Stderr, "graft: glint user configuration not sent to %s: %v\n", r.remoteHeavy.Host, err)
		}
		remote.Env = env
	}
	if r.snapshot != nil {
		// The host reads the clone through the client (cloneOwnerFile).
		remote.ExtraFiles = append(remote.ExtraFiles, r.snapshot.owner)
	}
	proc.StopOnCancel(remote, proc.StopGrace, func(err error) {
		fmt.Fprintf(r.Stderr, "graft: stopping %s on %s: %v\n", strings.Join(cmd.Args, " "), r.remoteHeavy.Host, err)
	})
	return remote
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
