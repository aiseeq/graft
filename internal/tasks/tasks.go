// Package tasks runs the project's tasks and the commit gate: steps run as
// argv (or through sh when asked), with a controlled environment, named
// read/write locks, and each task at most once per invocation.
package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/atomicfile"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/deploy"
	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/dotenv"
	"github.com/aiseeq/graft/v2/internal/envname"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/golist"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/lintcache"
	"github.com/aiseeq/graft/v2/internal/loadavg"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testreport"
	"github.com/aiseeq/graft/v2/internal/tools"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"github.com/gofrs/flock"
	"golang.org/x/term"
)

// MarkerEnv is set for git commands graft itself runs, so the pre-commit hook
// lets them through. It is never passed on to steps: a test that runs git
// commit must not inherit the pass.
const MarkerEnv = "GRAFT_COMMIT"

// ExecHeavyEnv marks a graft started by graft exec --heavy to admit its own
// top-level task instead of holding an outer queue slot.
const ExecHeavyEnv = "GRAFT_EXEC_HEAVY"

// ExecMemoryMaxEnv passes graft exec --heavy --memory-max to the graft it
// starts, which admits the work itself: the larger of it and the inner
// task's own ceiling holds.
const ExecMemoryMaxEnv = "GRAFT_EXEC_MEMORY_MAX"
const ExecMemoryHighEnv = "GRAFT_EXEC_MEMORY_HIGH"

// GateBaseEnv passes the gate's change base to every gate task and
// dependency; a graft that sees it runs inside the gate.
const GateBaseEnv = "GRAFT_GATE_BASE"

// HeldScopeEnv names, to the steps of heavy work, the scope graft holds it
// in under a memory ceiling: a graft they start may raise that ceiling.
const HeldScopeEnv = "GRAFT_HEAVY_SCOPE"

// LightParentEnv names the light task that started a nested graft.
const LightParentEnv = "GRAFT_LIGHT_PARENT"

// ModulesHoldEnv keeps graft release and install from raising modules.
const ModulesHoldEnv = "GRAFT_MODULES_HOLD"

// RefusalMarkerEnv points to the calling step’s private refusal marker.
const RefusalMarkerEnv = "GRAFT_REFUSAL_MARKER"

// longStepPeriod is how often the outermost graft says its step has not
// finished.
var longStepPeriod = 30 * time.Minute

// ArgsPlaceholder in a step receives the arguments given after --.
const ArgsPlaceholder = config.ArgsPlaceholder

// gateHistory is shared by the light-gate checks in one gate preparation.
type gateHistory struct {
	records []stats.Record
	since   time.Time
	err     error
	loaded  bool
}

type waitObserverKey struct{}

// Runner runs tasks of one project.
// ExitHeavyRefusal is the status for work refused because its heavy use is
// not explicit.
const ExitHeavyRefusal = 75

// HeavyRefusalError marks a refusal that callers can distinguish from the
// command that was not started.
type HeavyRefusalError struct{ Err error }

func (e *HeavyRefusalError) Error() string { return e.Err.Error() }
func (e *HeavyRefusalError) Unwrap() error { return e.Err }
func (e *HeavyRefusalError) ExitCode() int { return ExitHeavyRefusal }

func heavyRefusal(format string, args ...any) error {
	return &HeavyRefusalError{Err: fmt.Errorf(format, args...)}
}

type Runner struct {
	// HeavyHistoryPath and HeavyHistoryKeyPrefix select this machine's
	// fourteen-day admission samples for the project.
	HeavyHistoryPath      string
	HeavyHistoryKeyPrefix string
	LightLimit            time.Duration
	ForceHeavyTask        string
	LightByHistory        map[string]bool
	HeavyRefusalAllowed   bool
	// Rush tracks work already admitted by this command.
	Rush        *loadgate.RushRun
	gateHistory *gateHistory
	gateKey     string
	// NewTree: Root is a work tree made for this run, so the journal has no
	// gate of it to judge a light gate by and is not read for one.
	NewTree bool
	// GateBase is the commit or tree changed-line checks use during a gate.
	GateBase string
	// GateCommitHead returns the HEAD to attribute a gate run to when its
	// checkout is suitable for recording a commit.
	GateCommitHead       func() (string, error)
	gateFindings         string
	goFixStep            bool // the running step is the gate's go fix -diff
	refusalMarkerWarning sync.Once
	execRefusalMarker    string
	// stepStarted is a test hook called after cmd.Start has returned.
	stepStarted func()
	// admitTask overrides heavy-task admission in tests.
	admitTask func(context.Context, string) (loadgate.Admission, func() error, error)
	Root      string
	// InstallGate runs the full gate of an install: of the main tree, or of
	// the clean clone Root and Repo point at. nil runs the plain gate.
	InstallGate func(context.Context) error
	// InstallPrepare may advance HEAD before an install takes its commit; it
	// returns the commit it advanced to, "" for none.
	InstallPrepare func(context.Context) (string, error)
	// NoteInstalls gets, on Close, what the install tasks of this runner put
	// in place; nil when nobody asks.
	NoteInstalls      func([]Installed)
	installed         []Installed
	installGateRunMu  chan struct{}
	installGateMu     sync.Mutex
	installGateResult map[string]error
	installGateHead   string
	installRun        *installRun // of the install task that runs, nil outside one
	installCacheMu    sync.Mutex
	installCacheNoted map[string]bool
	// inputRoot is where the declared inputs of a cache key are read, "" for
	// Root: in the main tree while an install in a clean clone looks for the
	// full runs made there (requireInstallVerify).
	inputRoot string
	// Repo is the repository at Root; nil opens it when a step needs it.
	Repo *gitx.Repo
	// repoName names the repository in the profiles of its runs, set once;
	// noRepoName: it cannot be, said once.
	repoName   string
	noRepoName bool
	Config     *config.Config
	Stdout     io.Writer
	Stderr     io.Writer
	// notices is the Stderr the runner was made with: a line about a step
	// that runs on goes there while Stderr is captured or probed.
	notices io.Writer
	// nested: another graft, here or on the machine this one's heavy work
	// came from, started this one and tells of its long steps.
	nested bool
	// Stdin is given to steps; nil closes it (the gate: nothing may wait for
	// input there).
	Stdin io.Reader
	// LockDir holds the named locks.
	LockDir string
	// TestDB returns the checked test database for test_db tasks.
	TestDB func(context.Context) (TestDB, error)
	// Service starts, stops or restarts a service (every service when name
	// is empty) for {service: ...} steps.
	Service func(ctx context.Context, action, name string) error
	// ServiceRunning reports whether start would leave a configured service
	// running without building it.
	ServiceRunning func(ctx context.Context, name string) (bool, error)
	// Version returns the project version (graft version --describe) and
	// whether there is one: a repository without commits has none.
	Version func() (string, bool, error)
	// Extra are variables every step gets, such as the message of the commit
	// the gate guards.
	Extra map[string]string
	// Stats receives the resource use of every process a step runs and of
	// every task; nil records nothing.
	Stats *stats.Recorder
	// Top names, in the stats, the command the tasks run under (commit,
	// gate, deploy); empty names the outermost task instead.
	Top string
	// GraftVersion is this graft's version, part of the key of a whole gate's
	// pass; a task's key has taskCacheFormat instead.
	GraftVersion string
	// NoCache bypasses hits. Real checks still record their results.
	NoCache bool
	// LocalOnly keeps heavy tasks on this machine, including their deps.
	LocalOnly bool
	// NoTree says Root is no git work tree, only the directory graft runs
	// in: its heavy work is never sent to the host.
	NoTree   bool
	PastLoad string
	// ExecMemoryMax is graft exec --memory-max, "" for the default ceiling.
	ExecMemoryMax  string
	ExecMemoryHigh string
	// ExecClass and ExecForm are the kinds of graft exec's command its history
	// goes by, "" for a command that has none.
	ExecClass, ExecForm string
	// ExecAgain is graft exec with the flags of this command but --local, for a
	// command line graft prints to run in its place; empty when one would stay
	// here whatever it runs.
	ExecAgain string
	// heavyPlace is where the heavy work of this process runs and under
	// what memory ceiling; placeNoted holds the placement lines printed, so
	// that each step of a split gate does not print them again.
	heavyPlace      iosched.Placement
	heavyScopeOwned bool
	halfProcs       int
	placeNoted      map[string]bool

	lookup *dotenv.Lookup
	base   []string
	// lintCache is the work tree's golangci-lint cache, once looked for;
	// lintCacheErr says why there is none.
	lintCache    string
	lintCacheErr error
	// goEnvFlags is GOFLAGS of the go env file, once read: goEnvRead.
	goEnvFlags string
	goEnvRead  bool
	version    *string
	testDB     *TestDB
	confirmed  bool
	// ConfirmTask is replaceable by tests; nil uses sudo.
	ConfirmTask func(context.Context, string, io.Writer) error
	// ConfirmDeploy and RefuseSudo allow the same checks to be tested without sudo.
	ConfirmDeploy func(context.Context, string, io.Writer) error
	RefuseSudo    func() error
	done          map[string]bool
	held          map[string]lock.Mode
	// Load reads this machine's load settings for heavy tasks.
	Load func() (userconfig.MachineLoad, error)
	// Limits are the user's limits, which the outermost task's run is
	// held to when it ends.
	Limits func() (userconfig.LimitSelection, error)
	// heavy counts the heavy tasks running, admitted by the outermost.
	heavy int
	// early is the heavy task that began before its admission, nil once the
	// admission is taken.
	early *earlyStart
	// pendingGatePlacement belongs to the first local step of a whole gate.
	pendingGatePlacement stats.Placement
	// gateSplit runs a busy user's gate one process step at a time.
	gateSplit      bool
	lightRemainder bool
	// splitLeave releases the admission the steps a split gate keeps here
	// share, nil until the first of them takes it.
	splitLeave             func() error
	splitFallbackAdmission bool
	gateReasonsPrinted     map[string]bool
	// execHeavyTask is the top-level task that graft exec --heavy of graft
	// asked to run as heavy (ExecHeavyEnv), "" without it.
	execHeavyTask string
	// remoteDown is why remote_heavy's host did not answer, once asked:
	// remoteAsked; "" when it did.
	remoteAsked                bool
	remoteDown                 string
	hostDB                     hostDB // the server remote_heavy.test_db brought up, once asked
	remoteHeavy                *config.RemoteHeavy
	remoteLoadWarned           bool
	goFlagsWarned              bool
	userRemote                 bool
	remoteBrokenReason         string
	remoteBusyReason           string
	remoteStatusBlocksFallback bool
	remoteStatusPaths          map[*exec.Cmd]string
	remoteRetryDelay           time.Duration // overrides the worker retry interval in tests
	remoteControls             map[*exec.Cmd]*workerControl
	remoteStatuses             map[*exec.Cmd]remoteWorkerStatusResult
	retryingHostGit            bool
	// hostLists are the steps wrapped on the host to list what they write,
	// hostWrote the last one that wrote files there, hostWroteMemory the
	// steps known to write them (wrapsHostWrites).
	hostLists       map[*exec.Cmd]*hostWrites
	hostWrote       hostWrote
	hostWroteMemory map[string]string
	// hostWroteNoted are the reasons of the writes this run saw on the host.
	hostWroteNoted map[string]bool
	hostGitMemory  map[string]string
	// hostGitGoTest: a go test under graft exec in this repository used Git on
	// the host, so the next one is sent with the metadata, whatever its flags
	// and packages (shouldRunGit).
	hostGitGoTest bool
	// hostGitMemoryUsed marks a remembered local fallback so this run does not
	// refresh its expiry in the stats.
	hostGitMemoryUsed map[string]bool
	gateCosts         *gateStepCosts
	hostCopyMu        sync.Mutex
	hostCopies        map[string]hostCopyCheck

	// heldRecords, when set, takes the step records recordStep gets instead
	// of the frames and the stats: those of the gate's trimmed go vet probe
	// and of its go checks sent to the host as one command.
	heldRecords *[]heldRecord
	// goChecks is the group of the gate's go checks placedStep runs now.
	goChecks *goCheckGroup

	// frames are the tasks running now, outermost first; every process a
	// step runs counts in all of them.
	frames []*frame
	// failureHistory is read once from the newest journal tail when a task
	// fails; nested failed frames share that snapshot.
	failureHistory       []stats.Record
	failureHistoryLoaded bool
	// snapshot is the clean clone Root is while a task with an install step
	// runs there (enterInstallSnapshot), nil otherwise.
	snapshot *installSnapshot
	// installSnapshots serializes creation, activation and removal of the one
	// clean install snapshot retained across tasks and Run calls.
	installSnapshots installSnapshots
}

type inGateContextKey struct{}

type gateStepCost struct {
	here float64
	ok   bool
}

type gateStepCosts struct {
	local  map[string]gateStepCost
	fee    float64
	hasFee bool
	host   string
	// remote is remote_heavy as the busy gate decided by: a gate that did
	// not split has none of its own, and its step lines ask with this one.
	remote      *config.RemoteHeavy
	path        string
	project     string
	now         time.Time
	deepened    bool
	deepMatches []stats.RecordMatch
	stderr      io.Writer
}

// frame is a running task as the stats see it.
type frame struct {
	// goSkips is available only to the immediately following inline task.
	// A nil map means there is no complete report for an inline task.
	goSkips            map[string][]string
	placement          stepPlacement
	firstLocal         stats.Placement
	stack              *stackHold
	releaseStack       func() error
	check              *checkRun
	cut                bool // a later install left steps out
	rerun              *rerunRequest
	rerunPriority      bool
	rerunUnknownReport bool
	rerunPlace         *loadgate.RerunPlace
	task               string
	gateKey            string
	commit             string
	// hostWroteKey is the unfilled source key for the running step.
	hostWroteKey string
	ctx          context.Context
	waitObserver func(stats.WaitSpan)
	// in is the task or unit it runs in; "" for the outermost.
	in      string
	start   time.Time
	steps   int
	pcSteps int
	// args tells whether the task was given arguments: stats.RunPlain or
	// stats.RunArgs.
	args string
	use  stats.Usage
	// exit is the first non-zero exit status of its processes.
	exit int
	// reason is the first non-empty reason from a failed process step.
	reason string
	// db follows the test database's container in a test_db task.
	db   *stats.CgroupWatch
	load *stats.LoadWatch
	// remote runs the steps of a heavy task on remote_heavy's host; here is
	// why one with a host runs on this machine.
	remote bool
	heavy  bool
	here   string
	// remoteStarted records whether any status-file step in this task frame
	// proves that its command started on the host.
	remoteStarted bool
	queued        *localQueue // local winner, consumed by enterHeavy
	// stepHere is why the running step of a busy gate stays here though it
	// could go to the host.
	stepHere   string
	mark       string
	localNeeds string
	// program is the program a graft exec runs, which tells its kind.
	program          string
	waitedBehind     string
	releaseAdmission func() error
	// worker carries the placement and cost key from a step another graft sent here.
	worker *workerStep
	// argv is the command of an exec or the arguments a task was given: with the
	// profile it names the cost.
	// forecast is what load.order: cost expected of the task, nil without it.
	// ownBefore and cpuBefore are what it took before its first admission, such
	// as the gate an install runs first.
	// admitted tells that it queued here and got its place, also after the
	// place is given up: a split gate gives it up before the task ends.
	argv             []string
	forecast         *stats.CostForecast
	admitted         bool
	ownBefore        time.Duration
	cpuBefore        time.Duration
	loadMachine      string
	loadMachineSet   bool
	mixedLoadMachine bool
	stepLoads        stats.Usage
	loadStepUnknown  bool
	cgroupPeakMB     *float64
	pidsPeak         *uint64
}

// TestDB is the test database of test_db tasks.
type TestDB struct {
	DSN string
	// Cgroup is the container's cgroup when graft runs the container and
	// can see it; CgroupErr tells why it could not be found, empty both
	// when there is nothing to follow (a DSN from the environment, docker
	// in a virtual machine).
	Cgroup    string
	CgroupErr error
}

// VersionEnv carries the project version into every step.
const VersionEnv = "GRAFT_VERSION"

// MessageFileEnv names, in the gate of graft commit and graft amend, a file
// holding the message of the commit being made: the final text, work item key
// included.
const MessageFileEnv = "GRAFT_COMMIT_MESSAGE_FILE"

// NewRunner prepares a runner.
func NewRunner(root string, cfg *config.Config, stdout, stderr io.Writer) *Runner {
	return &Runner{
		Root: root, Config: cfg, Stdout: stdout, Stderr: stderr, Rush: &loadgate.RushRun{},
		installGateRunMu: make(chan struct{}, 1),
		notices:          stderr,
		nested:           stats.Nested() || os.Getenv(HeavyOriginEnv) == "host",
		lookup:           dotenv.NewLookup(filepath.Join(root, cfg.DotEnv)),
		done:             map[string]bool{},
		held:             map[string]lock.Mode{},
		Load:             userconfig.LoadSettings,
		Limits:           func() (userconfig.LimitSelection, error) { return userconfig.LimitSettingsFor(cfg.Limits) },
	}
}

// Close removes the clean install snapshot, if this runner made one, and
// tells NoteInstalls what was installed.
func (r *Runner) Close() error {
	if len(r.installed) > 0 {
		installed := r.installed
		r.installed = nil
		defer r.NoteInstalls(installed)
	}
	r.installSnapshots.mu.Lock()
	defer r.installSnapshots.mu.Unlock()
	if r.installSnapshots.snapshot == nil {
		return nil
	}
	snapshot := r.installSnapshots.snapshot
	r.installSnapshots.snapshot = nil
	if err := snapshot.remove(); err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s not removed: %v\n", snapshot.path, err)
	}
	return nil
}

// GoVetSource is how the implicit go vet step of a Go project's gate reads in
// the output; a module below the root adds its directory in parentheses.
const GoVetSource = "go vet ./..."

// GoFixSource is how a go_fix step reads, as GoVetSource does.
const GoFixSource = "go fix -diff ./..."

// GoFmtSource is how the implicit gofmt step reads in the gate.
const GoFmtSource = "gofmt -l"

// LexOutputsSource is how the built-in lex output check reads in the gate.
const LexOutputsSource = "lex check --codex <path> --outputs-under <root>"

const lexOutputsHint = "run lex absorb for the named files, then commit the generated outputs"

// gateStep is a step of the gate with the task that sets its directory,
// and what to do when it fails.
type gateStep struct {
	step        config.Step
	task        *config.Task
	hint        string
	run         func(context.Context) error
	measured    bool
	builtinCost bool
	builtin     bool
	// plan is a staticcheck step prepared by a gate that sends its steps to
	// the host first: it goes there, or has nothing to check. Without one it
	// runs here, for here.
	plan *staticcheckPlan
	here string
	// light is why a split gate runs this built-in check here without
	// waiting for this machine, "" when what it reads is over the bound of
	// a light check; nil for a step that always waits.
	light func(context.Context) (string, error)
}

func isBuiltinGoVet(s config.Step) bool {
	return len(s.Argv) > 1 && s.Argv[1] == "vet" && goCheckNoOutput(s.Argv, nil)
}

func isBuiltinGoFixDiff(s config.Step) bool {
	return goFixDiffNoOutput(s.Argv)
}

func builtinGateGoCheck(s config.Step) bool {
	return isBuiltinGoVet(s) || isBuiltinGoFixDiff(s)
}

// gateSteps is the gate: go vet ./... in every Go module of the tree first,
// unless go_vet is turned off, then go fix -diff ./... in each with go_fix,
// then, when lex headers are present, lex checks generated Markdown outputs
// against the main checkout from git worktree list, then staticcheck and
// gofmt, then the steps of the config. The checks that run only on this
// machine stand in a row after those that may go to remote_heavy's host: a
// split gate admits a row of local steps once (planStaticchecks moves the
// staticchecks that go there too, and the lex and gofmt checks before them).
// A module is the
// root when it has go.mod, and every directory below it with a go.mod that
// git lists (tracked, or not ignored); testdata, vendor and node_modules are
// skipped, and so are the directories of go_vet.exclude. The steps take
// go_vet.env, the project's build flags: vet with other flags is another
// build, which the build cache does not share.
func (r *Runner) gateSteps(ctx context.Context) ([]gateStep, error) {
	var steps []gateStep
	markdown, goMods, err := r.gateFiles()
	if err != nil {
		return nil, err
	}
	lexCodices, err := r.lexOutputCodices(ctx, markdown)
	if err != nil {
		return nil, err
	}
	var lex []gateStep
	if len(lexCodices) > 0 {
		lex = append(lex, gateStep{
			step: config.Step{Source: LexOutputsSource}, task: &config.Task{},
			run: func(ctx context.Context) error { return r.checkLexOutputs(ctx, lexCodices) }, measured: true,
			light: func(context.Context) (string, error) { return lexLightReason(len(lexCodices)), nil },
		})
	}
	if !r.Config.GoVet.IsEnabled() && !r.Config.GoFix.Enabled && !r.Config.Staticcheck.Enabled && !r.Config.GoFmt.IsEnabled() {
		return r.configSteps(lex), nil
	}
	mods, err := r.goModules(goMods)
	if err != nil {
		return nil, err
	}
	inModule := func(src, dir string) string {
		if dir != "." {
			src += " (" + dir + ")"
		}
		return src
	}
	if r.Config.GoVet.IsEnabled() {
		for _, dir := range mods {
			steps = append(steps, gateStep{
				step: config.Step{Argv: []string{"go", "vet", "./..."}, Source: inModule(GoVetSource, dir)},
				task: &config.Task{Dir: dir, Env: r.Config.GoVet.Env}, builtin: true,
			})
		}
	}
	if r.Config.GoFix.Enabled {
		// The build flags of go_vet.env: go fix analyzes the same build.
		for _, dir := range mods {
			steps = append(steps, gateStep{
				step: config.Step{Argv: []string{"go", "fix", "-diff", "./..."}, Source: inModule(GoFixSource, dir)},
				task: &config.Task{Dir: dir, Env: r.Config.GoVet.Env}, builtin: true,
			})
		}
	}
	steps = append(steps, lex...)
	if r.Config.Staticcheck.Enabled {
		for _, dir := range mods {
			steps = append(steps, gateStep{
				step: config.Step{Source: inModule(StaticcheckSource, dir)}, task: &config.Task{Dir: dir, Env: r.Config.GoVet.Env},
				run: func(ctx context.Context) error { return r.checkStaticcheck(ctx, dir) }, hint: staticcheckHint, builtinCost: true,
			})
		}
	}
	if r.Config.GoFmt.IsEnabled() && len(mods) > 0 {
		steps = append(steps, gateStep{
			step: config.Step{Source: GoFmtSource}, task: &config.Task{},
			run: func(ctx context.Context) error { return r.checkGoFmt(ctx, mods) }, builtinCost: true,
			light: func(ctx context.Context) (string, error) { return r.goFmtLight(ctx, mods) },
		})
	}
	return r.configSteps(steps), nil
}

// lexCodexFromHeader returns the codex path in a lex header on the first body
// line. A leading YAML front matter block is skipped.
func lexCodexFromHeader(firstLine func() (string, error)) (string, bool, error) {
	line, err := firstLine()
	if err != nil {
		return "", false, err
	}
	line = strings.TrimSuffix(line, "\r")
	if line == "---" {
		for {
			line, err = firstLine()
			if err != nil {
				return "", false, err
			}
			line = strings.TrimSuffix(line, "\r")
			if line == "---" {
				break
			}
		}
		line, err = firstLine()
		if err != nil {
			return "", false, err
		}
		line = strings.TrimSuffix(line, "\r")
	}
	if !strings.HasPrefix(line, "<!-- lex:") {
		return "", false, nil
	}
	for token := range strings.FieldsSeq(line) {
		marker := strings.Index(token, "/manifest/")
		if marker <= 0 {
			continue
		}
		yaml := strings.Index(token[marker+len("/manifest/"):], ".yaml")
		if yaml < 0 {
			continue
		}
		// lex writes a codex under the home directory as ~/…, which keeps
		// home paths out of public repositories.
		codex, err := userconfig.ExpandHome(token[:marker])
		if err != nil {
			return "", true, fmt.Errorf("lex header: %w", err)
		}
		return codex, true, nil
	}
	return "", true, errors.New("lex header has no <codex>/manifest/<name>.yaml path")
}

// checkLexOutputs checks generated Markdown files in each codex named by a
// lex header. Files without headers require no external lex executable.
func (r *Runner) checkLexOutputs(ctx context.Context, codices map[string]bool) error {
	if len(codices) == 0 {
		return nil
	}
	repo, err := r.repo()
	if err != nil {
		return fmt.Errorf("finding the main checkout for lex: %w", err)
	}
	mainCheckout, err := lexMainCheckout(repo)
	if err != nil {
		return err
	}
	lex, err := exec.LookPath("lex")
	if err != nil {
		return fmt.Errorf("lex header found, but lex was not found in PATH: %w", err)
	}
	paths := slices.Sorted(maps.Keys(codices))
	var failures []error
	refused := false
	var parts []stats.Usage
	for _, codex := range paths {
		args, argsErr := lexCheckArgs(codex, mainCheckout, r.Root)
		if argsErr != nil {
			return argsErr
		}
		cmd := exec.CommandContext(ctx, lex, args...)
		cmd.Dir, cmd.Stdin = r.Root, strings.NewReader("")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		gitVars, envErr := gitx.LocalEnvVars()
		if envErr != nil {
			return fmt.Errorf("listing git environment variables: %w", envErr)
		}
		cmd.Env = gitx.Without(os.Environ(), gitVars)
		stepUse, runErr := r.measureUnrecorded(ctx, cmd, LexOutputsSource)
		if cmd.Process != nil {
			parts = append(parts, stepUse)
		}
		if runErr != nil {
			fmt.Fprint(r.Stdout, stdout.String(), stderr.String())
			failures = append(failures, fmt.Errorf("lex binary %s check for codex %s failed: %w", lex, codex, runErr))
			var exitErr *exec.ExitError
			refused = refused || errors.As(runErr, &exitErr) && exitErr.ExitCode() == 1
		}
	}
	joined := errors.Join(failures...)
	if len(parts) > 0 {
		reason := ""
		if joined != nil {
			reason = joined.Error()
		}
		r.recordStep(LexOutputsSource, stats.SequentialUsage(parts), stepExit(joined), reason)
	}
	if len(failures) == 0 {
		return nil
	}
	if refused {
		return fmt.Errorf("%w\n%s", joined, lexOutputsHint)
	}
	return joined
}

// CheckLexOutputsTree checks Markdown headers from an immutable git tree.
func (r *Runner) CheckLexOutputsTree(ctx context.Context, repo *gitx.Repo, tree string, markdown []string) (bool, error) {
	codices := map[string]bool{}
	specs := make([]string, len(markdown))
	for i, path := range markdown {
		specs[i] = tree + ":" + path
	}
	blobs, err := repo.ReadBlobs(specs, 16<<20)
	if err != nil {
		return false, fmt.Errorf("reading Markdown from checked tree: %w", err)
	}
	for i, blob := range blobs {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("checking lex outputs: %w", err)
		}
		codex, found, err := lexHeaderForFile(markdown[i], bytes.NewReader(blob.Content))
		if err != nil {
			return false, err
		}
		if found {
			codices[codex] = true
		}
	}
	if len(codices) == 0 {
		return false, nil
	}
	if err := r.checkLexOutputs(ctx, codices); err != nil {
		return true, err
	}
	return true, nil
}

func lexMainCheckout(repo *gitx.Repo) (string, error) {
	if repo == nil || repo.Root == "" || repo.GitDir == "" || repo.CommonDir == "" {
		return "", errors.New("cannot determine the main checkout from git worktree list")
	}
	if filepath.Clean(repo.Root) == filepath.Clean(repo.GitDir) {
		return "", errors.New("cannot determine the main checkout from a bare repository")
	}
	main, err := repo.MainWorktree()
	if err != nil {
		return "", fmt.Errorf("cannot determine the main checkout: %w", err)
	}
	return main, nil
}

func lexCheckArgs(codex, mainCheckout, tree string) ([]string, error) {
	mainAbs, err := filepath.Abs(mainCheckout)
	if err != nil {
		return nil, fmt.Errorf("resolving main checkout %s: %w", mainCheckout, err)
	}
	treeAbs, err := filepath.Abs(tree)
	if err != nil {
		return nil, fmt.Errorf("resolving current tree %s: %w", tree, err)
	}
	mainResolved, err := filepath.EvalSymlinks(mainAbs)
	if err != nil {
		return nil, fmt.Errorf("resolving main checkout symlinks %s: %w", mainCheckout, err)
	}
	treeResolved, err := filepath.EvalSymlinks(treeAbs)
	if err != nil {
		return nil, fmt.Errorf("resolving current tree symlinks %s: %w", tree, err)
	}
	args := []string{"check", "--codex", codex, "--outputs-under", filepath.Clean(mainAbs)}
	if filepath.Clean(mainResolved) != filepath.Clean(treeResolved) {
		args = append(args, "--tree", filepath.Clean(treeAbs))
	}
	return args, nil
}

const lexHeaderReadLimit = 8 << 10

func readLexHeader(reader io.Reader) (string, bool, error) {
	data, err := io.ReadAll(io.LimitReader(reader, lexHeaderReadLimit+1))
	if err != nil {
		return "", false, fmt.Errorf("reading lex header: %w", err)
	}
	truncated := len(data) > lexHeaderReadLimit
	if truncated {
		data = data[:lexHeaderReadLimit]
	}
	codex, found, err := lexCodexFromHeader(lexHeaderLineReader(data, truncated))
	if errors.Is(err, io.EOF) {
		return "", false, nil
	}
	return codex, found, err
}

func lexHeaderForFile(file string, reader io.Reader) (string, bool, error) {
	codex, found, err := readLexHeader(reader)
	if err != nil {
		return "", false, fmt.Errorf("Markdown file %s: %w", file, err)
	}
	return codex, found, nil
}

// gateFiles lists, in one git ls-files, the files the gate's own steps look
// at: the Markdown files (*.md, for the lex outputs) and the nested go.mod
// files (*/go.mod, for the Go modules), each as its pathspec alone lists
// them: a path */go.mod lists does not end in .md, in any case
// (GIT_ICASE_PATHSPECS), and one *.md lists does.
func (r *Runner) gateFiles() (markdown, goMods []string, err error) {
	repo, err := r.repo()
	if err != nil {
		return nil, nil, fmt.Errorf("listing Markdown files: %w", err)
	}
	out, err := repo.Git("ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.md", "*/go.mod")
	if err != nil {
		return nil, nil, fmt.Errorf("listing Markdown files: %w", err)
	}
	for file := range strings.SplitSeq(out, "\x00") {
		switch {
		case file == "":
		case strings.HasSuffix(strings.ToLower(file), ".md"):
			markdown = append(markdown, file)
		default:
			goMods = append(goMods, file)
		}
	}
	return markdown, goMods, nil
}

// lexOutputCodices are the codices named in the lex headers of the
// Markdown files gateFiles listed.
func (r *Runner) lexOutputCodices(ctx context.Context, markdown []string) (map[string]bool, error) {
	codices := map[string]bool{}
	for _, file := range markdown {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("checking lex outputs: %w", err)
		}
		filePath := filepath.Join(r.Root, filepath.FromSlash(file))
		info, err := os.Stat(filePath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("checking Markdown file %s: %w", file, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		f, err := os.Open(filePath)
		if err != nil {
			if info, statErr := os.Stat(filePath); statErr == nil && info.IsDir() {
				continue
			}
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("reading Markdown file %s: %w", file, err)
		}
		codex, found, readErr := lexHeaderForFile(file, f)
		closeErr := f.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, fmt.Errorf("closing Markdown file %s: %w", file, closeErr)
		}
		if !found {
			continue
		}
		codices[codex] = true
	}
	return codices, nil
}

func lexHeaderLineReader(data []byte, truncated bool) func() (string, error) {
	position := 0
	return func() (string, error) {
		if position >= len(data) {
			return "", io.EOF
		}
		if newline := bytes.IndexByte(data[position:], '\n'); newline >= 0 {
			line := string(data[position : position+newline])
			position += newline + 1
			return line, nil
		}
		if truncated {
			position = len(data)
			return "", io.EOF
		}
		line := string(data[position:])
		position = len(data)
		return line, nil
	}
}

// configSteps are steps with the gate steps of the config after them.
func (r *Runner) configSteps(steps []gateStep) []gateStep {
	for _, s := range r.Config.Gate {
		steps = append(steps, gateStep{step: s, task: &config.Task{}})
	}
	return steps
}

// splitBusyGate enables per-step placement for a gate that would wait on this
// machine and has at least one eligible process step, including nested tasks.
// A gate with the user's host that stays here whole gets why, for its task
// line.
func (r *Runner) splitBusyGate(ctx context.Context, gate []gateStep) (bool, string, error) {
	if r.Config.RemoteHeavy != nil {
		return false, WhyGateProjectHost, nil
	}
	rh, err := userconfig.RemoteHeavySettings()
	if err != nil {
		return false, "", fmt.Errorf("reading user remote_heavy: %w", err)
	}
	switch {
	case rh == nil:
		return false, "", nil
	case os.Getenv(HeavyEnv) == "local":
		return false, heavyLocalReason(), nil
	}
	nestedAdmitted := r.heavy > 0 || os.Getenv(AdmittedEnv) != ""
	// when: always sends the gate's steps that may go first, busy or not, and
	// asks no price: the price here leaves out the wait for this machine.
	always := rh.When != "busy"
	if !always {
		busy, err := r.gateBusyNow(ctx, stats.GateTask, nestedAdmitted)
		if err != nil {
			return false, "", err
		}
		if !busy {
			if nestedAdmitted {
				return false, WhyInsideHeavy, nil
			}
			return false, WhyNotBusy, nil
		}
	}
	rhCopy := *rh
	previousRemoteHeavy := r.remoteHeavy
	r.remoteHeavy = &rhCopy
	candidate, err := r.gateHasEligible(gate)
	if err != nil {
		r.remoteHeavy = previousRemoteHeavy
		return false, "", err
	}
	if !candidate {
		r.remoteHeavy = previousRemoteHeavy
		return false, WhyGateNoStepForHost, nil
	}
	if always {
		return r.splitGateIfUp(ctx, rh, previousRemoteHeavy, nestedAdmitted)
	}
	costs, err := r.loadGateStepCosts(gate)
	if err != nil {
		r.remoteHeavy = previousRemoteHeavy
		return false, "", fmt.Errorf("reading stats for busy gate placement: %w", err)
	}
	r.gateCosts = costs
	eligible, err := r.gateHasEligible(gate)
	if err != nil {
		r.remoteHeavy = previousRemoteHeavy
		return false, "", err
	}
	if !eligible {
		r.remoteHeavy = previousRemoteHeavy
		return false, WhyGateCheaperHere, nil
	}
	return r.splitGateIfUp(ctx, rh, previousRemoteHeavy, nestedAdmitted)
}

// splitGateIfUp splits the gate when the host answers; one that does not
// keeps the gate here whole, its settings back to previous.
func (r *Runner) splitGateIfUp(ctx context.Context, rh, previousRemoteHeavy *config.RemoteHeavy, nestedAdmitted bool) (bool, string, error) {
	if down := r.remoteUp(ctx); down != "" {
		r.remoteHeavy = previousRemoteHeavy
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		// A gate that waits whole for a host that did not answer keeps no
		// step here for cost.
		r.gateCosts = nil
		r.remoteAsked, r.remoteDown = true, down
		why := fmt.Sprintf("%s did not answer (%s)", rh.Host, down)
		busy := ""
		if rh.When == "busy" {
			busy = "busy here, "
		}
		if nestedAdmitted {
			// The parent holds the admission: nothing is waited for again.
			fmt.Fprintf(r.Stderr, "graft: gate: %sruns here whole under the admitted task: %s\n", busy, why)
		} else {
			fmt.Fprintf(r.Stderr, "graft: gate: %swaits for this machine whole: %s\n", busy, why)
		}
		return false, why, nil
	}
	r.userRemote, r.remoteAsked = true, true
	return true, WhyGateSplit, nil
}

// gateBusyNow checks only machine load for a gate inside an admitted task;
// the parent already owns the queue admission.
func (r *Runner) gateBusyNow(ctx context.Context, name string, nestedAdmitted bool) (bool, error) {
	if !nestedAdmitted {
		return r.wouldWait(ctx, name)
	}
	l, err := r.Load()
	if err != nil {
		return false, err
	}
	started := time.Now()
	defer r.recordCheckWait("load-check", started)
	return checkMachineBusy(ctx, name, r.kind(name), l, "", r.Stderr)
}

const gateStatsTailBytes = 8 << 20
const gateStatsDeepBytes = 256 << 20
const gatePriceLifetime = 7 * 24 * time.Hour

func gateCostKey(profile, step string) string { return profile + "\x00" + step }

func freshGateCostRecord(rec *stats.Record, now time.Time) bool {
	return !rec.Time.Before(now.Add(-gatePriceLifetime))
}

func gateLocalPrice(values []float64) gateStepCost {
	values = lastFloats(values, 5)
	if len(values) == 0 {
		return gateStepCost{}
	}
	return gateStepCost{here: stats.Median(values), ok: true}
}

func gateCostPlacement(local gateStepCost, fee float64, host string) (bool, string) {
	if !local.ok {
		return false, fmt.Sprintf("price probe here: no fresh local price, %.1fs on %s", fee, host)
	}
	if local.here >= fee {
		return true, ""
	}
	return false, fmt.Sprintf("cheaper here: %.1fs here, %.1fs on %s", local.here, fee, host)
}

