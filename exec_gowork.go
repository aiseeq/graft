package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"golang.org/x/mod/modfile"
	"mvdan.cc/sh/v3/syntax"
)

// harmlessBeforeGo neither make a directory nor leave the one a script runs in.
var harmlessBeforeGo = []string{":", "date", "echo", "go", "printf", "pwd", "set", "true", "ulimit"}

// missingGoWorkNeighbour is the error for a Go command that cannot run in dir
// because go.work uses a directory that is not there: without it the command
// waits for its turn only to fail, and a script around it may still end with
// 0. A command graft is not sure about gets nil and runs.
func missingGoWorkNeighbour(dir string, argv []string) error {
	if !needsGoWorkspace(argv) {
		return nil
	}
	cmd := exec.Command("go", "env", "GOWORK", "GO111MODULE")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil { //nolint:silent-error-handling // Go says what is wrong when the command itself runs.
		return nil
	}
	path, modules, _ := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\n")
	if path == "" || path == "off" || modules == "off" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil { //nolint:silent-error-handling // as above
		return nil
	}
	work, err := modfile.ParseWork(path, data, nil)
	if err != nil { //nolint:silent-error-handling // as above
		return nil
	}
	for _, use := range work.Use {
		neighbour := use.Path
		if !filepath.IsAbs(neighbour) {
			neighbour = filepath.Join(filepath.Dir(path), neighbour)
		}
		if _, err := os.Stat(neighbour); errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s uses %s, which is not there, so no Go command works here; graft worktree add <branch> makes a worktree with its neighbours, GOWORK=off leaves go.work out", path, use.Path)
		}
	}
	return nil
}

// needsGoWorkspace reports whether argv, or the script it gives a shell,
// surely runs a Go command that loads go.work in the directory of argv.
func needsGoWorkspace(argv []string) bool {
	if slices.ContainsFunc(argv, func(word string) bool {
		return strings.Contains(word, "GOWORK") || strings.Contains(word, "GO111MODULE")
	}) {
		return false
	}
	if loadsGoWork(argv) {
		return true
	}
	script, found := shellScript(argv)
	if !found || strings.Contains(script, "`") || strings.Contains(script, "$(") {
		return false // commands inside a word run before the one it belongs to
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
	return err == nil && scriptLoadsGoWork(file.Stmts)
}

// scriptLoadsGoWork reads the simple commands of a script in their order up
// to the first Go command that loads go.work. A command before it that is not
// known to be harmless, or a compound one, leaves the question open.
func scriptLoadsGoWork(stmts []*syntax.Stmt) bool {
	for _, stmt := range stmts {
		for _, words := range simpleCommands(stmt) {
			if loadsGoWork(words) {
				return true
			}
			if len(words) == 0 || !slices.Contains(harmlessBeforeGo, words[0]) {
				return false
			}
		}
	}
	return false
}

// simpleCommands are the commands stmt joins with &&, || and |, in order. One
// that graft cannot read, writes a file or may not run is nil.
func simpleCommands(stmt *syntax.Stmt) [][]string {
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		if cmd.Op == syntax.OrStmt {
			return append(simpleCommands(cmd.X), nil)
		}
		return append(simpleCommands(cmd.X), simpleCommands(cmd.Y)...)
	case *syntax.CallExpr:
		if len(cmd.Args) == 0 && len(stmt.Redirs) == 0 {
			return nil // NAME=value alone
		}
		words := make([]string, 0, len(cmd.Args))
		for _, arg := range cmd.Args {
			word, ok := shellcmd.WordValue(arg)
			if !ok {
				word = ""
			}
			words = append(words, word)
		}
		if len(stmt.Redirs) > 0 && !loadsGoWork(words) {
			return [][]string{nil}
		}
		return [][]string{words}
	default:
		return [][]string{nil}
	}
}

// loadsGoWork reports whether words are a Go command that loads go.work.
func loadsGoWork(words []string) bool {
	if goCommandMayChangeDir(words) {
		return false
	}
	command := stripCommandPrefixes(words)
	leavesDir := func(word string) bool { return strings.HasPrefix(word, "-C") || strings.HasPrefix(word, "--C") }
	if tasks.MutGroup(command) {
		return !slices.ContainsFunc(command, leavesDir)
	}
	if len(command) < 2 || filepath.Base(command[0]) != "go" || !proc.GoLoadsPackages(command[1]) {
		return false
	}
	for i, word := range words {
		if leavesDir(word) || strings.HasPrefix(word, "-modfile") || strings.HasPrefix(word, "--modfile") {
			return false
		}
		// What the shell fills in may be -C right after the command, and a
		// package with its version for run and install.
		installs := command[1] == "run" || command[1] == "install"
		if word == "" && (installs || i <= len(words)-len(command)+2) || installs && strings.Contains(word, "@") {
			return false
		}
	}
	return true
}

// goCommandMayChangeDir reports whether a wrapper of words starts the command
// in another directory: env when its options say so, sudo, run0 and
// systemd-run always, as they may run it as another user.
func goCommandMayChangeDir(words []string) bool {
	for len(words) > 0 && shellAssignment(words[0]) {
		words = words[1:]
	}
	start, via := shellcmd.Unwrap(words)
	if slices.ContainsFunc(via, func(name string) bool { return name == "sudo" || name == "run0" || name == "systemd-run" }) {
		return true
	}
	for i, word := range words[:start] {
		if filepath.Base(word) != "env" {
			continue
		}
		options, _ := shellcmd.WrapperOptions("env", words[i+1:start])
		if slices.ContainsFunc(options, func(o shellcmd.WrapperOption) bool { return o.Name == "-C" || o.Name == "--chdir" }) {
			return true
		}
	}
	return false
}
