// Package proc starts, probes and stops local processes portably.
package proc

import (
	"slices"
	"strings"
)

// The exit statuses of a command that could not start, as env and a shell
// give them.
const (
	// ExitCannotRun is a command found but not started (not executable).
	ExitCannotRun = 126
	// ExitNotFound is a command not found.
	ExitNotFound = 127
)

// GoSubcommand returns the place in argv, a go command, of the word after go's
// one global flag, -1 for none, and the directory that flag, -C, names, "" for
// none.
func GoSubcommand(argv []string) (at int, chdir string) {
	at = 1
	if len(argv) > 1 {
		if name, dir, joined := strings.Cut(argv[1], "="); name == "-C" || name == "--C" {
			at, chdir = 2, dir
			if !joined && len(argv) > 2 {
				at, chdir = 3, argv[2]
			}
		}
	}
	if at >= len(argv) {
		return -1, chdir
	}
	return at, chdir
}

// GoLoadsPackages reports whether the subcommand of go loads packages, and
// go.work with them.
func GoLoadsPackages(subcommand string) bool {
	return slices.Contains([]string{"build", "fix", "install", "list", "run", "test", "vet"}, subcommand)
}
