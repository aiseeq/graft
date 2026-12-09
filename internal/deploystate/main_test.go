package deploystate

import (
	"fmt"
	"os"
	"testing"

	"github.com/aiseeq/graft/v2/internal/testutil"
)

// TestMain gives the tests a home and a config of their own and a trapped
// ssh: an install or a deploy of a test stays off the machine's hosts.
func TestMain(m *testing.M) {
	user, err := testutil.IsolateUser()
	if err != nil {
		fmt.Fprintln(os.Stderr, "isolate deploystate test user:", err)
		os.Exit(1)
	}
	code := m.Run()
	if err := user(); err != nil {
		fmt.Fprintln(os.Stderr, "remove deploystate test user:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
