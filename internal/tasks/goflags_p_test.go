package tasks

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/akit/v2/gitroot"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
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
	local, err := gitroot.LocalEnvVars()
	if err != nil {
		t.Fatal(err)
	}
	env := gitroot.Without(os.Environ(), append(local, "GOFLAGS", "GOENV", "GOMAXPROCS"))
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

// The child Go command checks both the effective flags and the fallback
// to GOENV that an empty value would allow.
func TestHeavyEnvGoFlags(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	for _, c := range []struct {
		name, goenv string
		env         []string
		task, want  string
	}{
		{"inherited", "", []string{"GOFLAGS=-modcacherw -p=16"}, "", "-modcacherw"},
		{"go env file", "GOFLAGS=-race -p=1\n", nil, "", "-race"},
		{"file only p", "GOFLAGS=-p=1\n", nil, "", "-modcacherw=false"},
		{"empty environment", "GOFLAGS=-p=1\n", []string{"GOFLAGS="}, "", "-modcacherw=false"},
		{"environment wins", "GOFLAGS=-race -p=1\n", []string{"GOFLAGS=-p=1"}, "", "-modcacherw=false"},
		{"no flags", "", nil, "", "-modcacherw=false"},
		{"task", "", []string{"GOFLAGS=-p=16"}, "-p=3", "-p=3"},
		{"task after file", "GOFLAGS=-tags=x --p=2\n", nil, "-p=3 -race", "-tags=x -p=3 -race"},
		{"explicit default", "", []string{"GOFLAGS=-modcacherw -p=1 -modcacherw=false"}, "", "-modcacherw -modcacherw=false"},
	} {
		base := append(goEnvBase(t, c.goenv), c.env...)
		task := &config.Task{Heavy: true}
		var own []string
		if c.task != "" {
			task.Env = map[string]string{goFlagsEnv: c.task}
			own = []string{"GOFLAGS=" + c.task}
		}
		var flags []string
		for _, threads := range []string{"2", "12"} {
			r := &Runner{base: slices.Clone(base)}
			env, err := r.heavyEnv(append(slices.Clone(base), own...), own, task, threads)
			if err != nil {
				t.Fatal(err)
			}
			value, _ := lookupEnv(env, goFlagsEnv)
			flags = append(flags, value)
			if got := goEnvGoFlags(t, env); got != c.want || value != c.want {
				t.Errorf("%s, threads %s: step GOFLAGS %q, go takes %q, want %q", c.name, threads, value, got, c.want)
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

func TestHeavyGoFlagsTaskExpansion(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, ".env")
	if err := os.WriteFile(file, []byte("GOFLAGS=-p=5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unsetTestEnv(t, goFlagsEnv)
	t.Setenv("N", "3")
	t.Setenv("CUSTOM_FLAGS", "-p=3 -race")
	r := &Runner{Root: root, lookup: dotenv.NewLookup(file), base: goEnvBase(t, "GOFLAGS=-p=1\n")}
	for _, c := range []struct{ raw, want string }{
		{"-p=${N} -race", "-p=3 -race"},
		{"${CUSTOM_FLAGS}", "-p=3 -race"},
		{"'-p=${N}' -modcacherw=false --p=7", "'-p=3' -modcacherw=false --p=7"},
		{"", "-p=5"},
	} {
		task := &config.Task{Heavy: true}
		if c.raw == "" {
			task.Keys = []config.DotEnvKey{{Name: goFlagsEnv}}
		} else {
			task.Env = map[string]string{goFlagsEnv: c.raw}
		}
		_, env, _, err := r.stepEnv(t.Context(), task, "", "8")
		if err != nil {
			t.Fatal(err)
		}
		if got := lookupEnvValue(env, goFlagsEnv); got != c.want {
			t.Errorf("task GOFLAGS %q: got %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestInheritedGOFLAGS(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`"-p=1" -modcacherw '--p=2'`, "-modcacherw"},
		{"-mod=mod\t-p 4\n-race --p\r2", "-mod=mod -race"},
		{`'-p' "3" --p '1' -tags=x`, "-tags=x"},
		{`"-p 1" '--p 2' -race`, "-race"},
		{`-tags=x '-ldflags=-s -p=1 -w' -p=3`, `-tags=x '-ldflags=-s -p=1 -w'`},
		{`-parallel=2 --pgo=off -p -race`, "-parallel=2 --pgo=off -race"},
		{`-modcacherw -modcacherw=false`, "-modcacherw -modcacherw=false"},
	} {
		if got, err := WithoutGoP(c.in); err != nil || got != c.want {
			t.Errorf("WithoutGoP(%q) = %q, %v, want %q", c.in, got, err, c.want)
		}
	}
	if _, err := WithoutGoP(`"-p=1`); err == nil {
		t.Error("accepted unterminated quote in GOFLAGS")
	}
}

// An inherited GOFLAGS go cannot parse does not stop a heavy step that may
// run no go: it is passed on as is, with one warning a run.
func TestHeavyEnvUnparsedGoFlags(t *testing.T) {
	const bad = `"-p=1 -race`
	base := append(goEnvBase(t, ""), "GOFLAGS="+bad)
	var stderr bytes.Buffer
	r := &Runner{base: slices.Clone(base), Stderr: &stderr}
	for range 2 {
		env, err := r.heavyEnv(slices.Clone(base), nil, &config.Task{Heavy: true}, "4")
		if err != nil {
			t.Fatalf("heavy step with unparsed GOFLAGS: %v", err)
		}
		if got, _ := lookupEnv(env, goFlagsEnv); got != bad {
			t.Errorf("GOFLAGS = %q, want %q as is", got, bad)
		}
	}
	if n := strings.Count(stderr.String(), "inherited GOFLAGS not parsed"); n != 1 {
		t.Errorf("warnings = %d, want 1:\n%s", n, stderr.String())
	}
}
