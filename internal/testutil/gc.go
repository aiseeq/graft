package testutil

import (
	"errors"
	"os"
	"runtime/debug"
)

// SpareGC makes this test process and the Go programs it starts collect less
// garbage. A go command or a graft over a fixture collects none below 1 GiB: it
// ends long before that, and would spend up to a half of its CPU on
// collections. The test process lives for minutes and would reach any limit, so
// it collects at five times its live heap: the CPU stays the same, the memory
// is a quarter of that or less.
func SpareGC() error {
	debug.SetGCPercent(400)                                                       //nolint:runtime-gc-tuning // This test process only; production runtime settings are unchanged.
	debug.SetMemoryLimit(1 << 30)                                                 //nolint:runtime-gc-tuning // This test process only; production runtime settings are unchanged.
	return errors.Join(os.Setenv("GOGC", "off"), os.Setenv("GOMEMLIMIT", "1GiB")) //nolint:runtime-gc-tuning // Child test tools need the same bounded collector.
}
