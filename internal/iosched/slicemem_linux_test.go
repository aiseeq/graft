//go:build linux

package iosched

import (
	"os"
	"path/filepath"
	"testing"
)

// TestOwnSliceIsWhereWorkGoes: the slice whose memory the work waits for is the
// one Configure moves it to, and none when Configure leaves it in its scope.
func TestOwnSliceIsWhereWorkGoes(t *testing.T) {
	const user = "/user.slice/user-1000.slice/user@1000.service"
	const pid = 77
	for _, tc := range []struct {
		name, cgroup, procs string
		limits              map[string]string
		want                string
	}{
		{name: "agent session", cgroup: user + "/agents.slice/agent-probe-77-r2.scope", procs: "5\n77\n", limits: map[string]string{"memory.max": "4096"}, want: user + "/agents.slice/agents-graft.slice"},
		{name: "in the slice already", cgroup: user + "/agents.slice/agents-graft.slice/graft-heavy-1.scope", procs: "77\n", want: user + "/agents.slice/agents-graft.slice"},
		{name: "login session", cgroup: "/user.slice/user-1000.slice/session-12.scope", procs: "77\n", want: user + "/app.slice/app-graft.slice"},
		{name: "login session with a ceiling", cgroup: "/user.slice/user-1000.slice/session-12.scope", procs: "77\n", limits: map[string]string{"memory.max": "4096"}},
		{name: "alone in its scope", cgroup: user + "/agents.slice/worker-1.scope", procs: "77\n"},
		{name: "a scope with a ceiling", cgroup: user + "/agents.slice/worker-1.scope", procs: "5\n77\n", limits: map[string]string{"memory.max": "4096"}},
		{name: "service", cgroup: user + "/app.slice/tool.service", procs: "77\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := t.TempDir()
			dir := cgroupBase(proc, tc.cgroup)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for name, content := range tc.limits {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(tc.procs), 0o644); err != nil {
				t.Fatal(err)
			}
			if got, err := ownSlice(proc, tc.cgroup, pid, 1000); err != nil || got != tc.want {
				t.Errorf("ownSlice = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