func (r *Runner) loadGateStepCosts(gate []gateStep) (*gateStepCosts, error) {
	path, err := stats.Path()
	if err != nil {
		return nil, err
	}
	root := filepath.Clean(r.Root)
	now := time.Now()
	needle := strings.SplitN(r.profile(&frame{task: stats.GateTask}), ":", 2)[0] + ":"
	records, malformed, err := stats.LoadTailMatching(path, gateStatsTailBytes, needle)
	if err != nil {
		return nil, err
	}
	costs := &gateStepCosts{local: map[string]gateStepCost{}, host: r.remoteHeavy.Host, remote: r.remoteHeavy, path: path, project: root, now: now, stderr: r.Stderr}
	if malformed > 0 {
		fmt.Fprintf(r.Stderr, "graft: %s: %d malformed line(s) left out\n", path, malformed)
	}
	accumulateGateCosts(records, costs)
	profileFor := func(name string) string { return r.profile(&frame{task: name}) }
	add := func(name string, step config.Step, task *config.Task) {
		costs.deepMatches = append(costs.deepMatches, stats.RecordMatch{Profile: profileFor(name), Step: r.gateCostStepText(step, task)})
	}
	for i := range gate {
		gs := &gate[i]
		if gs.builtin && builtinGateGoCheck(gs.step) {
			add(stats.GateTask, gs.step, gs.task)
		}
	}
	seen := map[string]bool{}
	var visit func(string)
	visit = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		task := r.Config.Tasks[name]
		if task == nil {
			return
		}
		for _, nested := range nestedTaskNames(task) {
			visit(nested)
		}
		if !r.gateTaskMayGo(task) {
			return
		}
		for _, s := range task.Run {
			eligible, _ := r.remoteGateVouchedStep(s, task)
			if eligible {
				add(name, s, task)
			}
		}
	}
	for i := range gate {
		gs := &gate[i]
		if gs.step.Task != "" {
			visit(gs.step.Task)
		}
	}
	return costs, nil
}

func (c *gateStepCosts) deepen() error {
	if c.deepened {
		return nil
	}
	c.deepened = true
	queries := make([]stats.RecordMatch, 0, len(c.deepMatches)+1)
	for _, query := range c.deepMatches {
		key := gateCostKey(query.Profile, query.Step)
		if !c.local[key].ok {
			queries = append(queries, query)
		}
	}
	if !c.hasFee {
		queries = append(queries, stats.RecordMatch{Project: c.project, Host: c.host})
	}
	rows, malformed, err := stats.LoadWindowMatching(c.path, c.now.Add(-gatePriceLifetime), queries, gateStatsDeepBytes)
	if err != nil {
		return err
	}
	if malformed > 0 {
		fmt.Fprintf(c.stderr, "graft: %s: %d malformed line(s) left out\n", c.path, malformed)
	}
	extra := &gateStepCosts{local: map[string]gateStepCost{}, host: c.host, project: c.project, now: c.now}
	accumulateGateCosts(rows, extra)
	mergeMissingGatePrices(c.local, extra.local)
	if !c.hasFee && extra.hasFee {
		c.fee, c.hasFee = extra.fee, true
	}
	return nil
}

func mergeMissingGatePrices(current, deeper map[string]gateStepCost) {
	for key, value := range deeper {
		if !current[key].ok {
			current[key] = value
		}
	}
}

func accumulateGateCosts(records []stats.Record, costs *gateStepCosts) {
	local := map[string][]float64{}
	var remote []float64
	for i := range records {
		rec := &records[i]
		if !freshGateCostRecord(rec, costs.now) || rec.Kind != stats.KindStep || rec.Exit != 0 || rec.WallS <= 0 {
			continue
		}
		if rec.Host == costs.host {
			if rec.Project == costs.project {
				remote = append(remote, rec.WallS)
			}
			continue
		}
		if rec.Host == "" && rec.Profile != "" && rec.Step != "" {
			key := gateCostKey(rec.Profile, rec.Step)
			local[key] = append(local[key], rec.WallS)
		}
	}
	for key, values := range local {
		costs.local[key] = gateLocalPrice(values)
	}
	remote = lastFloats(remote, 5)
	if len(remote) > 0 {
		costs.fee = slices.Min(remote)
		costs.hasFee = true
	}
}

func lastFloats(values []float64, n int) []float64 {
	if len(values) > n {
		values = values[len(values)-n:]
	}
	return values
}

func (r *Runner) gateStepPlacement(s config.Step, t *config.Task, taskName string, builtin bool) (bool, string, error) {
	if r.Config.StackTask(taskName) || r.Config.StackBuild(taskName) {
		return false, stackHere, nil
	}
	if builtin {
		why, err := r.stayHere(t, r.taskDir(t), true)
		if err != nil || why != "" {
			return false, why, err
		}
		if why := r.hostWroteBefore(s, t); why != "" {
			return false, why, nil
		}
		if !builtinGateGoCheck(s) && !(r.pcFirst() && isBuiltinStaticcheck(s)) {
			return false, "gofmt is a local gate check", nil
		}
	} else {
		why, err := r.stayHere(t, r.taskDir(t), true)
		if err != nil || why != "" {
			return false, why, err
		}
		if s.Install != nil {
			return false, "install steps run on this machine", nil
		}
		if s.ServiceAction != "" {
			return false, "service steps run on this machine", nil
		}
		if why := r.gateTaskStepHere(s, t, taskName); why != "" {
			return false, why, nil
		}
	}
	if r.gateCosts == nil {
		return true, "", nil
	}
	if !r.gateCosts.hasFee {
		if err := r.gateCosts.deepen(); err != nil {
			return false, "", fmt.Errorf("deepening gate step prices: %w", err)
		}
	}
	if !r.gateCosts.hasFee {
		return true, "", nil
	}
	profile := r.profile(&frame{task: taskName})
	key := gateCostKey(profile, r.gateCostStepText(s, t))
	local := r.gateCosts.local[key]
	if !local.ok {
		if err := r.gateCosts.deepen(); err != nil {
			return false, "", fmt.Errorf("deepening gate step prices: %w", err)
		}
		local = r.gateCosts.local[key]
	}
	if !r.gateCosts.hasFee {
		return true, "", nil
	}
	remote, reason := gateCostPlacement(local, r.gateCosts.fee, r.gateCosts.host)
	return remote, reason, nil
}

// gateTaskStepHere is why a split gate keeps step s of the gate's config
// (taskName gate) or of task t here, "" when it may go.
func (r *Runner) gateTaskStepHere(s config.Step, t *config.Task, taskName string) string {
	switch {
	case taskName == stats.GateTask && !remoteVouched(t):
		// The gate's own steps check the local tree under when: always too.
		return "only built-in go vet and go fix -diff steps can use user remote_heavy"
	case !r.gateTaskMayGo(t):
		return "the gate only sends steps of remote: true tasks to user remote_heavy"
	}
	if why := r.userRemoteRunHere(&config.Task{Remote: t.Remote, Run: []config.Step{s}}, nil); why != "" {
		return why
	}
	_, reason := r.remoteGateVouchedStep(s, t)
	return reason
}

func (r *Runner) remoteGateVouchedStep(s config.Step, t *config.Task) (bool, string) {
	goCheck := goCheckNoOutput(s.Argv, nil)
	glintCheck := !goCheck && glintCheckNoOutput(s.Argv, nil)
	if !remoteVouched(t) {
		if why := r.hostWroteBefore(s, t); why != "" {
			return false, why
		}
	}
	if goCheck {
		return true, ""
	}
	if glintCheck {
		if r.glintEligible(s.Argv, nil) {
			return true, ""
		}
		return false, r.copyStayReason(s.Argv[0])
	}
	if !remoteVouched(t) {
		// Unvouched, the step itself must need nothing of this machine,
		// and must not have written files on the host before.
		if why := r.hostStepHere(s, r.taskDir(t), nil, t); why != "" {
			return false, why
		}
	}
	if r.gateTaskMayGo(t) && len(t.Deps) == 0 && remoteSingleStep(t, s) {
		return true, ""
	}
	if !remoteVouched(t) {
		return false, "a split gate sends a shell or process step only when it is its task's only step"
	}
	return false, "a split gate sends a step of a remote: true task only when it is the whole task"
}

// gateTaskMayGo reports whether a split gate may send steps of t to the
// user's host: under when: busy only a task with remote: true; under when:
// always any but one with remote: false, a step that needs nothing of this
// machine.
func (r *Runner) gateTaskMayGo(t *config.Task) bool {
	return remoteVouched(t) || t.Remote == nil && r.pcFirst()
}

// pcFirst reports whether the user's host takes the work first (when:
// always), not only when this machine is busy.
func (r *Runner) pcFirst() bool {
	return r.remoteHeavy != nil && r.remoteHeavy.When != "busy"
}

func remoteSingleStep(t *config.Task, s config.Step) bool {
	return len(t.Run) == 1 &&
		t.Run[0].Task == "" && t.Run[0].Install == nil && t.Run[0].ServiceAction == "" &&
		(s.Shell != "" || len(s.Argv) > 0)
}

func (r *Runner) reportGateReason(task, line string) {
	if r.gateReasonsPrinted != nil && r.gateReasonsPrinted[task] {
		return
	}
	r.markGateReason(task)
	fmt.Fprintln(r.Stderr, line)
}

func (r *Runner) markGateReason(task string) {
	if r.gateReasonsPrinted == nil {
		r.gateReasonsPrinted = make(map[string]bool)
	}
	if r.gateReasonsPrinted[task] {
		return
	}
	r.gateReasonsPrinted[task] = true
}

// gateHasEligible finds a built-in Go check or any remotely placeable step
// of a task with remote: true in the gate's tasks or their deps.
func (r *Runner) gateHasEligible(gate []gateStep) (bool, error) {
	for i := range gate {
		gs := &gate[i]
		if gs.builtin || isBuiltinStaticcheck(gs.step) {
			remote, _, err := r.gateStepPlacement(gs.step, gs.task, stats.GateTask, true)
			if err != nil {
				return false, err
			}
			if remote {
				return true, nil
			}
		}
	}
	goSteps, glintSteps, singleSteps, err := r.remoteGateTaskKinds(gate)
	return goSteps || glintSteps || singleSteps, err
}

// remoteGateTaskKinds reports the remote-eligible step kinds in gate tasks
// and their deps.
func (r *Runner) remoteGateTaskKinds(gate []gateStep) (goSteps, glintSteps, singleSteps bool, err error) {
	var kinds remoteStepKinds
	seen := map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if seen[name] {
			return nil
		}
		seen[name] = true
		t := r.Config.Tasks[name]
		if t == nil {
			return nil
		}
		for _, nested := range nestedTaskNames(t) {
			if err := visit(nested); err != nil {
				return err
			}
		}
		return r.addRemoteStepKinds(&kinds, name, t)
	}
	for i := range gate {
		if name := gate[i].step.Task; name != "" {
			if err := visit(name); err != nil {
				return false, false, false, err
			}
		}
	}
	return kinds.goSteps, kinds.glintSteps, kinds.singleSteps, nil
}

type remoteStepKinds struct{ goSteps, glintSteps, singleSteps bool }

// nestedTaskNames lists a task's deps, then the tasks its steps call.
func nestedTaskNames(t *config.Task) []string {
	names := append([]string(nil), t.Deps...)
	for _, s := range t.Run {
		if s.Task != "" {
			names = append(names, s.Task)
		}
	}
	return names
}

// addRemoteStepKinds adds the kinds of a task's steps that a split gate
// sends to the host: a task with remote: false sends none.
func (r *Runner) addRemoteStepKinds(kinds *remoteStepKinds, name string, t *config.Task) error {
	if !r.gateTaskMayGo(t) {
		return nil
	}
	for _, s := range t.Run {
		goCheck := goCheckNoOutput(s.Argv, nil)
		glintCheck := !goCheck && glintCheckNoOutput(s.Argv, nil)
		remote, _, err := r.gateStepPlacement(s, t, name, false)
		if err != nil {
			return err
		}
		kinds.goSteps = kinds.goSteps || goCheck && remote
		kinds.glintSteps = kinds.glintSteps || glintCheck && remote
		kinds.singleSteps = kinds.singleSteps || !goCheck && !glintCheck && remote
	}
	return nil
}

// remoteVouched reports whether the project set remote: true in the task:
// a split gate may send eligible steps to the host.
func remoteVouched(t *config.Task) bool {
	return t.Remote != nil && *t.Remote
}

type hostCopyCheck struct {
	local, installed string
	ok               bool
}

func (r *Runner) glintEligible(argv, args []string) bool {
	if !glintCheckNoOutput(argv, args) || r.remoteHeavy == nil {
		return false
	}
	return r.hostCopy(argv[0]).ok
}

// hostCopy compares the program a step names (argv0, found as the step would
// find it: a path as it is, a bare name by PATH) with the copy install
// recorded on the host, once per process for each host and path.
func (r *Runner) hostCopy(argv0 string) hostCopyCheck {
	name, err := exec.LookPath(argv0)
	if err != nil && !errors.Is(err, exec.ErrNotFound) {
		fmt.Fprintf(r.Stderr, "graft: looking up %s: %v\n", argv0, err)
	}
	if err == nil {
		abs, absErr := filepath.Abs(name)
		if absErr != nil {
			fmt.Fprintf(r.Stderr, "graft: resolving the path %s: %v\n", name, absErr)
		} else {
			name = abs
		}
	}
	key := r.remoteHeavy.Host + "\x00" + name
	r.hostCopyMu.Lock()
	defer r.hostCopyMu.Unlock()
	if r.hostCopies == nil {
		r.hostCopies = map[string]hostCopyCheck{}
	}
	check, cached := r.hostCopies[key]
	if !cached {
		check.local = "none"
		if err == nil {
			data, readErr := os.ReadFile(name)
			if readErr != nil {
				fmt.Fprintf(r.Stderr, "graft: reading %s: %v\n", name, readErr)
			} else {
				sum := sha256.Sum256(data)
				check.local = fmt.Sprintf("%x", sum)
			}
		}
		var readErr error
		check.installed, readErr = installedSHA(r.remoteHeavy.Host, name)
		if readErr != nil {
			fmt.Fprintf(r.Stderr, "graft: reading the record of installed copies: %v\n", readErr)
			check.installed = ""
		}
		check.ok = check.local != "none" && check.local == check.installed
		r.hostCopies[key] = check
	}
	return check
}

func (r *Runner) copyStayReason(argv0 string) string {
	if r.remoteHeavy == nil {
		return "remote_heavy is off"
	}
	check := r.hostCopy(argv0)
	return filepath.Base(argv0) + " here (" + shortSHA(check.local) + ") is not the one install copied to " + r.remoteHeavy.Host + " (" + shortSHA(check.installed) + ")"
}

func shortSHA(sum string) string {
	if sum == "" {
		return "none"
	}
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

func hostCopiesPath() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the user cache: %w", err)
	}
	return filepath.Join(cache, "graft", "hosts.json"), nil
}

func installedSHA(host, path string) (string, error) {
	file, err := hostCopiesPath()
	if err != nil {
		return "", fmt.Errorf("locating cache: %w", err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("reading %s: %w", file, err)
	}
	var copies map[string]map[string]string
	if err := json.Unmarshal(data, &copies); err != nil {
		return "", fmt.Errorf("decoding %s: %w", file, err)
	}
	return copies[host][path], nil
}

func recordHostCopy(host, path, sum string) error {
	file, err := hostCopiesPath()
	if err != nil {
		return fmt.Errorf("locating host copy registry: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fmt.Errorf("creating host copy registry: %w", err)
	}
	fl := flock.New(file + ".lock")
	if err := fl.Lock(); err != nil {
		return fmt.Errorf("locking host copy registry: %w", err)
	}
	defer fl.Unlock()
	copies := map[string]map[string]string{}
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading host copy registry: %w", err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &copies); err != nil {
			return fmt.Errorf("decoding host copy registry: %w", err)
		}
	}
	if copies == nil {
		copies = map[string]map[string]string{}
	}
	if copies[host] == nil {
		copies[host] = map[string]string{}
	}
	copies[host][path] = sum
	data, err = json.MarshalIndent(copies, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding host copy registry: %w", err)
	}
	if err := atomicfile.Write(file, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("writing host copy registry: %w", err)
	}
	return nil
}

// goModules lists the directories to vet, relative to the root, "." first,
// from the nested go.mod files gateFiles listed.
func (r *Runner) goModules(goMods []string) ([]string, error) {
	var dirs []string
	// Any other error than a missing file leaves vet in: it fails visibly.
	if _, err := os.Stat(filepath.Join(r.Root, "go.mod")); !errors.Is(err, os.ErrNotExist) && !vetSkipped(".", r.Config.GoVet.Exclude) {
		dirs = append(dirs, ".")
	}
	for _, f := range goMods {
		dir, ok := strings.CutSuffix(strings.TrimSpace(f), "/go.mod")
		if !ok || vetSkipped(dir, r.Config.GoVet.Exclude) {
			continue
		}
		_, err := os.Stat(filepath.Join(r.Root, filepath.FromSlash(dir), "go.mod"))
		if errors.Is(err, os.ErrNotExist) {
			continue // tracked, but deleted in the work tree
		}
		if err != nil {
			return nil, fmt.Errorf("module %s: %w", dir, err)
		}
		dirs = append(dirs, dir)
	}
	slices.Sort(dirs[min(len(dirs), 1):])
	return r.inWorkspace(dirs)
}

// checkGoFmt is the gofmt -l step: it prints the Go files of modules that
// git lists and go/format would change, and fails on the ones it cannot
// parse. A file belongs to its nearest module, so a module left out of
// modules (go.work, go_vet.exclude) is not checked through the root.
func (r *Runner) checkGoFmt(ctx context.Context, modules []string) error {
	unformatted, broken, err := r.goFmtFiles(ctx, modules)
	if err != nil {
		return err
	}
	if len(unformatted) > 0 {
		found := goFmtFound + "\n" + strings.Join(unformatted, "\n") + "\n" + goFmtHint + "\n"
		r.addGateFinding(found)
		fmt.Fprint(r.Stdout, found)
	}
	if len(broken) > 0 {
		return fmt.Errorf("gofmt cannot parse %s", strings.Join(broken, "; "))
	}
	return nil
}

// goFmtSources are the Go files of the modules gofmt checks, in git's
// order, a file in a merge conflict once per stage.
func (r *Runner) goFmtSources(ctx context.Context, modules []string) ([]string, error) {
	repo, err := r.repo()
	if err != nil {
		return nil, fmt.Errorf("listing Go files: %w", err)
	}
	out, err := repo.Git("ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go", "go.mod", "*/go.mod")
	if err != nil {
		return nil, fmt.Errorf("listing Go files and modules: %w", err)
	}
	selected := make(map[string]bool, len(modules))
	for _, mod := range modules {
		selected[mod] = true
	}
	moduleDirs, err := goFmtModuleDirs(r.Root, out, modules)
	if err != nil {
		return nil, err
	}
	var files []string
	for file := range strings.SplitSeq(out, "\x00") {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("checking Go formatting: %w", err)
		}
		if !strings.HasSuffix(file, ".go") {
			continue
		}
		dir := path.Dir(file)
		if vetSkipped(dir, r.Config.GoVet.Exclude) {
			continue
		}
		if !goFmtInModule(file, moduleDirs, selected) {
			continue
		}
		files = append(files, file)
	}
	return files, nil
}

// goFmtFiles are the files of the modules gofmt would change, sorted, and
// apart from them the ones it cannot parse, each with its error.
func (r *Runner) goFmtFiles(ctx context.Context, modules []string) (unformatted, broken []string, err error) {
	files, err := r.goFmtSources(ctx, modules)
	if err != nil {
		return nil, nil, err
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("checking Go formatting: %w", err)
		}
		data, err := os.ReadFile(filepath.Join(r.Root, filepath.FromSlash(file)))
		if errors.Is(err, os.ErrNotExist) {
			continue // in the index, deleted in the work tree
		}
		if err != nil {
			return nil, nil, fmt.Errorf("reading Go file %s: %w", file, err)
		}
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		// format.Source takes a file without a package clause for a
		// fragment, which gofmt rejects.
		if _, err := parser.ParseFile(token.NewFileSet(), "", data, parser.PackageClauseOnly); err != nil {
			broken = append(broken, file+": "+err.Error())
			continue
		}
		formatted, err := format.Source(data)
		if err != nil {
			broken = append(broken, file+": "+err.Error())
		} else if !bytes.Equal(data, formatted) {
			unformatted = append(unformatted, file)
		}
	}
	slices.Sort(unformatted)
	slices.Sort(broken)
	// A file in a merge conflict is listed once per stage.
	return slices.Compact(unformatted), slices.Compact(broken), nil
}

// goFmtModuleDirs are the module directories of the git listing whose
// go.mod is in the work tree, and the selected ones.
func goFmtModuleDirs(root, listing string, selected []string) (map[string]bool, error) {
	dirs := make(map[string]bool, len(selected))
	for _, dir := range selected {
		dirs[dir] = true
	}
	for item := range strings.SplitSeq(listing, "\x00") {
		if dir, ok := strings.CutSuffix(item, "/go.mod"); ok {
			dirs[dir] = true
		} else if item == "go.mod" {
			dirs["."] = true
		}
	}
	for dir := range dirs {
		_, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir), "go.mod"))
		if errors.Is(err, os.ErrNotExist) {
			delete(dirs, dir)
		} else if err != nil {
			return nil, fmt.Errorf("checking module %s: %w", dir, err)
		}
	}
	return dirs, nil
}

// goFmtInModule reports whether the nearest module of file is selected.
func goFmtInModule(file string, dirs, selected map[string]bool) bool {
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if dirs[dir] {
			return selected[dir]
		}
		if dir == "." {
			return false
		}
	}
}

// measureFunc runs a gate step done in graft's process and records it as
// measure records a command's step, its error the reason of a failure.
func (r *Runner) measureFunc(source string, run func() error, builtin bool) error {
	start := time.Now()
	isBuiltin := builtin
	var cpuUserStart, cpuSysStart float64
	var cpuKnown bool
	var watch *stats.Watch
	if isBuiltin {
		var cpuErr error
		cpuUserStart, cpuSysStart, cpuErr = stats.ProcessCPU()
		cpuKnown = cpuErr == nil
		watch = stats.WatchProcess(os.Getpid())
	}
	err := run()
	reason := ""
	if err != nil {
		reason = err.Error()
	}
	use := stats.Usage{Wall: time.Since(start)}
	if isBuiltin {
		if watch != nil {
			if werr := use.Watched(watch.Stop()); werr != nil && r.Stats != nil {
				r.Stats.Warn(werr)
			}
		}
		if cpuUserEnd, cpuSysEnd, cpuErr := stats.ProcessCPU(); cpuKnown && cpuErr == nil && cpuUserEnd >= cpuUserStart && cpuSysEnd >= cpuSysStart {
			use.User = time.Duration((cpuUserEnd - cpuUserStart) * float64(time.Second))
			use.Sys = time.Duration((cpuSysEnd - cpuSysStart) * float64(time.Second))
		} else {
			cpuKnown = false
		}
	}
	r.recordStep(source, use, stepExit(err), reason, isBuiltin, cpuKnown)
	return err
}

// stepExit is the exit code a step done in graft records: 1 on an error.
func stepExit(err error) int {
	if err == nil {
		return 0
	}
	return 1
}

// warnGoFlags reports once a run an inherited GOFLAGS graft could not
// parse to drop its -p.
func (r *Runner) warnGoFlags(err error) {
	if r.goFlagsWarned {
		return
	}
	r.goFlagsWarned = true
	fmt.Fprintf(r.Stderr, "graft: inherited GOFLAGS not parsed, passed as is with its -p: %v\n", err)
}

// warnRemoteLoad reports the first failed remote load command in this run.
func (r *Runner) warnRemoteLoad(err error) {
	if r.remoteLoadWarned {
		return
	}
	r.remoteLoadWarned = true
	fmt.Fprintf(r.Stderr, "graft: remote load command %q failed: %v\n", r.remoteHeavy.Load, err)
}

// recordStep adds a step's usage and exit to the open frames and writes its
// stats record.
func (r *Runner) recordStep(source string, use stats.Usage, code int, reason string, builtin ...bool) {
	if len(r.frames) == 0 {
		return
	}
	if r.heldRecords != nil {
		*r.heldRecords = append(*r.heldRecords, heldRecord{source: source, use: use, code: code, reason: reason, builtin: builtin})
		return
	}
	if code == 0 {
		reason = ""
	}
	inner := r.frames[len(r.frames)-1]
	stepHost := r.hostOf(inner)
	stepHere, heavyFrame := r.recordedStepPlacement(inner, source, len(builtin) > 0 && builtin[0])
	if stepHere == "" && stepHost == "" && !r.gateSplit && inner.task == stats.GateTask {
		// A gate that did not split runs its own steps here for the gate's
		// reason (no step that may go to the host, a host
		// that did not answer); a split gate places each step itself.
		stepHere = inner.here
	}
	heavy := heavyFrame != nil && heavyFrame.remote == (stepHost != "")
	for _, f := range r.frames {
		if f.loadMachineSet && f.loadMachine != stepHost {
			f.mixedLoadMachine = true
		} else if !f.loadMachineSet {
			f.loadMachine, f.loadMachineSet = stepHost, true
		}
		f.steps++
		if stepHost != "" {
			f.pcSteps++
		}
		stepUse := use
		if len(use.WaitSpans) > 0 {
			stepUse.Wait = 0
			stepUse.WaitWhy = nil
			stepUse.WaitSpans = nil
		}
		f.use.Add(stepUse)
		f.stepLoads.Add(use)
		if !use.LoadKnown {
			f.loadStepUnknown = true
		}
		if f.exit == 0 {
			f.exit = code
		}
		if code != 0 && f.reason == "" {
			f.reason = reason
		}
	}
	for _, span := range use.WaitSpans {
		r.recordWaitSpan(span, nil)
	}
	isBuiltin := len(builtin) > 0 && builtin[0]
	builtinCostKnown := len(builtin) > 1 && builtin[1]
	rec := r.recordForFrame(stats.KindStep, inner)
	rec.Step, rec.Exit, rec.Reason = stats.StepText(source), code, reason
	rec.Host, rec.Here, rec.Heavy = stepHost, stepHere, heavy
	rec.LocalNeeds = inner.localNeeds
	inner.placement.fill(&rec)
	if stepHost == "" && r.pendingGatePlacement.StepID != "" {
		// A retry already has a step ID shared with the worker.
		if rec.StepID == "" {
			rec.Placement = r.pendingGatePlacement
		} else {
			rec.GatePlacement = r.pendingGatePlacement
		}
		inner.firstLocal = r.pendingGatePlacement
		r.pendingGatePlacement = stats.Placement{}
	}
	if rememberedHostReason(stepHere) || r.retryingHostGit {
		rec.HostWroteKey = inner.hostWroteKey
	}
	rec.HostRemembered = strings.HasPrefix(stepHere, WhyHostWrote) && !r.hostWroteNoted[stepHere]
	if strings.HasPrefix(stepHere, WhyHostWrote) {
		rec.HostWroteRule = hostWroteRule
	}
	if strings.HasPrefix(stepHere, WhyHostGit) && !r.hostGitMemoryUsed[inner.hostWroteKey] {
		rec.HostGitRule = hostGitRule
	}
	if r.retryingHostGit {
		rec.HostGitRule = hostGitRule
	}
	rec.Builtin, rec.BuiltinCostKnown = isBuiltin, builtinCostKnown
	r.write(rec, use, r.frames[0].task)
}

func (r *Runner) recordedStepPlacement(inner *frame, source string, builtin bool) (string, *frame) {
	var heavyFrame *frame
	for i := len(r.frames) - 1; i >= 0; i-- {
		if r.frames[i].heavy {
			heavyFrame = r.frames[i]
			break
		}
	}
	var stepHere string
	if heavyFrame != nil && !heavyFrame.remote {
		stepHere = heavyFrame.here
	}
	if inner.stepHere != "" {
		return inner.stepHere, heavyFrame
	}
	if costReason := r.recordedGateCostReason(inner, source, builtin); costReason != "" {
		return costReason, heavyFrame
	}
	return stepHere, heavyFrame
}

func (r *Runner) recordedGateCostReason(current *frame, source string, builtin bool) string {
	if r.gateSplit || r.gateCosts == nil || !r.gateCosts.hasFee {
		return ""
	}
	taskName := current.task
	if builtin {
		taskName = stats.GateTask
		step := config.Step{Source: source, Argv: strings.Fields(source)}
		if !builtinGateGoCheck(step) {
			return ""
		}
		return r.recordedGateCostReasonFor(taskName, step, nil)
	}
	task := r.Config.Tasks[taskName]
	if task == nil || !r.gateTaskMayGo(task) {
		return ""
	}
	for _, step := range task.Run {
		if !r.gateCostStepMatchesSource(step, task, source) {
			continue
		}
		// The gate did not split, so remote_heavy is off for its steps:
		// eligibility is asked with the settings the gate decided by, as
		// gateStepLine does.
		eligible := func() bool {
			saved := r.remoteHeavy
			r.remoteHeavy = r.gateCosts.remote
			defer func() { r.remoteHeavy = saved }()
			ok, _ := r.remoteGateVouchedStep(step, task)
			return ok
		}()
		if !eligible {
			continue
		}
		if reason := r.recordedGateCostReasonFor(taskName, step, task); reason != "" {
			return reason
		}
	}
	return ""
}

func (r *Runner) gateCostStepMatchesSource(step config.Step, task *config.Task, source string) bool {
	want := stats.StepText(source)
	if r.gateCostStepText(step, task) == want {
		return true
	}
	if r.remoteHeavy == nil {
		return false
	}
	filled, _, err := r.threadsForLocation(step, task, true)
	return err == nil && stats.StepText(filled.Source) == want
}

func (r *Runner) recordedGateCostReasonFor(taskName string, step config.Step, task *config.Task) string {
	profile := r.profile(&frame{task: taskName})
	local := r.gateCosts.local[gateCostKey(profile, r.gateCostStepText(step, task))]
	remote, reason := gateCostPlacement(local, r.gateCosts.fee, r.gateCosts.host)
	if remote {
		return ""
	}
	return reason
}

// gateCostStepText is the text the step's run here records, its {threads}
// filled in. A thread count that cannot be read leaves the raw text, which no
// record has: the step is a probe, and its own run tells the error.
func (r *Runner) gateCostStepText(step config.Step, task *config.Task) string {
	if task == nil {
		task = &config.Task{}
	}
	if strings.Contains(step.Source, config.ThreadsPlaceholder) {
		if filled, _, err := r.threadsForLocation(step, task, false); err == nil {
			step = filled
		}
	}
	return stats.StepText(step.Source)
}

// recordForFrame centralizes the fields shared by every task, step, and cache
// record so profile metadata is present consistently.
func (r *Runner) recordForFrame(kind string, f *frame) stats.Record {
	return stats.Record{Kind: kind, Task: f.task, Profile: r.profile(f), PastLoad: r.pastLoad(), Repo: r.recordRepo()}
}

func (r *Runner) recordRepo() string {
	if r.snapshot != nil {
		return r.snapshot.main.CommonDir
	}
	if r.Repo != nil {
		return r.Repo.CommonDir
	}
	return ""
}

// profile is the kind of a run the admission of heavy tasks knows it by:
// the repository's name, that of the main work tree's folder for every
// worktree, and the task; a graft exec, whose commands differ, adds the
// program it runs. "" when the repository cannot be read, said once to the
// stats.
func (r *Runner) profile(f *frame) string {
	if r.noRepoName {
		return ""
	}
	if r.repoName == "" {
		repo, err := r.repo()
		switch {
		case err == nil:
			r.repoName = filepath.Base(filepath.Dir(repo.CommonDir))
		case errors.Is(err, gitx.ErrNotRepo):
			// A graft exec outside a repository: its folder.
			r.repoName = filepath.Base(r.Root)
		default:
			r.noRepoName = true
			if r.Stats != nil {
				r.Stats.Warn(fmt.Errorf("naming the run for its profile: %w", err))
			}
			return ""
		}
	}
	if f.program != "" {
		return r.repoName + ":" + f.task + ":" + f.program
	}
	return r.repoName + ":" + f.task
}

// inWorkspace keeps, when the root has go.work, the modules its use lists:
// go.work defines the workspace, and a go.mod outside it (a fenced-off copy
// of foreign code) does not build with it. Without go.work, all dirs stay.
func (r *Runner) inWorkspace(dirs []string) ([]string, error) {
	if _, err := os.Stat(filepath.Join(r.Root, "go.work")); errors.Is(err, os.ErrNotExist) {
		return dirs, nil
	} else if err != nil {
		return nil, err
	}
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Dir}}")
	cmd.Dir = r.Root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing the modules of go.work: %w", err)
	}
	used := map[string]bool{}
	// One directory per line: a path may hold spaces.
	for d := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		rel, err := filepath.Rel(r.Root, d)
		if err != nil {
			return nil, fmt.Errorf("go.work module %s is not under %s: %w", d, r.Root, err)
		}
		used[filepath.ToSlash(rel)] = true
	}
	return slices.DeleteFunc(dirs, func(d string) bool { return !used[d] }), nil
}

// vetSkipped tells whether the module directory is never vetted: a testdata,
// vendor or node_modules segment in the path, or a go_vet.exclude directory
// that is the module or contains it.
func vetSkipped(dir string, exclude []string) bool {
	for seg := range strings.SplitSeq(dir, "/") {
		if seg == "testdata" || seg == "vendor" || seg == "node_modules" {
			return true
		}
	}
	return slices.ContainsFunc(exclude, func(e string) bool {
		e = strings.Trim(path.Clean(e), "/")
		return dir == e || strings.HasPrefix(dir, e+"/")
	})
}

func (r *Runner) gateCommitHead() (string, error) {
	if r.Stats == nil || r.GateCommitHead == nil {
		return "", nil
	}
	return r.GateCommitHead()
}

// Gate runs the commit gate with stdin closed.
func (r *Runner) Gate(ctx context.Context) (err error) {
	return r.GateWithAdvisory(ctx, nil, nil)
}

// GateWithAdvisory runs the configured gate in order, reporting failures of
// steps selected by advisory.
func (r *Runner) GateWithAdvisory(ctx context.Context, advisory func(string) bool, onAdvisory func(string, error)) (err error) {
	steps, err := r.gateSteps(ctx)
	if err != nil {
		return err
	}
	if len(steps) == 0 {
		fmt.Fprintln(r.Stdout, "graft: gate is empty, nothing to run")
		return nil
	}
	r.Stdin = nil
	r.gateReasonsPrinted = make(map[string]bool)
	r.gateFindings = ""
	if err := r.preflightGate(steps, advisory); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, inGateContextKey{}, true)
	previousGateKey := r.gateKey
	r.gateKey, err = lightGateKey(r.Config)
	if err != nil {
		return fmt.Errorf("encoding gate config key: %w", err)
	}
	defer func() { r.gateKey = previousGateKey }()
	previousHistory := r.gateHistory
	r.gateHistory = &gateHistory{}
	defer func() { r.gateHistory = previousHistory }()
	steps, light, spans, err := r.gatePlanAfterRush(ctx, steps, advisory)
	if err != nil {
		return err
	}
	if len(steps) == 0 {
		fmt.Fprintln(r.Stdout, "graft: gate is empty, nothing to run")
		return nil
	}
	f := r.begin(ctx, stats.GateTask)
	f.gateKey = r.gateKey
	commit, commitErr := r.gateCommitHead()
	if commitErr != nil && r.Stats != nil {
		r.Stats.Warn(fmt.Errorf("checking gate commit: %w", commitErr))
	}
	defer func() {
		after, afterErr := r.gateCommitHead()
		if afterErr != nil && r.Stats != nil {
			r.Stats.Warn(fmt.Errorf("checking gate commit after run: %w", afterErr))
		}
		if commitErr == nil && afterErr == nil && commit != "" && after == commit {
			f.commit = commit
		}
		r.end(f, err)
	}()
	r.recordRushEntry(f, spans)
	nestedAdmitted := r.heavy > 0 || os.Getenv(AdmittedEnv) != ""
	if !light {
		light = r.lightGate(ctx, r.gateKey, false)
	}
	splitGate, why := false, ""
	if !light {
		var splitErr error
		if splitGate, why, splitErr = r.splitBusyGate(ctx, steps); splitErr != nil {
			f.here = why
			return splitErr
		}
	}
	f.here = why
	defer func() { r.gateCosts = nil }()
	if splitGate {
		steps = r.planStaticchecks(ctx, steps)
	}
	leave, err := r.enterGateMode(ctx, steps, light, splitGate, why, nestedAdmitted)
	r.gateHistory = previousHistory
	if err != nil {
		return err
	}
	if leave != nil {
		defer func() { err = errors.Join(err, leave()) }()
	}
	if !splitGate && f.firstLocal.StepID != "" {
		// The first local step can be in any task or dependency. Keep the
		// ticket separate from each step's worker attempts until then.
		r.pendingGatePlacement = f.firstLocal
		f.placement = stepPlacement{}
		defer func() { r.pendingGatePlacement = stats.Placement{} }()
	}
	for i := 0; i < len(steps); {
		if i > 0 {
			f.placement = stepPlacement{}
		}
		n, err := r.goCheckGroupSize(steps[i:])
		if err != nil {
			return err
		}
		if n > 1 || n == 1 && steps[i].plan != nil {
			err = r.runGoCheckGroup(ctx, steps[i:i+n], i+1, len(steps))
		} else {
			n = 1
			err = r.runGateStep(ctx, &steps[i], i+1, len(steps), advisory, onAdvisory)
		}
		if err != nil {
			return err
		}
		i += n
	}
	return nil
}

