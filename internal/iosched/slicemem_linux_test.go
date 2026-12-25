//go:build linux

package iosched

import "testing"

// TestHeavySliceIsWhereWorkGoes: the slice whose memory is read is the one
// decide and decideSession move the work to.
func TestHeavySliceIsWhereWorkGoes(t *testing.T) {
	const user = "/user.slice/user-1000.slice/user@1000.service"
	for cgroup, want := range map[string]string{
		user + "/agents.slice/agent-probe-77-r2.scope":                user + "/agents.slice/agents-graft.slice",
		user + "/agents.slice/agents-graft.slice/graft-heavy-1.scope": user + "/agents.slice/agents-graft.slice",
		"/user.slice/user-1000.slice/session-12.scope":                user + "/app.slice/app-graft.slice",
		user + "/app.slice/tool.service":                              "",
		"/system.slice/console.scope":                                 "",
		"":                                                            "",
	} {
		if got := heavySlice(cgroup, 1000); got != want {
			t.Errorf("heavySlice(%q) = %q, want %q", cgroup, got, want)
		}
	}
}
