package app

import (
	"testing"

	"github.com/aiseeq/graft/v2/internal/testutil"
)

// TestTestsInheritNoRunVariable: a variable of graft's own named like the
// tests' own would reach graft's tests from the graft that runs them.
func TestTestsInheritNoRunVariable(t *testing.T) {
	for _, name := range ListRunVariables().Unset {
		if !testutil.RunVariable(name) {
			t.Errorf("%s reaches the tests: name it GRAFT_* without TEST_ or add it to testutil.RunVariable", name)
		}
	}
}
