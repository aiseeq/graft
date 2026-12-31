//go:build !linux

package testutil

import "os/exec"

func dieWithParent(*exec.Cmd) {}
