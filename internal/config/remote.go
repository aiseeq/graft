package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// RemoteHeavy sends the steps of heavy tasks and graft exec --heavy to
// another machine first: the laptop is shared, a build host is not. The
// project's own command carries the tree there and runs the step; graft
// only decides where a step runs.
type RemoteHeavy struct {
	// Host names the machine in graft's lines and in stats.
	Host string `yaml:"host"`
	// Up exits 0 when the host takes commands, quickly; any other exit
	// keeps the heavy work on this machine, said in a line.
	Up []string `yaml:"up"`
	// Run runs a command on the host, with the step's argv appended, and
	// exits with the command's status. It starts from the work tree root,
	// or from the task's directory when it names {root}, the work tree
	// root filled in; without {root} a task run in a subdirectory stays
	// on this machine.
	Run []string `yaml:"run"`
	// RunGit runs a step on the host with the work tree's Git metadata.
	RunGit []string `yaml:"run_git"`
	// Git says Run carries the work tree's Git metadata with the tree.
	Git bool `yaml:"git"`
	// TestDB brings the project's test database server up on the host,
	// outside Run's sandbox, where docker and the user's own home are: it
	// gets the server part of test_db as JSON on stdin (graft testdb server
	// there reads it) and prints the port the server listens on at the
	// host's 127.0.0.1, or the directory of its socket. A test_db task then goes to the host, and a graft
	// there migrates that server from the tree and gives the step its DSN.
	// nil keeps such a task here.
	TestDB []string `yaml:"test_db"`
	// Load prints the host's /proc/loadavg line; nil leaves host load unknown.
	Load []string `yaml:"load"`
	// Programs are the names of programs of the home directory that need
	// nothing else of it: a step that runs one goes to the host while its
	// copy there is the one install.hosts recorded.
	Programs []string `yaml:"programs"`
	// Threads fills {threads} and GRAFT_THREADS of a step run there; 0
	// leaves them to the host, and a step that uses {threads} is refused.
	Threads int `yaml:"threads"`
	// When selects whether this host is always used or only when this
	// machine is busy. Project settings default to always.
	When string `yaml:"when"`
	// BrokenExit is the exit status run uses when it could not carry a
	// command to the host; graft then runs the task here. The user's
	// settings default to DefaultBrokenExit, 0 included; a project's run
	// has none unless it names one, 0 standing for none there.
	BrokenExit int `yaml:"broken_exit"`
}

// RootPlaceholder in remote_heavy's run is the work tree root.
const RootPlaceholder = "{root}"

// StatusPlaceholder in remote_heavy commands receives the worker status path.
const StatusPlaceholder = "{status}"

// ControlPlaceholder names the worker pc control descriptor.
const ControlPlaceholder = "{control}"

// EnvPlaceholder in a word of remote_heavy's run gives one word per caller's
// variable graft passes, the placeholder replaced by its name, and none when
// there is none: `--env={env}` for worker pc. The value then goes in run's
// environment, not its command line.
const EnvPlaceholder = "{env}"

// FirstPlaceholder expands to the reason for queue priority on the host: a
// rush for this project, else the deploy the step belongs to. Without either
// the whole word disappears.
const FirstPlaceholder = "{first}"

// TestDBPlaceholder expands to the host directory of a socket test database.
// Without a socket database the whole word disappears.
const TestDBPlaceholder = "{test_db}"

// DefaultBrokenExit is the status of a step remote_heavy's run could not
// carry, when broken_exit names none: the one graft exec gives its own
// failures.
const DefaultBrokenExit = 125

// Normalize fills an unset when with defaultWhen and an unset broken_exit
// with defaultBroken, then validates r.
func (r *RemoteHeavy) Normalize(defaultWhen string, defaultBroken int) error {
	if r.When == "" {
		r.When = defaultWhen
	}
	if r.BrokenExit == 0 {
		r.BrokenExit = defaultBroken
	}
	return ValidateRemoteHeavy(r)
}

