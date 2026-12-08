package tasks

import (
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestAdmissionTrialPCStepMarksEveryOpenParentFrame(t *testing.T) {
	gate := &frame{task: "gate"}
	middle := &frame{task: "middle", in: "gate", remote: true}
	r := &Runner{
		frames:      []*frame{gate, middle},
		remoteHeavy: &config.RemoteHeavy{Host: "pc"},
		noRepoName:  true,
	}
	r.recordStep("remote PC step", stats.Usage{}, 0, "")
	if gate.pcSteps != 1 || middle.pcSteps != 1 {
		t.Fatalf("PC steps marked gate=%d middle=%d; want both 1", gate.pcSteps, middle.pcSteps)
	}
}
