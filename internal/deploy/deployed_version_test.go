package deploy

import (
	"context"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/envs"
)

func TestDeployedVersionDoesNotWaitForAChildOfTheCommand(t *testing.T) {
	t.Parallel()
	env := &envs.Env{Name: "test", Root: t.TempDir()}
	start := time.Now()
	got, err := DeployedVersion(t.Context(), env, config.EnvCommand{Shell: "sleep 15 & echo 1.2.3"})
	if err != nil || got != "1.2.3" {
		t.Errorf("DeployedVersion = %q, %v; want 1.2.3", got, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if got, err := DeployedVersion(ctx, env, config.EnvCommand{Shell: "sleep 15 & wait; echo 1.2.3"}); err == nil {
		t.Errorf("a canceled read answered %q", got)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("both reads took %s: they waited for the child", took)
	}
}
