package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/proc"
)

// ownPackages drops the packages a go test step names itself (./... after
// {args}) when the arguments name packages of their own: graft test --
// ./cmd/x runs ./cmd/x alone, as go test ./cmd/x would. It returns the step
// unchanged otherwise; dropped tells what went.
func ownPackages(argv, args []string) (out, dropped []string) {
	at := goTestAt(argv)
	if at < 0 || len(goPackages(args)) == 0 || !slices.Contains(argv, config.ArgsPlaceholder) {
		return argv, nil
	}
	own := goPackages(argv[at+1:])
	if len(own) == 0 {
		return argv, nil
	}
	for i, w := range argv {
		if slices.Contains(own, i-at-1) {
			dropped = append(dropped, w)
			continue
		}
		out = append(out, w)
	}
	return out, dropped
}

// goBoolFlags are the go test and build flags that take no separate value;
// any other flag written without = takes the next word as its value.
var goBoolFlags = []string{
	"a", "asan", "benchmem", "cover", "failfast", "fullpath", "i", "json",
	"linkshared", "msan", "n", "race", "short", "trimpath", "v", "work", "x",
}

// goPackages returns the indexes of the words go test reads as packages:
// those that are neither flags nor flag values, up to -args, which hands
// the rest to the test binary. go test at the start of a step and {args}
// are not packages either.
func goPackages(words []string) []int {
	var pkgs []int
	value := false
	for i, w := range words {
		switch {
		case value:
			value = false
		case w == "-args" || w == "--args":
			return pkgs
		case strings.HasPrefix(w, "-"):
			name := strings.TrimLeft(w, "-")
			value = !strings.Contains(name, "=") && !slices.Contains(goBoolFlags, name)
		case w == ArgsPlaceholder:
		case i < 2 && (w == "go" || w == "test"):
		default:
			pkgs = append(pkgs, i)
		}
	}
	return pkgs
}

// trimBuilds are the go commands that build the module's packages into the
// build cache.
var trimBuilds = []string{"build", "install", "run", "test"}

// rawGoFlags follows cmd/internal/quoted.Split but retains whole-field
// quotes so forwarding a flag never changes its arguments.
func rawGoFlags(s string) ([]string, error) {
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	var fields []string
	for len(s) > 0 {
		for len(s) > 0 && isSpace(s[0]) {
			s = s[1:]
		}
		if len(s) == 0 {
			break
		}
		if s[0] == '\'' || s[0] == '"' {
			quote := s[0]
			i := strings.IndexByte(s[1:], quote)
			if i < 0 {
				return nil, fmt.Errorf("unterminated %c string", quote)
			}
			fields = append(fields, s[:i+2])
			s = s[i+2:]
			continue
		}
		i := 0
		for i < len(s) && !isSpace(s[i]) {
			i++
		}
		fields = append(fields, s[:i])
		s = s[i:]
	}
	return fields, nil
}

func goFlagValue(raw string) string {
	if raw[0] == '"' || raw[0] == '\'' {
		return raw[1 : len(raw)-1]
	}
	return raw
}

func splitGoFlags(s string) ([]string, error) {
	fields, err := rawGoFlags(s)
	for i, field := range fields {
		fields[i] = goFlagValue(field)
	}
	return fields, err
}

// WithoutGoP drops inherited package parallelism, including a separate
// numeric argument. Keep every other flag in order, even a later flag
// that restores a Go default.
func WithoutGoP(flags string) (string, error) {
	fields, err := rawGoFlags(flags)
	if err != nil {
		return "", err
	}
	kept := fields[:0]
	for i := 0; i < len(fields); i++ {
		value := goFlagValue(fields[i])
		name := value
		if sep := strings.IndexAny(value, "= \t\n\r"); sep >= 0 {
			name = value[:sep]
		}
		if name != "-p" && name != "--p" {
			kept = append(kept, fields[i])
			continue
		}
		if name == value && i+1 < len(fields) {
			if _, err := strconv.Atoi(goFlagValue(fields[i+1])); err == nil {
				i++
			}
		}
	}
	return strings.Join(kept, " "), nil
}

// addTrimPath puts -trimpath after the selected go commands unless Go's
// resolved GOFLAGS or the command's own flags already name it, =false included.
// Without it the go command keys a package of the module by its directory,
// and every worktree of a repository fills the build cache with its own copy
// of what the others built. The gate's built-in vet and go fix -diff also use
// -trimpath; if they print anything or fail, they repeat without it so the
// result shows paths from this tree (builtinTrimmedStep). Ordinary go fix,
// which rewrites files, is not changed.
func addTrimPath(argv, flags []string, commands []string) []string {
	at, _ := goSubcommand(argv)
	if at < 0 || !slices.Contains(commands, argv[at]) {
		return argv
	}
	if named, _ := trimPathFlag(argv, flags); named {
		return argv
	}
	return slices.Concat(argv[:at+1], []string{"-trimpath"}, argv[at+1:])
}

