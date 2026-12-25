package main

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestSSHIsTrapped(t *testing.T) {
	t.Parallel()
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ssh, "projectA", "root-isolation").CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 255 || !strings.Contains(string(out), "test isolation: no real ssh") || !strings.Contains(string(out), "root-isolation") {
		t.Fatalf("ssh at %s = %v:\n%s; want trapped exit 255", ssh, err, out)
	}
}
