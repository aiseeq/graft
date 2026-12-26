package tasks

import (
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// TestGoRunRemote: a program of go_run.remote goes to the host, with Git from
// the first run on; any other keeps the step here, as does a word of the
// command that needs this machine.
func TestGoRunRemote(t *testing.T) {
	r := shellFormRunner(t)
	r.Config.GoRun.Remote = []string{"./cmd/check"}
	r.remoteHeavy.RunGit = []string{"rungit"}
	for text, want := range map[string]string{
		"go run ./cmd/check -v":                                "",
		"go vet ./...; go run ./cmd/check; echo \"code $?\"":   "",
		"for c in 'go run ./cmd/check'; do $c || exit 1; done": "",
		"go run ./cmd/other":                                   "runs go run",
		"go run ./cmd/check && go run ./cmd/other":             "runs go run",
		"go run ./cmd/check/sub":                               "runs go run",
		"go run -exec ./cmd/check ./cmd/other":                 "runs go run",
		"go run ./cmd/check /srv/data/x":                       "/srv/data/x, outside the work tree",
		"go run ./cmd/check ~/x":                               "home directory",
		"go run ./cmd/check > out.txt":                         "out.txt",
		"go run ./cmd/check; docker ps":                        "runs docker",
		"go run ./cmd/check; go build -o x ./cmd/x":            "go build writes files",
	} {
		step := config.Step{Argv: []string{"bash", "-c", text}}
		got := r.boundStep(step, r.Root, nil)
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s: bound %q, want %q", text, got, want)
		}
		if git := r.shouldRunGit(step.Argv, nil); want == "" && !git {
			t.Errorf("%s: goes without Git", text)
		}
	}
	if argv := []string{"go", "run", "./cmd/check", "-v"}; r.boundStep(config.Step{Argv: argv}, r.Root, nil) != "" || !r.shouldRunGit(argv, nil) {
		t.Errorf("%v: stays here or goes without Git", argv)
	}
	if argv := []string{"go", "vet", "./cmd/check"}; r.shouldRunGit(argv, nil) {
		t.Errorf("%v: goes with Git", argv)
	}
}