func (r *Runner) enterGateMode(ctx context.Context, steps []gateStep, light, splitGate bool, why string, nestedAdmitted bool) (leave func() error, err error) {
	if light {
		return r.enterLightGate(ctx)
	}
	if splitGate {
		return r.enterSplitGateMode(ctx, steps, nestedAdmitted)
	}
	if why == WhyNotBusy {
		fmt.Fprintf(r.Stderr, "graft: gate: heavy, on this machine whole, its heavy tasks with it: %s\n", why)
	}
	return r.enterHeavy(ctx, stats.GateTask, "", "")
}

func (r *Runner) enterSplitGateMode(ctx context.Context, steps []gateStep, nestedAdmitted bool) (leave func() error, err error) {
	r.gateSplit = true
	var remainderLeave func() error
	cleanup := func() error {
		r.gateSplit = false
		r.splitFallbackAdmission = false
		var errs error
		if remainderLeave != nil {
			errs = errors.Join(errs, remainderLeave())
		}
		if r.splitLeave != nil {
			errs = errors.Join(errs, r.splitLeave())
			r.splitLeave = nil
		}
		return errs
	}
	ready := false
	defer func() {
		if !ready {
			err = errors.Join(err, cleanup())
		}
	}()
	description, err := r.splitGateDescription(steps)
	if err != nil {
		return nil, err
	}
	restLight, restChecks := false, false
	if !nestedAdmitted {
		localSteps, stepErr := r.splitLocalStepNames(steps)
		switch {
		case stepErr != nil:
			fmt.Fprintf(r.Stderr, "graft: gate: not checked for a light remainder, it waits for this machine: %v\n", stepErr)
		case r.onlyLightChecks(ctx, steps, localSteps):
			restChecks = true
		default:
			restLight = r.lightSplitRemainder(localSteps)
		}
	}
	// when: always splits a gate whether this machine is busy or not.
	busy := ""
	if r.remoteHeavy.When == "busy" {
		busy = "busy here: "
	}
	if restChecks {
		fmt.Fprintf(r.Stderr, "graft: gate: %s%s on %s, the rest is built-in gofmt or lex within the bounds of a light check, not waiting for the machine\n", busy, description, r.remoteHeavy.Host)
	} else if restLight {
		remainderLeave, err = r.enterLightRemainder(ctx)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(r.Stderr, "graft: gate: %s%s on %s, the rest is light (its last %d local runs under %g s CPU and %g MB), not waiting for the machine\n", busy, description, r.remoteHeavy.Host, stats.LightGateRuns, stats.LightGateCPUSec, stats.LightGateTreeMemMB)
	} else if nestedAdmitted {
		fmt.Fprintf(r.Stderr, "graft: gate: %s%s on %s, the rest runs under the admitted task\n", busy, description, r.remoteHeavy.Host)
	} else {
		fmt.Fprintf(r.Stderr, "graft: gate: %s%s on %s, the rest waits for this machine, not held over host steps\n", busy, description, r.remoteHeavy.Host)
	}
	ready = true
	return cleanup, nil
}

func (r *Runner) splitLocalStepNames(gate []gateStep) ([]string, error) {
	var names []string
	seen := map[string]bool{}
	for i := range gate {
		gs := &gate[i]
		if gs.staticcheckToSend() {
			continue
		}
		if gs.run != nil {
			if err := r.appendLocalStepName(&names, gs.step, gs.task); err != nil {
				return nil, err
			}
		} else if gs.step.Task != "" {
			if err := r.appendLocalTaskStepNames(&names, seen, gs.step.Task); err != nil {
				return nil, err
			}
		} else {
			remote, _, err := r.gateStepPlacement(gs.step, gs.task, stats.GateTask, gs.builtin)
			if err != nil {
				return nil, err
			}
			if !remote {
				if err := r.appendLocalStepName(&names, gs.step, gs.task); err != nil {
					return nil, err
				}
			}
		}
	}
	return names, nil
}

func (r *Runner) appendLocalStepName(names *[]string, step config.Step, task *config.Task) error {
	if task == nil {
		task = &config.Task{}
	}
	filled, _, err := r.threads(step, task)
	if err != nil {
		return err
	}
	*names = append(*names, stats.StepText(filled.Source))
	return nil
}

func (r *Runner) appendLocalTaskStepNames(names *[]string, seen map[string]bool, name string) error {
	if seen[name] {
		return nil
	}
	seen[name] = true
	task := r.Config.Tasks[name]
	if task == nil {
		return nil
	}
	for _, dep := range task.Deps {
		if err := r.appendLocalTaskStepNames(names, seen, dep); err != nil {
			return err
		}
	}
	for _, step := range task.Run {
		if step.Task != "" {
			if err := r.appendLocalTaskStepNames(names, seen, step.Task); err != nil {
				return err
			}
			continue
		}
		remote, _, err := r.gateStepPlacement(step, task, name, false)
		if err != nil {
			return err
		}
		if !remote {
			if err := r.appendLocalStepName(names, step, task); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runner) lightSplitRemainder(localSteps []string) bool {
	if r.NewTree {
		return false
	}
	note := func(err error) bool {
		fmt.Fprintf(r.Stderr, "graft: gate: not checked for a light remainder, it waits for this machine: %v\n", err)
		return false
	}
	recs, since, err := r.lightGateRecords()
	if err != nil {
		return note(err)
	}
	info, err := os.Stat(filepath.Join(r.Root, ".graft.yaml"))
	if err != nil {
		return note(err)
	}
	return stats.SplitLightGateForKey(recs, filepath.Clean(r.Root), since, info.ModTime(), r.gateKey, localSteps)
}

func (r *Runner) enterLightRemainder(ctx context.Context) (func() error, error) {
	if err := r.holdCeiling(ctx, stats.GateTask, "", ""); err != nil {
		return nil, err
	}
	r.heavy++
	r.lightRemainder = true
	return func() error {
		if r.lightRemainder {
			r.heavy--
			r.lightRemainder = false
		}
		return nil
	}, nil
}

func (r *Runner) splitGateDescription(gate []gateStep) (string, error) {
	var parts []string
	vet, fix, staticcheck := false, false, false
	for i := range gate {
		gs := &gate[i]
		staticcheck = staticcheck || gs.staticcheckToSend()
		if !gs.builtin {
			continue
		}
		remote, _, err := r.gateStepPlacement(gs.step, gs.task, stats.GateTask, true)
		if err != nil {
			return "", err
		}
		if !remote {
			continue
		}
		if isBuiltinGoVet(gs.step) {
			vet = true
		}
		if isBuiltinGoFixDiff(gs.step) {
			fix = true
		}
	}
	if vet {
		parts = append(parts, "built-in go vet")
	}
	if fix {
		parts = append(parts, "built-in go fix -diff")
	}
	if staticcheck {
		parts = append(parts, "built-in staticcheck")
	}
	goSteps, glintSteps, singleSteps, err := r.remoteGateTaskKinds(gate)
	if err != nil {
		return "", err
	}
	of := "of remote: true tasks"
	if r.pcFirst() {
		of = "of its tasks"
	}
	if goSteps {
		parts = append(parts, "go test and go vet steps "+of)
	}
	if glintSteps {
		parts = append(parts, "glint check steps "+of)
	}
	if singleSteps {
		parts = append(parts, "single-step process and shell steps "+of)
	}
	if len(parts) == 2 {
		return parts[0] + " and " + parts[1], nil
	}
	if len(parts) > 2 {
		return strings.Join(parts[:len(parts)-1], ", ") + ", and " + parts[len(parts)-1], nil
	}
	if len(parts) == 0 {
		return "no checks", nil // only a staticcheck could go, and it has nothing to check
	}
	return parts[0], nil
}

func (r *Runner) preflightGate(steps []gateStep, advisory func(string) bool) error {
	var required []config.Step
	for i := range steps {
		gs := &steps[i]
		if advisory != nil && gs.step.Task != "" && advisory(gs.step.Task) {
			continue
		}
		required = append(required, gs.step)
	}
	return r.preflight(required, &config.Task{}, "gate")
}

func (r *Runner) runGateStep(ctx context.Context, gs *gateStep, number, total int, advisory func(string) bool, onAdvisory func(string, error)) error {
	s, threads, err := r.threads(gs.step, gs.task)
	if err != nil {
		return fmt.Errorf("gate: %w", err)
	}
	line, clearHere, err := r.gateStepLine(gs, s, number, total)
	if err != nil {
		return fmt.Errorf("gate: %w", err)
	}
	defer clearHere()
	fmt.Fprintln(r.Stdout, line)
	if advisory != nil && gs.step.Task != "" && advisory(gs.step.Task) {
		if err := r.preflight([]config.Step{gs.step}, &config.Task{}, "gate"); err != nil {
			return reportAdvisoryFailure(gs.step.Task, err, onAdvisory)
		}
	}
	var stepErr error
	if gs.run != nil {
		var entered bool
		if entered, stepErr = r.runBuiltinGateStep(ctx, gs, s); !entered {
			return stepErr
		}
	} else if r.gateSplit {
		// Where the step runs is decided in step, and its threads with it.
		stepErr = r.step(ctx, gs.step, gs.task, nil, "", gs.builtin)
	} else if gs.builtin && builtinGateGoCheck(gs.step) && r.Config.RemoteHeavy != nil {
		stepErr = r.projectBuiltinGoStep(ctx, gs)
	} else {
		stepErr = r.step(ctx, s, gs.task, nil, threads, gs.builtin)
	}
	if stepErr == nil {
		return nil
	}
	if advisory != nil && gs.step.Task != "" && advisory(gs.step.Task) {
		return reportAdvisoryFailure(gs.step.Task, stepErr, onAdvisory)
	}
	return gateStepFailure(gs, s.Source, stepErr)
}

func gateStepFailure(gs *gateStep, source string, err error) error {
	if gs.hint != "" {
		return fmt.Errorf("gate failed at %q (see graft stats --failures): %w\n%s", source, err, gs.hint)
	}
	return fmt.Errorf("gate failed at %q (see graft stats --failures): %w", source, err)
}

// gateHeader is the line a gate step starts with.
func gateHeader(source string, number, total int) string {
	return fmt.Sprintf("graft: gate %d/%d: %s", number, total, source)
}

// projectBuiltinGoStep uses the project's ordinary heavy placement, without
// changing placement of the gate's configured tasks.
func (r *Runner) projectBuiltinGoStep(ctx context.Context, gs *gateStep) error {
	frame := r.frames[len(r.frames)-1]
	var remote bool
	var here string
	var err error
	if inheritedExecLocal() {
		here = heavyLocalReason()
	} else {
		remote, here, err = r.placeHeavy(ctx, stats.GateTask, gs.task, r.taskDir(gs.task), nil)
	}
	if err != nil {
		return err
	}
	wasRemote, wasHere, wasTaskHere := frame.remote, frame.stepHere, frame.here
	frame.remote, frame.stepHere = remote, here
	defer func() { frame.remote, frame.stepHere, frame.here = wasRemote, wasHere, wasTaskHere }()
	err = r.stepHere(ctx, gs.step, gs.task, nil, true)
	if leave, fallback, fallbackErr := r.fallbackBrokenRemote(ctx, stats.GateTask, "", ""); fallback {
		if fallbackErr != nil {
			return errors.Join(err, fallbackErr)
		}
		frame.stepHere = frame.here
		err = r.stepHere(ctx, gs.step, gs.task, nil, true)
		return errors.Join(err, leave())
	}
	return err
}

// runBuiltinGateStep runs a gate step given as a function. entered is false
// when the split gate could not be entered; err is then that failure.
func (r *Runner) runBuiltinGateStep(ctx context.Context, gs *gateStep, s config.Step) (entered bool, err error) {
	run := func() error { return gs.run(ctx) }
	if r.gateSplit && isBuiltinStaticcheck(gs.step) {
		free, done, err := r.splitStaticcheckHere(ctx, gs)
		if err != nil {
			return false, err
		}
		defer done()
		if free {
			return true, r.measureFunc(s.Source, func() error {
				writeStaticcheckNotice(r, gs.plan.notice)
				return nil
			}, gs.builtinCost)
		}
	}
	if r.gateSplit {
		light, sizeErr := splitLight(ctx, gs)
		if sizeErr != nil {
			fmt.Fprintf(r.Stderr, "graft: gate: %v; it waits for this machine\n", sizeErr)
		}
		if light == "" {
			if err := r.enterSplit(ctx, stats.GateTask, "", "", false); err != nil {
				return false, err
			}
		}
		here := splitHere(light, gs)
		if light != "" && r.heavy > 0 {
			here = localGateCheckHere(gs.step.Source)
		}
		if here != "" && len(r.frames) > 0 {
			frame := r.frames[len(r.frames)-1]
			previous := frame.stepHere
			frame.stepHere = here
			defer func() { frame.stepHere = previous }()
		}
	}
	if gs.measured {
		return true, run()
	}
	return true, r.measureFunc(s.Source, run, gs.builtinCost)
}

func (r *Runner) gateStepLine(gs *gateStep, s config.Step, number, total int) (string, func(), error) {
	line := gateHeader(s.Source, number, total)
	if r.gateSplit || !gs.builtin || len(r.frames) == 0 {
		return line, func() {}, nil
	}
	frame := r.frames[len(r.frames)-1]
	if why := r.hostWroteBefore(s, gs.task); why != "" {
		previousHere, previousKey := frame.stepHere, frame.hostWroteKey
		frame.stepHere = why
		frame.hostWroteKey = r.hostWroteKey(s, gs.task)
		return line, func() { frame.stepHere, frame.hostWroteKey = previousHere, previousKey }, nil
	}
	if r.gateCosts == nil {
		return line, func() {}, nil
	}
	// The gate did not split, so remote_heavy is off for its steps: the
	// placement is asked with the settings the gate decided by.
	remote, reason, err := func() (bool, string, error) {
		saved := r.remoteHeavy
		r.remoteHeavy = r.gateCosts.remote
		defer func() { r.remoteHeavy = saved }()
		return r.gateStepPlacement(s, gs.task, stats.GateTask, true)
	}()
	if err != nil {
		return "", nil, err
	}
	if remote || reason == "" || len(r.frames) == 0 {
		return line, func() {}, nil
	}
	frame.stepHere = reason
	return line, func() { frame.stepHere = "" }, nil
}

func reportAdvisoryFailure(task string, err error, report func(string, error)) error {
	if err == nil || report == nil {
		return err
	}
	report(task, err)
	return nil
}

// Run runs a task with its deps. args replace {args} in its steps.
func (r *Runner) Run(ctx context.Context, name string, args []string) error {
	// Choose the target before admission. A selection can need services
	// here even when the full suite starts on a remote host.
	if t := r.Config.Tasks[name]; t != nil && t.WithArgs != "" && len(args) != 0 {
		if r.ForceHeavyTask == name {
			r.ForceHeavyTask = t.WithArgs
			defer func(original string) { r.ForceHeavyTask = original }(name)
		}
		name = t.WithArgs
	}
	return r.runChecked(ctx, name, args, nil)
}

func (r *Runner) runChecked(ctx context.Context, name string, args []string, rerun *rerunRequest) (err error) {
	t, ok := r.Config.Tasks[name]
	if !ok {
		return fmt.Errorf("unknown task %q (see graft help)", name)
	}
	if err := validateRunArgs(name, t, args); err != nil {
		return err
	}
	if err := r.preflight(t.Run, t, name); err != nil {
		return err
	}
	execHeavy, err := execHeavyAsked()
	if err != nil {
		return err
	}
	if execHeavy {
		r.execHeavyTask = name
		defer func() { r.execHeavyTask = "" }()
	}
	parent := lightParentTask(r)
	retry := "graft " + name + " --heavy"
	if rerun != nil {
		retry = taskCommand(rerun.source) + " --heavy --rerun " + envs.Quote(rerun.selector)
	}
	if err := r.admitTaskHistoryWithRetry(name, t, retry); err != nil {
		if parent != "" {
			return nestedTaskHeavyRefusal(name, parent)
		}
		return nestedRefusal(r, parent, err)
	}
	if parent != "" && !r.HeavyRefusalBypassed() && t.Heavy && !r.LightByHistory[name] && r.ForceHeavyTask != name && !execHeavy {
		return nestedTaskHeavyRefusal(name, parent)
	}
	if (!t.Heavy || r.LightByHistory[name]) && r.ForceHeavyTask != name && !execHeavy {
		if err := r.refuseHeavyGraphWithRetry(ctx, name, args, t, retry); err != nil {
			return nestedRefusal(r, parent, err)
		}
	}
	return r.runSelected(ctx, name, args, rerun)
}

// awaits tells whether the task awaits another machine.
func (r *Runner) awaits(name string) bool {
	if r.Config == nil {
		return false
	}
	t := r.Config.Tasks[name]
	return t != nil && t.Awaits != ""
}

func lightParentTask(r *Runner) string {
	if parent := os.Getenv(LightParentEnv); parent != "" {
		return parent
	}
	if len(r.frames) > 0 && !r.frames[0].heavy {
		// Service builds call Runner.Run in this process, so they do not
		// inherit the environment that step subprocesses receive.
		return r.frames[0].task
	}
	return ""
}

func nestedTaskHeavyRefusal(name, parent string) error {
	if parent == ExecTask {
		return heavyRefusal("refused: nested task %s is heavy under graft exec; run it as graft exec --heavy -- graft %s", name, name)
	}
	return heavyRefusal("refused: nested task %s is heavy under light task %s; run the parent as graft %s --heavy", name, parent, parent)
}

func validateRunArgs(name string, t *config.Task, args []string) error {
	if len(args) > 0 && !t.TakesArgs() {
		return fmt.Errorf("task %s takes no arguments (no %s in its steps)", name, ArgsPlaceholder)
	}
	if len(args) == 0 && t.Args == config.ArgsRequired {
		return fmt.Errorf("task %s needs arguments: graft %s -- %s", name, name, t.UsageText())
	}
	return checkArgs(name, t, args)
}

func nestedRefusal(r *Runner, parent string, err error) error {
	if parent == "" || err == nil || r.HeavyRefusalBypassed() {
		return err
	}
	return fmt.Errorf("refused under light task %s: %w", parent, err)
}

func (r *Runner) admitTaskByHistory(name string, t *config.Task) error {
	return r.admitTaskHistoryWithRetry(name, t, "graft "+name+" --heavy")
}

func (r *Runner) admitTaskHistoryWithRetry(name string, t *config.Task, retry string) error {
	if r.taskHistoryAdmissionBypassed() {
		return nil
	}
	if r.HeavyHistoryPath == "" || r.HeavyHistoryKeyPrefix == "" || r.LightLimit <= 0 {
		return nil
	}
	h, refused, light, err := TaskHistoryOf(r.HeavyHistoryPath, r.HeavyHistoryKeyPrefix+"\x00"+name, r.LightLimit, time.Now(), t)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: task history unavailable for %s: %v\n", name, err)
		return nil
	}
	return r.applyTaskHistoryAdmissionVerdict(name, t, h, refused, light, retry)
}

// TaskHistoryOf is TaskHistoryByKey for the task t as its config has it: one
// that awaits another machine is judged by its CPU here, over its runs since
// it awaits.
func TaskHistoryOf(path, key string, limit time.Duration, now time.Time, t *config.Task) (history TaskHistory, refused, light bool, err error) {
	history, refused, light, err = TaskHistoryByKey(path, key, limit, now, t.Heavy)
	if err == nil && t.Awaits != "" {
		refused = history.AwaitsClean > 0
	}
	return history, refused, light, err
}

// TaskHistoryByKey reads task history and applies the same admission verdict
// for a keyed task history used by both graft and graft stats.
func TaskHistoryByKey(path, key string, limit time.Duration, now time.Time, marked bool) (history TaskHistory, refused, light bool, err error) {
	rows, err := stats.LoadHeavyHistory(path, "task", key, now)
	if err != nil {
		return TaskHistory{}, false, false, err
	}
	history = MeasureTaskHistory(rows, limit)
	if marked {
		return history, false, history.Light(limit), nil
	}
	return history, history.Heavy(limit), false, nil
}

// TaskHistory is a task's history as the admission rule reads it: toward
// heavy every run counts, runs on the remote_heavy host by their time only;
// toward light only the runs on this machine (README.md, "Light and heavy
// commands"). graft stats reads it too, so that its lines say what a run
// does.
type TaskHistory struct {
	// Own and CPU are the p90 over all runs, Recent how many of the latest
	// 5 were over the limit, Count how many runs there are.
	Own, CPU      float64
	Recent, Count int
	// LocalOwn, LocalCPU and LocalCount are the same over the runs on this
	// machine.
	LocalOwn, LocalCPU float64
	LocalCount         int
	// AwaitsCount is the number of runs here as a task that awaits another
	// machine, AwaitsCPU the CPU of the last one, AwaitsClean how many runs
	// under the limit it needs to run without --heavy again, 0 if none.
	AwaitsCount, AwaitsClean int
	AwaitsCPU                float64
}

// MeasureTaskHistory measures a task's runs against the light limit.
func MeasureTaskHistory(rows []stats.HeavySample, limit time.Duration) TaskHistory {
	var h TaskHistory
	h.Own, h.CPU, h.Recent, h.Count = taskHistoryMeasure(rows, limit)
	local := stats.LocalHeavySamples(rows)
	h.LocalOwn, h.LocalCPU, _, h.LocalCount = taskHistoryMeasure(local, limit)
	var over []bool
	for _, row := range local {
		if row.Awaits {
			h.AwaitsCPU = row.CPUS
			over = append(over, row.CPUS > limit.Seconds())
		}
	}
	h.AwaitsCount, h.AwaitsClean = len(over), awaitsClean(over)
	return h
}

// awaitsClean is how many runs under the limit end the refusal of a task that
// awaits another machine: it is refused while its last run was over, or 2 of
// the latest 5 were, so that a light run that ends after one that worked here
// hides only a single one. The first run has no history, so one run that
// worked here refuses the next.
func awaitsClean(over []bool) int {
	clean := 0
	if len(over) > 0 && over[len(over)-1] {
		clean = 1
	}
	for ; ; clean++ {
		recent := 0
		for _, o := range over[max(0, len(over)-5+clean):] {
			if o {
				recent++
			}
		}
		if recent < 2 {
			return clean
		}
	}
}

// Heavy tells whether an unmarked task is refused without --heavy.
func (h TaskHistory) Heavy(limit time.Duration) bool {
	return historyHeavy(limit, h.Own, h.CPU, h.Recent, h.Count)
}

// Light tells whether a marked task runs without the queue.
func (h TaskHistory) Light(limit time.Duration) bool {
	return historyLight(limit, h.LocalOwn, h.LocalCPU, h.Recent, h.LocalCount)
}

// historyHeavy: at least 5 runs and p90 own time or CPU over the limit, or 3
// of the latest 5 runs over it.
func historyHeavy(limit time.Duration, own, cpu float64, recent, count int) bool {
	return count >= 5 && (own > limit.Seconds() || cpu > limit.Seconds() || recent >= 3)
}

// historyLight: at least 5 runs on this machine with both p90 under 0.8 of
// the limit, and fewer than 3 of the latest 5 runs anywhere over it.
func historyLight(limit time.Duration, localOwn, localCPU float64, recent, localCount int) bool {
	return localCount >= 5 && localOwn < .8*limit.Seconds() && localCPU < .8*limit.Seconds() && recent < 3
}

// noteLightByHistory lets a marked task light by its history run without
// the queue, and says so.
func (r *Runner) noteLightByHistory(name string, localOwn, localCPU float64, localCount int) {
	if r.LightByHistory == nil {
		r.LightByHistory = map[string]bool{}
	}
	r.LightByHistory[name] = true
	fmt.Fprintf(r.Stderr, "graft: %s: light by its history (%s by p90, cpu %s, %d runs); runs without the queue; heavy: true can go\n", name, historyDuration(localOwn), historyDuration(localCPU), localCount)
}

func (r *Runner) taskHistoryAdmissionBypassed() bool {
	return r.HeavyRefusalBypassed()
}

// HeavyRefusalBypassed unifies the inherited and local contexts which already
// authorize heavy work. Every refusal path consults this predicate.
func (r *Runner) HeavyRefusalBypassed() bool {
	return r.heavy > 0 || r.awaitsOuter() || r.HeavyRefusalAllowed || os.Getenv(AdmittedEnv) != "" || execHeavyInherited() || os.Getenv(deploystate.Env) != "" || os.Getenv(GateBaseEnv) != "" || os.Getenv(HeavyRefusalEnv) != "" || os.Getenv(HeavyOriginEnv) == "host" || len(r.frames) > 0 && (r.frames[0].task == "deploy" || r.frames[0].task == "merge.after" || r.frames[0].task == "worktree.setup")
}

func (r *Runner) applyTaskHistoryAdmission(name string, t *config.Task, own, cpu float64, recent, count int, localOwn, localCPU float64, localCount int) error {
	history := TaskHistory{Own: own, CPU: cpu, Recent: recent, Count: count, LocalOwn: localOwn, LocalCPU: localCPU, LocalCount: localCount}
	refused, light := false, false
	if t != nil {
		refused, light = taskHistoryVerdict(history, t.Heavy, r.LightLimit)
	}
	return r.applyTaskHistoryAdmissionVerdict(name, t, history, refused, light, "graft "+name+" --heavy")
}

func taskHistoryVerdict(history TaskHistory, marked bool, limit time.Duration) (refused, light bool) {
	if marked {
		return false, history.Light(limit)
	}
	return history.Heavy(limit), false
}

func (r *Runner) applyTaskHistoryAdmissionVerdict(name string, t *config.Task, history TaskHistory, refused, light bool, retry string) error {
	switch {
	case r.ForceHeavyTask == name:
		return nil
	case t.Heavy && light:
		r.noteLightByHistory(name, history.LocalOwn, history.LocalCPU, history.LocalCount)
	case t.Awaits != "" && refused:
		runs := "its last run"
		if history.AwaitsCPU <= r.LightLimit.Seconds() {
			runs = "2 or more of its last 5 runs"
		}
		return heavyRefusal("refused: %s awaits %s, but %s took more than %s of CPU on this machine (the last %.1fs, nested tasks included; user config limits.light); run it as %s: the refusal ends after %d such run(s) that pass under the limit; work that belongs here needs heavy: true in place of awaits", name, t.Awaits, runs, r.LightLimit, history.AwaitsCPU, retry, history.AwaitsClean)
	case !t.Heavy && refused:
		reason := fmt.Sprintf("%s by p90 without waits", historyDuration(history.Own))
		if history.Recent >= 3 && history.Own <= r.LightLimit.Seconds() && history.CPU <= r.LightLimit.Seconds() {
			reason = "3 of the latest 5 runs were over the light limit"
		} else if history.Own <= r.LightLimit.Seconds() && history.CPU > r.LightLimit.Seconds() {
			reason = historyDuration(history.CPU).String() + " CPU by p90"
		}
		return heavyRefusal("refused: %s is heavy by its history (%s, %d runs) and has no heavy mark; run it as %s, and mark it heavy: true in .graft.yaml", name, reason, history.Count, retry)
	}
	return nil
}

func historyDuration(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second)).Round(time.Second)
}

func taskHistoryMeasure(rows []stats.HeavySample, limit time.Duration) (own, cpu float64, recent, count int) {
	own, cpu, count = stats.HeavyHistoryP90(rows)
	for _, row := range rows[max(0, len(rows)-5):] {
		if row.OwnS > limit.Seconds() || row.CPUS > limit.Seconds() {
			recent++
		}
	}
	return
}

func (r *Runner) refuseHeavyGraph(ctx context.Context, parent string, args []string, top *config.Task) error {
	return r.refuseHeavyGraphWithRetry(ctx, parent, args, top, "graft "+parent+" --heavy")
}

func (r *Runner) refuseHeavyGraphWithRetry(ctx context.Context, parent string, args []string, top *config.Task, retry string) error {
	if r.HeavyRefusalBypassed() {
		return nil
	}
	if hit, err := r.cacheProbe(ctx, parent, args, top); err != nil {
		fmt.Fprintf(r.Stderr, "graft: cache check unavailable for %s: %v\n", parent, err)
	} else if hit {
		return nil
	}
	walker := heavyGraphWalker{runner: r, ctx: ctx, seen: map[string]bool{parent: true}}
	walker.visitTaskRefs(top)
	return heavyGraphRefusal(r.Config, parent, walker.misses, retry)
}

type heavyGraphMiss struct {
	name        string
	unskippable bool
}

type heavyGraphWalker struct {
	noCache bool // the suggested --no-cache command must be admissible too
	runner  *Runner
	ctx     context.Context
	seen    map[string]bool
	misses  []heavyGraphMiss
}

func (w *heavyGraphWalker) visit(name string) {
	if name == "" || w.seen[name] {
		return
	}
	w.seen[name] = true
	t := w.runner.Config.Tasks[name]
	if t == nil {
		return
	}
	var cacheErr error
	if !w.noCache {
		var hit bool
		hit, cacheErr = w.runner.cacheProbe(w.ctx, name, nil, t)
		if cacheErr == nil && hit {
			return
		}
	}
	w.visitTaskRefs(t)
	heavy, historyErr := w.heavyByMarkOrHistory(name, t)
	if historyErr != nil {
		fmt.Fprintf(w.runner.Stderr, "graft: task history unavailable for %s: %v\n", name, historyErr)
		return
	}
	if !heavy {
		return
	}
	// Nor does a run of its own help while an ignored source spoils its passes.
	spoiler, spoilErr := w.runner.spoilingSource(name)
	unskippable := w.noCache || !w.runner.skipsByCache(name, t) || cacheErr != nil || hasInstallInGraph(w.runner.Config, name) || spoiler != "" || spoilErr != nil
	w.misses = append(w.misses, heavyGraphMiss{name: name, unskippable: unskippable})
}

func (w *heavyGraphWalker) visitTaskRefs(t *config.Task) {
	for _, dep := range t.Deps {
		w.visit(dep)
	}
	for _, step := range t.Run {
		w.visit(step.Task)
		w.visitServiceBuilds(step)
	}
}

func (w *heavyGraphWalker) visitServiceBuilds(step config.Step) {
	if step.ServiceAction != "start" && step.ServiceAction != "restart" {
		return
	}
	for _, serviceName := range slices.Sorted(maps.Keys(w.runner.Config.Services)) {
		service := w.runner.Config.Services[serviceName]
		if step.ServiceName == "" || step.ServiceName == serviceName {
			if step.ServiceAction == "start" && w.runner.ServiceRunning != nil {
				running, err := w.runner.ServiceRunning(w.ctx, serviceName)
				if err == nil && running {
					continue
				}
			}
			w.visit(service.Build)
		}
	}
}

func (w *heavyGraphWalker) heavyByMarkOrHistory(name string, t *config.Task) (bool, error) {
	if w.runner.HeavyHistoryPath == "" || w.runner.LightLimit <= 0 || w.runner.HeavyHistoryKeyPrefix == "" {
		return t.Heavy, nil
	}
	h, refused, light, err := TaskHistoryOf(w.runner.HeavyHistoryPath, w.runner.HeavyHistoryKeyPrefix+"\x00"+name, w.runner.LightLimit, time.Now(), t)
	if err != nil {
		return false, err
	}
	if !t.Heavy {
		return refused, nil
	}
	if !light {
		return true, nil
	}
	// The dependency then runs as a light one, without the queue, as it
	// would on its own.
	w.runner.noteLightByHistory(name, h.LocalOwn, h.LocalCPU, h.LocalCount)
	return false, nil
}

func formatHeavyGraphRefusal(cfg *config.Config, parent string, misses []heavyGraphMiss) error {
	return heavyGraphRefusal(cfg, parent, misses, "graft "+parent+" --heavy")
}

func heavyGraphRefusal(cfg *config.Config, parent string, misses []heavyGraphMiss, retry string) error {
	if len(misses) == 0 {
		return nil
	}
	var firstUnskippable string
	for _, miss := range misses {
		if miss.unskippable && firstUnskippable == "" {
			firstUnskippable = miss.name
		}
	}
	if firstUnskippable != "" {
		return heavyRefusal("refused: %s is light; its heavy dependency %s cannot be skipped. Run all of it as heavy: %s", parent, firstUnskippable, retry)
	}
	lines := []string{fmt.Sprintf("refused: %s is light; its dep %s is heavy and has no pass on this tree. Run it explicitly, then %s again:", parent, misses[0].name, parent)}
	for _, miss := range misses {
		lines = append(lines, heavyGraphCommand(cfg, parent, miss))
	}
	lines = append(lines, "or run all of it as heavy: "+retry)
	return heavyRefusal("%s", strings.Join(lines, "\n"))
}

func heavyGraphCommand(cfg *config.Config, parent string, miss heavyGraphMiss) string {
	cmd := "  graft " + miss.name
	task := cfg.Tasks[miss.name]
	if task == nil || task.Heavy {
		return cmd
	}
	if miss.unskippable {
		return "  graft " + parent + " --heavy"
	}
	return cmd + " --heavy"
}

// Skip marks a task complete without running it.
func (r *Runner) Skip(name string) {
	r.done[name] = true
}

// execHeavyInherited is ExecHeavyEnv set true by a graft exec --heavy above.
// A false value bypasses nothing; a value that does not parse bypasses the
// refusal, so the command reports it as graft's own error (125).
func execHeavyInherited() bool {
	heavy, err := execHeavyAsked()
	return err != nil || heavy
}

// execHeavyAsked tells whether graft exec --heavy started this graft to run
// its top-level task or command as heavy (ExecHeavyEnv).
func execHeavyAsked() (bool, error) {
	v := os.Getenv(ExecHeavyEnv)
	if v == "" {
		return false, nil
	}
	heavy, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s=%q: %w", ExecHeavyEnv, v, err)
	}
	return heavy, nil
}

// checkArgs fits the arguments into the task's steps before anything runs,
// deps included: {args} inside a word takes exactly one.
func checkArgs(name string, t *config.Task, args []string) error {
	for _, s := range t.Run {
		var err error
		switch {
		case s.Shell != "":
			_, err = envs.ShellArgs(s.Shell, args, nil)
		case len(s.Argv) > 0:
			_, err = envs.ExpandArgv(s.Argv, args, nil)
		}
		if err != nil {
			return fmt.Errorf("task %s: %w", name, err)
		}
	}
	return nil
}

// preflight checks, before any step runs, that every .env key and ${KEY}
// the steps need, through deps and task steps, is set: a missing key found
// after the build has run wastes the build and hides the next missing key.
func (r *Runner) preflight(steps []config.Step, owner *config.Task, name string) error {
	if problems := r.problems(steps, owner, name); len(problems) > 0 {
		return fmt.Errorf("nothing was run, missing:\n  %s", strings.Join(problems, "\n  "))
	}
	return nil
}

// DepsMissing is the preflight of tasks run as deps of something that is not
// a task (a deploy target): what they and their own deps need but do not find.
func (r *Runner) DepsMissing(deps []string) []string {
	return r.problems(nil, &config.Task{Deps: deps}, "deps")
}

// RunDeps runs tasks the way a task's deps run: in order, each at most once
// per runner, stopping at the first failure.
func (r *Runner) RunDeps(ctx context.Context, deps []string) error {
	return r.RunDepsWithAdvisory(ctx, deps, nil)
}

// RunDepsWithAdvisory runs dependencies in order and lets onAdvisory handle
// selected task failures without stopping later dependencies.
func (r *Runner) RunDepsWithAdvisory(ctx context.Context, deps []string, onAdvisory func(string, error) bool) (err error) {
	for _, d := range deps {
		if err := r.run(ctx, d, nil); err != nil && (onAdvisory == nil || !onAdvisory(d, err)) {
			return err
		}
	}
	return nil
}

// problems lists, for preflight, what the steps of a task and of everything
// it runs need but do not find, each prefixed with the task's name.
func (r *Runner) problems(steps []config.Step, owner *config.Task, name string) []string {
	var problems []string
	r.visitTaskGraph(steps, owner, name, false, func(name string, task *config.Task, steps []config.Step) {
		for _, p := range r.missing(task, steps) {
			problems = append(problems, name+": "+p)
		}
	})
	return problems
}

func (r *Runner) visitTaskGraph(steps []config.Step, owner *config.Task, name string, withBuilds bool, handle func(string, *config.Task, []config.Step)) {
	seen := map[string]bool{name: true}
	var visit func(name string, t *config.Task, steps []config.Step)
	follow := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			task := r.Config.Tasks[name]
			visit(name, task, task.Run)
		}
	}
	visit = func(name string, t *config.Task, steps []config.Step) {
		for _, d := range t.Deps {
			follow(d)
		}
		for _, s := range steps {
			follow(s.Task)
			if withBuilds {
				r.visitServiceBuilds(s, follow)
			}
		}
		handle(name, t, steps)
	}
	visit(name, owner, steps)
}

// missing lists what a task's steps need from the environment and .env but
// do not find.
func (r *Runner) missing(t *config.Task, steps []config.Step) []string {
	provided := map[string]bool{VersionEnv: true}
	for k := range t.Env {
		provided[k] = true
	}
	if t.TestDB {
		provided[r.Config.TestDB.DSNVar] = true
	}
	if reportFile(t) {
		provided[config.TestReportEnv] = true
	}
	c := NewKeyCheck(r.lookup, provided)
	c.Keys(t.Keys)
	var texts []string
	for _, k := range slices.Sorted(maps.Keys(t.Env)) {
		texts = append(texts, t.Env[k])
	}
	c.Refs(texts)
	var argv []string
	for _, s := range steps {
		argv = append(argv, s.Argv...)
	}
	c.refsBy(argv, dotenv.ShellRefs)
	return c.Problems()
}

func (r *Runner) run(ctx context.Context, name string, args []string) error {
	return r.runSelected(ctx, name, args, nil)
}

