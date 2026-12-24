package testinputs

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gitx"
)

func TestPerRunEnvNameCaseByOS(t *testing.T) {
	for _, tc := range []struct {
		goos string
		name string
		want bool
	}{
		{"linux", "GOMAXPROCS", false},
		{"linux", "gomaxprocs", true},
		{"windows", "GOMAXPROCS", false},
		{"windows", "gomaxprocs", false},
		{"windows", "invocation_id", false},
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
		"SHLVL=3",
		"OLDPWD=/somewhere",
		"_=/usr/bin/go",
		"GOFLAGS=-p=7 -mod=mod",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z",
		"PATH=/bin",
		"UNKNOWN_TOOL_SETTING=on",
		"EMAIL=someone@example.org",
		"SSH_AUTH_SOCK=/run/agent.sock",
	}, func(name string) string {
		reads = append(reads, name)
		return ""
	})
	read := make(map[string]bool, len(reads))
	for _, name := range reads {
		read[name] = true
	}
	for _, name := range []string{
		"GIT_AUTHOR_DATE", "GOFLAGS", "GRAFT_CUSTOM", "PATH", "UNKNOWN_TOOL_SETTING", "EMAIL", "SSH_AUTH_SOCK",
		"GIT_AUTHOR_NAME", "GIT_CEILING_DIRECTORIES", "GIT_SSH", "GIT_ASKPASS", "GNUPGHOME", "XDG_CONFIG_HOME", "GOENV",
	} {
		if !read[name] {
			t.Errorf("readEnv did not read %q; reads: %v", name, reads)
		}
	}
	for _, name := range []string{
		"GOMAXPROCS", "GRAFT_RUN_ID", "GRAFT_CHILD_WAITS", "GRAFT_GATE_BASE", "GRAFT_HEAVY_SCOPE",
		"INVOCATION_ID", "SYSTEMD_EXEC_PID", "CLAUDE_PID", "WORKER_JOB", "SHLVL", "OLDPWD", "_",
	} {
		if read[name] {
			t.Errorf("readEnv read excluded variable %q", name)
		}
	}
}

// A variable in no list is read: it may change what a child does, and a
// false hit of the cache is worse than a miss.
func TestShouldReadEnvReadsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"GIT_AUTHOR_DATE", true},
		{"GOFLAGS", true},
		{"GRAFT_CUSTOM", true},
		{"EMAIL", true},
		{"SSH_AUTH_SOCK", true},
		{"GNUPGHOME", true},
		{"SOME_TOOL_SETTING", true},
		{"INVOCATION_ID", false},
		{"SHLVL", false},
		{"OLDPWD", false},
		{"CLAUDE_PID", false},
		{"WORKER_JOB", false},
		{"GRAFT_GATE_BASE", false},
	} {
		if got := shouldReadEnv(tc.name, "linux"); got != tc.want {
			t.Errorf("shouldReadEnv(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

const childEnv = "GRAFT_TEST_INPUTS_CHILD"

// TestInputsChild is the test TestCacheMissesOnChildInputs runs through go
// test: it only reads the inputs.
func TestInputsChild(t *testing.T) {
	if os.Getenv(childEnv) != "1" {
		t.Skip("a command of TestCacheMissesOnChildInputs")
	}
	Env()
}

// TestCacheMissesOnChildInputs runs a test that calls Env through go test,
// and the go test cache keeps its result only while the variables a child
// git or ssh reads stay the same: a new EMAIL, a new SSH_AUTH_SOCK and a
// GIT_CEILING_DIRECTORIES that was not there each miss it, while the
// session variables do not.
func TestCacheMissesOnChildInputs(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	local, err := gitx.LocalEnvVars()
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	// Values no earlier run cached a result for.
	u := hex.EncodeToString(b)
	base := gitx.Without(os.Environ(), append(local, "GOFLAGS", "EMAIL", "SSH_AUTH_SOCK", "GIT_CEILING_DIRECTORIES", "INVOCATION_ID", "CLAUDE_PID"))
	// GOFLAGS set, so neither the caller's -count=1 nor the go env file's
	// flags reach the runs.
	base = append(base, childEnv+"=1", "GOFLAGS=-modcacherw=false", "EMAIL=a-"+u+"@example.org", "SSH_AUTH_SOCK=/nonexistent/a-"+u)
	run := func(env ...string) bool {
		t.Helper()
		cmd := exec.Command("go", "test", "-run", "^TestInputsChild$", ".")
		cmd.Env = append(slices.Clone(base), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go test: %v\n%s", err, out)
		}
		return strings.Contains(string(out), "(cached)")
	}
	if run("INVOCATION_ID=one", "CLAUDE_PID=1") {
		t.Fatal("first run with fresh values cached")
	}
	if !run("INVOCATION_ID=two", "CLAUDE_PID=2") {
		t.Fatal("a run differing only in session variables missed the cache")
	}
	for _, step := range []struct{ name, kv string }{
		{"EMAIL", "EMAIL=b-" + u + "@example.org"},
		{"SSH_AUTH_SOCK", "SSH_AUTH_SOCK=/nonexistent/b-" + u},
		{"GIT_CEILING_DIRECTORIES", "GIT_CEILING_DIRECTORIES=/nonexistent/" + u},
	} {
		base = append(base, step.kv)
		if run() {
			t.Errorf("a run with a new %s was cached", step.name)
		}
	}
}