// ValidateRemoteHeavy validates the fields shared by project and user
// remote_heavy settings.
func ValidateRemoteHeavy(r *RemoteHeavy) error {
	if r == nil {
		return nil
	}
	if err := validateRemoteHeavyCommands(r); err != nil {
		return err
	}
	for _, name := range r.Programs {
		if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
			return fmt.Errorf("remote_heavy.programs: %q is not a program's name without a directory", name)
		}
	}
	switch {
	case r.Host == "":
		return errors.New("remote_heavy.host: name the machine")
	case len(r.Up) == 0 || r.Up[0] == "":
		return errors.New("remote_heavy.up: a command that exits 0 when the host takes commands")
	case len(r.Run) == 0 || r.Run[0] == "":
		return errors.New("remote_heavy.run: the command that runs a step on the host")
	case r.RunGit != nil && (len(r.RunGit) == 0 || r.RunGit[0] == ""):
		return errors.New("remote_heavy.run_git: a command that runs a step with Git metadata on the host")
	case r.TestDB != nil && (len(r.TestDB) == 0 || r.TestDB[0] == ""):
		return errors.New("remote_heavy.test_db: a command that brings the test database up on the host and prints its port or the directory of its socket, such as [ssh, -o, BatchMode=yes, pc, graft, testdb, server]")
	case r.Load != nil && (len(r.Load) == 0 || r.Load[0] == ""):
		return errors.New("remote_heavy.load: a command that prints the host's /proc/loadavg line")
	case r.Threads < 0:
		return fmt.Errorf("remote_heavy.threads: %d is below 0", r.Threads)
	case r.When != "always" && r.When != "busy":
		return fmt.Errorf("remote_heavy.when: want always or busy, got %q", r.When)
	case r.BrokenExit < 0 || r.BrokenExit > 255:
		return fmt.Errorf("remote_heavy.broken_exit: %d is not an exit code", r.BrokenExit)
	}
	return nil
}

func validateRemoteHeavyCommands(r *RemoteHeavy) error {
	for name, command := range map[string][]string{"run": r.Run, "run_git": r.RunGit} {
		if i := slices.Index(command, "--"); i >= 0 {
			for _, placeholder := range []string{EnvPlaceholder, FirstPlaceholder, TestDBPlaceholder} {
				if commandNames(command[i:], placeholder) {
					return fmt.Errorf("remote_heavy.%s: %s after -- would be a word of the step, not of %s", name, placeholder, command[0])
				}
			}
		}
	}
	if CommandNamesControl(r.Run) && !CommandNamesStatus(r.Run) {
		return errors.New("remote_heavy.run: {control} requires {status} to confirm whether the command started")
	}
	if CommandNamesControl(r.RunGit) && !CommandNamesStatus(r.RunGit) {
		return errors.New("remote_heavy.run_git: {control} requires {status} to confirm whether the command started")
	}
	if r.RunGit == nil {
		return nil
	}
	for _, placeholder := range []string{RootPlaceholder, StatusPlaceholder, ControlPlaceholder, EnvPlaceholder, FirstPlaceholder, TestDBPlaceholder} {
		if commandNames(r.Run, placeholder) != commandNames(r.RunGit, placeholder) {
			return fmt.Errorf("remote_heavy.run and remote_heavy.run_git must both name %s or both omit it", placeholder)
		}
	}
	if r.Git {
		return errors.New("remote_heavy.run_git cannot be used with remote_heavy.git: true")
	}
	return nil
}

func commandNames(command []string, placeholder string) bool {
	return slices.ContainsFunc(command, func(arg string) bool { return strings.Contains(arg, placeholder) })
}

// CommandNamesStatus says whether a remote_heavy command names {status}.
func CommandNamesStatus(command []string) bool {
	return commandNames(command, StatusPlaceholder)
}

// CommandNamesEnv says whether a remote_heavy command names {env}.
func CommandNamesEnv(command []string) bool {
	return commandNames(command, EnvPlaceholder)
}

// CommandNamesFirst says whether a remote_heavy command names {first}.
func CommandNamesFirst(command []string) bool {
	return commandNames(command, FirstPlaceholder)
}

// CommandNamesTestDB says whether a remote_heavy command names {test_db}.
func CommandNamesTestDB(command []string) bool {
	return commandNames(command, TestDBPlaceholder)
}

// CommandNamesControl says whether a remote_heavy command names {control}.
func CommandNamesControl(command []string) bool {
	return commandNames(command, ControlPlaceholder)
}

func (c *Config) validateRemoteHeavy() error {
	r := c.RemoteHeavy
	if r == nil {
		return nil
	}
	// A project's command may exit 125 of its own, as graft exec, docker run
	// or timeout do: the fallback here, which runs the task again, is the
	// project's to ask for.
	return r.Normalize("always", 0)
}