func (r *Runner) runSelected(ctx context.Context, name string, args []string, rerun *rerunRequest) (err error) {
	if rerun == nil && r.done[name] {
		return nil
	}
	request, err := r.stackRequest(name)
	if err != nil {
		return err
	}
	t := r.task(name)
	// Every selected test gets its own execution and report, even when
	// another selector has already run this task in the same command.
	var key taskKey
	if rerun == nil {
		var hit bool
		if key, hit = r.taskCache(ctx, name, args, t); hit {
			r.done[name] = true
			return nil
		}
	}
	spans, err := r.waitRunRush(ctx, name, t)
	if err != nil {
		return err
	}
	f := r.begin(ctx, name)
	f.args = stats.RunPlain
	if len(args) > 0 {
		f.args, f.argv = stats.RunArgs, args
	}
	r.recordRushEntry(f, spans)
	defer func() {
		use := r.end(f, err)
		switch {
		case f.cut && err == nil: // Neither passed nor failed: nothing to record or to keep.
		case f.check != nil:
			r.finishCheck(ctx, f, args, use, err)
		case r.Config.RecordsRuns(name): // Without a check the run does not count.
		case err == nil && key.id != "":
			r.keep(ctx, key, name, args, use)
		case r.NoCache && err != nil && ctx.Err() == nil && t.Cache.CanSkip():
			r.forgetPass(ctx, name, args)
		}
		if f.releaseStack != nil {
			err = errors.Join(err, f.releaseStack())
		}
	}()
	ctx, t, leaveSnapshot, err := r.prepareTaskRun(ctx, name, t)
	defer func() { err = leaveSnapshot(err) }()
	if err != nil {
		return err
	}
	f.rerun = rerun
	return r.runPrepared(ctx, f, t, args, key.id, request)
}

// runPrepared places the task of f and runs it with its dependencies. prior is
// its cache key from before the run, request the stack lock it needs.
func (r *Runner) runPrepared(ctx context.Context, f *frame, t *config.Task, args []string, prior string, request *stackHold) (err error) {
	// A rerun admission is for the selected task alone. Finish dependencies
	// with normal cache and placement rules before asking for the ticket.
	if f.rerun != nil {
		leaveWatch, err := f.rerun.openWatch()
		if err != nil {
			return err
		}
		defer leaveWatch()
		if err := r.RunDeps(ctx, t.Deps); err != nil {
			return err
		}
	}
	leave, err := r.placeTask(ctx, f, f.task, t, args)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, leave()) }()
	if f.rerun == nil {
		if err := r.RunDeps(ctx, t.Deps); err != nil {
			return err
		}
	}
	if t.Confirm == "sudo" { // prepareTaskRun may have asked: Confirm asks once
		if err := r.Confirm(ctx, f.task, false); err != nil {
			return err
		}
	}
	if request != nil {
		f.releaseStack, err = r.takeStack(ctx, f, request)
		if err != nil {
			return err
		}
	}
	if r.Config.RecordsRuns(f.task) || r.Config.StackTask(f.task) {
		f.check = r.startCheck(ctx, f.task, args, prior)
		if f.check != nil {
			f.check.rerun = f.rerun != nil
		}
	}
	finishWatch, err := r.watchNestedTests(f)
	if err != nil {
		return err
	}
	err = r.runTaskSteps(ctx, f.task, args, t)
	if finishWatch != nil {
		finishWatch()
	}
	r.checkRerun(f)
	return err
}

// taskCache looks the task up in the cache; one it cannot look up runs.
func (r *Runner) taskCache(ctx context.Context, name string, args []string, t *config.Task) (taskKey, bool) {
	installGraph := hasInstallInGraph(r.Config, name)
	if t.Cache != nil && installGraph {
		r.installCacheMu.Lock()
		if r.installCacheNoted == nil {
			r.installCacheNoted = make(map[string]bool)
		}
		noted := r.installCacheNoted[name]
		r.installCacheNoted[name] = true
		r.installCacheMu.Unlock()
		if !noted {
			fmt.Fprintf(r.Stderr, "graft: %s: cache ignored: install always runs the gate\n", name)
		}
		return taskKey{}, false
	}
	if !r.skipsByCache(name, t) {
		return taskKey{}, false
	}
	key, hit, err := r.cached(ctx, name, args)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: not looked up in the cache, running: %v\n", name, err)
		return taskKey{}, false
	}
	return key, hit
}

// prepareTaskRun readies the tree the task runs on, that of an install with
// its gate, and gives what leaves it, never nil.
func (r *Runner) prepareTaskRun(ctx context.Context, name string, t *config.Task) (context.Context, *config.Task, func(error) error, error) {
	stay := func(err error) error { return err }
	leave := stay
	treeChosen, _ := ctx.Value(installTreeContextKey{}).(bool)
	inGate, _ := ctx.Value(inGateContextKey{}).(bool)
	if hasInstallStep(t) {
		if !treeChosen && !inGate {
			var err error
			if leave, err = r.enterInstallSnapshot(ctx, name); err != nil {
				return ctx, t, stay, err
			}
			leaveTree := leave
			leave = func(err error) error {
				r.keepInstalled(r.installRun, err != nil)
				r.installRun = nil
				return leaveTree(err)
			}
			r.installRun = &installRun{}
			ctx = context.WithValue(ctx, installTreeContextKey{}, true)
			t = r.task(name)
		}
		if err := r.requireInstallVerify(ctx, name, t); err != nil {
			// Not a failure of the clean clone, which leave would blame.
			return ctx, t, stay, errors.Join(err, leave(nil))
		}
		if !inGate {
			if err := r.runInstallGate(ctx); err != nil {
				return ctx, t, leave, err
			}
		}
	}
	if err := r.unlinkWorktreeLinks(name); err != nil {
		return ctx, t, leave, err
	}
	if t.Heavy && t.Confirm == "sudo" && len(t.Deps) == 0 {
		// Placement checks a remote host before dependencies run. Confirm first
		// so a host check cannot proceed before the task's sudo approval. When
		// deps exist, wait for them before asking so their failure needs no sudo.
		if err := r.Confirm(ctx, name, false); err != nil {
			return ctx, t, leave, err
		}
	}
	return ctx, t, leave, nil
}

func (r *Runner) runTaskSteps(ctx context.Context, name string, args []string, t *config.Task) error {
	release, waited, err := r.lock(ctx, name, t.Lock)
	r.Waited(WhyLock, waited)
	if err != nil {
		return err
	}
	err = r.steps(ctx, name, t, args)
	if leave, fallback, herr := r.fallbackBrokenRemote(ctx, name, taskMemoryMax(t), taskMemoryHigh(t)); fallback {
		if herr != nil {
			return errors.Join(err, herr)
		}
		err = r.steps(ctx, name, t, args)
		err = errors.Join(err, leave())
	}
	// A task cut short by a later install is not done for the next install
	// task of the run.
	if r.installRun != nil && r.installRun.overtaken {
		r.frames[len(r.frames)-1].cut = true
	} else {
		r.done[name] = true
	}
	return errors.Join(err, release())
}

func (r *Runner) runInstallGate(ctx context.Context) error {
	select {
	case r.installGateRunMu <- struct{}{}:
		defer func() { <-r.installGateRunMu }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	repo, err := r.repo()
	if err != nil {
		return fmt.Errorf("install: opening repository for gate: %w", err)
	}
	key, head, err := installGateContentKey(repo)
	if err != nil {
		return err
	}
	r.installGateMu.Lock()
	if result, ok := r.installGateResult[key]; ok {
		r.installGateHead = head
		r.installGateMu.Unlock()
		return result
	}
	r.installGateMu.Unlock()
	switch {
	case r.InstallGate == nil:
		if _, err = r.WaitGateRush(ctx); err == nil {
			err = r.Gate(ctx)
		}
	case r.snapshot != nil:
		// It runs on this runner, which counts its own waits.
		err = r.InstallGate(ctx)
	default:
		err = r.InstallGate(r.waitsContext(ctx))
	}
	r.installGateMu.Lock()
	if r.installGateResult == nil {
		r.installGateResult = make(map[string]error)
	}
	r.installGateResult[key] = err
	r.installGateHead = head
	r.installGateMu.Unlock()
	return err
}

// installGateContentKey binds a reused gate result to the source tree and its
// current tracked and untracked contents. In particular, a clean in-place
// gate cannot authorize a later install that moved into a clone of HEAD.
func installGateContentKey(repo *gitx.Repo) (string, string, error) {
	head, err := repo.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("install: reading HEAD before gate: %w", err)
	}
	head = strings.TrimSpace(head)
	status, err := repo.Git("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "", "", fmt.Errorf("install: checking tree before gate: %w", err)
	}
	diff, err := repo.Git("diff", "--binary", "HEAD", "--")
	if err != nil {
		return "", "", fmt.Errorf("install: reading tree before gate: %w", err)
	}
	untracked, err := repo.Git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", "", fmt.Errorf("install: listing tree before gate: %w", err)
	}
	var contents bytes.Buffer
	contents.WriteString(filepath.Clean(repo.Root))
	contents.WriteByte(0)
	contents.WriteString(head)
	contents.WriteByte(0)
	contents.WriteString(status)
	contents.WriteByte(0)
	contents.WriteString(diff)
	for name := range strings.SplitSeq(untracked, "\x00") {
		if name == "" {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(repo.Root, filepath.FromSlash(name)))
		if readErr != nil {
			return "", "", fmt.Errorf("install: reading untracked file %s before gate: %w", name, readErr)
		}
		contents.WriteString(name)
		contents.WriteByte(0)
		contents.Write(data)
		contents.WriteByte(0)
	}
	sum := sha256.Sum256(contents.Bytes())
	return fmt.Sprintf("%x", sum), head, nil
}

// task is the named task as it runs: heavy when graft exec --heavy asked so.
func (r *Runner) task(name string) *config.Task {
	t := r.Config.Tasks[name]
	if name == r.execHeavyTask || name == r.ForceHeavyTask {
		heavyTask := *t
		heavyTask.Heavy = true
		t = &heavyTask
	}
	return t
}

// Confirm asks once per runner, sharing confirmation between tasks and deploy.
func (r *Runner) Confirm(ctx context.Context, name string, target bool) error {
	if r.confirmed {
		return nil
	}
	refuse := r.RefuseSudo
	if refuse == nil {
		refuse = proc.RefusedSudo
	}
	if err := refuse(); err != nil {
		return err
	}
	confirm := r.ConfirmTask
	if confirm == nil {
		confirm = deploy.ConfirmTaskSudo
	}
	if target {
		confirm = r.ConfirmDeploy
		if confirm == nil {
			confirm = deploy.ConfirmSudo
		}
	}
	// While a top-level deploy asks to confirm its target, install does not
	// wait for it; once confirmed, its steps wait for an install already
	// replacing. A task's confirmation marks nothing.
	err := deploystate.Confirm(ctx, r.Stderr, target, func() error {
		start := time.Now()
		err := confirm(ctx, name, r.Stderr)
		r.Waited(WhySudo, time.Since(start))
		return err
	}, func(start, end time.Time) {
		r.waitedBetween(WhyInstall, start, end)
	})
	if err == nil {
		r.confirmed = true
	}
	return err
}

// placeTask places a heavy task, on the host or admitted here, and returns
// what releases its admission; a split gate places each step instead.
func (r *Runner) placeTask(ctx context.Context, f *frame, name string, t *config.Task, args []string) (leave func() error, err error) {
	if err := r.refuseUncountedCPU(name, t, args); err != nil {
		return nil, err
	}
	if r.gateSplit {
		f.heavy = t.Heavy
		if t.Heavy {
			f.here = WhyGateSplit
		}
		return holdsNothing, nil
	}
	if t.Heavy {
		return r.placeHeavyTask(ctx, f, name, t, args)
	}
	return r.placeUnmarked(ctx, f, name, t, args)
}

// holdsNothing releases the admission of a task that took none.
func holdsNothing() error { return nil }

// refuseUncountedCPU refuses a task that awaits another machine while its
// steps work in a container here: the CPU of a container is in no measure the
// task is judged by.
func (r *Runner) refuseUncountedCPU(name string, t *config.Task, args []string) error {
	if t.Awaits == "" || t.Heavy {
		return nil
	}
	for _, s := range t.Run {
		why, err := r.containerHere(s, r.taskDir(t), args)
		if err != nil {
			return err
		}
		if why != "" {
			return fmt.Errorf("task %s awaits %s, but %s, and their CPU would not be counted; mark the task heavy: true in place of awaits, or move that work off this machine", name, t.Awaits, why)
		}
	}
	return nil
}

// placeUnmarked places a task without a heavy mark: by itself it needs no
// admission, but its own history or the task around it may ask for one.
func (r *Runner) placeUnmarked(ctx context.Context, f *frame, name string, t *config.Task, args []string) (leave func() error, err error) {
	if len(r.frames) < 2 || !r.frames[len(r.frames)-2].remote {
		if !r.awaitsOuter() {
			return holdsNothing, nil
		}
		// It runs as it would alone, without the queue, unless its own
		// runs were heavy.
		heavy, err := r.taskHeavyByHistory(name, t)
		if err != nil || !heavy {
			return holdsNothing, err
		}
		return r.enterHeavy(ctx, name, taskMemoryMax(t), taskMemoryHigh(t))
	}
	light, err := r.taskLightByHistory(name, t)
	if err != nil {
		return nil, err
	}
	if light {
		return holdsNothing, nil
	}
	// An unmarked child of a task placed on the host follows it unless
	// its own runs here have proved it light. Treat the inherited work
	// as heavy for placement and stats, but let the ordinary heavy
	// placement rules keep machine-bound work here.
	f.heavy = true
	remote, here, err := r.chooseHeavyPlacement(ctx, name, taskMemoryMax(t), taskMemoryHigh(t), func() (bool, string, error) {
		return r.placeHeavy(ctx, name, t, r.Root, args)
	})
	if err != nil {
		return nil, err
	}
	f.remote, f.here = remote, here
	if !remote {
		heavy, err := r.taskHeavyByHistory(name, t)
		if err != nil {
			return nil, err
		}
		if f.heavy = heavy; heavy {
			return r.enterHeavy(ctx, name, taskMemoryMax(t), taskMemoryHigh(t))
		}
	}
	return holdsNothing, nil
}

// placeHeavyTask places a heavy task as a whole, a rerun with its priority.
func (r *Runner) placeHeavyTask(ctx context.Context, f *frame, name string, t *config.Task, args []string) (leave func() error, err error) {
	if r.LightByHistory[name] {
		f.heavy = false
		f.here = "here"
		return holdsNothing, nil
	}
	f.heavy = true
	if f.rerun != nil && r.heavy == 0 && !r.awaitsOuter() && os.Getenv(AdmittedEnv) == "" && r.pastLoad() == "" {
		f.rerunPlace = r.tryRerunPlace(name, f.rerun)
		defer func() {
			// A successful priority admission owns the release. Placement
			// and admission setup may fail before the queue sees the place.
			if f.rerunPlace != nil && !f.rerunPriority {
				err = errors.Join(err, f.rerunPlace.Release())
				f.rerun.releaseClaim(r)
			}
			f.rerunPlace = nil
		}()
	}
	// Placement precedes deps so a local admission covers them and host changes during deps do not revise it.
	remote, here, err := r.chooseHeavyPlacement(ctx, name, taskMemoryMax(t), taskMemoryHigh(t), func() (bool, string, error) {
		if f.rerunPlace != nil {
			return false, "rerun priority", nil
		}
		return r.placeHeavy(ctx, name, t, r.Root, args)
	})
	if err != nil {
		return nil, err
	}
	f.remote, f.here = remote, here
	if remote {
		return holdsNothing, nil
	}
	if r.startsEarly(f, name, t) {
		return r.enterEarly(ctx, f, name, taskMemoryMax(t), taskMemoryHigh(t))
	}
	return r.enterHeavy(ctx, name, taskMemoryMax(t), taskMemoryHigh(t))
}

// taskLightByHistory reports whether this unmarked task has enough cheap
// runs on this machine to stay local inside a host task.
func (r *Runner) taskLightByHistory(name string, t *config.Task) (bool, error) {
	if r.HeavyHistoryPath == "" || r.HeavyHistoryKeyPrefix == "" || r.LightLimit <= 0 {
		return false, nil
	}
	h, _, _, err := TaskHistoryOf(r.HeavyHistoryPath, r.HeavyHistoryKeyPrefix+"\x00"+name, r.LightLimit, time.Now(), t)
	if err != nil {
		return false, fmt.Errorf("reading light history for task %s: %w", name, err)
	}
	return h.Light(r.LightLimit), nil
}

// taskHeavyByHistory reports whether an unmarked task needs this machine's
// heavy queue when its parent host cannot take it.
func (r *Runner) taskHeavyByHistory(name string, t *config.Task) (bool, error) {
	if r.HeavyHistoryPath == "" || r.HeavyHistoryKeyPrefix == "" || r.LightLimit <= 0 {
		return false, nil
	}
	_, heavy, _, err := TaskHistoryOf(r.HeavyHistoryPath, r.HeavyHistoryKeyPrefix+"\x00"+name, r.LightLimit, time.Now(), t)
	if err != nil {
		return false, fmt.Errorf("reading heavy history for task %s: %w", name, err)
	}
	return heavy, nil
}

func taskMemoryHigh(t *config.Task) string {
	if t == nil || t.MemoryHigh.Kind == 0 {
		return ""
	}
	return t.MemoryHigh.Value
}

// taskMemoryMax is the task's memory_max, "" when it sets none.
func taskMemoryMax(t *config.Task) string {
	if t == nil || t.MemoryMax.Kind == 0 {
		return ""
	}
	return t.MemoryMax.Value
}

func (r *Runner) memoryRequest(name, memoryMax, memoryHigh string) iosched.Request {
	req := iosched.Request{Value: memoryMax, Source: "memory_max of task " + name, Held: os.Getenv(HeldScopeEnv), Kind: r.kind(name)}
	if name == ExecTask {
		req.Source = "--memory-max"
	}
	outerHigh := os.Getenv(ExecMemoryHighEnv)
	if outerHigh != "" {
		memoryHigh = outerHigh
	}
	req.High, req.HighSource = memoryHigh, "memory_high of task "+name
	if name == ExecTask && memoryHigh != "" {
		req.HighSource = "--memory-high"
	}
	if outer := os.Getenv(ExecMemoryMaxEnv); outer != "" {
		req.Outer, req.OuterSource = outer, outerMemorySource
	}
	if outerHigh != "" {
		req.HighSource = outerMemoryHighSource
	}
	return req
}

func (r *Runner) validateMemoryHigh(name, memoryMax, memoryHigh string) (int64, error) {
	return iosched.ValidateMemoryHigh(os.Getenv(loadgate.ProcEnv), r.memoryRequest(name, memoryMax, memoryHigh))
}

func (r *Runner) noteRemoteMemoryHigh(high int64, host string) {
	if high == 0 {
		return
	}
	message := fmt.Sprintf("memory high %s not applied: remote heavy on %s", iosched.Bytes(high), host)
	if r.placeNoted[message] {
		return
	}
	fmt.Fprintf(r.Stderr, "graft: %s\n", message)
	if r.placeNoted == nil {
		r.placeNoted = map[string]bool{}
	}
	r.placeNoted[message] = true
}

func (r *Runner) chooseHeavyPlacement(ctx context.Context, name, memoryMax, memoryHigh string, choose func() (bool, string, error)) (bool, string, error) {
	high, err := r.validateMemoryHigh(name, memoryMax, memoryHigh)
	if err != nil {
		return false, "", err
	}
	remote, here, err := choose()
	if err != nil {
		return false, "", err
	}
	if remote {
		spans, err := r.waitRush(ctx, r.project(), name, nil)
		r.recordRushWait(ctx, spans)
		if err != nil {
			return false, "", err
		}
		// The inherited root that let this dispatch through can exit before
		// the runner's next step. Remember the dispatch in this process.
		r.startRushRun()
		if high > 0 {
			r.noteRemoteMemoryHigh(high, r.remoteHeavy.Host)
		}
	}
	return remote, here, nil
}

func (r *Runner) steps(ctx context.Context, name string, t *config.Task, args []string) (err error) {
	var failed []string
	var refusal error
	ownFallbackAdmission := false
	var queueLeave func() error
	defer func() {
		if queueLeave != nil {
			err = errors.Join(err, queueLeave())
		}
		if ownFallbackAdmission && !r.gateSplit && r.splitLeave != nil {
			err = errors.Join(err, r.splitLeave())
			r.splitLeave = nil
		}
	}()
	for i, original := range t.Run {
		if overtaken, err := r.installOvertaken(); err != nil {
			return err
		} else if overtaken {
			fmt.Fprintf(r.Stderr, "graft: %s: a later commit is installed, not run: %s\n", name, stepSources(t.Run[i:]))
			if err := r.checkLeftInstalls(ctx, name, t, t.Run[i:]); err != nil {
				return err
			}
			break
		}
		f := r.frames[len(r.frames)-1]
		if i > 0 {
			f.placement = stepPlacement{}
		}
		// Only an inline task can consume the preceding step's report.
		// It consumes it even on a cache hit or an already completed task.
		if original.Task == "" {
			f.goSkips = nil
		}
		s := original
		s, err = r.taskStep(ctx, name, s, t, args)
		if original.Task != "" || err != nil {
			f.goSkips = nil
		}
		if r.frames[len(r.frames)-1].queued != nil {
			// Continue locally from this step, including with keep_going.
			var admitErr error
			queueLeave, _, admitErr = r.fallbackBrokenRemote(ctx, name, taskMemoryMax(t), taskMemoryHigh(t))
			if admitErr != nil {
				return admitErr
			}
			err = r.stepHere(ctx, original, t, args, false)
		}
		if err == nil {
			continue
		}
		if r.remoteHostWriteRetryAllowed(err) {
			hw, line := r.takeHostWrote(name)
			if hw.why != "" {
				fmt.Fprintln(r.Stderr, line)
				r.remoteBrokenReason = ""
				var localFrame *frame
				var wasRemote bool
				var wasHere string
				if len(r.frames) > 0 {
					localFrame = r.frames[len(r.frames)-1]
					wasRemote, wasHere = localFrame.remote, localFrame.here
					localFrame.remote, localFrame.here = false, hw.why
				}
				ownedBefore := r.splitLeave == nil
				if err := r.enterSplit(ctx, name, taskMemoryMax(t), taskMemoryHigh(t), true); err != nil {
					return err
				}
				ownFallbackAdmission = ownFallbackAdmission || ownedBefore && !r.gateSplit
				fmt.Fprintf(r.Stderr, "graft: %s: %s\n", name, s.Source)
				err = r.stepHere(ctx, original, t, args, false)
				if localFrame != nil {
					localFrame.remote, localFrame.here = wasRemote, wasHere
				}
				if err == nil {
					continue
				}
			}
		}
		if !t.KeepGoing || errors.Is(err, errHostWrote) {
			if s.Task != "" {
				return err // the inner task already names its failing step
			}
			return r.stepFailure(name, s, err)
		}
		var heavyRefusal *HeavyRefusalError
		if errors.As(err, &heavyRefusal) && refusal == nil {
			refusal = r.stepFailure(name, s, err)
		}
		fmt.Fprintf(r.Stderr, "graft: %s: %q failed: %v (keep_going)\n", name, s.Source, err)
		failed = append(failed, s.Source)
	}
	if len(failed) > 0 {
		summary := fmt.Errorf("task %s: %d of %d steps failed: %s", name, len(failed), len(t.Run), strings.Join(failed, "; "))
		if refusal != nil {
			return &HeavyRefusalError{Err: errors.Join(summary, refusal)}
		}
		return summary
	}
	return nil
}

// taskStep runs step s of task name and returns it as it ran: its {threads}
// are those of the place a split gate picks for it.
func (r *Runner) taskStep(ctx context.Context, name string, s config.Step, t *config.Task, args []string) (config.Step, error) {
	currentFrame := r.frames[len(r.frames)-1]
	if e := r.early; e != nil && (e.admitted() || e.frame == currentFrame && !admitsItself(s)) {
		if err := r.takeEarly(ctx); err != nil {
			return s, err
		}
	}
	previousHostWroteKey := currentFrame.hostWroteKey
	currentFrame.hostWroteKey = r.hostWroteKey(s, t)
	defer func() { currentFrame.hostWroteKey = previousHostWroteKey }()
	if len(r.frames) > 0 && !r.gateSplit && r.frames[len(r.frames)-1].remote {
		if why := r.hostWroteBefore(s, t); why != "" {
			frame := r.frames[len(r.frames)-1]
			wasRemote, wasHere := frame.remote, frame.here
			frame.remote, frame.here = false, why
			defer func() { frame.remote, frame.here = wasRemote, wasHere }()
			leave, err := r.enterHeavy(ctx, name, taskMemoryMax(t), taskMemoryHigh(t))
			if err != nil {
				return s, err
			}
			fmt.Fprintf(r.Stderr, "graft: %s: %s\n", name, s.Source)
			filled, threads, err := r.threads(s, t)
			if err == nil {
				err = r.placedStep(ctx, filled, t, args, threads, false)
			}
			return s, errors.Join(err, leave())
		}
	}
	if why := r.hostWroteBefore(s, t); why != "" && currentFrame.stepHere == "" {
		previousHere := currentFrame.stepHere
		currentFrame.stepHere = why
		defer func() { currentFrame.stepHere = previousHere }()
	}
	finish := func(err error) error { return err }
	var threads string
	var err error
	if r.gateSplit && s.Task == "" {
		s, threads, finish, err = r.placeGateStep(ctx, s, t, args, false)
	} else {
		s, threads, err = r.threads(s, t)
	}
	if err != nil {
		return s, err
	}
	fmt.Fprintf(r.Stderr, "graft: %s: %s\n", name, s.Source)
	return s, finish(r.placedStep(ctx, s, t, args, threads, false))
}

// enterSplit admits the steps a split gate keeps here: the first of a run
// of them waits for this machine, the rest of the run share its admission,
// so that a busy machine does not queue each cheap step again. The
// admission lasts until the gate's next host step (leaveSplitForHost) or
// its end, not to the end of the task that took it.
func (r *Runner) enterSplit(ctx context.Context, name, memoryMax, memoryHigh string, fallback bool) error {
	if r.splitLeave != nil {
		// Admitted already: a task of the gate asking for more raises the
		// ceiling, a light one too.
		return r.holdCeiling(ctx, name, memoryMax, memoryHigh)
	}
	if !fallback && r.splitStepLightByHistory(name) {
		return nil
	}
	remoteFallback := fallback
	if r.lightRemainder && !remoteFallback {
		return r.holdCeiling(ctx, name, memoryMax, memoryHigh)
	}
	if r.lightRemainder && remoteFallback {
		// A remote failure can move expensive host steps here. Drop the
		// light remainder's local slot before asking admission for the
		// heavier fallback; the deferred light leave then becomes a no-op.
		r.heavy--
		r.lightRemainder = false
	}
	var owner *frame
	var ownerRelease func() error
	if n := len(r.frames); n > 0 {
		owner = r.frames[n-1]
		ownerRelease = owner.releaseAdmission
	}
	leave, err := r.enterHeavy(ctx, name, memoryMax, memoryHigh)
	if err != nil {
		return err
	}
	if r.gateSplit && owner != nil {
		// splitLeave owns this admission: the end of the step's task must
		// not give it back under the later local steps of the run.
		owner.releaseAdmission = ownerRelease
	}
	r.splitLeave = leave
	return nil
}

// namesGraft tells whether the text of step s has graft as a word of its own.
// boundStep ends at the first reason to stay here, which may be another.
func namesGraft(s config.Step) bool {
	for _, word := range strings.FieldsFunc(s.Shell+" "+strings.Join(s.Argv, " "), func(c rune) bool {
		return unicode.IsSpace(c) || strings.ContainsRune(";&|()`'\"{}<>", c)
	}) {
		if filepath.Base(word) == "graft" {
			return true
		}
	}
	return false
}

// splitStepLightByHistory tells whether the steps of task name, kept here by
// a split gate, run without admission: its own runs on this machine were
// light, by the rule a marked task is judged by when it runs alone. A task
// without the mark is judged alike, it would run alone without the queue. A
// task that runs others or graft itself is not: its history does not say
// what they take. Runs with arguments say nothing of a run without them, and
// the other way round; runs that do not tell which they were count for
// neither. A history that cannot be read leaves the step in the queue.
func (r *Runner) splitStepLightByHistory(name string) bool {
	if r.HeavyHistoryPath == "" || r.HeavyHistoryKeyPrefix == "" || r.LightLimit <= 0 || r.ForceHeavyTask == name {
		return false
	}
	t := r.Config.Tasks[name]
	if t == nil || len(t.Deps) != 0 {
		return false
	}
	for _, step := range t.Run {
		if step.Task != "" || step.Install != nil || step.ServiceAction != "" || namesGraft(step) || strings.Contains(r.boundStep(step, r.taskDir(t), nil), machineCommands["graft"]) {
			return false
		}
	}
	rows, err := stats.LoadHeavyHistory(r.HeavyHistoryPath, "task", r.HeavyHistoryKeyPrefix+"\x00"+name, time.Now())
	if err != nil {
		// Without runs the task is not light.
		fmt.Fprintf(r.Stderr, "graft: task history unavailable for %s: %v\n", name, err)
		rows = nil
	}
	frame := r.frames[len(r.frames)-1]
	rows = slices.DeleteFunc(rows, func(row stats.HeavySample) bool { return row.Args != frame.args })
	h := MeasureTaskHistory(rows, r.LightLimit)
	if !h.Light(r.LightLimit) {
		return false
	}
	why := fmt.Sprintf("light by its history (%s by p90, cpu %s, %d runs)", historyDuration(h.LocalOwn), historyDuration(h.LocalCPU), h.LocalCount)
	if frame.stepHere == "" {
		// Why the step is not on the host, when that is known, stays.
		frame.stepHere = name + " is " + why
		frame.here = frame.stepHere
	}
	r.reportGateReason(name+"\x00light", fmt.Sprintf("graft: %s: %s; runs without the queue", name, why))
	return true
}

// leaveSplitForHost gives back the admission of the split gate's local steps
// before a step goes to the host: the host step neither waits for this
// machine nor holds it, and the next local step queues here again. A nested
// heavy task still running under that admission keeps it.
func (r *Runner) leaveSplitForHost() error {
	if !r.gateSplit || r.splitLeave == nil || (r.heavy != 1 && !r.splitFallbackAdmission) {
		return nil
	}
	leave := r.splitLeave
	r.splitLeave = nil
	r.splitFallbackAdmission = false
	return leave()
}

// placeGateStep places the gate's step s as prepareGateStep does and fills
// its {threads} where it runs: here admitted, or on remote_heavy's host with
// the host's threads.
func (r *Runner) placeGateStep(ctx context.Context, s config.Step, t *config.Task, args []string, builtin bool) (config.Step, string, func(error) error, error) {
	finish, err := r.prepareGateStep(ctx, s, t, args, builtin)
	if err != nil {
		return s, "", nil, err
	}
	filled, threads, err := r.threads(s, t)
	if err != nil {
		return s, "", nil, finish(err)
	}
	return filled, threads, finish, nil
}

// prepareGateStep places one process step of a split gate, admitted here
// with the gate's other steps here or sent to the host.
func (r *Runner) prepareGateStep(ctx context.Context, s config.Step, t *config.Task, args []string, builtin bool) (func(error) error, error) {
	frame := r.frames[len(r.frames)-1]
	wasRemote, remote, started, err := r.admitGateStep(ctx, frame, s, t, builtin)
	if err != nil {
		return nil, err
	}
	return func(stepErr error) error {
		return r.finishGateStep(frame, wasRemote, remote, started, stepErr, func(why string, busy bool) error {
			return r.rerunGateStepHere(ctx, frame, why, s, t, args, builtin, busy)
		})
	}, nil
}

func (r *Runner) admitGateStep(ctx context.Context, frame *frame, s config.Step, t *config.Task, builtin bool) (bool, bool, time.Time, error) {
	wasRemote := frame.remote
	remote, cheaperReason, remoteBroken, err := r.chooseGateStepPlacement(ctx, s, t, frame.task, builtin)
	if err != nil {
		return wasRemote, false, time.Time{}, err
	}
	if remoteBroken {
		// The path broke on an earlier step of this gate.
		frame.stepHere = cheaperReason
		frame.here = frame.stepHere
		if r.gateTaskMayGo(t) {
			r.reportGateReason(frame.task, fmt.Sprintf("graft: %s: %s, running here", frame.task, frame.stepHere))
		}
	}
	frame.remote = remote
	if cheaperReason != "" && !remote {
		frame.stepHere = cheaperReason
		frame.here = cheaperReason
		if r.gateTaskMayGo(t) {
			r.reportGateReason(frame.task, fmt.Sprintf("graft: %s: %s", frame.task, cheaperReason))
		}
	}
	started := time.Now()
	if !remote {
		if err := r.enterSplit(ctx, frame.task, taskMemoryMax(t), taskMemoryHigh(t), false); err != nil {
			frame.remote = wasRemote
			frame.stepHere = ""
			return wasRemote, remote, started, err
		}
	}
	return wasRemote, remote, started, nil
}

// finishGateStep ends what admitGateStep placed; rerun runs it here for why
// when its run on the host did not stand.
func (r *Runner) finishGateStep(frame *frame, wasRemote, remote bool, started time.Time, stepErr error, rerun func(why string, busy bool) error) error {
	hostWroteStep := false
	if remote && stepErr == nil && r.gateCosts != nil {
		elapsed := time.Since(started).Seconds()
		if elapsed > 0 && (!r.gateCosts.hasFee || elapsed < r.gateCosts.fee) {
			r.gateCosts.fee, r.gateCosts.hasFee = elapsed, true
		}
	}
	if hw, line := r.takeHostWrote(frame.task); hw.why != "" && !r.remoteStatusBlocksFallback {
		hostWroteStep = true
		// The host works: only this step runs here, the files it
		// writes are wanted here.
		fmt.Fprintln(r.Stderr, line)
		stepErr = rerun(hw.why, false)
	}
	if r.remoteStatusBlocksFallback {
		r.remoteStatusBlocksFallback = false
	}
	if remote && (r.remoteBrokenReason != "" || r.remoteBusyReason != "") {
		reason := r.remoteBrokenReason
		r.remoteBrokenReason = ""
		busy := reason == "queue_timeout" || r.remoteBusyReason != ""
		if r.remoteBusyReason != "" {
			reason = r.remoteBusyReason
			r.remoteBusyReason = ""
		}
		where := "path broken"
		if busy {
			where = "busy"
		} else {
			// The gate's later go steps run here: the path is broken. A write
			// already announced this step's local rerun, so do not print a
			// second running-here notice for the same step.
			r.remoteDown = reason
		}
		if !hostWroteStep {
			fmt.Fprintf(r.Stderr, "graft: %s: %s %s: %s, running here\n", frame.task, r.remoteHeavy.Host, where, reason)
			if !busy {
				r.markGateReason(frame.task)
			}
		}
		if err := r.journalFallback(frame, reason); err != nil {
			stepErr = errors.Join(stepErr, err)
		} else if !hostWroteStep {
			stepErr = rerun(r.remoteHeavy.Host+" "+where+": "+reason, busy)
		}
	}
	frame.remote = wasRemote
	frame.stepHere = ""
	return stepErr
}

// rerunGateStepHere runs the gate's step s here for why, admitted with the
// gate's other steps here, after its run on the host did not stand.
func (r *Runner) rerunGateStepHere(ctx context.Context, frame *frame, why string, s config.Step, t *config.Task, args []string, builtin, busy bool) error {
	return r.rerunHere(ctx, frame, why, t, busy, func() error { return r.stepHere(ctx, s, t, args, builtin) })
}

func (r *Runner) rerunHere(ctx context.Context, frame *frame, why string, t *config.Task, busy bool, run func() error) error {
	frame.remote, frame.stepHere = false, why
	frame.here = frame.stepHere
	queued := frame.queued != nil
	if err := r.enterSplit(ctx, frame.task, taskMemoryMax(t), taskMemoryHigh(t), true); err != nil {
		return err
	}
	if busy && queued && frame.queued == nil && r.gateSplit {
		r.splitFallbackAdmission = true
	}
	split := r.gateSplit
	r.gateSplit = false
	defer func() { r.gateSplit = split }()
	return run()
}

func (r *Runner) chooseGateStepPlacement(ctx context.Context, s config.Step, t *config.Task, taskName string, builtin bool) (bool, string, bool, error) {
	remoteBroken := false
	remote, reason, err := r.chooseHeavyPlacement(ctx, taskName, taskMemoryMax(t), taskMemoryHigh(t), func() (bool, string, error) {
		remote, reason, err := r.gateStepPlacement(s, t, taskName, builtin)
		if remote && r.remoteDown != "" {
			remoteBroken = true
			return false, r.remoteHeavy.Host + " path broken: " + r.remoteDown, err
		}
		if remote && err == nil {
			if why := r.hostTestDBDown(ctx, t); why != "" {
				return false, why, ctx.Err()
			}
			// Before the rush wait: a host step waits as any host step. A
			// failed host step queues here again in rerunGateStepHere.
			err = r.leaveSplitForHost()
		}
		return remote, reason, err
	})
	return remote, reason, remoteBroken, err
}

// stepHere runs the gate's step s on this machine, its {threads} filled
// with this machine's threads, after its host's path broke.
func (r *Runner) stepHere(ctx context.Context, s config.Step, t *config.Task, args []string, builtin bool) error {
	currentFrame := r.frames[len(r.frames)-1]
	previousHostWroteKey := currentFrame.hostWroteKey
	currentFrame.hostWroteKey = r.hostWroteKey(s, t)
	defer func() { currentFrame.hostWroteKey = previousHostWroteKey }()
	s, threads, err := r.threads(s, t)
	if err != nil {
		return err
	}
	return r.step(ctx, s, t, args, threads, builtin)
}

