// Package golist runs go list with the settings graft uses for module inspection.
package golist

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/envx"
)

// List runs go list in root outside any workspace, with this machine's
// GOOS, GOARCH and GOFLAGS. Stdout contains
// only go list's machine-readable output; diagnostics stay on stderr.
func List(ctx context.Context, root string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", append([]string{"list"}, args...)...)
	cmd.WaitDelay = time.Second
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolving go list directory %s: %w", root, err)
	}
	cmd.Dir = absRoot
	cmd.Env = envx.Set(os.Environ(), "GOWORK", "off")
	cmd.Env = envx.Set(cmd.Env, "PWD", absRoot)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("go list: %s", strings.Join(strings.Fields(detail), " "))
	}
	return stdout.String(), nil
}