// goSubcommand is proc.GoSubcommand of argv when its program is go, -1
// otherwise.
func goSubcommand(argv []string) (at int, chdir string) {
	if len(argv) == 0 || argv[0] != "go" {
		return -1, ""
	}
	return proc.GoSubcommand(argv)
}

// goDir is the directory a go command started in dir works in, given its -C.
func goDir(dir, chdir string) string {
	if filepath.IsAbs(chdir) {
		return chdir
	}
	return filepath.Join(dir, chdir)
}

// trimPathFlag tells whether GOFLAGS or the go command's own flags name
// -trimpath, and whether the last of them, the one Go obeys, turns it on.
func trimPathFlag(argv, flags []string) (named, on bool) {
	words := slices.Clone(flags)
	at, _ := goSubcommand(argv)
	for _, w := range argv[at+1:] {
		if w == "-args" || w == "--args" || (argv[at] == "run" && !strings.HasPrefix(w, "-")) {
			break
		}
		words = append(words, w)
	}
	for _, w := range words {
		if name, value, hasValue := strings.Cut(strings.TrimLeft(w, "-"), "="); name == "trimpath" {
			set, err := strconv.ParseBool(value)
			named, on = true, !hasValue || err == nil && set
		}
	}
	return named, on
}

// trimRun resolves GOFLAGS with go env in the step environment, adds -trimpath
// unless it is named and, when go run or go test builds with it, whoever named
// it, and env sets no GOROOT, gets GOROOT from go env in dir: a program or test built with
// -trimpath takes runtime.GOROOT() from its environment only, and go/importer
// and go/build find no standard library without it. go env runs in dir with
// env, so a toolchain go.mod switches to answers for itself. On the host of
// remote_heavy, which gets none of this environment, go run and go test go
// without -trimpath: the GOROOT found here is no answer there.
func trimRun(ctx context.Context, dir string, argv, env []string, remote bool) ([]string, []string, error) {
	at, chdir := goSubcommand(argv)
	if at < 0 || !slices.Contains(trimBuilds, argv[at]) {
		return argv, env, nil
	}
	if remote {
		if argv[at] == "build" || argv[at] == "install" {
			flags, _ := lookupEnv(env, "GOFLAGS")
			return addTrimPath(argv, strings.Fields(flags), trimBuilds), env, nil
		}
		return argv, env, nil
	}
	needRoot := (argv[at] == "run" || argv[at] == "test") && lookupEnvValue(env, "GOROOT") == ""
	query := []string{"GOFLAGS"}
	if needRoot {
		query = []string{"-json", "GOFLAGS", "GOROOT"}
	}
	out, err := goEnvOutput(ctx, goDir(dir, chdir), env, query...)
	if err != nil {
		return nil, nil, fmt.Errorf("go env %s for -trimpath: %w", strings.Join(query, " "), err)
	}
	var info struct{ GOROOT, GOFLAGS string }
	if needRoot {
		if err := json.Unmarshal(out, &info); err != nil {
			return nil, nil, fmt.Errorf("go env -json GOFLAGS GOROOT for -trimpath: %w", err)
		}
	} else {
		info.GOFLAGS = strings.TrimSpace(string(out))
	}
	flags, err := splitGoFlags(info.GOFLAGS)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing go env GOFLAGS for -trimpath: %w", err)
	}
	trimmed := addTrimPath(argv, flags, trimBuilds)
	if _, on := trimPathFlag(trimmed, flags); on && needRoot && info.GOROOT != "" {
		env = append(slices.Clip(env), "GOROOT="+info.GOROOT)
	}
	return trimmed, env, nil
}

func lookupEnvValue(env []string, key string) string { v, _ := lookupEnv(env, key); return v }

func resolveGoFlags(ctx context.Context, dir string, env []string) (string, error) {
	out, err := goEnvOutput(ctx, dir, env, "GOFLAGS")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func goEnvOutput(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, "go", append([]string{"env"}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("go env %s: %w", strings.Join(args, " "), err)
	}
	cmd.Dir, cmd.Env = dir, asksGo(env)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return nil, fmt.Errorf("go env %s: %w: %s", strings.Join(args, " "), err, message)
		}
		return nil, fmt.Errorf("go env %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}