// step runs s, its {threads} already filled unless the gate splits; threads is the thread count a
// heavy task passes as GRAFT_THREADS.
func (r *Runner) step(ctx context.Context, s config.Step, t *config.Task, args []string, threads string, builtin bool) (err error) {
	currentFrame := r.frames[len(r.frames)-1]
	previousHostWroteKey := currentFrame.hostWroteKey
	if currentFrame.hostWroteKey == "" {
		currentFrame.hostWroteKey = r.hostWroteKey(s, t)
	}
	defer func() { currentFrame.hostWroteKey = previousHostWroteKey }()
	if s.Task == "" && r.gateSplit {
		var finish func(error) error
		if s, threads, finish, err = r.placeGateStep(ctx, s, t, args, builtin); err != nil {
			return err
		}
		defer func() { err = finish(err) }()
	}
	return r.placedStep(ctx, s, t, args, threads, builtin)
}

// placedStep runs s where it was placed, its {threads} filled.
func (r *Runner) placedStep(ctx context.Context, s config.Step, t *config.Task, args []string, threads string, builtin bool) (result error) {
	if s.Task != "" {
		r.reportNestedGateReason(s, t)
		// An inline task, like an external graft, needs its own admission
		// when the outer one was only for a single test.
		if r.frames[len(r.frames)-1].rerunPriority {
			outer := r.heavy
			r.heavy = 0
			defer func() { r.heavy = outer }()
		}
		return r.run(ctx, s.Task, nil)
	}
	if s.Install != nil {
		r.observeStepReport(nil, stepReport{})
		return r.install(ctx, s, t)
	}
	if s.ServiceAction != "" {
		if r.Service == nil {
			return errors.New("service steps are not available here")
		}
		r.observeStepReport(nil, stepReport{})
		return r.Service(ctx, s.ServiceAction, s.ServiceName)
	}
	if slices.Contains(s.Argv, goSkipsPlaceholder) {
		argv, cleanup, err := r.fillGoSkips(s.Argv)
		if err != nil {
			return err
		}
		defer cleanup()
		s.Argv = argv
	}
	return r.commandStep(ctx, s, t, args, threads, builtin)
}

// fillGoSkips is argv with the test skips of the go test step before this
// inline task in a file, which cleanup removes.
func (r *Runner) fillGoSkips(argv []string) (filled []string, cleanup func(), err error) {
	if len(r.frames) < 2 || r.onHost() {
		return nil, nil, fmt.Errorf("%s needs a local inline task after a go test step", goSkipsPlaceholder)
	}
	parent := r.frames[len(r.frames)-2]
	if parent.goSkips == nil {
		return nil, nil, fmt.Errorf("%s: no complete go test report in task %s", goSkipsPlaceholder, parent.task)
	}
	data, err := json.Marshal(parent.goSkips)
	if err != nil {
		return nil, nil, fmt.Errorf("encoding test skips: %w", err)
	}
	dir, err := os.MkdirTemp("", "graft-skips-")
	if err != nil {
		return nil, nil, fmt.Errorf("creating test skips file directory: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(dir) } //nolint:ignored-error // Temporary file cleanup must not change the step's result.
	path := filepath.Join(dir, "skips.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("writing test skips: %w", err)
	}
	filled = slices.Clone(argv)
	for i, word := range filled {
		if word == goSkipsPlaceholder {
			filled[i] = path
		}
	}
	return filled, cleanup, nil
}

// onHost reports whether the innermost task runs on remote_heavy's host.
func (r *Runner) onHost() bool {
	return len(r.frames) > 0 && r.frames[len(r.frames)-1].remote
}

// commandStep runs the command of s, on the host for a task placed there.
func (r *Runner) commandStep(ctx context.Context, s config.Step, t *config.Task, args []string, threads string, builtin bool) (result error) {
	var report string
	if reportFile(t) {
		dir, err := os.MkdirTemp("", "graft-tests-")
		if err != nil {
			return fmt.Errorf("a directory for the test report: %w", err)
		}
		defer os.RemoveAll(dir)
		report = filepath.Join(dir, "report.json")
		if r.onHost() {
			report = hostReportPath()
		}
	}
	vars, env, err := r.stepEnv(ctx, t, report, threads)
	if err != nil {
		return err
	}
	if inInstall, _ := ctx.Value(installTreeContextKey{}).(bool); inInstall && runsRelease(s) {
		// The install raised the modules already. A second raise, over a
		// version published meanwhile, would move HEAD off the checked commit.
		env = append(env, ModulesHoldEnv+"=1")
	}
	if r.stepLightParent() != "" {
		marker, cleanup, err := newRefusalMarker()
		if err != nil {
			r.warnRefusalMarker(err)
		} else {
			defer cleanup()
			env = append(env, RefusalMarkerEnv+"="+marker)
			defer r.markHeavyRefusal(marker, &result)
		}
	}
	r.goFixStep = builtin && isBuiltinGoFixDiff(s)
	defer func() { r.goFixStep = false }()
	argv, words, env, err := r.stepCommand(ctx, s, t, args, vars, env)
	if err != nil {
		return err
	}
	prepare := func(argv []string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = r.taskDir(t)
		cmd.Env = env
		local := !r.onHost()
		if r.goFixStep {
			goFixCommand(cmd, local)
		}
		r.stopLocalCommand(cmd, local)
		if !local {
			cmd = r.remoteCmd(ctx, cmd, t, vars, threads)
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = r.Stdin, r.Stdout, r.Stderr
		return cmd
	}
	trimmed, err := r.builtinTrimPath(ctx, s, t, builtin, words, env)
	if err != nil {
		return err
	}
	if trimmed != nil {
		return r.builtinTrimmedGoStep(ctx, s, trimmed, words, prepare)
	}
	cmd := prepare(argv)
	r.noteTestSelection(t.Tests, words, cmd)
	priorResults := r.snapshotFrameResults()
	cmd, err = r.runQueued(ctx, cmd, priorResults, func(attempt *exec.Cmd) error {
		return r.attemptStep(ctx, attempt, s, t, words, report)
	})
	err = r.noteHostWrites(cmd, s.Source, t, err)
	if r.retryingHostGit && err != nil && cmd.Process == nil {
		r.remoteBrokenReason = "run could not start: " + err.Error()
	}
	if retried, retryErr := r.retryHostGit(s.Source, err, priorResults, func() error {
		return r.placedStep(ctx, s, t, args, threads, builtin)
	}); retried {
		return retryErr
	}
	return err
}

// stepCommand is the command line of s with the task's args, its words, which
// tell what a shell line runs, and the env it runs with.
func (r *Runner) stepCommand(ctx context.Context, s config.Step, t *config.Task, args []string, vars map[string]string, env []string) (argv, words, stepEnv []string, err error) {
	if t.Tests == config.TestsJest {
		args = jestArgs(s, args, r.Root)
	}
	if s.Shell != "" {
		line, err := envs.ShellArgs(s.Shell, args, nil)
		if err != nil {
			return nil, nil, nil, err
		}
		return []string{"sh", "-c", line}, strings.Fields(line), env, nil
	}
	argv, err = r.argv(s, t, args, vars)
	if err != nil {
		return nil, nil, nil, err
	}
	if r.goChecks != nil {
		argv = append(argv, r.goChecks.dirs...)
	}
	argv, env, err = trimRun(ctx, r.taskDir(t), argv, env, r.onHost())
	return argv, argv, env, err
}

// attemptStep runs cmd, s here or on the host, and reads the tests it reports.
func (r *Runner) attemptStep(ctx context.Context, cmd *exec.Cmd, s config.Step, t *config.Task, words []string, report string) error {
	var remoteStderr bytes.Buffer
	var err error
	switch t.Tests {
	case config.TestsGo:
		return r.goTestStep(ctx, cmd, s.Source, t.Tests, words, s.Shell == "" && isDirectGoTest(words), &remoteStderr)
	case config.TestsJest, config.TestsPlaywright:
		err = r.reportFileStep(ctx, cmd, s.Source, t.Tests, report, &remoteStderr)
	default:
		if r.goChecks != nil {
			err = r.measureGoChecks(ctx, cmd, s.Source, &remoteStderr)
		} else {
			_, err = r.measureWithCapture(ctx, cmd, s.Source, true, &remoteStderr)
		}
		r.observeStepReport(cmd, stepReport{})
	}
	r.noteBrokenRemote(ctx, cmd, err, remoteStderr.String())
	return err
}

func newRefusalMarker() (string, func(), error) {
	tmp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", nil, fmt.Errorf("resolving temporary directory: %w", err)
	}
	dir, err := os.MkdirTemp(tmp, "graft-refusal-")
	if err != nil {
		return "", nil, fmt.Errorf("creating refusal marker directory: %w", err)
	}
	return filepath.Join(dir, "refused"), func() { _ = os.RemoveAll(dir) }, nil //nolint:ignored-error // Temporary marker cleanup must not change the task result.
}

func (r *Runner) warnRefusalMarker(err error) {
	r.refusalMarkerWarning.Do(func() {
		fmt.Fprintf(r.Stderr, "graft: refusal marker unavailable; nested refusals may be reported as ordinary failures: %v\n", err)
	})
}

// retryHostGit retries a host step that lacked Git metadata through run_git.
// The retry is the step's result, including when it fails.
type frameResult struct {
	frame  *frame
	exit   int
	reason string
}

func (r *Runner) snapshotFrameResults() []frameResult {
	results := make([]frameResult, 0, len(r.frames))
	for _, f := range r.frames {
		results = append(results, frameResult{frame: f, exit: f.exit, reason: f.reason})
	}
	return results
}

func restoreFrameResults(prior []frameResult) {
	for _, result := range prior {
		result.frame.exit, result.frame.reason = result.exit, result.reason
	}
}

func (r *Runner) retryHostGit(source string, err error, prior []frameResult, retry func() error) (bool, error) {
	if r.retryingHostGit || r.remoteHeavy == nil || len(r.remoteHeavy.RunGit) == 0 ||
		!r.remoteHostWriteRetryAllowed(err) || !strings.HasPrefix(r.hostWrote.why, WhyHostGit) {
		return false, err
	}
	if r.NoTree {
		fmt.Fprintf(r.Stderr, "graft: repeating step here because its tree has no Git repository: %s\n", source)
	} else {
		fmt.Fprintf(r.Stderr, "graft: repeating step via run_git because it used Git on the host: %s\n", source)
	}
	r.hostWrote = hostWrote{}
	r.remoteBrokenReason = ""
	restoreFrameResults(prior)
	var remoteFrames []bool
	if r.NoTree {
		remoteFrames = make([]bool, len(r.frames))
		for i, f := range r.frames {
			remoteFrames[i] = f.remote
			f.remote = false
		}
		defer func() {
			for i, f := range r.frames {
				f.remote = remoteFrames[i]
			}
		}()
	}
	r.retryingHostGit = true
	defer func() { r.retryingHostGit = false }()
	retryErr := retry()
	r.rememberHostGitRetry(source)
	return true, retryErr
}

func (r *Runner) remoteHostWriteRetryAllowed(err error) bool {
	return errors.Is(err, errHostWrote) && !r.remoteStatusBlocksFallback
}

// builtinTrimPath adds -trimpath to the local built-in vet and go fix diff
// gate steps, unless Go's resolved GOFLAGS or the command line already names
// it. remote_heavy's host gets neither this environment nor known tree paths.
func (r *Runner) builtinTrimPath(ctx context.Context, s config.Step, t *config.Task, builtin bool, argv, env []string) ([]string, error) {
	if !builtin || t.Tests != "" || s.Shell != "" || r.frames[len(r.frames)-1].remote || (!isBuiltinGoVet(s) && !isBuiltinGoFixDiff(s)) {
		return nil, nil
	}
	flagsText, err := resolveGoFlags(ctx, r.taskDir(t), env)
	if err != nil {
		return nil, fmt.Errorf("%s -trimpath: reading GOFLAGS: %w", argv[1], err)
	}
	flags, err := splitGoFlags(flagsText)
	if err != nil {
		return nil, fmt.Errorf("%s -trimpath: parsing GOFLAGS: %w", argv[1], err)
	}
	trimmed := addTrimPath(argv, flags, []string{"vet", "fix"})
	if len(trimmed) == len(argv) {
		return nil, nil
	}
	return trimmed, nil
}

func (r *Runner) builtinTrimmedGoStep(ctx context.Context, s config.Step, trimmed, argv []string, command func([]string) *exec.Cmd) error {
	if isBuiltinGoVet(s) {
		return r.builtinVetStep(ctx, s.Source, trimmed, argv, command)
	}
	return r.builtinGoFixStep(ctx, s.Source, trimmed, argv, command)
}

// vetRerunNotice is the line a reported trimmed vet is rerun with.
const vetRerunNotice = "graft: go vet reported; rerun without -trimpath for this tree's paths"

// builtinVetStep runs the gate's built-in go vet first as trimmed, which
// shares the build cache between the work trees of a repository but can
// replay what another tree cached, with that tree's paths. That run is a
// probe: its output, graft's lines included, and its stats record are held.
// A vet that reported, that exited by itself non-zero or printed anything,
// runs again as argv, on the same machine, and the step is that run: its
// output, its exit, its reason, the CPU of both; either run not starting is
// the step's failure, recorded with the cost of what ran. A clean vet prints
// nothing, so it shows no paths; a probe that did not finish by itself
// (cancelled, stopped by a signal, not started) or during which the kernel
// killed processes of the heavy scope is not rerun either: the probe's output
// and record stand for the step, which a memory failure fails.
func (r *Runner) builtinVetStep(ctx context.Context, source string, trimmed, argv []string, command func([]string) *exec.Cmd) error {
	return r.builtinTrimmedStep(ctx, source, trimmed, argv, command, vetRerunNotice,
		func(ctx context.Context, cmd *exec.Cmd, printed bool, err error) bool {
			return vetReported(ctx, cmd, printed)
		})
}

const goFixRerunNotice = "graft: go fix -diff reported; rerun without -trimpath for this tree's paths"

func (r *Runner) builtinGoFixStep(ctx context.Context, source string, trimmed, argv []string, command func([]string) *exec.Cmd) error {
	return r.builtinTrimmedStep(ctx, source, trimmed, argv, command, goFixRerunNotice,
		func(_ context.Context, _ *exec.Cmd, printed bool, err error) bool { return printed || err != nil })
}

func (r *Runner) builtinTrimmedStep(ctx context.Context, source string, trimmed, argv []string, command func([]string) *exec.Cmd, notice string, rerun func(context.Context, *exec.Cmd, bool, error) bool) error {
	probe := &vetProbe{}
	findings := r.gateFindings
	stdout, stderr := r.Stdout, r.Stderr
	r.Stdout, r.Stderr = probe.stream(false, false), probe.stream(true, false)
	held := r.holdRecords()
	cmd := command(trimmed)
	cmd.Stdout, cmd.Stderr = probe.stream(false, true), probe.stream(true, true)
	_, err := r.measureWithCapture(ctx, cmd, source, true, nil)
	r.Stdout, r.Stderr = stdout, stderr
	first := held()
	if len(first) == 0 && cmd.ProcessState == nil && err != nil {
		// It did not start: the step is that failure, recorded as a rerun
		// that does not start is.
		first = []heldRecord{{source: source, code: stepExit(err), reason: err.Error()}}
	}
	if isMemoryFailure(err) || !rerun(ctx, cmd, probe.reported(), err) {
		for i := range first {
			rec := &first[i]
			r.recordStep(rec.source, rec.use, rec.code, rec.reason, rec.builtin...)
		}
		return errors.Join(err, probe.replay(stdout, stderr))
	}
	fmt.Fprintln(stderr, notice)
	r.gateFindings = findings
	held = r.holdRecords()
	cmd = command(argv)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	_, err = r.measureWithCapture(ctx, cmd, source, true, nil)
	again := held()
	if len(again) == 0 && len(first) > 0 {
		// The rerun did not start: the step is that failure, its cost the
		// trimmed run's.
		again = []heldRecord{{source: source, code: stepExit(err), reason: err.Error(), builtin: first[len(first)-1].builtin}}
	}
	for i := range again {
		rec := &again[i]
		if i == len(again)-1 {
			parts := make([]stats.Usage, 0, len(first)+1)
			for j := range first {
				parts = append(parts, first[j].use)
			}
			rec.use = stats.SequentialUsage(append(parts, rec.use))
		}
		r.recordStep(rec.source, rec.use, rec.code, rec.reason, rec.builtin...)
	}
	return err
}

// vetReported tells whether a finished vet run reported: it exited by itself,
// its context still live, with a non-zero status or after printing.
func vetReported(ctx context.Context, cmd *exec.Cmd, printed bool) bool {
	if ctx.Err() != nil || cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
		return false
	}
	return cmd.ProcessState.ExitCode() != 0 || printed
}

// heldRecord is a step record recordStep held back.
type heldRecord struct {
	source  string
	use     stats.Usage
	code    int
	reason  string
	builtin []bool
}

// holdRecords makes recordStep hold the step records it gets, touching
// neither the frames nor the stats, until the returned func, which gives
// them back and ends the hold.
func (r *Runner) holdRecords() func() []heldRecord {
	held := &[]heldRecord{}
	r.heldRecords = held
	return func() []heldRecord {
		r.heldRecords = nil
		return *held
	}
}

// vetProbeLimit bounds the output of a probe vet graft holds, as tailCapture
// bounds a step's reason.
const vetProbeLimit = 64 << 10

// vetProbe holds the output of a probe vet run in the order it came, the
// latest vetProbeLimit bytes of it.
type vetProbe struct {
	mu      sync.Mutex
	chunks  []vetChunk
	size    int
	dropped int
	printed bool
}

type vetChunk struct {
	stderr bool
	data   []byte
}

type vetStream struct {
	probe           *vetProbe
	stderr, process bool
}

// stream is a writer into the probe: stderr's or stdout's, the process's own
// or graft's.
func (p *vetProbe) stream(stderr, process bool) io.Writer {
	return vetStream{probe: p, stderr: stderr, process: process}
}

func (w vetStream) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	p := w.probe
	p.mu.Lock()
	defer p.mu.Unlock()
	if w.process {
		p.printed = true
	}
	p.chunks = append(p.chunks, vetChunk{stderr: w.stderr, data: bytes.Clone(b)})
	p.size += len(b)
	for p.size > vetProbeLimit && len(p.chunks) > 0 {
		over := p.size - vetProbeLimit
		head := &p.chunks[0]
		if len(head.data) <= over {
			p.size -= len(head.data)
			p.dropped += len(head.data)
			p.chunks = p.chunks[1:]
			continue
		}
		head.data = head.data[over:]
		p.size -= over
		p.dropped += over
	}
	return len(b), nil
}

func (p *vetProbe) reported() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.printed
}

// replay writes the held output to stdout and stderr, saying first how much
// of its start the limit dropped.
func (p *vetProbe) replay(stdout, stderr io.Writer) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	if p.dropped > 0 {
		_, err := fmt.Fprintf(stderr, "graft: go vet: the first %d bytes of its output were dropped\n", p.dropped)
		errs = append(errs, err)
	}
	for _, c := range p.chunks {
		w := stdout
		if c.stderr {
			w = stderr
		}
		_, err := w.Write(c.data)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// stepEnv is the variables and the environment of a step of t, threads its
// heavy thread count.
func (r *Runner) stepEnv(ctx context.Context, t *config.Task, report, threads string) (map[string]string, []string, error) {
	vars, err := r.vars(ctx, t, report)
	if err != nil {
		return nil, nil, err
	}
	env, own, err := r.env(t, vars)
	if err != nil {
		return nil, nil, err
	}
	env, err = r.heavyEnv(env, own, t, threads)
	if len(r.frames) > 0 && r.frames[0].rerun != nil {
		env = append(env, rerunWatchEnv+"="+r.frames[0].rerun.watch)
	}
	if parent := r.stepLightParent(); err == nil && parent != "" {
		env = append(env, LightParentEnv+"="+parent)
	}
	return vars, env, err
}

// stepLightParent names the light task whose steps get LightParentEnv, or "".
func (r *Runner) stepLightParent() string {
	if len(r.frames) == 0 || r.heavy != 0 || r.awaitsOuter() || r.frames[0].heavy || os.Getenv(AdmittedEnv) != "" || os.Getenv(GateBaseEnv) != "" {
		return ""
	}
	// Heavy work started by a step of a task that awaits another machine
	// queues for itself.
	if parent := r.frames[0].task; parent != "deploy" && !r.awaits(parent) {
		return parent
	}
	return ""
}

// stepFailure names the failing step while preserving a nested refusal.
func (r *Runner) stepFailure(name string, s config.Step, err error) error {
	return fmt.Errorf("task %s failed at %q: %w", name, s.Source, err)
}

func (r *Runner) reportNestedGateReason(s config.Step, t *config.Task) {
	if !r.gateSplit || !remoteVouched(t) || len(r.frames) == 0 {
		return
	}
	_, reason := r.remoteGateVouchedStep(s, t)
	if reason == "" {
		return
	}
	task := r.frames[len(r.frames)-1].task
	r.reportGateReason(task, fmt.Sprintf("graft: %s: %s", task, reason))
}

// checkRunWords hands the report the go test command line as go reads it:
// the flags of GOFLAGS (the environment's, or go env -w's) before its own
// words, which override them.
func (r *Runner) checkRunWords(report *testreport.GoTest, cmd *exec.Cmd, words []string) {
	value, err := r.stepGoflags(cmd, words)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: reading GOFLAGS for the -run check: %v; -run not checked\n", err)
		return
	}
	goflags := strings.Fields(value)
	// go takes each GOFLAGS field as a flag of its own, and one without = as
	// a switch set to true (-modcacherw): written so, it cannot take the next
	// field as its value here. A field that is no flag (text a wrapper of go
	// printed) leaves the step unchecked.
	for i, field := range goflags {
		if !strings.HasPrefix(field, "-") {
			return
		}
		if !strings.Contains(field, "=") {
			goflags[i] = field + "=true"
		}
	}
	at := goTestAt(words)
	if at < 0 {
		return // a wrapper's own words are no go test flags
	}
	line := append([]string{"go", "test"}, goflags...)
	report.CheckRunWords(append(line, words[at+1:]...))
}

// stepGoflags is the GOFLAGS go reads for the step. On the remote_heavy host it
// is what the step is sent with: asking the host would cost a second trip
// through its run, and a value of the host's own that changes what runs is not
// a setup a host for these steps has.
func (r *Runner) stepGoflags(cmd *exec.Cmd, words []string) (string, error) {
	if r.frames[len(r.frames)-1].remote {
		sent := cmd.Args[:max(len(cmd.Args)-len(words), 0)]
		for _, word := range slices.Backward(sent) {
			if value, ok := strings.CutPrefix(word, "GOFLAGS="); ok {
				return value, nil
			}
		}
		return "", nil
	}
	_, chdir := goSubcommand(words)
	goenv := exec.Command("go", "env", "GOFLAGS")
	goenv.Env, goenv.Dir = asksGo(cmd.Environ()), goDir(cmd.Dir, chdir)
	out, err := goenv.Output()
	return string(out), err
}

// goTestAt is the place of the word test in argv, a go test command by its
// own words, go -C dir test included; -1 for any other command.
func goTestAt(argv []string) int {
	if at, _ := goSubcommand(argv); at > 0 && argv[at] == "test" {
		return at
	}
	return -1
}

func isDirectGoTest(argv []string) bool {
	return runsGoTest(argv, envs.QuoteArgs(argv))
}

func isDirectGoTestText(text string) bool {
	return runsGoTest(strings.Fields(text), text)
}

// runsGoTest tells whether a command is a go test: by its words, or by its text
// when a wrapper or a shell runs it.
func runsGoTest(words []string, text string) bool {
	if goTestAt(words) > 0 {
		return true
	}
	calls, err := shellcmd.Calls(text)
	return err == nil && callsIncludeGoTest(calls)
}

func callsIncludeGoTest(calls []shellcmd.Call) bool {
	for i := range calls {
		call := &calls[i]
		if goTestAt(append([]string{call.Name}, call.Args...)) > 0 {
			return true
		}
	}
	return false
}

func (r *Runner) noteBrokenRemote(ctx context.Context, cmd *exec.Cmd, err error, stderr string) {
	if ctx.Err() != nil {
		return // the stop ended the client, not the path
	}
	if result, present := r.remoteStatuses[cmd]; present {
		if result.valid && !result.status.Started {
			r.remoteBrokenReason = refusalReason(result.status)
		}
		return
	}
	if err == nil || cmd.ProcessState == nil || r.remoteHeavy == nil || r.remoteHeavy.BrokenExit == 0 || len(r.frames) == 0 || !r.frames[len(r.frames)-1].remote {
		return
	}
	code := cmd.ProcessState.ExitCode()
	if code != r.remoteHeavy.BrokenExit {
		return
	}
	reason := fmt.Sprintf("run exited %d", code)
	if line := lastLine(stderr); line != "" {
		reason += ": " + line
	}
	r.remoteBrokenReason = reason
}

// fallbackBrokenRemote, after the running task or exec was sent to the
// host, the user's or the project's, and run told the path broke, says
// so, journals it and takes the heavy queue here; fallback is false when
// nothing broke.
func (r *Runner) fallbackBrokenRemote(ctx context.Context, name, memoryMax, memoryHigh string) (func() error, bool, error) {
	if len(r.frames) == 0 || !r.frames[len(r.frames)-1].remote {
		return nil, false, nil
	}
	if r.remoteStatusBlocksFallback && r.remoteBrokenReason == "" {
		r.remoteStatusBlocksFallback = false
		return nil, false, nil
	}
	if r.remoteBrokenReason == "" {
		return r.fallbackHostWrote(ctx, name, memoryMax, memoryHigh)
	}
	reason := r.remoteBrokenReason
	r.remoteBrokenReason = ""
	if r.frames[len(r.frames)-1].remoteStarted {
		r.remoteStatusBlocksFallback = false
		return nil, false, nil
	}
	r.remoteStatusBlocksFallback = false
	label := "path broken"
	if reason == "queue_timeout" {
		label = "busy"
	}
	fmt.Fprintf(r.Stderr, "graft: %s: %s %s: %s, running here\n", name, r.remoteHeavy.Host, label, reason)
	if err := r.journalFallback(r.frames[len(r.frames)-1], reason); err != nil {
		return nil, true, err
	}
	top := r.frames[len(r.frames)-1]
	top.remote, top.here = false, r.remoteHeavy.Host+" "+label+": "+reason
	leave, err := r.enterHeavy(ctx, name, memoryMax, memoryHigh)
	return leave, true, err
}

// fallbackHostWrote, after a step of the running task or exec wrote files
// on the host, says so and takes the heavy queue here; fallback is false
// when no step did.
func (r *Runner) fallbackHostWrote(ctx context.Context, name, memoryMax, memoryHigh string) (func() error, bool, error) {
	hw, line := r.takeHostWrote(name)
	if hw.why == "" {
		return nil, false, nil
	}
	fmt.Fprintln(r.Stderr, line)
	top := r.frames[len(r.frames)-1]
	top.remote, top.here = false, hw.why
	leave, err := r.enterHeavy(ctx, name, memoryMax, memoryHigh)
	return leave, true, err
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) == 0 {
		return ""
	}
	return strings.TrimSpace(lines[len(lines)-1])
}

// reportFile tells whether the task's steps write a test report to the file
// in GRAFT_TEST_REPORT.
func reportFile(t *config.Task) bool {
	return t.Tests == config.TestsJest || t.Tests == config.TestsPlaywright
}

// reportFileStep runs a step whose test runner writes its JSON report to
// path, the file in GRAFT_TEST_REPORT, then records the tests in it; the
// failed tests in it are the step's reason, the runner's closing lines say
// less.
func (r *Runner) reportFileStep(ctx context.Context, cmd *exec.Cmd, source, runner, path string, remoteStderr *bytes.Buffer) error {
	if w := r.hostLists[cmd]; w != nil && w.report != nil {
		return r.hostReportStep(ctx, cmd, source, w.report, remoteStderr)
	}
	tree := r.treeID()
	var (
		runs []stats.PackageRun
		rerr error
		once sync.Once
	)
	read := func() { runs, rerr = readTestReport(path, runner, cmd.Dir) }
	reason := func() string {
		once.Do(read)
		return testreport.FailureReason(runs)
	}
	use, err := r.measureWithReason(ctx, cmd, source, true, true, remoteStderr, reason, nil, true)
	once.Do(read)
	r.observeStepReport(cmd, stepReport{file: path, readErr: rerr})
	switch {
	case errors.Is(rerr, os.ErrNotExist):
		if strings.Contains(source, runner) {
			fmt.Fprintf(r.Stderr, "graft: %s: the task has tests: %s, but the step wrote no report to %s; see README, Tasks\n", r.frames[len(r.frames)-1].task, runner, config.TestReportEnv)
		}
		return err
	case rerr != nil:
		fmt.Fprintf(r.Stderr, "graft: %v\n", rerr)
		return err
	}
	r.recordTests(runs, runs, tree, runner, use)
	return err
}

// readTestReport reads the JSON report a jest or playwright step wrote to path.
func readTestReport(path, runner, dir string) ([]stats.PackageRun, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the %s report: %w", runner, err)
	}
	var runs []stats.PackageRun
	if runner == config.TestsJest {
		runs, err = testreport.ParseJest(data, dir)
	} else {
		runs, err = testreport.ParsePlaywright(data)
	}
	if err != nil {
		return nil, fmt.Errorf("the %s report is not recorded: %w", runner, err)
	}
	return runs, nil
}

// verboseGoTest tells whether the command asks go test for -v: the report
// then prints every line, as go test -v would.
func verboseGoTest(words []string) bool {
	return slices.ContainsFunc(words, func(w string) bool {
		flag, ok := strings.CutPrefix(w, "-")
		flag = strings.TrimPrefix(flag, "-")
		return ok && (flag == "v" || flag == "v=true" || flag == "test.v" || flag == "test.v=true")
	})
}

// treeID identifies the work tree a tests step runs on; "" when the stats
// are off or the tree cannot be read, which the flaky report then skips.
func (r *Runner) treeID() string {
	return r.treeIDWithOverlay(nil, nil, "")
}

// treeIDWithOverlay identifies a go test run, including files supplied by its
// overlay. With no overlay, it returns the work tree ID unchanged.
func (r *Runner) treeIDWithOverlay(words, env []string, dir string) string {
	if r.Stats == nil {
		return ""
	}
	id, err := r.goTestTreeID(words, env, dir)
	if err == nil {
		return id
	}
	r.Stats.Warn(err)
	return ""
}

func (r *Runner) goTestTreeID(words, env []string, dir string) (string, error) {
	repo, err := r.repo()
	if err != nil {
		return "", fmt.Errorf("identifying the work tree of the tests: %w", err)
	}
	id, err := repo.WorkTreeID()
	if err != nil {
		return "", fmt.Errorf("identifying the work tree of the tests: %w", err)
	}
	overlay, found, err := goTestOverlay(words, env, dir)
	if err != nil {
		return "", fmt.Errorf("reading the go test overlay: %w", err)
	}
	if !found {
		return id, nil
	}
	return overlayTreeID(id, overlay), nil
}

