package tasks

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// goEnvFileWithP is an environment whose GOFLAGS is empty and whose go env
// file sets -p=1, the reviewer's probe: go takes an empty GOFLAGS for
// none and reads the file's.
func goEnvFileWithP(t *testing.T) []string {
	t.Helper()
	goenv := filepath.Join(t.TempDir(), "go.env")
	if err := os.WriteFile(goenv, []byte("GOFLAGS=-p=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	local, err := gitx.LocalEnvVars()
	if err != nil {
		t.Fatal(err)
	}
	env := gitx.Without(os.Environ(), append(local, "GOFLAGS", "GOENV", "GOMAXPROCS"))
	return append(env, "GOENV="+goenv, "GOFLAGS=")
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

// TestHeavyEnvKeepsGoEnvFilePOut: the go command of a heavy step takes -p
// from GOMAXPROCS, not from a go env file's GOFLAGS, and the GOFLAGS the
// step gets is the same for any threads.
func TestHeavyEnvKeepsGoEnvFilePOut(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	base := goEnvFileWithP(t)
	if got := goEnvGoFlags(t, base); got != "-p=1" {
		t.Fatalf("the probe's own GOFLAGS = %q, want -p=1 from the go env file", got)
	}
	var flags []string
	for _, threads := range []string{"2", "8"} {
		r := &Runner{base: slices.Clone(base)}
		env, err := r.heavyEnv(slices.Clone(base), nil, &config.Task{Heavy: true}, threads)
		if err != nil {
			t.Fatal(err)
		}
		value, _ := lookupEnv(env, goFlagsEnv)
		flags = append(flags, value)
		if got := goEnvGoFlags(t, env); namesP(got) {
			t.Errorf("threads %s: the step's go takes GOFLAGS %q, a -p over GOMAXPROCS", threads, got)
		}
		if procs, _ := lookupEnv(env, "GOMAXPROCS"); procs != threads {
			t.Errorf("threads %s: GOMAXPROCS = %q", threads, procs)
		}
	}
	if flags[0] != flags[1] || flags[0] != neutralGoFlags {
		t.Errorf("GOFLAGS by threads = %q, want %q for both", flags, neutralGoFlags)
	}
}

// namesP says whether GOFLAGS sets -p.
func namesP(flags string) bool {
	fields, err := goFlagFields(flags)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(fields, func(f goFlagField) bool { return isP(f.value) })
}

// TestHeavyEnvTaskPExpanded: a task's own -p written with ${KEY} reaches
// the step expanded, as the rest of its GOFLAGS.
func TestHeavyEnvTaskPExpanded(t *testing.T) {
	t.Setenv("N", "3")
	task := &config.Task{Heavy: true, Env: map[string]string{goFlagsEnv: "-p=${N} -race"}}
	own := []string{"GOFLAGS=-p=16 -p=3 -race"}
	r := &Runner{base: []string{"GOFLAGS=-p=16"}, lookup: dotenv.NewLookup(filepath.Join(t.TempDir(), ".env"))}
	env, err := r.heavyEnv(slices.Clone(own), own, task, "8")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := lookupEnv(env, goFlagsEnv); got != "-race -p=3" {
		t.Errorf("GOFLAGS = %q, want -race -p=3", got)
	}
}

// TestWithoutPQuoted: go takes a quoted field of GOFLAGS as a flag of its
// own, so a quoted -p is an inherited -p too, and the other fields keep
// their quotes.
func TestWithoutPQuoted(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`"-p=1" -modcacherw`, "-modcacherw"},
		{`'--p=2'`, ""},
		{"-mod=mod\t-p=4\n-race", "-mod=mod -race"},
		{`-tags=x '-ldflags=-s -w' -p=3`, `-tags=x '-ldflags=-s -w'`},
		{`-parallel=2 -pgo=off`, `-parallel=2 -pgo=off`},
		{neutralGoFlags + " -race", "-race"},
	} {
		if got, err := withoutP(c.in); err != nil || got != c.want {
			t.Errorf("withoutP(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	// go refuses an unterminated quote, and so does graft.
	if got, err := withoutP(`"-p=1`); err == nil {
		t.Errorf("withoutP of an unterminated quote = %q, no error", got)
	}
}

// remoteGoFlags is the GOFLAGS remoteCmd sends the host for a step of task
// with vars.
func remoteGoFlags(t *testing.T, r *Runner, task *config.Task, vars map[string]string) string {
	t.Helper()
	cmd := r.remoteCmd(context.Background(), exec.Command("true"), task, vars, "8")
	var flags []string
	for _, w := range cmd.Args {
		if v, ok := strings.CutPrefix(w, goFlagsEnv+"="); ok {
			flags = append(flags, v)
		}
	}
	if len(flags) != 1 {
		t.Fatalf("GOFLAGS words %q in %q, want one", flags, cmd.Args)
	}
	return flags[0]
}

// TestRemoteCmdGoFlags: the host's go gets no inherited -p, quoted or not,
// nor the -p of its own go env file, and a task's own -p expanded.
func TestRemoteCmdGoFlags(t *testing.T) {
	t.Setenv(PassEnvEnv, "")
	t.Setenv("N", "3")
	r := &Runner{Root: t.TempDir(), Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA", Run: []string{"run"}}}
	r.lookup = dotenv.NewLookup(filepath.Join(r.Root, ".env"))
	for _, c := range []struct {
		name, caller string
		task         *config.Task
		vars         map[string]string
		want         string
	}{
		{"inherited -p only", "-p=1", &config.Task{Heavy: true}, nil, neutralGoFlags},
		{"no GOFLAGS", "", &config.Task{Heavy: true}, nil, neutralGoFlags},
		{"quoted inherited -p", `"-p=1" -race`, &config.Task{Heavy: true}, nil, "-race"},
		{"unterminated quote, for go to refuse", `"-p=1`, &config.Task{Heavy: true}, nil, `"-p=1`},
		{"task -p with a key", "-p=1", &config.Task{Heavy: true, Env: map[string]string{goFlagsEnv: "-p=${N} -race"}},
			map[string]string{goFlagsEnv: "-p=3 -race"}, "-race -p=3"},
	} {
		t.Setenv(goFlagsEnv, c.caller)
		if got := remoteGoFlags(t, r, c.task, c.vars); got != c.want {
			t.Errorf("%s: GOFLAGS=%q, want %q", c.name, got, c.want)
		}
	}
}
