package deploy

import (
	"fmt"
	"os"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

// TestMain keeps git away from the user's configuration, and a home and a
// config of their own and a trapped ssh keep a deploy of a test off the
// machine's hosts.
func TestMain(m *testing.M) {
	if err := gittest.IsolateTestProcess(); err != nil {
		fmt.Fprintln(os.Stderr, "isolate deploy test git environment:", err)
		os.Exit(1)
	}
	user, err := testutil.IsolateUser()
	if err != nil {
		fmt.Fprintln(os.Stderr, "isolate deploy test user:", err)
		os.Exit(1)
	}
	code := m.Run()
	if err := user(); err != nil {
		fmt.Fprintln(os.Stderr, "remove deploy test user:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
