package app

import (
	"slices"

	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// leaksCheckedEnv names, for the pre-push hook, the file that says which
// commit release has checked for leaks.
const leaksCheckedEnv = "GRAFT_LEAKS_CHECKED_COMMIT"

// RunVariables are the variables graft gives the processes it starts: a caller
// that starts a graft of its own from one of them unsets the first list.
type RunVariables struct {
	// Unset are graft's own. None of them is a user's setting, and those a
	// project names in its configuration are not among them.
	Unset []string `json:"unset"`
	// Shared may be set without graft too, so they are not to be unset
	// unconditionally.
	Shared []tasks.SharedVariable `json:"shared"`
}

// ListRunVariables lists the variables for programs.
func ListRunVariables() RunVariables {
	unset := append(tasks.RunVariables(),
		EnvDeployTarget, EnvDeployEnv, EnvDeploySHA, EnvDeployVersion, EnvDeployPrevious,
		deploystate.Env, leaksCheckedEnv)
	slices.Sort(unset)
	return RunVariables{Unset: unset, Shared: tasks.SharedVariables()}
}
