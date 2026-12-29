package tasks

import (
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/lintcache"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// SharedVariable is a variable graft sets for what it starts that its caller
// may have set as well.
type SharedVariable struct {
	Name string `json:"name"`
	// Note says when the value is graft's.
	Note string `json:"note"`
}

// Variables of a step on remote_heavy's host.
const (
	hostTmpdirEnv   = "GRAFT_HOST_TMPDIR"
	tmpdirPassedEnv = "GRAFT_TMPDIR_PASSED"
	remoteHostEnv   = "GRAFT_REMOTE_HOST"
)

// RunVariables are the service variables graft gives the steps of a task and
// the command of exec: without them a graft started there is an outermost one.
func RunVariables() []string {
	return []string{
		stats.EnvRun, stats.EnvWorkerJob,
		loadgate.RootEnv, loadgate.WorkBranchEnv, loadgate.EnvPriority, loadgate.EnvBudget, loadgate.EnvThen,
		AdmittedEnv, RerunAdmittedEnv, AdmissionEnv, HeldScopeEnv, HeavyRefusalEnv, LightParentEnv, RefusalMarkerEnv,
		HeavyByEnv, HeavyOriginEnv, ExecHeavyEnv, ExecMemoryMaxEnv, ExecChainEnv, childWaitEnv,
		ThreadsEnv, placementEnv, costEnv, rerunWatchEnv,
		MarkerEnv, VersionEnv, MessageFileEnv, GateBaseEnv, config.TestReportEnv,
		TreeRootEnv, TestDBPortEnv, TestDBSocketEnv, TestDBSourcesEnv, TestDBDSNEnv,
		hostTmpdirEnv, tmpdirPassedEnv, remoteHostEnv,
	}
}

// SharedVariables are those of the same environment to be left alone unless
// the caller knows that the value is graft's.
func SharedVariables() []SharedVariable {
	return []SharedVariable{
		{"GOMAXPROCS", "set to the threads of a heavy step"},
		{goFlagsEnv, "the caller's flags with -p of a heavy step added"},
		{lintcache.Env, "a cache of the worktree's own, set unless the caller chose one"},
		{"GOCACHE", "the caller's build cache, named for a local step so that a test that changes HOME keeps it, unless the caller or the task sets it or what it follows from"},
		{"GOMODCACHE", "the caller's module cache, named for a local step in the same way"},
		{"GOROOT", "set for go run and go test with -trimpath unless the caller set it"},
		{HeavyEnv, "graft's when " + HeavyByEnv + " is set; a user sets it to local too"},
		{PassEnvEnv, "the names of variables that go to the host with a step; graft exec --env adds to the caller's"},
		{NoCacheEnv, "set for a step on the host as the caller's run has it, --no-cache included; a user sets it too"},
		{ModulesHoldEnv, "set to 1 for a release step of an install; a user sets it too"},
	}
}