// overlayTreeID is the tree id of a run whose overlay replaces files of the
// work tree id: the overlay's paths and the contents it puts there.
func overlayTreeID(id string, overlay []overlayFile) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00", id)
	for _, item := range overlay {
		if item.deleted {
			fmt.Fprintf(h, "%d:%sD", len(item.path), item.path)
			continue
		}
		fmt.Fprintf(h, "%d:%sF%d:%s", len(item.path), item.path, len(item.content), item.content)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

type overlayFile struct {
	path, content string
	deleted       bool
}

// goTestOverlay reads the overlay named by the go test flags or GOFLAGS: a
// flag on the command line wins over GOFLAGS, as with go, and the words after
// -args go to the test binary. A nil env is the inherited environment.
func goTestOverlay(words, env []string, dir string) ([]overlayFile, bool, error) {
	flags, err := goFlags(env, dir)
	if err != nil {
		return nil, false, err
	}
	if i := slices.Index(words, "-args"); i >= 0 {
		words = words[:i]
	}
	args := slices.Concat(strings.Fields(flags), words)
	var name string
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w == "--overlay" || w == "-overlay" {
			if i+1 == len(args) {
				return nil, true, fmt.Errorf("-overlay has no value")
			}
			i++
			name = args[i]
		} else if v, ok := strings.CutPrefix(w, "-overlay="); ok {
			name = v
		} else if v, ok := strings.CutPrefix(w, "--overlay="); ok {
			name = v
		}
	}
	if name == "" {
		return nil, false, nil
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(dir, name)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, true, fmt.Errorf("reading %s: %w", name, err)
	}
	var doc struct {
		Replace map[string]string `json:"Replace"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, true, fmt.Errorf("parsing %s: %w", name, err)
	}
	keys := slices.Sorted(maps.Keys(doc.Replace))
	files := make([]overlayFile, 0, len(keys))
	for _, original := range keys {
		replacement := doc.Replace[original]
		content := ""
		if replacement != "" {
			p := replacement
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return nil, true, fmt.Errorf("reading replacement %s: %w", p, err)
			}
			content = string(b)
		}
		files = append(files, overlayFile{path: original, content: content, deleted: replacement == ""})
	}
	return files, true, nil
}

// recordTests writes the package runs of a tests step to the tests file.
func (r *Runner) recordTests(runs, checks []stats.PackageRun, tree, runner string, use stats.Usage) {
	if len(r.frames) == 0 {
		return
	}
	if check := r.frames[len(r.frames)-1].check; check != nil {
		check.report(runner, checks)
	}
	if r.Stats == nil {
		return
	}
	for i := range runs {
		run := &runs[i]
		run.Project, run.Task, run.Top = r.project(), r.frames[len(r.frames)-1].task, r.top(r.frames[0].task)
		run.Tree, run.Runner = tree, runner
		run.LoadStart, run.LoadMax = use.Loads()
		r.Stats.WriteTests(*run)
	}
}

// top is what the tasks run under: the runner's Top, or the outermost task.
func (r *Runner) top(outermost string) string {
	if r.Top != "" {
		return r.Top
	}
	return outermost
}

// ExecTask names in the stats a command run by graft exec.
const ExecTask = "exec"

// graftCommand tells whether argv runs graft itself.
func graftCommand(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	base := filepath.Base(argv[0])
	return base == "graft" || strings.EqualFold(base, "graft.exe")
}

// prepareExec places a heavy exec and admits it when it stays here; the
// function it returns, nil when there is nothing to release, releases it.
func (r *Runner) prepareExec(ctx context.Context, f *frame, t *config.Task, dir string, heavy bool) (func() error, error) {
	if !heavy {
		return nil, nil
	}
	f.heavy = true
	remembered := ""
	if len(t.Run) == 1 {
		remembered = r.hostWroteBefore(t.Run[0], t)
		if remembered != "" {
			fmt.Fprintf(r.Stderr, "graft: %s: %s\n", ExecTask, remembered)
		}
	}
	remote, here, err := r.chooseHeavyPlacement(ctx, ExecTask, r.ExecMemoryMax, r.ExecMemoryHigh, func() (bool, string, error) {
		if remembered != "" {
			return false, remembered, nil
		}
		return r.placeHeavy(ctx, ExecTask, t, dir, nil)
	})
	if err != nil {
		return nil, err
	}
	f.remote, f.here = remote, here
	if remote {
		return nil, nil
	}
	if len(t.Run) == 1 {
		f.argv = t.Run[0].Argv
		sent, sentErr := workerTicket(t.Run[0].Argv)
		if sentErr != nil {
			fmt.Fprintln(r.Stderr, "graft: worker admission unlinked:", sentErr)
		}
		if sent != nil {
			f.placement.local, f.worker = sent.key, sent
		}
	}
	return r.enterHeavy(ctx, ExecTask, r.ExecMemoryMax, r.ExecMemoryHigh)
}

// execCommand builds the command of an exec, on the host when remote;
// innerGraft marks a graft started by a heavy exec to admit its task itself.
func (r *Runner) execCommand(ctx context.Context, dir string, argv []string, t *config.Task, source string, remote, innerGraft bool) (*exec.Cmd, error) {
	s, threads, err := r.threads(config.Step{Argv: argv, Source: source}, t)
	if err != nil {
		return nil, err
	}
	var vars map[string]string
	if t.TestDB && !remote {
		vars = map[string]string{}
		if err := r.testDBVar(ctx, vars); err != nil {
			return nil, err
		}
	}
	env, own, err := r.env(t, vars)
	if err != nil {
		return nil, err
	}
	if env, err = r.heavyEnv(env, own, t, threads); err != nil {
		return nil, err
	}
	if !innerGraft && len(r.frames) > 0 && r.heavy == 0 && !r.frames[0].heavy && !r.HeavyRefusalBypassed() {
		env = append(env, LightParentEnv+"="+r.frames[0].task)
	}
	// A light exec's marker goes to its command even where this graft may
	// run heavy work itself: a nested graft that runs without those markers
	// may still refuse, and only the marker tells that refusal from the
	// command's own 75.
	if marker := r.execRefusalMarker; marker != "" && !innerGraft {
		env = append(env, RefusalMarkerEnv+"="+marker)
	}
	if innerGraft {
		env = append(env, ExecHeavyEnv+"=1")
		if r.ExecMemoryMax != "" {
			env = append(env, ExecMemoryMaxEnv+"="+r.ExecMemoryMax)
		}
		if r.ExecMemoryHigh != "" {
			env = append(env, ExecMemoryHighEnv+"="+r.ExecMemoryHigh)
		}
		// BaseEnv dropped it, and an exec that leaves admission to its graft
		// is not counted heavy for heavyEnv to give it again: without it that
		// graft cannot raise the ceiling of a scope a parent graft was alone in.
		if held := os.Getenv(HeldScopeEnv); held != "" && !remote {
			env = append(env, HeldScopeEnv+"="+held)
		}
	}
	if r.HeavyRefusalAllowed {
		env = append(env, HeavyRefusalEnv+"=1")
	}
	commandArgv, env, err := trimRun(ctx, dir, s.Argv, env, remote)
	if err != nil {
		return nil, err
	}
	env = withStarted(env, execMark(t.Heavy)+execLink(dir, commandArgv), commandArgv[0])
	cmd := exec.CommandContext(ctx, commandArgv[0], commandArgv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	r.stopLocalCommand(cmd, !remote)
	if remote {
		cmd = r.remoteCmd(ctx, cmd, t, nil, threads)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r.Stdin, r.Stdout, r.Stderr
	return cmd, nil
}

// localStopGrace lets a cancelled local command clean up before its tree is killed.
var localStopGrace = proc.StopGrace

// stopLocalCommand makes a local command run under a reaper, whose orphans
// cannot reach the session manager, and stop when its context ends.
func (r *Runner) stopLocalCommand(cmd *exec.Cmd, local bool) {
	r.stopLocalCommandWithin(cmd, local, localStopGrace)
}

// readOnlyStopGrace is the grace of a command that only reads and has nothing
// to clean up: go fix -diff and go list, which run also before the queue under
// a lock other gates wait for.
const readOnlyStopGrace = time.Second

func (r *Runner) stopLocalCommandWithin(cmd *exec.Cmd, local bool, grace time.Duration) {
	if local {
		proc.Reap(cmd)
		if r.snapshot != nil {
			proc.HoldInReaper(cmd, r.snapshot.owner)
		}
		// StopOnCancel keeps the reaper alive long enough to finish stopping
		// the command tree and to preserve the command's exit status.
		proc.StopOnCancel(cmd, grace, func(err error) {
			if r.Stats != nil {
				r.Stats.Warn(fmt.Errorf("stopping command tree: %w", err))
			}
		})
	}
}

func (r *Runner) markHeavyRefusal(marker string, result *error) {
	if *result == nil {
		return
	}
	if _, err := os.Stat(marker); err == nil {
		*result = &HeavyRefusalError{Err: *result}
	} else if !errors.Is(err, os.ErrNotExist) {
		*result = errors.Join(*result, fmt.Errorf("read refusal marker: %w", err))
	}
}

// Exec runs argv in dir, a command that is not a task, recorded as the task
// exec. A heavy one queues for the machine as a heavy task does and gets
// {threads} filled and GRAFT_THREADS.
func (r *Runner) Exec(ctx context.Context, dir string, argv []string, heavy, usesTestDB bool) (err error) {
	if !heavy {
		if heavy, err = execHeavyAsked(); err != nil {
			return err
		}
	}
	if !heavy {
		marker, cleanup, markerErr := newRefusalMarker()
		if markerErr != nil {
			r.warnRefusalMarker(markerErr)
		} else {
			r.execRefusalMarker = marker
			defer cleanup()
			defer r.markHeavyRefusal(marker, &err)
		}
	}
	var spans []stats.WaitSpan
	if heavy {
		spans, err = r.waitRush(ctx, dir, ExecTask, nil)
		if err != nil {
			r.recordRushWait(ctx, spans)
			return err
		}
	}
	t := &config.Task{Heavy: heavy, TestDB: usesTestDB}
	innerGraft := graftCommand(argv)
	if heavy && !innerGraft {
		t.Run = []config.Step{{Argv: slices.Clone(argv)}}
	}
	f := r.begin(ctx, ExecTask)
	r.recordRushEntry(f, spans)
	f.program = filepath.Base(argv[0])
	if heavy && !innerGraft {
		f.hostWroteKey = r.hostWroteKey(config.Step{Argv: argv, Source: strings.Join(argv, " ")}, t)
	}
	defer func() { r.end(f, err) }()
	leave, err := r.prepareExec(ctx, f, t, dir, heavy && !innerGraft)
	if !heavy && !innerGraft && r.awaitsOuter() {
		// The refusal is lifted under a heavy task, so the command may be heavy.
		leave, err = r.enterHeavy(ctx, ExecTask, r.ExecMemoryMax, r.ExecMemoryHigh)
	}
	if err != nil {
		return err
	}
	if leave != nil {
		defer func() { err = errors.Join(err, leave()) }()
	}
	source := strings.Join(argv, " ")
	cmd, err := r.execCommand(ctx, dir, argv, t, source, f.remote, heavy && innerGraft)
	if err != nil {
		return err
	}
	// A shell can hide the output of graft exec from its own reporter.
	// Exec has no reporter of its own, so its marker always stays.
	if _, err := r.watchNestedTests(f); err != nil {
		return err
	}
	priorResults := r.snapshotFrameResults()
	cmd, err = r.runQueued(ctx, cmd, priorResults, func(attempt *exec.Cmd) error {
		var remoteStderr bytes.Buffer
		_, runErr := r.measureExec(ctx, attempt, source, &remoteStderr, f)
		r.noteBrokenRemote(ctx, attempt, runErr, remoteStderr.String())
		return runErr
	})
	err = r.noteHostWrites(cmd, source, t, err)
	if retried, retryErr := r.retryHostGit(source, err, priorResults, func() error {
		var retryStderr bytes.Buffer
		retryCmd, runErr := r.execCommand(ctx, dir, argv, t, source, f.remote, false)
		if runErr != nil {
			r.remoteBrokenReason = "run could not start: " + runErr.Error()
			return runErr
		}
		_, runErr = r.measureExec(ctx, retryCmd, source, &retryStderr, f)
		r.noteBrokenRemote(ctx, retryCmd, runErr, retryStderr.String())
		runErr = r.noteHostWrites(retryCmd, source, t, runErr)
		if runErr != nil && retryCmd.Process == nil {
			r.remoteBrokenReason = "run could not start: " + runErr.Error()
		}
		return runErr
	}); retried {
		err = retryErr
	}
	if leave, fallback, herr := r.fallbackBrokenRemote(ctx, ExecTask, r.ExecMemoryMax, r.ExecMemoryHigh); fallback {
		if herr != nil {
			return errors.Join(err, herr)
		}
		localCmd, runErr := r.execCommand(ctx, dir, argv, t, source, false, false)
		if runErr != nil {
			return errors.Join(err, runErr, leave())
		}
		_, err = r.measureExec(ctx, localCmd, source, nil, f)
		return errors.Join(commandError(localCmd, err), leave())
	}
	switch {
	case err == nil:
		return nil
	case f.remote && cmd.Process == nil:
		// remote_heavy's run did not start: no command ran.
		return fmt.Errorf("remote_heavy run: %w", err)
	}
	return commandError(cmd, err)
}

func commandError(cmd *exec.Cmd, err error) error {
	if err == nil {
		return nil
	}
	return &CommandError{Started: cmd.Process != nil, Err: err}
}

// CommandError is how the command Exec runs failed, told apart from the
// failures of graft around it.
type CommandError struct {
	// Started is false when the command could not be started.
	Started bool
	Err     error
}

func (e *CommandError) Error() string { return e.Err.Error() }

func (e *CommandError) Unwrap() error { return e.Err }

// Unit runs fn as name, a unit of work that is not a task (a deploy), and
// records it the way a task is recorded: the tasks fn runs are recorded as
// run in it, and Measure records its steps.
func (r *Runner) Unit(ctx context.Context, name string, fn func() error) (err error) {
	f := r.begin(ctx, name)
	defer func() { r.end(f, err) }()
	return fn()
}

// Measure runs cmd as a step of the unit or task running, and records it
// the way task steps are recorded.
func (r *Runner) Measure(ctx context.Context, source string, cmd *exec.Cmd) error {
	_, err := r.measureWithCapture(ctx, cmd, source, false, nil)
	return err
}

// measure runs cmd and records what it cost against every running task.
// A command that never started records nothing: no process ran.
func (r *Runner) measureUnrecorded(ctx context.Context, cmd *exec.Cmd, source string) (stats.Usage, error) {
	return r.measureWithReason(ctx, cmd, source, true, true, nil, nil, nil, false)
}

// goSkipsPlaceholder hands the parent task's skipped test and subtest
// names to a local command, keyed by package. No shared journal or host file.
const goSkipsPlaceholder = "{go_skips}"

// goTestStep runs a step of a tests: go task: its stdout is go test -json,
// parsed into the tests journal and the reason of its stats line.
func (r *Runner) goTestStep(ctx context.Context, cmd *exec.Cmd, source, runner string, words []string, directGoTest bool, remoteStderr *bytes.Buffer) error {
	tree := r.treeIDWithOverlay(words, cmd.Env, cmd.Dir)
	remote := len(r.frames) > 0 && r.frames[len(r.frames)-1].remote
	var report *testreport.GoTest
	if remote {
		report = testreport.NewRemoteGoTest(r.Stdout, verboseGoTest(words))
	} else {
		report = testreport.NewGoTest(r.Stdout, verboseGoTest(words))
	}
	if directGoTest && testreport.HasRun(words) {
		r.checkRunWords(report, cmd, words)
	}
	cmd.Stdout = report
	// The stats line takes its reason from the parsed stream, so the report
	// closes before it is written; a step that never got there (it did not
	// start) closes it here.
	var runs []stats.PackageRun
	var cerr error
	closed := false
	missingRunFailure := false
	use, err := r.measureGoTest(ctx, cmd, source, remoteStderr, func() string {
		closed = true
		runs, cerr = report.Close()
		if _, truncated := report.TruncatedBytes(); truncated {
			return ""
		}
		reason := report.Reason()
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0 {
			if message := report.MissingRunMessage(); message != "" {
				if reason != "" {
					reason += "\n"
				}
				reason += message
			}
		}
		return reason
	}, func() bool {
		if _, truncated := report.TruncatedBytes(); truncated {
			return false
		}
		missingRunFailure = len(report.MissingRunNames()) > 0
		return missingRunFailure
	})
	if !closed {
		runs, cerr = report.Close()
	}
	if len(r.frames) > 0 {
		f := r.frames[len(r.frames)-1]
		f.goSkips = nil
		if err == nil {
			f.goSkips = report.SkippedTests()
		}
	}
	r.observeStepReport(cmd, stepReport{stream: report})
	r.noteBrokenRemote(ctx, cmd, err, remoteStderr.String())
	r.reportGoTestDiagnostics(cmd, source, report, cerr, missingRunFailure)
	r.recordTests(runs, report.CheckRuns(), tree, runner, use)
	return err
}

func (r *Runner) reportGoTestDiagnostics(cmd *exec.Cmd, source string, report *testreport.GoTest, cerr error, missingRunFailure bool) {
	if omitted, truncated := report.TruncatedBytes(); truncated {
		warning := "graft: the remote output of this tests: go step was cut"
		if omitted != "" {
			warning += " (" + omitted + " bytes omitted)"
		}
		warning += "; its test statistics are not recorded"
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() != 0 {
			warning += "; failures in the omitted part may be missing from the output: rerun it here with GRAFT_HEAVY=local"
		}
		fmt.Fprintln(r.Stderr, warning)
	}
	if cerr != nil {
		fmt.Fprintf(r.Stderr, "graft: printing the test output: %v\n", cerr)
	}
	if _, truncated := report.TruncatedBytes(); !truncated && report.Events() == 0 && strings.Contains(source, "go test") {
		fmt.Fprintf(r.Stderr, "graft: %s: the task has tests: go, but go test printed no -json events; pass -json to it\n", r.frames[len(r.frames)-1].task)
	}
	if missingRunFailure {
		fmt.Fprintf(r.Stderr, "graft: %s\n", report.MissingRunMessage())
	}
}

// measureGoTest is measure for a go test -json step: its stdout is the
// stream, so only stderr is kept, and reason gives the parsed failures.
func (r *Runner) measureGoTest(ctx context.Context, cmd *exec.Cmd, source string, remoteStderr *bytes.Buffer, reason func() string, missingRunNames func() bool) (stats.Usage, error) {
	return r.measureWithReason(ctx, cmd, source, true, false, remoteStderr, reason, missingRunNames, true)
}

// backgroundPipeWait bounds how long an inherited output pipe can keep Wait
// blocked after the step exits, while allowing ordinary child shutdown.
const backgroundPipeWait = 2 * time.Second

const remoteLoadInterval = 5 * time.Second
const remoteLoadTimeout = 5 * time.Second
const remoteLoadStopWait = 100 * time.Millisecond

// watchLongStep says, every longStepPeriod until stop, that the step has not
// finished: nothing ends a step for its time, so whoever waits for it is told
// to look at it. The outermost graft alone speaks.
func (r *Runner) watchLongStep(source string, notices io.Writer) (stop func()) {
	if r.nested || len(r.frames) == 0 || r.notices == nil {
		return func() {}
	}
	what := r.frames[0].task + ": " + source
	if r.frames[len(r.frames)-1].remote && r.remoteHeavy != nil {
		what += " on " + r.remoteHeavy.Host
	}
	start, done, finished := time.Now(), make(chan struct{}), make(chan struct{})
	ticker := time.NewTicker(longStepPeriod)
	go func() {
		defer close(finished)
		defer ticker.Stop()
		defer func() {
			if p := recover(); p != nil {
				fmt.Fprintf(r.Stderr, "graft: telling of a long step: panic: %v\n", p)
			}
		}()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				fmt.Fprintf(notices, "graft: %s has not finished in %s, still waiting for it (its waits included)\n", what, time.Since(start).Round(time.Second))
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

type remoteLoadWatch struct {
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	cancel   context.CancelFunc
	mu       sync.Mutex
	sample   stats.Sample
	err      error
	stopping bool
}

func readRemoteLoad(parent context.Context, argv []string) (float64, error) {
	ctx, cancel := context.WithTimeout(parent, remoteLoadTimeout)
	defer cancel()
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, argv[0], argv[1:]...)
	if err != nil {
		return 0, err
	}
	cmd.WaitDelay = remoteLoadStopWait
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("command failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	load, err := loadavg.Parse(string(out))
	if err != nil {
		return 0, fmt.Errorf("cannot parse output %q: %w", strings.TrimSpace(string(out)), err)
	}
	return load, nil
}

func watchRemoteLoad(parent context.Context, argv []string) *remoteLoadWatch {
	ctx, cancel := context.WithCancel(parent)
	w := &remoteLoadWatch{stop: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	go w.run(ctx, argv)
	return w
}

func (w *remoteLoadWatch) run(ctx context.Context, argv []string) {
	defer close(w.done)
	defer w.cancel()
	defer func() {
		if p := recover(); p != nil {
			w.failed(fmt.Errorf("sampling panicked: %v", p), true)
		}
	}()
	load, err := readRemoteLoad(ctx, argv)
	if err != nil {
		w.fail(ctx, err)
		return
	}
	w.record(load, true)
	t := time.NewTicker(remoteLoadInterval)
	defer t.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-ctx.Done():
			w.fail(ctx, ctx.Err())
			return
		case <-t.C:
			load, err := readRemoteLoad(ctx, argv)
			if err != nil {
				w.fail(ctx, err)
				return
			}
			w.record(load, false)
		}
	}
}

func (w *remoteLoadWatch) record(load float64, first bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return
	}
	if first {
		w.sample.LoadStart = load
	}
	w.sample.LoadMax = max(w.sample.LoadMax, load)
	w.sample.LoadKnown = true
}

// fail leaves the load unknown. A step whose context ended (Ctrl-C, the
// task cancelled) stopped the sampling, the command did not fail: no error
// to warn about.
func (w *remoteLoadWatch) fail(ctx context.Context, err error) {
	w.failed(err, ctx.Err() == nil)
}

// failed leaves the load unknown and keeps err to warn about when warn.
func (w *remoteLoadWatch) failed(err error, warn bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return
	}
	w.sample.LoadKnown = false
	if warn {
		w.err = err
	}
}

func (w *remoteLoadWatch) stopAndSample() stats.Sample {
	w.stopOnce.Do(func() {
		w.mu.Lock()
		w.stopping = true
		w.mu.Unlock()
		w.cancel()
		close(w.stop)
	})
	t := time.NewTimer(remoteLoadStopWait)
	defer t.Stop()
	finished := false
	select {
	case <-w.done:
		finished = true
	case <-t.C:
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	sample := w.sample
	if w.err != nil {
		sample.LoadErr = w.err
	}
	if !finished {
		sample.LoadKnown = false
	}
	return sample
}

func (r *Runner) remoteStepLoad(ctx context.Context) (*remoteLoadWatch, bool) {
	if len(r.frames) == 0 || !r.frames[len(r.frames)-1].remote {
		return nil, false
	}
	if len(r.remoteHeavy.Load) == 0 {
		return nil, true
	}
	return watchRemoteLoad(ctx, r.remoteHeavy.Load), false
}

func finishRemoteStepLoad(sample stats.Sample, watch *remoteLoadWatch, failed bool) (stats.Sample, error) {
	if watch != nil {
		remote := watch.stopAndSample()
		sample.LoadStart, sample.LoadMax, sample.LoadKnown = remote.LoadStart, remote.LoadMax, remote.LoadKnown
		sample.LoadErr = nil
		return sample, remote.LoadErr
	}
	if failed {
		sample.LoadKnown, sample.LoadErr = false, nil
	}
	return sample, nil
}

// measureWithCapture is measure; with capture the step's output also goes to
// a bounded tail, the reason of its stats line when it fails.
func (r *Runner) measureWithCapture(ctx context.Context, cmd *exec.Cmd, source string, capture bool, remoteStderr *bytes.Buffer) (stats.Usage, error) {
	return r.measureWithReason(ctx, cmd, source, capture, capture, remoteStderr, nil, nil, true)
}

// Only exec owns an admission for exactly one command. Task steps use
// os/exec's normal output handling and leave admission to the whole task.
func (r *Runner) measureExec(ctx context.Context, cmd *exec.Cmd, source string, remoteStderr *bytes.Buffer, f *frame) (stats.Usage, error) {
	defer r.observeStepReport(cmd, stepReport{})
	return r.measureCommand(ctx, cmd, source, true, true, remoteStderr, nil, nil, true, f)
}

// measureWithReason runs and records cmd; the reason of a failed step is the
// first useful cleaned reason from reasonSource, stderr, or stdout.
func (r *Runner) measureWithReason(ctx context.Context, cmd *exec.Cmd, source string, wantStderr, wantStdout bool, remoteStderr *bytes.Buffer, reasonSource func() string, missingRunNames func() bool, record bool) (stats.Usage, error) {
	return r.measureCommand(ctx, cmd, source, wantStderr, wantStdout, remoteStderr, reasonSource, missingRunNames, record, nil)
}

func (r *Runner) measureCommand(ctx context.Context, cmd *exec.Cmd, source string, wantStderr, wantStdout bool, remoteStderr *bytes.Buffer, reasonSource func() string, missingRunNames func() bool, record bool, owner *frame) (stats.Usage, error) {
	control := r.remoteControls[cmd]
	delete(r.remoteControls, cmd)
	waits := prepareChildWaits(cmd, r.Stderr)
	defer waits.close(r.Stderr)
	if !r.onHost() {
		remoteStderr = nil
	}
	output := stepOutput{
		control: control, independent: owner != nil, unframed: len(r.frames) == 0,
		notices: stepLog{dst: r.notices}, warnings: r.Stderr, keep: r.goFixStep || r.goChecks != nil,
	}
	err := output.prepare(cmd, wantStderr, wantStdout, r.hostLists[cmd], remoteStderr)
	if err != nil {
		r.discardRemoteStatusPath(cmd)
		return stats.Usage{}, err
	}
	if output.piped && cmd.WaitDelay == 0 {
		cmd.WaitDelay = backgroundPipeWait
	}
	before := r.memoryEventsBefore(source)
	start := time.Now()
	stopControl, err := control.start(ctx, cmd)
	if err != nil {
		return stats.Usage{}, errors.Join(r.startFailure(ctx, cmd, err), output.finish(ctx))
	}
	if r.stepStarted != nil {
		r.stepStarted()
	}
	stopNotice := r.watchLongStep(source, &output.notices)
	watchStep := stats.WatchProcess
	if r.onHost() {
		watchStep = stats.WatchClient
	}
	watch := watchStep(cmd.Process.Pid)
	remoteLoad, remoteLoadFailed := r.remoteStepLoad(ctx)
	err = cmd.Wait()
	returned := time.Now()
	stopControl()
	wall := time.Since(start)
	owner.releaseBeforeDrain()
	// A descendant or a slow destination can keep the relay alive after
	// exit. Stop sampling now, but wait for both streams before reporting.
	seen, loadErr := finishRemoteStepLoad(watch.Stop(), remoteLoad, remoteLoadFailed)
	memoryErr := r.memoryFailure(before, source)
	stopNotice()
	err = output.finishWaited(ctx, cmd, err)
	for _, kept := range output.kept {
		r.addGoFixFindings(kept.String())
	}
	if loadErr != nil {
		r.warnRemoteLoad(loadErr)
	}
	if memoryErr != nil {
		err = errors.Join(err, memoryErr)
	}
	if len(r.frames) == 0 {
		return stats.Usage{}, err
	}
	m := measured{
		use: stats.FromProcess(cmd.ProcessState, wall), start: start,
		code: cmd.ProcessState.ExitCode(), err: err, memoryErr: memoryErr,
	}
	waits.addTo(&m.use, r.Stderr)
	_, hasRemoteStatus := r.remoteStatusPaths[cmd]
	if remoteStderr != nil {
		m.addHostWait(remoteStderr.String(), hasRemoteStatus)
	}
	if werr := m.use.Watched(seen); werr != nil && r.Stats != nil {
		r.Stats.Warn(werr)
	}
	m.judge(&output, reasonSource, missingRunNames)
	if hasRemoteStatus {
		r.applyHostStatus(cmd, control, returned, &m)
	}
	if r.onHost() {
		m.use.HostSpans = append(m.use.HostSpans, stats.NewWaitSpan(start, start.Add(m.use.Wall), WhyHost))
	}
	if record {
		r.recordMeasured(ctx, cmd, source, control, &m)
	}
	return m.use, m.err
}

// releaseBeforeDrain gives up the admission of an exec, f, whose command ended
// though its output may still drain; f is nil for a task's step.
func (f *frame) releaseBeforeDrain() {
	if f != nil && f.releaseAdmission != nil {
		// leave returns the memoized result to Exec and reports diagnostics
		// only once output has drained, even on a failed command, so the
		// error of this early call is read there, not here.
		_ = f.releaseAdmission() //nolint:ignored-error // leave reports the memoized release error after command output drains.
	}
}

// startFailure is why cmd did not start; the host's run is broken then.
func (r *Runner) startFailure(ctx context.Context, cmd *exec.Cmd, err error) error {
	if r.discardRemoteStatusPath(cmd) && ctx.Err() == nil {
		r.remoteBrokenReason = "run could not start: " + err.Error()
	}
	return fmt.Errorf("start %s: %w", cmd.Path, err)
}

// measured is a step's command that ended: what it took and how it ended.
type measured struct {
	use       stats.Usage
	start     time.Time
	code      int
	reason    string
	err       error
	memoryErr error
}

// addHostWait counts the queue on the host that its stderr tells of.
func (m *measured) addHostWait(stderr string, hasStatus bool) {
	// The host's wait is part of the step's wall time: a line claiming
	// more counts no more than that.
	waited := remoteAdmissionWait(stderr)
	if !hasStatus && remotePCQueueTimeout(stderr, m.code) {
		waited = m.use.Wall
	}
	if waited = min(waited, m.use.Wall); waited > 0 {
		m.use.Wait += waited
		if m.use.WaitWhy == nil {
			m.use.WaitWhy = map[string]time.Duration{}
		}
		m.use.WaitWhy[WhyHost] += waited
		m.use.WaitSpans = append(m.use.WaitSpans, stats.NewWaitSpan(m.start, m.start.Add(waited), WhyHost))
		m.use.UnionWaits()
	}
}

// judge finds the reason of a failure, and fails a command that exited 0 when
// the memory ceiling killed in it or it ran none of the tests named.
func (m *measured) judge(output *stepOutput, reasonSource func() string, missingRunNames func() bool) {
	sourceReason := ""
	if reasonSource != nil {
		sourceReason = reasonSource()
	}
	m.reason = stepFailureReason(sourceReason, output.stderr, output.stdout, m.code)
	missing := successfulGoTestHasMissingRunNames(m.code, missingRunNames)
	m.code, m.err = failGoTestStepOnMissingRunNames(missing, sourceReason, m.code, m.err)
	if m.memoryErr != nil {
		m.reason = m.memoryErr.Error()
		if m.code == 0 {
			m.code = 1
		}
	}
}

// applyHostStatus corrects m by the status file and the replies of the host's run.
func (r *Runner) applyHostStatus(cmd *exec.Cmd, control *workerControl, returned time.Time, m *measured) {
	r.observeWorkerReply(cmd, control, returned)
	r.applyRemoteWorkerStatus(cmd, &m.use, m.start, &m.code, &m.reason, &m.err)
	if control != nil && control.checkStatus(r.remoteStatuses[cmd], m.start, &m.use, &m.code, &m.reason, &m.err) {
		r.remoteStatusBlocksFallback = true
	}
}

// recordMeasured records the step, on the host with its placement there.
func (r *Runner) recordMeasured(ctx context.Context, cmd *exec.Cmd, source string, control *workerControl, m *measured) {
	reason := m.reason
	if m.code != 0 && m.memoryErr == nil && errors.Is(ctx.Err(), context.Canceled) {
		reason = "cancelled"
	}
	if r.onHost() {
		r.workerPlacement(cmd, control)
	}
	r.recordStep(source, m.use, m.code, reason)
}

func successfulGoTestHasMissingRunNames(code int, missingRunNames func() bool) bool {
	// The reason names the missing alternatives on exit 0 whatever err is,
	// so the step fails on them on exit 0 too: its stats line agrees.
	if code != 0 || missingRunNames == nil {
		return false
	}
	return missingRunNames()
}

// failGoTestStepOnMissingRunNames fails a successful go test step only when
// its parsed -run alternatives were absent from every package that ran.
func failGoTestStepOnMissingRunNames(missing bool, reason string, code int, err error) (int, error) {
	if code != 0 || !missing {
		return code, err
	}
	if err == nil {
		err = errors.New(reason)
	}
	return 1, err
}

// memoryEventsBefore reads the memory events of the heavy scope graft holds
// the work in, before a step; nil when it holds none.
func (r *Runner) memoryEventsBefore(source string) map[string]uint64 {
	if r.heavy == 0 || r.heavyPlace.Ceiling == 0 {
		return nil
	}
	events, err := iosched.MemoryEvents(os.Getenv(loadgate.ProcEnv))
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: memory ceiling not watched: %v\n", source, err)
		return nil
	}
	return events
}

// memoryFailure is the error of a step during which the kernel killed
// processes of the heavy scope, nil when it killed none.
func (r *Runner) memoryFailure(before map[string]uint64, source string) error {
	if before == nil {
		return nil
	}
	after, err := iosched.MemoryEvents(os.Getenv(loadgate.ProcEnv))
	if err != nil {
		return memoryError{fmt.Errorf("memory ceiling of %s: %w", source, err)}
	}
	if err := memoryKills(r.heavyPlace, before, after, currentTask(r)); err != nil {
		return memoryError{err}
	}
	return nil
}

// memoryError is memoryFailure's error: the kernel killed processes of the
// heavy scope during the step, or its memory events could not be read after.
type memoryError struct{ error }

func (e memoryError) Unwrap() error { return e.error }

// isMemoryFailure tells whether err holds a step's memoryFailure.
func isMemoryFailure(err error) bool {
	var memory memoryError
	return errors.As(err, &memory)
}

// memoryKills says what the growth of memory.events from before to after
// means for a step of task in heavy scope p: oom counts reaching the scope's
// own ceiling, oom_kill the processes killed for it or for a limit above.
func memoryKills(p iosched.Placement, before, after map[string]uint64, task string) error {
	killed := after["oom_kill"] - min(before["oom_kill"], after["oom_kill"])
	if killed == 0 {
		return nil
	}
	if after["oom"] > before["oom"] {
		above := " above " + iosched.Bytes(p.Ceiling)
		raise := "set memory_max of task " + task + " in .graft.yaml" + above
		if task == ExecTask {
			raise = "pass --memory-max" + above + " to graft exec"
		}
		if strings.HasPrefix(p.Source, outerMemorySource+" ") {
			raise = "pass --memory-max" + above + " to the graft exec that started this graft, or " + raise
		}
		return fmt.Errorf("heavy scope %s hit its memory ceiling %s (%s): the kernel killed %d process(es) during this step; to give it more, %s",
			p.Scope, iosched.Bytes(p.Ceiling), p.Source, killed, raise)
	}
	above := "a memory limit above it"
	if p.Slice != "" {
		above = fmt.Sprintf("the ceiling of %s, all heavy work there together (%s)", p.Slice, iosched.Bytes(p.SliceMax))
	}
	return fmt.Errorf("the kernel killed %d process(es) of heavy scope %s during this step below its own ceiling %s: at %s or for lack of machine memory",
		killed, p.Scope, iosched.Bytes(p.Ceiling), above)
}

func currentTask(r *Runner) string {
	if len(r.frames) > 0 {
		return r.frames[len(r.frames)-1].task
	}
	return ExecTask
}

func stepFailureReason(sourceReason string, stderr, stdout *tailCapture, code int) string {
	var stderrReason, stdoutReason string
	if stderr != nil {
		stderrReason = stderr.reason()
	}
	if stdout != nil {
		stdoutReason = stdout.reason()
	}
	for _, candidate := range []string{sourceReason, stderrReason, stdoutReason} {
		if reason := stats.CleanReason(candidate); reason != "" {
			return reason
		}
	}
	hadOutput := sourceReason != "" || (stderr != nil && stderr.hasOutput()) || (stdout != nil && stdout.hasOutput())
	if hadOutput {
		return fmt.Sprintf("command failed with exit code %d", code)
	}
	return ""
}

// stepOutput groups the original destinations before adding any filters.
// A common sink can share a pipe only when no consumer needs stream identity.
type stepOutput struct {
	control            *workerControl
	independent, piped bool
	unframed           bool
	keep               bool // keep the streams' whole output in kept
	kept               []*keptOutput
	stdout, stderr     *tailCapture
	host               *hostWrites
	notices            stepLog
	warnings           io.Writer
	drains             []func(context.Context) error
}

// ErrOutputUnread is a stopped step whose last output found no reader: the
// caller keeps the pipe open and does not read it (a dead ssh session does).
var ErrOutputUnread = errors.New("the output of the stopped command stays unread")

// unreadOutputWait is how long a stopped step waits for that reader.
const unreadOutputWait = 2 * time.Second

func sameOutputWriter(a, b io.Writer) bool {
	return a != nil && reflect.ValueOf(a).Comparable() && a == b
}

func (o *stepOutput) prepare(cmd *exec.Cmd, wantStderr, wantStdout bool, host *hostWrites, remote *bytes.Buffer) error {
	shared := sameOutputWriter(cmd.Stdout, cmd.Stderr)
	// With no open frame measureCommand never reads a failure reason.
	merge := shared && host == nil && remote == nil && (o.unframed || !wantStderr && !wantStdout)
	_, file := cmd.Stdout.(*os.File)
	if shared && !merge && !file {
		// Join only at the sink, after keeping the two failure tails,
		// host markers and remote transcript separate. Files already
		// serialize writes and terminals must stay direct.
		dst := &o.notices
		if !sameOutputWriter(cmd.Stdout, dst.dst) {
			dst = &stepLog{dst: cmd.Stdout}
		}
		cmd.Stdout, cmd.Stderr = dst, dst
	}
	o.host = host
	var err error
	cmd.Stderr, o.stderr, err = o.stream(cmd.Stderr, wantStderr || merge && wantStdout, host, remote)
	if err != nil {
		return err
	}
	if host != nil {
		host.tail = o.stderr
	}
	if merge {
		cmd.Stdout = cmd.Stderr
	} else {
		if o.control != nil && cmd.Stdout != nil {
			cmd.Stdout = workerOutput{o.control, cmd.Stdout}
		}
		cmd.Stdout, o.stdout, err = o.stream(cmd.Stdout, wantStdout, nil, nil)
	}
	if err != nil {
		return errors.Join(err, o.finish(context.Background())) //nolint:context-first,context-background // The command has not started: closing its pipes ends the drains at once.
	}
	return nil
}

func (o *stepOutput) stream(dst io.Writer, capture bool, host *hostWrites, remote *bytes.Buffer) (io.Writer, *tailCapture, error) {
	if host == nil && remote == nil {
		if file, ok := dst.(*os.File); !o.keep && (!capture || ok && term.IsTerminal(int(file.Fd()))) {
			return dst, nil, nil
		}
	}
	if dst == nil {
		dst = io.Discard
	} else if sameOutputWriter(dst, o.notices.dst) {
		// A periodic notice can arrive while the child is still writing.
		dst = &o.notices
	}
	var tail *tailCapture
	if capture {
		tail = &tailCapture{}
		dst = io.MultiWriter(dst, tail)
	}
	if o.keep {
		kept := &keptOutput{}
		o.kept = append(o.kept, kept)
		dst = io.MultiWriter(dst, kept)
	}
	if remote != nil {
		dst = io.MultiWriter(dst, remote)
	}
	if host != nil {
		host.dst = dst
		dst = host
	}
	writer, err := o.pipe(dst)
	return writer, tail, err
}

func (o *stepOutput) pipe(dst io.Writer) (io.Writer, error) {
	o.piped = true
	if !o.independent {
		return dst, nil
	}
	// A file keeps Cmd.Wait independent of the copy. Close our writer
	// even on a failed Start and join the copy before using the tail.
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("creating command output pipe: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(dst, reader)
		reader.Close()
		done <- err
	}()
	o.drains = append(o.drains, func(ctx context.Context) error {
		writer.Close()
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
		}
		select {
		case err := <-done:
			return err
		case <-time.After(unreadOutputWait):
			return ErrOutputUnread
		}
	})
	return writer, nil
}

// finishWaited is finish after cmd.Wait returned err: the error of the step.
func (o *stepOutput) finishWaited(ctx context.Context, cmd *exec.Cmd, err error) error {
	// A successful step is not failed by a daemon holding its pipe.
	if o.piped && errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	// Like Cmd.Wait, return a copy error only if the command succeeded.
	if outputErr := o.finish(ctx); err == nil || errors.Is(outputErr, ErrOutputUnread) {
		err = errors.Join(err, outputErr)
	}
	return err
}

func (o *stepOutput) finish(ctx context.Context) error {
	var err error
	for _, drain := range o.drains {
		drainErr := drain(ctx)
		if errors.Is(drainErr, ErrOutputUnread) {
			return errors.Join(err, drainErr)
		}
		err = errors.Join(err, drainErr)
	}
	if o.host != nil {
		if flushErr := o.host.flush(); flushErr != nil && o.warnings != nil {
			fmt.Fprintf(o.warnings, "graft: %v\n", flushErr)
		}
	}
	return err
}

// tailCapture stores only the latest output bytes, so verbose steps use
// bounded memory while their reason is collected.
type tailCapture struct {
	mu   sync.Mutex
	data []byte
}

// TailCapture retains the bounded output tail used for task failures.
type TailCapture = tailCapture

// Reason returns the last lines suitable for a failure message.
func (c *tailCapture) Reason() string { return c.reason() }

func (c *tailCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = append(c.data, p...)
	if len(c.data) > 64<<10 {
		c.data = append([]byte(nil), c.data[len(c.data)-(64<<10):]...)
	}
	return len(p), nil
}

func (c *tailCapture) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = nil
}

func (c *tailCapture) reason() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	text := string(c.data)
	lines := strings.Split(strings.TrimRight(text, "\r\n"), "\n")
	if len(lines) > 10 {
		lines = lines[len(lines)-10:]
	}
	return stats.CleanReason(strings.Join(lines, "\n"))
}

func (c *tailCapture) hasOutput() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.data) > 0
}

// begin opens the stats frame of a task.
func (r *Runner) begin(ctx context.Context, task string) *frame {
	f := &frame{task: task, ctx: ctx, start: time.Now(), waitObserver: waitObserverFrom(ctx)}
	if len(r.frames) > 0 {
		f.in = r.frames[len(r.frames)-1].task
	}
	r.frames = append(r.frames, f)
	if r.Stats == nil {
		return f
	}
	f.load = stats.WatchLoad()
	load, err := loadavg.Read()
	switch {
	case err == nil:
		f.use.LoadStart, f.use.LoadMax, f.use.LoadKnown = load, load, true
	case !stats.Unsupported(err):
		r.Stats.Warn(fmt.Errorf("reading the load average: %w", err))
	}
	return f
}

// taskLoad keeps a task's load only when its host steps all ran on the same
// host and each step has a complete sample.
func taskLoad(use stats.Usage, f *frame, host string) stats.Usage {
	if host == "" {
		if f.mixedLoadMachine || f.loadMachineSet && f.loadMachine != "" {
			use.LoadKnown = false
		}
		return use
	}
	if f.mixedLoadMachine || f.loadMachine != host || !f.loadMachineSet || f.loadStepUnknown {
		use.LoadKnown = false
	} else {
		use.LoadStart, use.LoadMax, use.LoadKnown = f.stepLoads.LoadStart, f.stepLoads.LoadMax, f.stepLoads.LoadKnown
	}
	return use
}

// end closes the task frame and records whole-task usage.
func (r *Runner) end(f *frame, err error) stats.Usage {
	r.frames = r.frames[:len(r.frames)-1]
	rec := r.recordForFrame(stats.KindTask, f)
	rec.Rerun, rec.RerunPriority = f.rerun != nil, f.rerunPriority
	rec.Placement = f.firstLocal
	rec.Interrupted = f.ctx != nil && f.ctx.Err() != nil
	rec.In, rec.Steps, rec.Host, rec.Here, rec.PCSteps = f.in, f.steps, r.hostOf(f), f.here, f.pcSteps
	rec.Mark, rec.WaitedBehind, rec.CgroupPeakMB, rec.PIDsPeak = f.mark, f.waitedBehind, f.cgroupPeakMB, f.pidsPeak
	rec.LocalNeeds = f.localNeeds
	rec.GateKey = gateKeyForFrame(f)
	rec.Commit = f.commit
	if f.releaseAdmission != nil {
		if releaseErr := f.releaseAdmission(); releaseErr != nil {
			fmt.Fprintf(r.Stderr, "graft: %s: releasing admission: %v\n", f.task, releaseErr)
		}
	}
	if err != nil {
		rec.Time = time.Now()
		rec.Project = r.project()
		// A failure outside the processes (a missing key, a cancelled lock wait)
		// has no exit status of its own.
		rec.Exit = f.exit
		if rec.Exit == 0 {
			rec.Exit = -1
		}
		rec.Reason = f.reason
		if rec.Reason == "" {
			rec.Reason = stats.LimitReason(err.Error())
		}
		if after, count, same := r.sameFailure(rec); same {
			fmt.Fprintf(r.Stderr, "graft: %s: %s\n", f.task, stats.RepeatFailureLine(after, count))
		}
	}
	use := f.use
	use.UnionWaits()
	use.Wall = time.Since(f.start)
	if f.load != nil {
		if err := use.Watched(f.load.Stop()); err != nil && r.Stats != nil {
			r.Stats.Warn(err)
		}
	}
	use = taskLoad(use, f, rec.Host)
	if err := r.recordCost(f, &rec, use); err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: cost not recorded: %v\n", f.task, err)
	}
	if f.db != nil {
		if use.DB = f.db.Stop(); use.DB.Err == nil {
			use.DBKnown = true
		} else if r.Stats != nil {
			r.Stats.Warn(fmt.Errorf("reading the test database's container: %w", use.DB.Err))
		}
	}
	outermost := f.task // the outermost task's own frame is already closed
	if len(r.frames) > 0 {
		outermost = r.frames[0].task
	}
	r.writeRun(rec, use, outermost, f.args)
	if len(r.frames) == 0 {
		reportChildWait(use, r.Stderr)
		r.overLimit(f.task, use)
	}
	return use
}

// gateKeyForFrame keys every gate record: light-gate history selects roots by
// the recorded Parent field, which is independent of the task's In label.
func gateKeyForFrame(f *frame) string {
	if f.task == stats.GateTask {
		return f.gateKey
	}
	return ""
}

func (r *Runner) sameFailure(current stats.Record) (time.Duration, int, bool) {
	if !r.failureHistoryLoaded {
		r.failureHistoryLoaded = true
		if path, err := stats.Path(); err == nil {
			history, _, loadErr := stats.LoadTail(path, 1<<20)
			if loadErr == nil {
				r.failureHistory = history
			} else {
				fmt.Fprintf(r.Stderr, "graft: reading previous failure history: %v\n", loadErr)
			}
		}
	}
	return stats.SameFailure(r.failureHistory, current)
}

// overLimit says when the outermost task took longer than its configured
// limit without its waits, the line graft stats marks a slow task with.
func (r *Runner) overLimit(task string, use stats.Usage) {
	if r.Limits == nil {
		return
	}
	limits, err := r.Limits()
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %v\n", err)
		return
	}
	limit, source := limits.Values.Gate, limits.GateSource
	if task != stats.GateTask {
		limit, source = limits.Values.Task, limits.TaskSource
	}
	if own, over := overLimitWork(use.Wall, use.Wait, limit); over {
		fmt.Fprintf(r.Stderr, "graft: %s\n", stats.FormatRunOverLimit(task, own, limit, source))
	}
}

func overLimitWork(wall, wait, limit time.Duration) (time.Duration, bool) {
	own := wall - wait
	return own, own > limit
}

// write records rec with its usage; outermost names the top when the runner
// has no Top of its own.
func (r *Runner) write(rec stats.Record, use stats.Usage, outermost string) {
	r.writeRun(rec, use, outermost, "")
}

// writeRun is write for a task run of the kind args, as stats.HeavySample has it.
func (r *Runner) writeRun(rec stats.Record, use stats.Usage, outermost, args string) {
	if r.Stats == nil {
		return
	}
	rec.Time = time.Now()
	rec.Project = r.project()
	rec.Top = r.top(outermost)
	use.Fill(&rec)
	r.Stats.Write(rec)
	// The exec and gate pseudo-tasks are journal names, not tasks a project
	// can mark: their history would be the largest files and nobody reads it.
	if rec.Kind == stats.KindTask && rec.Task != "" && rec.Task != ExecTask && rec.Task != stats.GateTask {
		cpu := time.Duration(0)
		if rec.Host == "" {
			cpu = use.User + use.Sys
		}
		// Of a task that awaits another machine, a run that did not pass says
		// only that it worked here, never that it is light.
		awaits := r.awaits(rec.Task)
		unfinished := rec.Interrupted || awaits && rec.Exit != 0
		if unfinished && (!awaits || cpu <= r.LightLimit) {
			return
		}
		path, err := stats.Path()
		if err != nil {
			r.Stats.Warn(err)
		} else {
			own := max(use.Wall-use.Wait, 0)
			repo := rec.Repo
			if repo == "" && r.Repo != nil {
				repo = r.Repo.CommonDir
			}
			if repo == "" {
				repo = rec.Project
			}
			// A split gate sends steps to the host one by one: a task with any
			// of them there did not show what it takes here. What a task that
			// awaits another machine took here over the limit still counts.
			host := rec.Host != "" || rec.PCSteps > 0 && !(awaits && cpu > r.LightLimit)
			sample := stats.HeavySample{Time: rec.Time, OwnS: own.Seconds(), CPUS: cpu.Seconds(), Host: host, Args: args, Awaits: awaits}
			if err := stats.AppendHeavySample(path, "task", repo+"\x00"+rec.Task, sample); err != nil {
				r.Stats.Warn(err)
			}
		}
	}
}

// vars are the variables graft sets for a task's steps: its env values, the
// project version and the test database DSN. ${KEY} in argv sees them too.
func (r *Runner) vars(ctx context.Context, t *config.Task, report string) (map[string]string, error) {
	vars := map[string]string{}
	lookup := r.lookup
	if report != "" {
		lookup = lookup.With(map[string]string{config.TestReportEnv: report})
	}
	for _, k := range slices.Sorted(maps.Keys(t.Env)) {
		v, err := dotenv.Expand(t.Env[k], lookup)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		vars[k] = v
	}
	if r.version == nil && r.Version != nil {
		v, ok, err := r.Version()
		if err != nil {
			return nil, fmt.Errorf("project version: %w", err)
		}
		if ok {
			r.version = &v
		}
	}
	if r.version != nil {
		vars[VersionEnv] = *r.version
	}
	maps.Copy(vars, r.Extra)
	if r.GateBase != "" {
		vars[GateBaseEnv] = r.GateBase
	}
	if report != "" {
		vars[config.TestReportEnv] = report
	}
	if t.TestDB && !r.hostTestDB(t) {
		if err := r.testDBVar(ctx, vars); err != nil {
			return nil, err
		}
	}
	return vars, nil
}

// testDBVar sets the DSN variable of the test database in vars, bringing the
// database up the first time.
func (r *Runner) testDBVar(ctx context.Context, vars map[string]string) error {
	if r.TestDB == nil {
		return errors.New("test_db is set but no test database is configured")
	}
	if r.testDB == nil {
		db, err := r.TestDB(ctx)
		if err != nil {
			return err
		}
		r.testDB = &db
	}
	vars[r.Config.TestDB.DSNVar] = r.testDB.DSN
	r.watchDB()
	return nil
}

// watchDB starts following the test database's container for the running
// task, once, from its first step on.
func (r *Runner) watchDB() {
	if r.Stats == nil || len(r.frames) == 0 {
		return
	}
	f := r.frames[len(r.frames)-1]
	switch {
	case f.db != nil:
	case r.testDB.CgroupErr != nil:
		r.Stats.Warn(fmt.Errorf("the test database's container: %w", r.testDB.CgroupErr))
		r.testDB.CgroupErr = nil // one warning
	case r.testDB.Cgroup != "":
		f.db = stats.WatchCgroup(r.testDB.Cgroup)
	}
}

// env is the base environment (without graft's marker and git's hook
// variables) plus the task's .env keys and vars, and the work tree's own
// golangci-lint cache unless one is set (lintcache). own is what the task
// sets itself, its .env keys the environment does not set and its expanded
// vars. Keep these separate from inherited GOFLAGS until heavyEnv.
func (r *Runner) env(t *config.Task, vars map[string]string) (env, own []string, err error) {
	if r.base == nil {
		base, err := BaseEnv()
		if err != nil {
			return nil, nil, err
		}
		r.base = gitx.Without(base, []string{loadgate.RootEnv})
	}
	env = slices.Clone(r.base)
	// The runner can pass its first rush entry or admission after a light
	// step populated the base environment.
	if root := os.Getenv(loadgate.RootEnv); root != "" {
		env = append(env, loadgate.RootEnv+"="+root)
	}
	keys, err := KeyValues(r.lookup, t.Keys)
	if err != nil {
		return nil, nil, err
	}
	// A key the environment sets takes its value from there, as the lookup
	// reads it: it is the environment's, not the task's, when the base keeps
	// it; one the base drops (a local git variable, a marker) the step gets
	// only as the task's.
	for _, kv := range keys {
		name, _, _ := strings.Cut(kv, "=")
		if _, inherited := lookupEnv(env, name); !inherited {
			own = append(own, kv)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		own = append(own, k+"="+vars[k])
	}
	env = append(env, own...)
	if v, set := lookupEnv(env, lintcache.Env); set {
		owned, err := lintcache.Owned(v)
		if err != nil {
			return nil, nil, fmt.Errorf("%s=%s: %w", lintcache.Env, v, err)
		}
		if !owned {
			return env, own, nil
		}
	}
	env = gitx.Without(env, []string{lintcache.Env})
	r.lookLintCache()
	if r.lintCacheErr != nil {
		return env, own, nil
	}
	return append(env, lintcache.Env+"="+r.lintCache), own, nil
}

// lookLintCache finds the work tree's golangci-lint cache, once.
func (r *Runner) lookLintCache() {
	if r.lintCache != "" || r.lintCacheErr != nil {
		return
	}
	r.lintCache, r.lintCacheErr = lintcache.Dir(r.Root)
	if r.lintCacheErr != nil {
		// Once: a failover, which tasks without golangci-lint need not stop on.
		fmt.Fprintf(r.Stderr, "graft: no golangci-lint cache of this work tree, steps share golangci-lint's own: %v\n", r.lintCacheErr)
	}
}

const goFlagsEnv = "GOFLAGS"

// inheritedGoFlags reads the caller's flags on this machine, even for a
// remote step. A nonempty environment value takes precedence over the file.
func (r *Runner) inheritedGoFlags() (string, error) {
	// An empty GOFLAGS, as go has it, is none: the go env file's holds.
	user, _ := lookupEnv(r.base, goFlagsEnv)
	if user == "" {
		if !r.goEnvRead {
			// The go env file's, read by the go of this machine:
			// GOTOOLCHAIN=local keeps a go.mod from switching it.
			cmd := exec.Command("go", "env", goFlagsEnv)
			cmd.Dir, cmd.Env = r.Root, append(slices.Clone(asksGo(r.base)), "GOTOOLCHAIN=local")
			out, err := cmd.Output()
			if err != nil && !errors.Is(err, exec.ErrNotFound) {
				return "", fmt.Errorf("go env GOFLAGS: %w", err)
			}
			r.goEnvFlags, r.goEnvRead = strings.TrimSpace(string(out)), true
		}
		user = r.goEnvFlags
	}
	return strings.TrimSpace(user), nil
}

// stepGoFlags filters only the inherited flags, before appending the task's
// expanded env value. A .env key supplied by the file replaces the caller's
// flags, just as it does for a step without threads.
func (r *Runner) stepGoFlags(own []string, t *config.Task, threaded bool) (string, error) {
	task := lookupEnvValue(own, goFlagsEnv)
	if t.Env[goFlagsEnv] == "" && strings.TrimSpace(task) != "" {
		return task, nil
	}
	user, err := r.inheritedGoFlags()
	if err != nil {
		return "", err
	}
	if threaded {
		// A GOFLAGS go cannot parse fails go commands by itself; the
		// step may run no go at all, so it is passed on as is.
		if kept, err := WithoutGoP(user); err != nil {
			r.warnGoFlags(err)
		} else {
			user = kept
		}
	}
	if !threaded || strings.TrimSpace(task) != "" {
		if user != "" {
			return user + " " + task, nil
		}
		return task, nil
	}
	if user == "" {
		// Go treats an empty GOFLAGS as unset and would read -p from
		// the go env file again. Send an explicit Go default instead.
		return "-modcacherw=false", nil
	}
	return user, nil
}

// lookupEnv is the last value of the variable in env, which is the one a
// process sees.
func lookupEnv(env []string, name string) (string, bool) {
	return lookupEnvForOS(env, name, runtime.GOOS)
}

func lookupEnvForOS(env []string, name, goos string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		k, v, _ := strings.Cut(env[i], "=")
		same := envname.Same(goos, k, name)
		if goos == runtime.GOOS {
			same = gitx.SameEnvName(k, name)
		}
		if same {
			return v, true
		}
	}
	return "", false
}

// KeyCheck collects what .env lacks for a command, each key reported once.
type KeyCheck struct {
	lookup   *dotenv.Lookup
	seen     map[string]bool
	problems []string
}

// NewKeyCheck starts a check; provided holds the keys that need no .env value.
func NewKeyCheck(l *dotenv.Lookup, provided map[string]bool) *KeyCheck {
	seen := map[string]bool{}
	maps.Copy(seen, provided)
	return &KeyCheck{lookup: l, seen: seen}
}

func (c *KeyCheck) require(key string) {
	if c.seen[key] {
		return
	}
	c.seen[key] = true
	if _, err := c.lookup.Value(key); err != nil {
		c.problems = append(c.problems, err.Error())
	}
}

// Keys checks the declared keys: a required one is set, a "KEY!" one set and
// not empty; an optional one may be missing.
func (c *KeyCheck) Keys(keys []config.DotEnvKey) {
	for _, k := range keys {
		switch {
		case k.NonEmpty:
			c.seen[k.Name] = true
			if v, err := c.lookup.Value(k.Name); err != nil {
				c.problems = append(c.problems, err.Error())
			} else if v == "" {
				c.problems = append(c.problems, k.Name+" is empty")
			}
		case !k.Optional:
			c.require(k.Name)
		}
	}
}

// Refs checks that every ${KEY} in texts is set.
func (c *KeyCheck) Refs(texts []string) { c.refsBy(texts, dotenv.Refs) }

// refsBy requires the keys find lists in texts.
func (c *KeyCheck) refsBy(texts []string, find func(string) ([]string, error)) {
	for _, text := range texts {
		refs, err := find(text)
		if err != nil {
			c.problems = append(c.problems, err.Error())
			continue
		}
		for _, key := range refs {
			c.require(key)
		}
	}
}

// Problems lists what is missing, in the order found.
func (c *KeyCheck) Problems() []string { return c.problems }

// KeyValues resolves .env keys into KEY=VALUE entries; optional keys set
// nowhere are left out.
func KeyValues(l *dotenv.Lookup, keys []config.DotEnvKey) ([]string, error) {
	var env []string
	for _, k := range keys {
		if !k.Optional {
			v, err := l.Value(k.Name)
			if err != nil {
				return nil, err
			}
			if k.NonEmpty && v == "" {
				return nil, fmt.Errorf("%s is empty", k.Name)
			}
			env = append(env, k.Name+"="+v)
			continue
		}
		v, ok, err := l.Optional(k.Name)
		if err != nil {
			return nil, err
		}
		if ok {
			env = append(env, k.Name+"="+v)
		}
	}
	return env, nil
}

// BaseEnv is the process environment without graft's commit marker and
// without the variables git sets for hooks (GIT_DIR, GIT_INDEX_FILE, ...):
// a step started from a hook must not have its own git calls, or those of the
// tests it runs, silently redirected to this repository's index.
func BaseEnv() ([]string, error) {
	gitVars, err := gitx.LocalEnvVars()
	if err != nil {
		return nil, fmt.Errorf("listing git environment variables: %w", err)
	}
	// PWD is the caller's directory, not the step's: the go command hashes
	// it into the key of a test that calls os.Getwd, and the same code
	// called from elsewhere would miss the test cache. A shell sets its own.
	// Non-nil even when empty: the runner caches it and nil means not read yet.
	return append([]string{}, gitx.Without(commandChain(os.Environ()), append(gitVars, MarkerEnv, RefusalMarkerEnv, placementEnv, continuesEnv, costEnv, loadgate.EnvQueueFirst, ExecHeavyEnv, ExecMemoryMaxEnv, ExecMemoryHighEnv, HeldScopeEnv, "PWD"))...), nil
}

// localAdmission consumes a winning admission without rejoining the FIFO.
// The same queue logger stays with the admission until its release.
func (r *Runner) localAdmission(ctx context.Context, name string) (loadgate.Admission, func() error, *stepLog, error) {
	if f := r.admissionFrame(); f != nil && f.queued != nil {
		q := f.queued
		f.queued = nil
		if q.adm.Resolve != nil {
			q.adm.Resolve(false, nil)
		}
		return q.adm, q.release, q.log, nil
	}
	log := &stepLog{dst: r.Stderr}
	line, err := r.heavyStartLine(name)
	if err != nil {
		return loadgate.Admission{}, nil, log, err
	}
	fmt.Fprintln(r.Stderr, line)
	adm, release, err := r.admit(ctx, name, log)
	return adm, release, log, err
}

// admissionFrame is the running task an admission belongs to: one that started
// before its own, else the innermost.
func (r *Runner) admissionFrame() *frame {
	for _, f := range slices.Backward(r.frames) {
		if f.queued != nil {
			return f
		}
	}
	if n := len(r.frames); n > 0 {
		return r.frames[n-1]
	}
	return nil
}

// enterHeavy is admitHeavy after the admission of the task around it, when
// that one started early.
func (r *Runner) enterHeavy(ctx context.Context, name, memoryMax, memoryHigh string) (leave func() error, err error) {
	if err := r.takeEarly(ctx); err != nil {
		return nil, err
	}
	return r.admitHeavy(ctx, name, memoryMax, memoryHigh)
}

// admitHeavy admits a heavy task run on this machine, unless a running one
// was admitted and took it in, counts it running, and holds it under the
// memory ceiling memoryMax asks for ("" for the default); leave, when the
// task ends, gives its admission up.
func (r *Runner) admitHeavy(ctx context.Context, name, memoryMax, memoryHigh string) (leave func() error, err error) {
	f := r.admissionFrame()
	release := func() error { return nil }
	log := &stepLog{dst: r.Stderr}
	// Release even if scope placement panics.
	admittedNow, placed := false, false
	defer func() {
		if placed {
			return
		}
		if releaseErr := release(); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release heavy admission: %w", releaseErr))
		}
		if admittedNow && f != nil {
			f.releaseAdmission = nil
		}
	}()
	if r.heavy == 0 && (r.gateSplit || !r.LightByHistory[name]) {
		adm, admitted, admissionLog, err := r.localAdmission(ctx, name)
		log = admissionLog
		if err == nil {
			release, admittedNow = sync.OnceValue(admitted), true
		}
		r.waitedFor(adm)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(r.Stderr, "graft: %s: heavy, admitted after %.3fs\n", name, adm.Waits.Total().Seconds())
		if f != nil {
			r.markLocalWinner(f)
			if !f.admitted {
				f.ownBefore, f.cpuBefore = f.spent()
			}
			f.releaseAdmission = release
			f.rerunPriority = adm.RerunPriority
		}
	} else if r.heavy > 0 {
		// A heavy task started inside another heavy task of this graft is
		// admitted by the outer one; it names its own start all the same.
		fmt.Fprintf(r.Stderr, "graft: %s: heavy, admitted after 0.000s\n", name)
	}
	if err := r.holdCeiling(ctx, name, memoryMax, memoryHigh); err != nil {
		return nil, err
	}
	pidsBefore := r.pidsEventsBefore(name)
	if name == ExecTask {
		log.hold()
	}
	placed = true
	if admittedNow && f != nil {
		f.admitted = true
	}
	r.heavy++
	return sync.OnceValue(func() error {
		err := release()
		r.heavy--
		err = errors.Join(err, log.flush())
		if r.heavy == 0 {
			procRoot := os.Getenv(loadgate.ProcEnv)
			if len(r.frames) > 0 && r.heavyScopeOwned {
				f := r.frames[len(r.frames)-1]
				if mb, err := iosched.MemoryPeakMB(procRoot); err == nil {
					f.cgroupPeakMB = &mb
				}
				if peak, err := iosched.PIDsPeak(procRoot); err == nil {
					f.pidsPeak = &peak
				}
			}
			r.reportPIDsLimit(name, procRoot, pidsBefore)
		}
		return err
	}), nil
}

// stepLog serializes diagnostics with writes to the same destination.
// Queue messages are live. Once exec starts, keep diagnostics off the output
// streams until both the admission and the command pipes are finished.
type stepLog struct {
	mu   sync.Mutex
	dst  io.Writer
	held *bytes.Buffer
	// tell, set while the log is held, takes each line that says what the
	// admission waits for; only the last of them, reason, is kept.
	tell   func(reason string) error
	reason string
}

func (l *stepLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		return l.dst.Write(p)
	}
	for line := range bytes.Lines(p) {
		if l.tell != nil && saysWait(line) {
			if l.reason = string(line); l.tell(l.reason) == nil {
				continue
			}
		}
		l.held.Write(line)
	}
	return len(p), nil
}

// saysWait tells a line of the queues about what a task waits for from their
// other messages.
func saysWait(line []byte) bool {
	return bytes.HasPrefix(line, []byte("graft: waiting ")) || bytes.HasPrefix(line, []byte("graft: still waiting ")) ||
		bytes.HasSuffix(line, []byte(", waiting\n")) || bytes.Contains(line, []byte(": quiet mode, waiting; "))
}

// holdBut is hold for a task at work while its admission waits.
func (l *stepLog) holdBut(tell func(reason string) error) {
	l.hold()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tell = tell
}

// settle ends the wait: nothing it said before holds any more.
func (l *stepLog) settle() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tell, l.reason = nil, ""
}

func (l *stepLog) hold() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held = new(bytes.Buffer)
}

func (l *stepLog) flush() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		return nil
	}
	l.held.WriteString(l.reason)
	_, err := l.held.WriteTo(l.dst)
	l.held, l.tell, l.reason = nil, nil, ""
	return err
}

func (r *Runner) heavyStartLine(name string) (string, error) {
	line := "graft: " + name + ": heavy"
	if r.HeavyHistoryPath == "" || r.HeavyHistoryKeyPrefix == "" {
		return line, nil
	}
	h, _, _, err := TaskHistoryByKey(r.HeavyHistoryPath, r.HeavyHistoryKeyPrefix+"\x00"+name, r.LightLimit, time.Now(), false)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: task history unavailable for %s: %v\n", name, err)
		return line, nil
	}
	if h.Count == 0 {
		return line, nil
	}
	rows, err := stats.LoadHeavyHistory(r.HeavyHistoryPath, "task", r.HeavyHistoryKeyPrefix+"\x00"+name, time.Now())
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: task history unavailable for %s: %v\n", name, err)
		return line, nil
	}
	own := make([]float64, 0, len(rows))
	for _, row := range rows {
		own = append(own, row.OwnS)
	}
	slices.Sort(own)
	median := time.Duration(own[(len(own)-1)/2] * float64(time.Second)).Round(time.Second)
	p90 := historyDuration(own[max(0, (len(own)*90+99)/100-1)])
	return fmt.Sprintf("%s, ~%s by median (p90 %s) without waits", line, median, p90), nil
}

func (r *Runner) pidsEventsBefore(name string) map[string]uint64 {
	if r.heavy != 0 || !r.heavyScopeOwned {
		return nil
	}
	events, err := iosched.PIDsEvents(os.Getenv(loadgate.ProcEnv))
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: TasksMax limit not watched: %v\n", name, err)
		return nil
	}
	return events
}

func (r *Runner) reportPIDsLimit(name, procRoot string, before map[string]uint64) {
	if before == nil {
		return
	}
	after, err := iosched.PIDsEvents(procRoot)
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: TasksMax limit not watched after command: %v\n", name, err)
		return
	}
	if warning := pidsLimitWarning(name, pidsMaxGrowth(before, after)); warning != "" {
		fmt.Fprintln(r.Stderr, warning)
	}
}

func pidsMaxGrowth(before, after map[string]uint64) uint64 {
	if after["max"] <= before["max"] {
		return 0
	}
	return after["max"] - before["max"]
}

func pidsLimitWarning(name string, refused uint64) string {
	if refused == 0 {
		return ""
	}
	return fmt.Sprintf("graft: %s: a task limit was hit in the heavy scope (TasksMax=%d) or a cgroup inside it; process or thread creation was refused %d time(s), which may have caused the command to fail", name, iosched.HeavyTasksMax, refused)
}

// holdCeiling places heavy work under its requested memory ceiling and passes
// its optional memory.high to a newly created scope.
func (r *Runner) holdCeiling(ctx context.Context, name, memoryMax, memoryHigh string) error {
	quota, procs, until, err := halfMode()
	if err != nil {
		return fmt.Errorf("read half-mode state: %w", err)
	}
	r.halfProcs = procs
	req := r.memoryRequest(name, memoryMax, memoryHigh)
	req.CPUQuotaUSec, req.HalfUntil = quota, until
	req.Note = func(line string) { fmt.Fprintf(r.Stderr, "graft: %s: %s\n", name, line) }
	place, err := configureHeavy(ctx, os.Getpid(), os.Getenv(loadgate.ProcEnv), req)
	if err != nil {
		return err
	}
	if place.Ceiling > 0 {
		r.heavyPlace = place
		r.heavyScopeOwned = r.heavyScopeOwned || place.Own
	}
	if place.Message != "" && !r.placeNoted[place.Message] {
		fmt.Fprintf(r.Stderr, "graft: %s: %s\n", name, place.Message)
		if r.placeNoted == nil {
			r.placeNoted = map[string]bool{}
		}
		r.placeNoted[place.Message] = true
	}
	if place.HighMessage != "" && !r.placeNoted[place.HighMessage] {
		fmt.Fprintf(r.Stderr, "graft: %s: %s\n", name, place.HighMessage)
		if r.placeNoted == nil {
			r.placeNoted = map[string]bool{}
		}
		r.placeNoted[place.HighMessage] = true
	}
	return nil
}

// outerMemorySource names the ceiling a graft exec --memory-max asked for
// the graft it started.
const outerMemorySource = "--memory-max of the graft exec that started this graft"
const outerMemoryHighSource = "--memory-high of the graft exec that started this graft"

// configureHeavy places the heavy work under its memory ceiling; tests
// replace it.
var (
	configureHeavy = iosched.Configure
	halfMode       = iosched.HalfMode
)

// lightGate says whether this gate need not wait for a busy machine: one this
// machine would make wait, whose last runs cost next to nothing
// (stats.LightGate), since the gate-relevant config last changed. If it cannot
// read the journal, it leaves the gate in the queue.
func (r *Runner) lightGate(ctx context.Context, key string, rushWaiting bool) bool {
	if r.NewTree || r.heavy > 0 || os.Getenv(AdmittedEnv) != "" {
		return false
	}
	note := func(err error) bool {
		fmt.Fprintf(r.Stderr, "graft: gate: not checked for a light gate, it waits as any: %v\n", err)
		return false
	}
	if !rushWaiting {
		busy, err := r.wouldWait(ctx, stats.GateTask)
		if err != nil {
			return note(err)
		}
		if !busy {
			return false
		}
	}
	recs, since, err := r.lightGateRecords()
	if err != nil {
		return note(err)
	}
	info, err := os.Stat(filepath.Join(r.Root, ".graft.yaml"))
	if err != nil {
		return note(fmt.Errorf("config age: %w", err))
	}
	return stats.LightGateForKey(recs, filepath.Clean(r.Root), since, info.ModTime(), key)
}

// lightGateRecords loads the journal runs a light gate is judged by: those of
// the last lightGateWindow. The config mtime is retained separately as the
// compatibility boundary for journal records written before gate keys.
func (r *Runner) lightGateRecords() ([]stats.Record, time.Time, error) {
	if h := r.gateHistory; h != nil {
		if !h.loaded {
			h.records, h.since, h.err = r.readLightGateRecords()
			h.loaded = true
		}
		return h.records, h.since, h.err
	}
	return r.readLightGateRecords()
}

var loadGateHistory = stats.LoadGateHistory

func (r *Runner) readLightGateRecords() ([]stats.Record, time.Time, error) {
	since := time.Now().Add(-lightGateWindow)
	_, err := os.Stat(filepath.Join(r.Root, ".graft.yaml"))
	if err != nil {
		return nil, since, fmt.Errorf("config age: %w", err)
	}
	path, err := stats.Path()
	if err != nil {
		return nil, since, err
	}
	recs, err := loadGateHistory(path, filepath.Clean(r.Root), since)
	return recs, since, err
}

// lightGateWindow is how far back the runs of a light gate are looked for.
const lightGateWindow = 30 * 24 * time.Hour

// enterLightGate lets a light gate run without the queue, its heavy tasks
// with it, under the memory ceiling of any heavy work.
func (r *Runner) enterLightGate(ctx context.Context) (func() error, error) {
	if err := r.holdCeiling(ctx, stats.GateTask, "", ""); err != nil {
		return nil, err
	}
	fmt.Fprintf(r.Stderr, "graft: gate: light (its last %d runs under %g s CPU and %g MB), not waiting for the machine\n", stats.LightGateRuns, stats.LightGateCPUSec, stats.LightGateTreeMemMB)
	r.heavy++
	return func() error {
		r.heavy--
		return nil
	}, nil
}

// AdmittedEnv marks the steps of a heavy task this machine admitted: a graft
// they start was admitted with them and does not queue again.
const AdmittedEnv = "GRAFT_ADMITTED"

// HeavyRefusalEnv marks built-in lifecycle tasks whose callers cannot ask
// the user to rerun them with --heavy, while retaining their normal queue.
const HeavyRefusalEnv = "GRAFT_HEAVY_REFUSAL_BYPASS"

// admit waits until the machine takes a heavy task and returns how long it
// waited, by why, and the release the task calls when it ends.
func (r *Runner) admit(ctx context.Context, name string, log io.Writer) (loadgate.Admission, func() error, error) {
	if r.admitTask == nil && (r.heavy > 0 || os.Getenv(AdmittedEnv) != "") {
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	wait, err := r.prepareAdmission(name, log)
	if err != nil {
		return loadgate.Admission{}, nil, err
	}
	return wait(ctx)
}

// Resolve the runner's mutable configuration and profile before starting
// a wait concurrently with a remote command.
func (r *Runner) prepareAdmission(name string, log io.Writer, extra ...loadgate.Option) (admissionWait, error) {
	wait, err := r.prepareOwnAdmission(name, log, extra...)
	if path := os.Getenv(AdmissionEnv); err == nil && path != "" && os.Getenv(AdmittedEnv) == "" {
		wait = outerAdmission(path, name, log, wait)
	}
	return wait, err
}

func (r *Runner) prepareOwnAdmission(name string, log io.Writer, extra ...loadgate.Option) (admissionWait, error) {
	placement := r.localPlacement()
	if r.admitTask != nil {
		admit := r.admitTask
		return func(ctx context.Context) (loadgate.Admission, func() error, error) { return admit(ctx, name) }, nil
	}
	l, err := r.Load()
	if err != nil {
		return nil, err
	}
	lockPath, err := loadLock()
	if err != nil {
		return nil, err
	}
	var priority *loadgate.Priority
	p, ok, err := loadgate.PriorityFromEnv()
	if err != nil {
		return nil, err
	}
	if ok {
		priority = &p
	}
	options := append([]loadgate.Option{loadgate.ForPlacement(placement), loadgate.InRush(r.project(), r.rushRun())}, extra...)
	if n := len(r.frames); n > 0 && r.frames[n-1].task == name && r.frames[n-1].rerun != nil {
		options = append(options, loadgate.Rerun(r.frames[n-1].rerunPlace))
	}
	if n := len(r.frames); n > 0 && r.frames[n-1].task == name && l.Order == userconfig.OrderCost {
		options = append(options, loadgate.ByCost(r.forecastCost(r.frames[n-1])))
	}
	kind, past := r.kind(name), r.pastLoad()
	return func(ctx context.Context) (loadgate.Admission, func() error, error) {
		return loadgate.Wait(ctx, name, kind, priority, l, lockPath, log, past, options...)
	}, nil
}

// pastLoad is the run's authorization to pass CPU load limits: the command's
// --past-load, else the project's past_load key, which covers every heavy run
// of the project, nested and worker-started ones too.
func (r *Runner) pastLoad() string {
	if r.PastLoad != "" {
		return r.PastLoad
	}
	if r.Config != nil && r.Config.PastLoad != "" {
		reason := strings.TrimSpace(r.Config.PastLoad)
		if reason == "" { //nolint:config-value-fallback // Directly constructed Config values can bypass validation and still need an auditable reason.
			reason = config.NoReason
		}
		return ".graft.yaml past_load: " + reason
	}
	return ""
}

// kind is the heavy task name's kind for the admission: the profile of the
// running task of that name, or of a task of that name.
func (r *Runner) kind(name string) string {
	if n := len(r.frames); n > 0 && r.frames[n-1].task == name {
		return r.profile(r.frames[n-1])
	}
	return r.profile(&frame{task: name})
}

// loadLock is the lock of this machine's heavy queue.
func loadLock() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the cache for the load queue: %w", err)
	}
	return filepath.Join(cache, "graft", "load.lock"), nil
}

// heavyEnv gives a step its threads through GOMAXPROCS, Go's default -p.
// Keeping the count out of GOFLAGS preserves cached tests that read it.
func (r *Runner) heavyEnv(env, own []string, t *config.Task, threads string) ([]string, error) {
	if r.HeavyRefusalAllowed {
		env = append(env, HeavyRefusalEnv+"=1")
	}
	if threads != "" {
		env = r.heavyThreadEnv(env, own, t, threads)
	}
	if threads != "" || t.Env[goFlagsEnv] != "" {
		flags, err := r.stepGoFlags(own, t, threads != "")
		if err != nil {
			return nil, err
		}
		env = append(env, goFlagsEnv+"="+flags)
	}
	return r.heavyAdmissionEnv(env)
}

// heavyThreadEnv gives heavy work the admitted threads over the caller's
// GOMAXPROCS, which sessions set to 1 for what runs without the queue.
func (r *Runner) heavyThreadEnv(env, own []string, t *config.Task, threads string) []string {
	heavy := t.Heavy || r.heavy > 0
	if heavy {
		env = append(env, ThreadsEnv+"="+threads)
	}
	local := len(r.frames) == 0 || !r.frames[len(r.frames)-1].remote
	if n, err := strconv.Atoi(threads); r.halfProcs > 0 && local && (err != nil || n > r.halfProcs) {
		threads = strconv.Itoa(r.halfProcs)
	}
	_, ownProcs := lookupEnv(own, "GOMAXPROCS")
	_, procs := lookupEnv(env, "GOMAXPROCS")
	if !ownProcs && (heavy || !procs) {
		env = append(env, "GOMAXPROCS="+threads)
	}
	return env
}

func (r *Runner) heavyAdmissionEnv(env []string) ([]string, error) {
	if (r.heavy > 0 || r.early != nil) && len(r.frames) > 0 && !r.frames[len(r.frames)-1].remote {
		switch {
		case r.heavy == 0:
			env = append(env, AdmissionEnv+"="+r.early.path, HeavyRefusalEnv+"=1")
		case !r.frames[len(r.frames)-1].rerunPriority:
			env = append(env, AdmittedEnv+"=1", AdmissionEnv+"=")
		}
		if r.heavyPlace.Scope != "" {
			env = append(env, HeldScopeEnv+"="+r.heavyPlace.Scope)
		}
	}
	return env, nil
}

// Why a task waited besides the machine, whose waits are loadgate's Why
// constants.
const (
	// WhyHost is the admission wait reported by remote_heavy's host.
	WhyHost = "host"
	// WhyLock is the wait for a task lock or the repository's, held by another
	// graft.
	WhyLock = "lock"
	// WhySudo is the wait for a deploy's sudo confirmation.
	WhySudo = "sudo"
	// WhyDeploy is the wait for another deployment to finish before install.
	WhyDeploy = "deploy"
	// WhyInstall is the wait, after a confirmation inside a deploy, for an
	// install already replacing binaries.
	WhyInstall = "install"
)

// remoteAdmissionWait finds the first admission notice written by graft on
// the remote host. Other run scripts may use the same line format.
func remoteAdmissionWait(stderr string) time.Duration {
	const prefix, marker, suffix = "graft: ", ": heavy, admitted after ", "s"
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		_, rest, ok := strings.Cut(strings.TrimPrefix(line, prefix), marker)
		if !ok || !strings.HasSuffix(rest, suffix) {
			continue
		}
		value := strings.TrimSuffix(rest, suffix)
		whole, fraction, ok := strings.Cut(value, ".")
		if !ok || whole == "" || len(fraction) != 3 {
			continue
		}
		digits := whole + fraction
		valid := true
		for _, c := range digits {
			if c < '0' || c > '9' {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		d, err := time.ParseDuration(value + "s")
		if err == nil {
			return d
		}
	}
	return 0
}

// remotePCQueueTimeout recognizes the worker's explicit queue timeout reason.
// Exit status 125 alone also covers failures after work has started.
func remotePCQueueTimeout(stderr string, code int) bool {
	const prefix = "worker: очередь PC дольше "
	if code != 125 {
		return false
	}
	var last string
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) != "" {
			last = line
		}
	}
	value, ok := strings.CutPrefix(last, prefix)
	if !ok {
		return false
	}
	_, err := time.ParseDuration(value)
	return err == nil
}

// Waited adds a wait before steps (the load, a lock, a confirmation) to
// every running task: the innermost's own and those it runs under, whose
// wall time holds it too. why says what it waited for.
func (r *Runner) Waited(why string, d time.Duration) {
	if d <= 0 {
		return
	}
	end := time.Now()
	r.waitedBetween(why, end.Add(-d), end)
}

func (r *Runner) waitedBetween(why string, start, end time.Time) {
	r.recordWaitSpan(stats.NewWaitSpan(start, end, why), nil)
}

func (r *Runner) waitedBetweenContext(ctx context.Context, span stats.WaitSpan) {
	r.recordWaitSpan(span, waitObserverFrom(ctx))
}

func (r *Runner) recordWaitSpan(span stats.WaitSpan, fallback func(stats.WaitSpan)) {
	d := span.End.Sub(span.Start)
	for _, f := range r.frames {
		f.use.Wait += d
		f.use.WaitSpans = append(f.use.WaitSpans, span)
		if f.use.WaitWhy == nil {
			f.use.WaitWhy = map[string]time.Duration{}
		}
		f.use.WaitWhy[span.Why] += d
	}
	observer := fallback
	for i := len(r.frames) - 1; i >= 0; i-- {
		if r.frames[i].waitObserver != nil {
			observer = r.frames[i].waitObserver
			break
		}
	}
	if observer != nil {
		observer(span)
	}
}

func waitObserverFrom(ctx context.Context) func(stats.WaitSpan) {
	if ctx == nil {
		return nil
	}
	observer, _ := ctx.Value(waitObserverKey{}).(func(stats.WaitSpan))
	return observer
}

// WaitedIn adds a wait of d that ends now to the tasks ctx was made for, if any.
func WaitedIn(ctx context.Context, why string, d time.Duration) {
	if observe := waitObserverFrom(ctx); observe != nil && d > 0 {
		end := time.Now()
		observe(stats.NewWaitSpan(end.Add(-d), end, why))
	}
}

// waitsContext is ctx for work of the running tasks outside this runner: its
// waits are theirs.
func (r *Runner) waitsContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, waitObserverKey{}, func(span stats.WaitSpan) {
		r.waitedBetweenContext(ctx, span)
	})
}

// waitedFor adds the waits of a heavy task's admission.
func (r *Runner) waitedFor(a loadgate.Admission) {
	if len(a.WaitSpans) > 0 {
		for _, span := range a.WaitSpans {
			r.waitedBetween(span.Why, span.Start, span.End)
		}
	} else {
		// Synthetic admissions can provide totals without intervals.
		start := time.Now().Add(-a.Waits.Total())
		for _, why := range slices.Sorted(maps.Keys(a.Waits)) {
			d := a.Waits[why]
			if d > 0 {
				end := start.Add(d)
				r.waitedBetween(why, start, end)
				start = end
			}
		}
	}
	if n := len(r.frames); n > 0 && a.WaitedBehind != "" {
		r.frames[n-1].waitedBehind = a.WaitedBehind
	}
}

// ThreadsEnv carries the user config's load.threads into a heavy task.
const ThreadsEnv = "GRAFT_THREADS"

// threads fills {threads} in the step, its echoed source included, and
// returns the thread count for a heavy task's GRAFT_THREADS: "" when the step
// does not use it and the task is not heavy.
func (r *Runner) threads(s config.Step, t *config.Task) (config.Step, string, error) {
	remote := len(r.frames) > 0 && r.frames[len(r.frames)-1].remote
	return r.threadsForLocation(s, t, remote)
}

func (r *Runner) threadsForLocation(s config.Step, t *config.Task, remote bool) (config.Step, string, error) {
	uses := strings.Contains(s.Shell, config.ThreadsPlaceholder) ||
		slices.ContainsFunc(s.Argv, func(w string) bool { return strings.Contains(w, config.ThreadsPlaceholder) })
	if !uses && !t.Heavy && r.heavy == 0 && !remote {
		return s, "", nil
	}
	var n string
	if remote {
		rh := r.remoteHeavy
		if rh.Threads == 0 {
			if uses {
				return s, "", fmt.Errorf("%s in a step run on %s: set remote_heavy.threads", config.ThreadsPlaceholder, rh.Host)
			}
			return s, "", nil
		}
		n = strconv.Itoa(rh.Threads)
	} else {
		l, err := r.Load()
		if err != nil {
			return s, "", err
		}
		n = strconv.Itoa(l.Threads)
	}
	s.Shell = strings.ReplaceAll(s.Shell, config.ThreadsPlaceholder, n)
	s.Source = strings.ReplaceAll(s.Source, config.ThreadsPlaceholder, n)
	s.Argv = slices.Clone(s.Argv)
	for i, w := range s.Argv {
		s.Argv[i] = strings.ReplaceAll(w, config.ThreadsPlaceholder, n)
	}
	return s, n, nil
}

// Hold takes a named lock for who the way a task's lock is taken, so tasks
// run while it is held reuse it instead of waiting for it.
func (r *Runner) Hold(ctx context.Context, who string, l *config.TaskLock) (func() error, error) {
	release, _, err := r.lock(ctx, who, l)
	return release, err
}

// lock takes the task's named lock. A lock this invocation already holds is
// reused: a task inside a task under the same lock would otherwise wait for
// itself. Upgrading read to write is refused for the same reason.
func (r *Runner) lock(ctx context.Context, task string, l *config.TaskLock) (release func() error, waited time.Duration, err error) {
	noop := func() error { return nil }
	if l == nil {
		return noop, 0, nil
	}
	mode := lock.Shared
	if l.Mode == "write" {
		mode = lock.Exclusive
	}
	if held, ok := r.held[l.Name]; ok {
		if held == lock.Shared && mode == lock.Exclusive {
			return nil, 0, fmt.Errorf("task %s needs the %s lock for writing, but it is held for reading by an outer task", task, l.Name)
		}
		return noop, 0, nil
	}
	lk, err := lock.AcquireMode(ctx, filepath.Join(r.LockDir, l.Name+".lock"), mode, r.Config.Lock.Timeout, "graft "+task, r.Stderr)
	if err != nil {
		return nil, 0, err
	}
	r.startRushRun()
	r.held[l.Name] = mode
	if lk.Waited > 0 && len(r.frames) > 0 {
		r.frames[len(r.frames)-1].waitedBehind = lk.WaitedBehind
	}
	return func() error {
		delete(r.held, l.Name)
		return lk.Release()
	}, lk.Waited, nil
}

// argv is the command of a step that is not a shell line, the arguments in
// it; in a tests: go step packages among them replace the step's own.
func (r *Runner) argv(s config.Step, t *config.Task, args []string, vars map[string]string) ([]string, error) {
	own := s.Argv
	if t.Tests == config.TestsGo {
		var dropped []string
		if own, dropped = ownPackages(s.Argv, args); len(dropped) > 0 {
			fmt.Fprintf(r.Stderr, "graft: the packages after -- replace %s of the step\n", strings.Join(dropped, " "))
		}
	}
	return envs.ExpandArgv(own, args, r.lookup.With(vars))
}

// repo is the repository at Root, opened once. With NoTree Git is not asked
// again: on remote_heavy's host its refusal counts as the step using Git.
func (r *Runner) repo() (*gitx.Repo, error) {
	if r.Repo == nil {
		if r.NoTree {
			return nil, gitx.ErrNotRepo
		}
		repo, err := gitx.Open(r.Root)
		if err != nil {
			return nil, err
		}
		r.Repo = repo
	}
	return r.Repo, nil
}

// install expands source patterns, validates each binary, then installs it.
func (r *Runner) install(ctx context.Context, s config.Step, t *config.Task) error {
	files, err := r.installFiles(s, t)
	if err != nil {
		return err
	}
	repo, err := r.repo()
	if err != nil {
		return fmt.Errorf("install: opening repository: %w", err)
	}
	head, err := repo.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("install: reading HEAD: %w", err)
	}
	head = strings.TrimSpace(head)
	r.installGateMu.Lock()
	gateHead := r.installGateHead
	r.installGateMu.Unlock()
	if gateHead != "" {
		changed, statusErr := repo.ChangedFilesIncludingSubmodules()
		if statusErr != nil {
			return fmt.Errorf("install: checking tree after gate: %w", statusErr)
		}
		if head != gateHead || len(changed) > 0 {
			return errors.New("install: the tree changed after the gate")
		}
	}
	candidates := make([]installCandidate, 0, len(files))
	for _, file := range files {
		candidate, err := prepareInstall(ctx, repo, head, file, s.Install.To)
		if err != nil {
			return err
		}
		candidates = append(candidates, candidate)
	}
	var hosts []string
	switch cfg, _, err := userconfig.Load(); {
	case errors.Is(err, userconfig.ErrNotFound):
	case err != nil:
		return fmt.Errorf("reading install hosts: %w", err)
	default:
		hosts = cfg.Install.Hosts
	}
	destinations := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		destinations = append(destinations, candidate.destination)
	}
	replacing, err := deploystate.WaitForOthers(ctx, r.Config.Lock.Timeout, r.Stderr, strings.Join(destinations, ", "), func(start, end time.Time) {
		r.waitedBetween(WhyDeploy, start, end)
	})
	if err != nil {
		return err
	}
	// A deploy that starts after this scan sees each local atomic replacement
	// whole; host copies use rsync's atomic file replacement too. A deploy
	// confirmed meanwhile waits until replacing is released, once the host
	// copies are done too, failed or not.
	//
	// The destination's lock comes after the wait, which may be for a deploy
	// whose own step installs there, and is held until the host copies are
	// done: an install that waited for it sees what the one before it left,
	// here and on the hosts.
	lk, err := r.lockDestination(ctx, candidates[0].destination)
	if err == nil {
		// Every file is installed here before any host: a host down does not
		// leave the rest of them old here.
		candidates, err = r.writeInstalls(head, candidates)
		if err == nil {
			err = r.copyInstallToHosts(ctx, hosts, candidates)
		}
		err = errors.Join(err, lk.Release())
	}
	if releaseErr := replacing(); releaseErr != nil {
		err = errors.Join(err, fmt.Errorf("install: releasing the install marker: %w", releaseErr))
	}
	return err
}

// lockDestination takes the lock of the directory dest is in, one for every
// repository that installs there.
func (r *Runner) lockDestination(ctx context.Context, dest string) (*lock.Lock, error) {
	dir, err := filepath.Abs(filepath.Dir(dest))
	if err != nil {
		return nil, fmt.Errorf("install: resolving the destination %s: %w", dest, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("install: creating destination directory: %w", err)
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, fmt.Errorf("install: resolving the destination %s: %w", dest, err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("install: locating the lock of %s: %w", dir, err)
	}
	path := filepath.Join(cache, "graft", "install-locks", fmt.Sprintf("%x.lock", sha256.Sum256([]byte(dir))))
	lk, err := lock.Acquire(ctx, path, r.Config.Lock.Timeout, "graft: install to "+dir, r.Stderr)
	if err != nil {
		return nil, fmt.Errorf("install: %w", err)
	}
	r.Waited(WhyLock, lk.Waited)
	return lk, nil
}

// installRun is what one install task, with the tasks it runs, has put in
// place.
type installRun struct {
	head      string
	written   []string // destinations of the Go binaries
	overtaken bool     // a later commit was installed there meanwhile
	installed []Installed
}

// Installed is a file an install task put in place.
type Installed struct {
	Head, Destination string
	// Version is the project's version at Head, "" when it has none.
	Version string
	// Previous is the commit of the Go binary that was there, "" when no
	// file or a file without one was.
	Previous string
	// TaskFailed is set when a later step of the task failed.
	TaskFailed bool
}

// keepInstalled keeps what a finished install task installed for
// NoteInstalls. It runs in the tree the task ran in, whose version it reads.
func (r *Runner) keepInstalled(run *installRun, failed bool) {
	if len(run.installed) == 0 {
		return
	}
	version := ""
	if r.version != nil {
		version = *r.version
	} else if r.Version != nil {
		v, ok, err := r.Version()
		if err != nil {
			fmt.Fprintf(r.Stderr, "graft: warning: install: the project version is not known: %v\n", err)
		}
		if ok {
			version = v
		}
	}
	for _, in := range run.installed {
		in.Version, in.TaskFailed = version, failed
		r.installed = append(r.installed, in)
	}
}

// writeInstalls puts the candidates in place and returns them, or none of
// them when one of their destinations holds a later commit than head already,
// installed while this install ran: a file without a revision cannot be told
// apart, so it stays with the binary beside it. The caller holds the
// destination's lock.
func (r *Runner) writeInstalls(head string, candidates []installCandidate) ([]installCandidate, error) {
	run := r.installRun
	if run == nil {
		run = &installRun{} // a step outside an install task has no steps to stop
	}
	run.head = head
	stamped := slices.Clone(run.written)
	for _, candidate := range candidates {
		if candidate.stamped {
			stamped = append(stamped, candidate.destination)
		}
	}
	at, later, err := r.overtakenBy(run, stamped)
	if err != nil {
		return nil, err
	}
	if at != "" {
		for _, candidate := range candidates {
			fmt.Fprintf(r.Stderr, "graft: install: %s %s not installed: %s has the later commit %s\n", candidate.name, shortRevision(head), at, shortRevision(later))
		}
		return nil, nil
	}
	var installed []Installed
	for i, candidate := range candidates {
		if r.NoteInstalls != nil {
			destination, err := filepath.Abs(candidate.destination)
			if err != nil {
				return nil, fmt.Errorf("install destination %s: %w", candidate.destination, err)
			}
			installed = append(installed, Installed{Head: head, Destination: destination, Previous: revisionInstalled(destination)})
		}
		if candidates[i].unchanged, err = sameFile(candidate.destination, candidate.data, candidate.mode); err != nil {
			return nil, fmt.Errorf("install destination %s: %w", candidate.destination, err)
		}
	}
	for i, candidate := range candidates {
		if err := r.writeInstall(candidate); err != nil {
			return nil, err
		}
		// Kept one by one: a later file that fails leaves this one in place.
		if r.NoteInstalls != nil {
			run.installed = append(run.installed, installed[i])
		}
	}
	run.written = stamped
	return candidates, nil
}

// installOvertaken says whether a later commit has been installed over what
// the install task that runs was to install or has installed: its remaining
// steps would put the older commit's files beside the later binary.
func (r *Runner) installOvertaken() (bool, error) {
	run := r.installRun
	if run == nil || run.overtaken || len(run.written) == 0 {
		return run != nil && run.overtaken, nil
	}
	at, later, err := r.overtakenBy(run, run.written)
	if at != "" {
		fmt.Fprintf(r.Stderr, "graft: install: %s has the later commit %s\n", at, shortRevision(later))
	}
	return run.overtaken, err
}

// overtakenBy finds the first of dests that holds a later commit than the
// run's, "" for none, and marks the run overtaken. It is an error when others
// of dests do not hold one: the install that put it there was of a part, and
// nothing brings the rest up to it.
func (r *Runner) overtakenBy(run *installRun, dests []string) (at, later string, err error) {
	repo, err := r.mainRepo()
	if err != nil {
		return "", "", err
	}
	mainHead, err := repo.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("install: reading HEAD: %w", err)
	}
	if strings.TrimSpace(mainHead) == run.head {
		return "", "", nil // the older commit was asked for
	}
	var stale []string
	for _, dest := range dests {
		revision, err := laterInstalled(repo, run.head, dest)
		switch {
		case err != nil:
			return "", "", fmt.Errorf("install %s: %w", filepath.Base(dest), err)
		case revision == "":
			stale = append(stale, dest)
		case at == "":
			at, later = dest, revision
		}
	}
	if at == "" {
		return "", "", nil
	}
	run.overtaken = true
	if len(stale) > 0 {
		return "", "", fmt.Errorf("install: %s has the later commit %s, installed meanwhile, but %s does not: run the install again", at, shortRevision(later), strings.Join(stale, ", "))
	}
	return at, later, nil
}

// mainRepo is the main tree's repository: a clean clone has no commit made
// after it.
func (r *Runner) mainRepo() (*gitx.Repo, error) {
	if r.snapshot != nil {
		return r.snapshot.main, nil
	}
	repo, err := r.repo()
	if err != nil {
		return nil, fmt.Errorf("install: opening repository: %w", err)
	}
	return repo, nil
}

// checkLeftInstalls is an error when a file that steps, left out for a later
// install, would have installed is missing or a binary not of a later commit:
// that install was of a part, and nothing brings this file up to it.
func (r *Runner) checkLeftInstalls(ctx context.Context, name string, t *config.Task, steps []config.Step) error {
	repo, err := r.mainRepo()
	if err != nil {
		return err
	}
	var stale []string
	var failed []error
	r.visitTaskGraph(steps, t, name, false, func(_ string, task *config.Task, steps []config.Step) {
		for _, s := range steps {
			if s.Install == nil {
				continue
			}
			left, err := r.leftInstalls(ctx, repo, s, task)
			if err != nil {
				failed = append(failed, err)
			}
			stale = append(stale, left...)
		}
	})
	if err := errors.Join(failed...); err != nil {
		return err
	}
	if len(stale) > 0 {
		return fmt.Errorf("install: a later commit was installed meanwhile, but not to %s: run the install again", strings.Join(stale, ", "))
	}
	return nil
}

func (r *Runner) leftInstalls(ctx context.Context, repo *gitx.Repo, s config.Step, t *config.Task) ([]string, error) {
	destination, err := installDestination(ctx, s.Install.To)
	if err != nil {
		return nil, fmt.Errorf("install destination: %w", err)
	}
	names, err := r.installedNames(s, t, destination)
	if err != nil {
		return nil, err
	}
	var stale []string
	for _, name := range names {
		dest := filepath.Join(destination, name)
		if _, err := os.Stat(dest); errors.Is(err, os.ErrNotExist) {
			stale = append(stale, dest)
			continue
		} else if err != nil {
			return nil, fmt.Errorf("install destination: %w", err)
		}
		info, err := buildinfo.ReadFile(dest)
		if err != nil { //nolint:silent-error-handling // Missing or non-Go installs have no commit to compare.
			continue
		}
		if _, stamped := installSetting(info, "vcs.revision"); !stamped {
			continue
		}
		later, err := laterInstalled(repo, r.installRun.head, dest)
		if err != nil {
			return nil, fmt.Errorf("install %s: %w", name, err)
		}
		if later == "" {
			stale = append(stale, dest)
		}
	}
	return stale, nil
}

func stepSources(steps []config.Step) string {
	sources := make([]string, 0, len(steps))
	for _, s := range steps {
		sources = append(sources, strconv.Quote(s.Source))
	}
	return strings.Join(sources, ", ")
}

// revisionInstalled is the commit the installed Go binary names, "" when
// there is no file yet or it names none.
func revisionInstalled(dest string) string {
	info, err := buildinfo.ReadFile(dest)
	if err != nil { //nolint:error-masking,silent-error-handling // Missing or non-Go installs have no revision to compare.
		return ""
	}
	revision, _ := installSetting(info, "vcs.revision")
	return revision
}

// laterInstalled is the Go revision of the installed file when it is a
// descendant of head in repo, "" for a file without one, an unrelated commit
// or one repo does not have.
func laterInstalled(repo *gitx.Repo, head, dest string) (string, error) {
	revision := revisionInstalled(dest)
	if revision == "" || revision == head {
		return "", nil
	}
	if known, err := repo.RefExists(revision + "^{commit}"); err != nil || !known {
		return "", err
	}
	if later, err := repo.IsAncestor(head, revision); err != nil || !later {
		return "", err
	}
	return revision, nil
}

func (r *Runner) copyInstallToHosts(ctx context.Context, hosts []string, candidates []installCandidate) error {
	var errs []error
	for _, host := range hosts {
		missed, reason, err := copyInstallToHost(ctx, host, candidates, func(candidate installCandidate) error {
			abs, err := filepath.Abs(candidate.destination)
			if err != nil {
				return fmt.Errorf("resolving destination %s: %w", candidate.destination, err)
			}
			sum := sha256.Sum256(candidate.data)
			if err := recordHostCopy(host, abs, fmt.Sprintf("%x", sum)); err != nil {
				return err
			}
			fmt.Fprintf(r.Stderr, "graft: install: %s %s -> %s:%s\n", candidate.name, shortRevision(candidate.revision), host, candidate.destination)
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("install to %s: %w", host, err))
		}
		switch {
		case len(missed) > 0 && ctx.Err() != nil:
			errs = append(errs, fmt.Errorf("install to %s: %w; not there: %s", host, ctx.Err(), strings.Join(missed, ", ")))
		case len(missed) > 0:
			fmt.Fprintf(r.Stderr, "graft: warning: install to %s: rsync: %s; not there: %s\n", host, reason, strings.Join(missed, ", "))
		}
	}
	return errors.Join(errs...)
}

func copyInstallToHost(ctx context.Context, host string, candidates []installCandidate, record func(installCandidate) error) (missed []string, reason string, err error) {
	for i, candidate := range candidates {
		tmp, err := os.CreateTemp("", "graft-host-copy-*")
		if err != nil {
			return nil, "", fmt.Errorf("creating host install copy: %w", err)
		}
		tmpName := tmp.Name()
		_, err = tmp.Write(candidate.data)
		if err == nil {
			err = tmp.Chmod(candidate.mode)
		}
		closeErr := tmp.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(tmpName)
			return nil, "", fmt.Errorf("preparing host install copy: %w", err)
		}
		cmd, err := execx.CommandContext(ctx, execx.ShortGrace, "rsync", "--archive", "--mkpath", "-e", "ssh -o BatchMode=yes -o ConnectTimeout=10", tmpName, host+":"+candidate.destination)
		if err != nil {
			_ = os.Remove(tmpName) //nolint:ignored-error // Failed cleanup must not replace the command creation result.
			return installCandidateNames(candidates[i:]), err.Error(), nil
		}
		out, err := cmd.CombinedOutput()
		_ = os.Remove(tmpName) //nolint:ignored-error // Failed cleanup must not replace the rsync result.
		if err != nil {
			// rsync's last line is its own summary ("unexplained error");
			// ssh's reason comes before it, so every line is kept.
			var lines []string
			for line := range strings.SplitSeq(string(out), "\n") {
				if line = strings.TrimSpace(line); line != "" {
					lines = append(lines, line)
				}
			}
			reason := strings.Join(lines, "; ")
			if reason == "" {
				reason = err.Error()
			}
			return installCandidateNames(candidates[i:]), reason, nil
		}
		if err := record(candidate); err != nil {
			return nil, "", err
		}
	}
	return nil, "", nil
}

func installCandidateNames(candidates []installCandidate) []string {
	names := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		names = append(names, candidate.name)
	}
	return names
}

type installCandidate struct {
	name, revision, destination, source string
	data                                []byte
	mode                                os.FileMode
	unchanged                           bool
	stamped                             bool // the file itself names its revision
}

func prepareInstall(ctx context.Context, repo *gitx.Repo, head, file, to string) (installCandidate, error) {
	name := filepath.Base(file)
	info, err := os.Stat(file)
	if err != nil {
		return installCandidate{}, fmt.Errorf("install %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return installCandidate{}, fmt.Errorf("install %s: not a regular file", name)
	}
	build, buildErr := buildinfo.ReadFile(file)
	revision, hasRevision := installSetting(build, "vcs.revision")
	rev := head
	if buildErr == nil && hasRevision {
		if modified, ok := installSetting(build, "vcs.modified"); ok && modified == "true" {
			return installCandidate{}, fmt.Errorf("install %s: refusing uncommitted binary (revision %s)", name, shortRevision(revision))
		}
		if revision != head {
			return installCandidate{}, fmt.Errorf("install %s: binary revision %s does not match HEAD %s", name, shortRevision(revision), shortRevision(head))
		}
		rev = revision
	} else {
		if buildErr == nil && filepath.Clean(repo.GitDir) != filepath.Clean(repo.CommonDir) {
			return installCandidate{}, refusingLinkedWorktreeBinary(repo, name)
		}
		clean, err := repo.IsClean()
		if err != nil {
			return installCandidate{}, fmt.Errorf("install %s: checking clean tree: %w", name, err)
		}
		if !clean {
			return installCandidate{}, fmt.Errorf("install %s: refusing binary without Go revision; working tree must be clean", name)
		}
	}
	destination, err := installDestination(ctx, to)
	if err != nil {
		return installCandidate{}, fmt.Errorf("install destination for %s: %w", name, err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return installCandidate{}, fmt.Errorf("install %s: reading file: %w", name, err)
	}
	dest := filepath.Join(destination, name)
	mode := installMode(info.Mode().Perm(), data, to)
	return installCandidate{name: name, revision: rev, destination: dest, source: file, data: data, mode: mode, stamped: buildErr == nil && hasRevision}, nil
}

func refusingLinkedWorktreeBinary(repo *gitx.Repo, name string) error {
	main, err := repo.MainWorktreePath()
	if err != nil {
		return fmt.Errorf("install %s: %w", name, err)
	}
	return fmt.Errorf("install %s: refusing Go binary without vcs.revision from linked worktree; go build does not embed VCS metadata there, install from the main worktree (%s) after merging", name, main)
}

// installMode is the mode a file is installed with: executable for a file
// that is a program here, starts with #! or goes to the tools directory (to
// empty), the source's own mode without execution, at most 0644, for the
// rest, like a systemd unit.
func installMode(source os.FileMode, data []byte, to string) os.FileMode {
	if to == "" || source&0o111 != 0 || bytes.HasPrefix(data, []byte("#!")) {
		return 0o755
	}
	return source & 0o644
}

// sameFile tells whether dest is a regular file holding data, executable when
// mode is and only then. A symlink is never the same: it may lead to the build
// output, which the next build changes behind the install, so the rename
// replaces the link with a file.
func sameFile(dest string, data []byte, mode os.FileMode) (bool, error) {
	fi, err := os.Lstat(dest)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking the installed file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return false, nil
	}
	if (fi.Mode().Perm()&0o111 != 0) != (mode&0o111 != 0) {
		return false, nil
	}
	existing, err := os.ReadFile(dest)
	if err != nil {
		return false, fmt.Errorf("reading the installed file: %w", err)
	}
	return bytes.Equal(existing, data), nil
}

func (r *Runner) writeInstall(candidate installCandidate) error {
	if candidate.unchanged {
		fmt.Fprintf(r.Stderr, "graft: install: %s %s unchanged: %s\n", candidate.name, shortRevision(candidate.revision), candidate.destination)
		return nil
	}
	if err := installAtomic(candidate.destination, candidate.data, candidate.mode); err != nil {
		return fmt.Errorf("install %s to %s: %w", candidate.name, candidate.destination, err)
	}
	fmt.Fprintf(r.Stderr, "graft: install: %s %s -> %s\n", candidate.name, shortRevision(candidate.revision), candidate.destination)
	return nil
}

func installSetting(info *debug.BuildInfo, key string) (string, bool) {
	if info == nil {
		return "", false
	}
	for _, setting := range info.Settings {
		if setting.Key == key {
			return setting.Value, true
		}
	}
	return "", false
}

func installDestination(ctx context.Context, to string) (string, error) {
	if to == "" {
		return tools.InstallDir(ctx)
	}
	return userconfig.ExpandHome(to)
}

func shortRevision(rev string) string {
	if len(rev) > 7 {
		return rev[:7]
	}
	return rev
}

func installAtomic(dest string, data []byte, mode os.FileMode) (err error) {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating destination directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".graft-install-*")
	if err != nil {
		return fmt.Errorf("creating temporary file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if e := os.Remove(tmpName); e != nil && !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("removing temporary file: %w", e))
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		return errors.Join(fmt.Errorf("writing temporary file: %w", err), tmp.Close())
	}
	if err = tmp.Chmod(mode); err != nil {
		return errors.Join(fmt.Errorf("setting mode %s: %w", mode, err), tmp.Close())
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("closing temporary file: %w", err)
	}
	if err = os.Rename(tmpName, dest); err == nil {
		return nil
	}
	return fmt.Errorf("replacing destination: %w", err)
}

// installFiles expands an install step's paths exactly as install does.
func (r *Runner) installFiles(s config.Step, t *config.Task) ([]string, error) {
	if len(strings.Fields(s.Install.Path)) == 0 {
		return nil, errors.New("install: empty path")
	}
	return r.installMatches(s, t, func(pattern string) ([]string, error) {
		return nil, fmt.Errorf("install glob %q matched no files", pattern)
	})
}

// installedNames are the names an install step gives its files in the
// destination. When a glob has no local matches yet, use its basename to find
// possible installed files; revision checks below discard binaries from other
// repositories.
func (r *Runner) installedNames(s config.Step, t *config.Task, destination string) ([]string, error) {
	files, err := r.installMatches(s, t, func(pattern string) ([]string, error) {
		base := filepath.Base(filepath.FromSlash(pattern))
		if strings.ContainsAny(base, "*?[") {
			return installedMatches(destination, base)
		}
		return []string{filepath.FromSlash(pattern)}, nil
	})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, filepath.Base(file))
	}
	return names, nil
}

// installedMatches are the regular files of the install directory whose
// name matches base. The directory is listed, not globbed: its own path may
// hold glob characters. A FIFO or device is left out: reading its build
// info would wait for a writer.
func installedMatches(destination, base string) ([]string, error) {
	entries, err := os.ReadDir(destination)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listing the install directory: %w", err)
	}
	var names []string
	for _, e := range entries {
		ok, err := filepath.Match(base, e.Name())
		if err != nil {
			return nil, fmt.Errorf("install pattern %s: %w", base, err)
		}
		if !ok {
			continue
		}
		// Stat, not the entry's Lstat: a symlink to a binary counts.
		info, err := os.Stat(filepath.Join(destination, e.Name()))
		if err != nil { //nolint:silent-error-handling // An entry gone, dangling or unreadable since the listing is not an installed binary to check.
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		names = append(names, e.Name())
	}
	return names, nil
}

// installMatches globs each path of an install step in the task's
// directory; a path matching nothing gets what unmatched says.
func (r *Runner) installMatches(s config.Step, t *config.Task, unmatched func(pattern string) ([]string, error)) ([]string, error) {
	var files []string
	for pattern := range strings.FieldsSeq(s.Install.Path) {
		matches, err := filepath.Glob(filepath.Join(r.taskDir(t), filepath.FromSlash(pattern)))
		if err != nil {
			return nil, fmt.Errorf("install glob %q: %w", pattern, err)
		}
		if len(matches) == 0 {
			if matches, err = unmatched(pattern); err != nil {
				return nil, err
			}
		}
		files = append(files, matches...)
	}
	return files, nil
}

// InstallFreshnessWarnings reports installed Go binaries older than reference.
// Missing, unreadable, non-Go or unversioned files are skipped; Git errors
// are returned as advisory warnings.
func (r *Runner) InstallFreshnessWarnings(ctx context.Context, reference string) []string {
	return r.installFreshnessWarnings(ctx, reference, 10*time.Second)
}

func (r *Runner) installFreshnessWarnings(ctx context.Context, reference string, goListBudget time.Duration) []string {
	ctx, cancel := context.WithTimeout(ctx, goListBudget)
	defer cancel()
	repo, repoErr := r.repo()
	if repoErr != nil {
		return []string{fmt.Sprintf("cannot inspect installed binaries: %v", repoErr)}
	}
	var warnings []string
	taskNames := slices.Sorted(maps.Keys(r.Config.Tasks))
	for _, taskName := range taskNames {
		task := r.Config.Tasks[taskName]
		for _, step := range task.Run {
			if step.Install == nil {
				continue
			}
			destination, err := installDestination(ctx, step.Install.To)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("cannot resolve install destination for task %s: %v", taskName, err))
				continue
			}
			names, err := r.installedNames(step, task, destination)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("cannot inspect install paths for task %s: %v", taskName, err))
				continue
			}
			for _, name := range names {
				installed := filepath.Join(destination, name)
				info, err := buildinfo.ReadFile(installed)
				if err != nil { //nolint:silent-error-handling // Missing and non-Go installed files are intentionally ignored.
					continue
				}
				revision, ok := installSetting(info, "vcs.revision")
				if !hasInstallRevision(revision, ok) {
					continue
				}
				count, behind, approximate, err := installBuildRevisionDistance(ctx, repo, r.Root, r.taskDir(task), revision, reference, info)
				if errors.Is(err, errInstallRevisionUnknown) {
					continue
				}
				if err != nil {
					warnings = append(warnings, fmt.Sprintf("cannot check installed binary %s for task %s: %v", name, taskName, err))
					continue
				}
				if !behind {
					continue
				}
				commits := "commits"
				if count == 1 {
					commits = "commit"
				}
				if approximate {
					warnings = append(warnings, fmt.Sprintf("%s is from %s, about %d %s behind (build inputs unknown); run graft %s", name, shortRevision(revision), count, commits, taskName))
				} else {
					warnings = append(warnings, fmt.Sprintf("%s is from %s, %d %s behind; run graft %s", name, shortRevision(revision), count, commits, taskName))
				}
			}
		}
	}
	return warnings
}

// installBuildRevisionDistance counts commits that change inputs of the
// installed main package. A cheap path filter avoids go list for ordinary
// documentation and test-only commits; if package inspection fails, the
// filtered count remains an advisory fallback.
func installBuildRevisionDistance(ctx context.Context, repo *gitx.Repo, repoRoot, taskDir, revision, reference string, info *debug.BuildInfo) (int, bool, bool, error) {
	known, err := repo.RefExists(revision + "^{commit}")
	if err != nil {
		return 0, false, false, fmt.Errorf("checking installed revision %s: %w", shortRevision(revision), err)
	}
	if !known {
		return 0, false, false, errInstallRevisionUnknown
	}
	cheap, err := installCheapInputDistance(repo, revision, reference)
	if err != nil {
		return 0, false, false, err
	}
	if cheap == 0 {
		return 0, false, false, nil
	}
	inputs, err := installPackageInputs(ctx, repoRoot, taskDir, info.Path)
	if err != nil { //nolint:error-masking,silent-error-handling // go list failure keeps the advisory cheap count.
		// Package inspection only refines the advisory; the cheap count remains useful.
		return cheap, true, true, nil
	}
	count, err := installChangedInputCommits(repo, revision, reference, inputs)
	if err != nil {
		return 0, false, false, err
	}
	return count, count > 0, false, nil
}

func installCheapInputDistance(repo *gitx.Repo, revision, reference string) (int, error) {
	paths := []string{".", ":!*_test.go"}
	args := []string{"rev-list", "--count", revision + ".." + reference, "--"}
	args = append(args, paths...)
	out, err := repo.Git(args...)
	if err != nil {
		return 0, err
	}
	var count int
	if _, err := fmt.Sscan(out, &count); err != nil {
		return 0, fmt.Errorf("parsing filtered git revision count %q: %w", out, err)
	}
	return count, nil
}

func installPackageInputs(ctx context.Context, repoRoot, taskDir, importPath string) (map[string]struct{}, error) {
	if importPath == "" {
		return nil, errors.New("installed binary has no main package path")
	}
	data, err := golist.List(ctx, taskDir, "-deps", "-json", importPath)
	if err != nil {
		return nil, err
	}
	inputs := make(map[string]struct{})
	err = decodeGoListPackages(strings.NewReader(data), func(pkg staticcheckPackage) error {
		if pkg.Module == nil {
			return nil
		}
		rel, within, err := packageDirWithin(repoRoot, pkg.Dir)
		if err != nil {
			return err
		}
		if !within {
			return nil
		}
		for _, name := range slices.Concat(pkg.GoFiles, pkg.CgoFiles, pkg.EmbedFiles) {
			inputs[filepath.ToSlash(filepath.Join(rel, name))] = struct{}{}
		}
		if pkg.Module.GoMod != "" {
			modPath, within, err := packageDirWithin(repoRoot, pkg.Module.GoMod)
			if err != nil {
				return err
			}
			if within {
				inputs[modPath] = struct{}{}
				sumPath := strings.TrimSuffix(modPath, ".mod") + ".sum"
				inputs[sumPath] = struct{}{}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("decoding go list package inputs: %w", err)
	}
	return inputs, nil
}

func installChangedInputCommits(repo *gitx.Repo, revision, reference string, inputs map[string]struct{}) (int, error) {
	if len(inputs) == 0 {
		return 0, nil
	}
	paths := slices.Sorted(maps.Keys(inputs))
	args := []string{"log", "--format=%H", revision + ".." + reference, "--"}
	args = append(args, paths...)
	out, err := repo.Git(args...)
	if err != nil {
		return 0, err
	}
	return len(strings.Fields(out)), nil
}

var errInstallRevisionUnknown = errors.New("installed revision is not in this repository")

func hasInstallRevision(revision string, present bool) bool {
	return present && revision != ""
}

// taskDir is the directory a task's steps run in.
func (r *Runner) taskDir(t *config.Task) string {
	if t.Dir != "" {
		return filepath.Join(r.Root, filepath.FromSlash(t.Dir))
	}
	return r.Root
}

// goFlags is the GOFLAGS go sees in env (nil: the inherited one) run in dir:
// the variable when set, otherwise go env's, which also reads the go env file
// (go env -w).
func goFlags(env []string, dir string) (string, error) {
	if env == nil {
		env = os.Environ()
	}
	if v, _ := lookupEnv(env, "GOFLAGS"); v != "" {
		return v, nil
	}
	cmd := exec.Command("go", "env", "GOFLAGS")
	cmd.Env, cmd.Dir = asksGo(env), dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go env GOFLAGS: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
