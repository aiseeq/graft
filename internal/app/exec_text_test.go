package app

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/tasks"
)

// A whole script may be the argument of bash -c: the failure names it in a line.
func TestExecErrorNamesTheCommandInALine(t *testing.T) {
	argv := []string{"bash", "-c", "set -e\n" + strings.Repeat("echo word\n", 1000) + "exit 7"}
	ran := exec.Command(argv[0], argv[1:]...).Run()
	for name, err := range map[string]error{
		"exit":    &tasks.CommandError{Started: true, Err: ran},
		"started": &tasks.CommandError{Started: true, Err: errors.New("lost")},
	} {
		got := execError(t.Context(), argv, ExecOptions{}, err)
		if got == nil {
			t.Fatalf("%s: no error", name)
		}
		if text := got.Error(); !strings.HasPrefix(text, "exec: bash -c set -e echo word") || len(text) > 200 || strings.Contains(text, "\n") {
			t.Errorf("%s: %.300q", name, text)
		}
	}
}
