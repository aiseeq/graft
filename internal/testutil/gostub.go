package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// StubGoTest writes to dir, for a PATH that starts with it, a go whose test
// and vet only say they ran, for tests of where and whether a step runs; what
// else is asked of it, the real go answers.
func StubGoTest(dir string) error {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return fmt.Errorf("the go behind the stub: %w", err)
	}
	script := "#!/bin/sh\ncase \"$1\" in test|vet) echo stub-go \"$1\"; exit 0;; esac\nexec '" + goBin + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o755); err != nil {
		return fmt.Errorf("the go stub: %w", err)
	}
	return nil
}
