package testutil

import (
	"errors"
	"os"
	"runtime/debug"
)

// SpareGC keeps this test process and the Go programs it starts from
// collecting garbage below 1 GiB each: a go command or a graft over a fixture
// ends long before that, and spends up to a half of its CPU on collections.
func SpareGC() error {
	debug.SetGCPercent(-1)
	debug.SetMemoryLimit(1 << 30)
	return errors.Join(os.Setenv("GOGC", "off"), os.Setenv("GOMEMLIMIT", "1GiB"))
}
