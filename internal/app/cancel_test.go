package app

import (
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/deploystate"
)

// The mark a deploy leaves in the environment outlives it: a later deploy of
// the same project and target is not the one the run is inside.
func TestRunIsInsideOnlyTheDeployThatStartedIt(t *testing.T) {
	run := &graftRun{
		args:     []string{"exec", "--", "sleep", "60"},
		env:      map[string]string{deploystate.Env: deploystate.ChildIdentity(deploystate.Identity("/src/projectB", "test"), "/src/projectA", "box")},
		duration: time.Minute,
	}
	for name, c := range map[string]struct {
		live deploystate.Deployment
		want string
	}{
		"started before the run": {deploystate.Deployment{Project: "/src/projectA", Target: "box", Started: time.Now().Add(-2 * time.Minute)}, "it runs inside the deploy of /src/projectA to box"},
		"the outer deploy":       {deploystate.Deployment{Project: "/src/projectB", Target: "test"}, "it runs inside the deploy of /src/projectB to test"},
		"started after the run":  {deploystate.Deployment{Project: "/src/projectA", Target: "box", Started: time.Now()}, ""},
		"another target":         {deploystate.Deployment{Project: "/src/projectA", Target: "stage"}, ""},
	} {
		if got, err := run.deployment(nil, []deploystate.Deployment{c.live}); err != nil || got != c.want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, c.want)
		}
	}
}
