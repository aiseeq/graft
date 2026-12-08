package testinputs

import "testing"

func TestPerRunEnvNameCaseByOS(t *testing.T) {
	for _, tc := range []struct {
		goos string
		name string
		want bool
	}{
		{"linux", "GOMAXPROCS", false},
		{"linux", "gomaxprocs", false},
		{"windows", "GOMAXPROCS", false},
		{"windows", "gomaxprocs", false},
	} {
		if got := shouldReadEnv(tc.name, tc.goos); got != tc.want {
			t.Errorf("shouldReadEnv(%q, %q) = %v, want %v", tc.name, tc.goos, got, tc.want)
		}
	}
}

func TestEnvReadsInheritedAndNewlySetInputs(t *testing.T) {
	var reads []string
	readEnv([]string{
		"GOMAXPROCS=4",
		"GRAFT_RUN_ID=test-run",
		"GRAFT_CHILD_WAITS=/tmp/graft-child-waits-1",
		"GRAFT_GATE_BASE=base-a",
		"GRAFT_HEAVY_SCOPE=scope-a",
		"GRAFT_CUSTOM=value",
		"INVOCATION_ID=session-a",
		"SYSTEMD_EXEC_PID=123",
		"CLAUDE_PID=456",
		"WORKER_JOB=job-a",
		"GOFLAGS=-p=7 -mod=mod",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z",
		"PATH=/bin",
	}, func(name string) string {
		reads = append(reads, name)
		return ""
	})
	read := make(map[string]bool, len(reads))
	for _, name := range reads {
		read[name] = true
	}
	for _, name := range []string{"GIT_AUTHOR_DATE", "GOFLAGS", "GRAFT_CUSTOM", "PATH", "GIT_AUTHOR_NAME"} {
		if !read[name] {
			t.Errorf("readEnv did not read %q; reads: %v", name, reads)
		}
	}
	for _, name := range []string{
		"GOMAXPROCS", "GRAFT_RUN_ID", "GRAFT_CHILD_WAITS", "GRAFT_GATE_BASE",
		"GRAFT_HEAVY_SCOPE", "INVOCATION_ID", "SYSTEMD_EXEC_PID", "CLAUDE_PID", "WORKER_JOB",
	} {
		if read[name] {
			t.Errorf("readEnv read excluded variable %q", name)
		}
	}
}

func TestShouldReadEnvAllowlist(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"GIT_AUTHOR_DATE", true},
		{"GOFLAGS", true},
		{"GRAFT_CUSTOM", true},
		{"PGHOST", true},
		{"LC_MESSAGES", true},
		{"XDG_CACHE_HOME", true},
		{"INVOCATION_ID", false},
		{"SHLVL", false},
		{"OLDPWD", false},
		{"CLAUDE_PID", false},
	} {
		if got := shouldReadEnv(tc.name, "linux"); got != tc.want {
			t.Errorf("shouldReadEnv(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
