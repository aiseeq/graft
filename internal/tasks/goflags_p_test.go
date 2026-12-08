package tasks

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// goEnvBase is the environment of this test without the caller's GOFLAGS,
// GOMAXPROCS and git's local variables, with a go env file of the test's
// own holding goenv.
func goEnvBase(t *testing.T, goenv string) []string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "go.env")
	if err := os.WriteFile(file, []byte(goenv), 0o644); err != nil {
		t.Fatal(err)
	}
	local, err := gitx.LocalEnvVars()
	if err != nil {
		t.Fatal(err)
	}
	env := gitx.Without(os.Environ(), append(local, "GOFLAGS", "GOENV", "GOMAXPROCS"))
	return append(env, "GOENV="+file)
}

// goEnvGoFlags is the GOFLAGS the go command takes in env.
func goEnvGoFlags(t *testing.T, env []string) string {
	t.Helper()
	cmd := exec.Command("go", "env", "GOFLAGS")
	cmd.Env = append(slices.Clone(env), "GOTOOLCHAIN=local")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go env GOFLAGS: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestHeavyEnvLeavesGoFlags: two steps of a heavy task admitted with
// different threads give go the same GOFLAGS and their threads as
// GOMAXPROCS; a -p of the inherited GOFLAGS, of the go env file or of the
// task's own reaches go as it is.
func TestHeavyEnvLeavesGoFlags(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	for _, c := range []struct {
		name, goenv string
		env         []string
		task        *config.Task
		own         []string
		want        string
	}{
		{"inherited", "", []string{"GOFLAGS=-modcacherw -p=16"}, &config.Task{Heavy: true}, nil, "-modcacherw -p=16"},
		{"go env file", "GOFLAGS=-race -p=1\n", nil, &config.Task{Heavy: true}, nil, "-race -p=1"},
		// own is GOFLAGS as env builds it: the user's flags, then the task's.
		{"task", "", []string{"GOFLAGS=-p=16"}, &config.Task{Heavy: true, Env: map[string]string{goFlagsEnv: "-p=3"}},
			[]string{"GOFLAGS=-p=16 -p=3"}, "-p=16 -p=3"},
	} {
		base := append(goEnvBase(t, c.goenv), c.env...)
		var flags []string
		for _, threads := range []string{"2", "12"} {
			r := &Runner{base: slices.Clone(base)}
			env, err := r.heavyEnv(append(slices.Clone(base), c.own...), c.own, c.task, threads)
			if err != nil {
				t.Fatal(err)
			}
			value, _ := lookupEnv(env, goFlagsEnv)
			flags = append(flags, value)
			if got := goEnvGoFlags(t, env); got != c.want {
				t.Errorf("%s, threads %s: go takes GOFLAGS %q, want %q", c.name, threads, got, c.want)
			}
			if procs, _ := lookupEnv(env, "GOMAXPROCS"); procs != threads {
				t.Errorf("%s, threads %s: GOMAXPROCS = %q", c.name, threads, procs)
			}
		}
		if flags[0] != flags[1] {
			t.Errorf("%s: GOFLAGS by threads = %q, want one value", c.name, flags)
		}
	}
}
