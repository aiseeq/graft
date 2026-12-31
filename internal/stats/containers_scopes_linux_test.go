package stats

import (
	"fmt"
	"os"
	"slices"
	"testing"
)

func TestScopeDirs(t *testing.T) {
	uid := os.Getuid()
	want := []string{
		"/sys/fs/cgroup/system.slice",
		fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service/user.slice", uid, uid),
	}
	if got := scopeDirs(); !slices.Equal(got, want) {
		t.Fatalf("scopeDirs() = %q, want %q", got, want)
	}
}
