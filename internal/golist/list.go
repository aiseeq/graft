// Package golist runs go list with the settings graft uses for module inspection.
package golist

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// List runs go list in root outside any workspace, with this machine's
// GOOS, GOARCH and GOFLAGS.
func List(root string, args ...string) (string, error) {
	cmd := exec.Command("go", append([]string{"list"}, args...)...)
	cmd.Dir, cmd.Env = root, append(os.Environ(), "GOWORK=off")
	data, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s", strings.Join(strings.Fields(string(data)), " "))
	}
	return string(data), nil
}
