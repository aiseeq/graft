package tasks

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
)

func goRunRunner(t *testing.T) *Runner {
	t.Helper()
	r := shellFormRunner(t)
	r.Config.GoRun.Remote = []string{"./cmd/check", "./sub/cmd/tool", "."}
	r.remoteHeavy.RunGit = []string{"rungit"}
	writeTestFile(t, filepath.Join(r.Root, "Makefile"), "check:\n\tgo run ./cmd/check -v\n")
	writeTestFile(t, filepath.Join(r.Root, "other.mk"), "check:\n\tgo run ./cmd/check -v\nother:\n\tgo run ./cmd/other\n")
	writeTestFile(t, filepath.Join(r.Root, "exp.mk"), "export DATABASE_URL = postgres://localhost:5432/db\ncheck:\n\tgo run ./cmd/check\n")
	const url, check = "DATABASE_URL = postgres://localhost:5432/db\n", "check:\n\tgo run ./cmd/check\n"
	writeTestFile(t, filepath.Join(r.Root, "later.mk"), url+"export DATABASE_URL\n"+check)
	writeTestFile(t, filepath.Join(r.Root, "all.mk"), ".EXPORT_ALL_VARIABLES:\n"+url+check)
	writeTestFile(t, filepath.Join(r.Root, "dev.env"), url)
	writeTestFile(t, filepath.Join(r.Root, "inc.mk"), "include dev.env\nexport\n"+check)
	writeTestFile(t, filepath.Join(r.Root, "target.mk"), "check: export "+url+check)
	const root = "#!/bin/sh\nROOT=$(cd \"$(dirname \"$0\")/..\" && pwd)\ngo run ./cmd/check -config \"$ROOT"
	writeTestFile(t, filepath.Join(r.Root, "scripts", "root.sh"), root+"/a.yaml\"\n")
	writeTestFile(t, filepath.Join(r.Root, "scripts", "dir.sh"), "#!/bin/sh\ngo run ./cmd/check -config \"$(dirname \"$0\")/../../shared.yaml\"\n")
	writeTestFile(t, filepath.Join(r.Root, "scripts", "up.sh"), root+"/../shared.yaml\"\n")
	writeTestFile(t, filepath.Join(r.Root, "pkg.mk"), "PKG ?= ./cmd/check\ncheck:\n\tgo run $(PKG)\n")
	writeTestFile(t, filepath.Join(r.Root, "env.sh"), "export DATABASE_URL=postgres://localhost:5432/db\n")
	writeTestFile(t, filepath.Join(r.Root, "src.sh"), "#!/bin/sh\n. ./env.sh\ngo run ./cmd/check\n")
	writeTestFile(t, filepath.Join(r.Root, "note.sh"), "#!/bin/sh\n# not on localhost\ngo run ./cmd/check\n")
	writeTestFile(t, filepath.Join(r.Root, "check.sh"), "#!/bin/sh\ngo run ./cmd/check \"$@\"\n")
	return r
}

// TestGoRunRemote: a program of go_run.remote goes to the host, with Git from
// the first run on, whatever starts it; any other keeps the step here, as does
// a word of the command that needs this machine.
func TestGoRunRemote(t *testing.T) {
	r := goRunRunner(t)
	for text, want := range map[string]string{
		"go run ./cmd/check -v": "",
		"go run ./cmd/check/":   "",
		"go run .":              "",
		"go vet ./...; go run ./cmd/check; echo \"code $?\"":   "",
		"for c in 'go run ./cmd/check'; do $c || exit 1; done": "",
		"make check":                                                  "",
		"bash check.sh a":                                             "",
		"./check.sh":                                                  "",
		"GO=go; $GO run ./cmd/check":                                  "",
		"P=./cmd/check; go run $P":                                    "",
		"bash -c 'go run $1' _ ./cmd/check":                           "",
		"go run ./cmd/check>/dev/null":                                "",
		"go run \\\n  ./cmd/check":                                    "",
		"go -C sub run ./cmd/tool":                                    "",
		"go run ./cmd/other":                                          "runs go run",
		"make -f other.mk check":                                      "runs go run",
		"go run ./cmd/check && go run ./cmd/other":                    "runs go run",
		"go run ./cmd/check/sub":                                      "runs go run",
		"go run -exec ./cmd/check ./cmd/other":                        "runs go run",
		"go run -race ./cmd/check":                                    "no flag before it",
		"go -C sub run ./cmd/check":                                   "runs go run",
		"cd sub && go run ./cmd/check":                                "runs go run",
		"cd \"$X\" && go run ./cmd/check":                             "runs go run",
		"env -C sub go run ./cmd/check":                               "runs go run",
		"go run ./cmd/check /srv/data/x":                              "/srv/data/x, outside the work tree",
		"go run ./cmd/check ~/x":                                      "home directory",
		"go run ./cmd/check -config=../shared.yaml":                   "../shared.yaml, outside the work tree",
		"go run ./cmd/check cmd/../../x":                              "cmd/../../x, outside the work tree",
		"go run ./cmd/check < ../x":                                   "../x, outside the work tree",
		"CONFIG=../x go run ./cmd/check":                              "../x, outside the work tree",
		"go run ./cmd/check -dsn postgres://localhost:5432/db":        "localhost, a service of this machine",
		"DATABASE_URL=postgres://127.0.0.1:5432/x go run ./cmd/check": "127.0.0.1, a service of this machine",
		"DATABASE_URL=postgres://localhost:5432/db bash -c 'go run ./cmd/check'": "localhost, a service of this machine",
		"DATABASE_URL=postgres://localhost:5432/db ./check.sh":                   "localhost, a service of this machine",
		"export DATABASE_URL=postgres://localhost:5432/db; make check":           "localhost, a service of this machine",
		"./check.sh -dsn postgres://localhost:5432/db":                           "localhost, a service of this machine",
		"./check.sh -config=../shared.yaml":                                      "../shared.yaml, outside the work tree",
		"./src.sh":                                                               "localhost, a service of this machine",
		"make -f exp.mk check":                                                   "localhost, a service of this machine",
		"./scripts/dir.sh":                                                       "/../../shared.yaml, outside the work tree",
		"make -f later.mk check":                                                 "localhost, a service of this machine",
		"make -f all.mk check":                                                   "localhost, a service of this machine",
		"make -f inc.mk check":                                                   "localhost, a service of this machine",
		"make -f target.mk check":                                                "localhost, a service of this machine",
		"./scripts/root.sh":                                                      "",
		"./scripts/up.sh":                                                        "/../shared.yaml, ",
		"go run ./cmd/check -config \"$PWD/../shared.yaml\"":                     "/../shared.yaml, outside the work tree",
		"go run ./cmd/check -config \"$(pwd)/../shared.yaml\"":                   "/../shared.yaml, ",
		"go run ./cmd/check -config ${X}/../shared.yaml":                         "/../shared.yaml, outside the work tree",
		"go run ./cmd/check -I../inc":                                            "-I../inc, outside the work tree",
		"go run ./cmd/check @../args":                                            "@../args, outside the work tree",
		"go run ./cmd/check cmd/../sub/x":                                        "",
		"go run ./cmd/check -addr=::1":                                           "::1, a service of this machine",
		"go run ./cmd/check -addr 127.0.0.2:80":                                  "127.0.0.2, a service of this machine",
		"env \"PKG=./cmd/other\" make -f pkg.mk check":                           "runs go run",
		"make -f pkg.mk check":                                                   "",
		"PKG=./cmd/other make -f pkg.mk check":                                   "runs go run",
		"cp -r tpl/. gen && cd gen && go run ./cmd/check":                        "runs go run",
		"go run ./cmd/check -title 'fix #12' -dsn localhost:5432":                "localhost, a service of this machine",
		"go run ./cmd/check -addr ::1":                                           "::1, a service of this machine",
		"./note.sh":                                                              "",
		"go run ./cmd/check > out.txt":                                           "writes out.txt where it runs",
		"go run ./cmd/check; docker ps":                                          "runs docker",
		"go run ./cmd/check; go build -o x ./cmd/x":                              "go build writes files",
	} {
		step := config.Step{Argv: []string{"bash", "-c", text}}
		got := r.boundStep(step, r.Root, nil)
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s: bound %q, want %q", text, got, want)
		}
		if git := r.shouldRunGit(step.Argv, r.Root, nil); want == "" && !git {
			t.Errorf("%s: goes without Git", text)
		}
	}
	if argv := []string{"go", "run", "./cmd/check", "-v"}; r.boundStep(config.Step{Argv: argv}, r.Root, nil) != "" || !r.shouldRunGit(argv, r.Root, nil) {
		t.Errorf("%v: stays here or goes without Git", argv)
	}
	for _, argv := range [][]string{{"go", "vet", "./cmd/check"}, {"bash", "-c", "echo 'go run ./cmd/check'"}, {"bash", "-c", "go vet ./... # go run ./cmd/check"}} {
		if r.shouldRunGit(argv, r.Root, nil) {
			t.Errorf("%v: goes with Git", argv)
		}
	}
}

// TestGoRunRemoteInSubdirectory: a program is named by its path from the root,
// not by the word of the command.
func TestGoRunRemoteInSubdirectory(t *testing.T) {
	r := goRunRunner(t)
	sub := filepath.Join(r.Root, "sub")
	tool := []string{"go", "run", "./cmd/tool"}
	if got := r.boundStep(config.Step{Argv: tool}, sub, nil); got != "" || !r.shouldRunGit(tool, sub, nil) {
		t.Errorf("%v in sub: bound %q or goes without Git", tool, got)
	}
	check := []string{"go", "run", "./cmd/check"}
	if got := r.boundStep(config.Step{Argv: check}, sub, nil); !strings.Contains(got, "runs go run") {
		t.Errorf("%v in sub: bound %q", check, got)
	}
}

// TestGoRunRemoteWithoutGit: with nothing to carry Git the program stays here,
// where it finds the repository.
func TestGoRunRemoteWithoutGit(t *testing.T) {
	r := goRunRunner(t)
	r.remoteHeavy.RunGit = nil
	if got := r.boundStep(config.Step{Argv: []string{"go", "run", "./cmd/check"}}, r.Root, nil); !strings.Contains(got, "has no .git") {
		t.Errorf("bound %q", got)
	}
}

// TestGoRunRemoteForcedGoesWithGit: remote: true sends also a step graft has a
// reason to keep, and the listed program in it gets Git there.
func TestGoRunRemoteForcedGoesWithGit(t *testing.T) {
	r := goRunRunner(t)
	for _, text := range []string{"go run ./cmd/other; go run ./cmd/check", "go build -o x ./cmd/x; go run ./cmd/check", "cd sub && go run ./cmd/tool", "go run -race ./cmd/check"} {
		if !r.shouldRunGit([]string{"bash", "-c", text}, r.Root, nil) {
			t.Errorf("%s: goes without Git", text)
		}
	}
}

// TestGoRunRemoteReadsTheEnvironmentOfTheTask: a value of the task's env that
// names this machine keeps the program here, and only the program.
func TestGoRunRemoteReadsTheEnvironmentOfTheTask(t *testing.T) {
	r := goRunRunner(t)
	writeTestFile(t, filepath.Join(r.Root, ".env"), "HOST=localhost\nREMOTE=db.example\n")
	writeTestFile(t, filepath.Join(r.Root, "named.mk"), "DATABASE_URL ?= ./cmd/check\ncheck:\n\tgo run $(DATABASE_URL)\n")
	r.lookup = dotenv.NewLookup(filepath.Join(r.Root, ".env"))
	for _, tc := range []struct{ text, value, want string }{
		{"go run ./cmd/check", "postgres://${HOST}:5432/db", "env DATABASE_URL names localhost, a service of this machine"},
		{"make check", "../shared.yaml", "../shared.yaml, outside the work tree"},
		{"go run ./cmd/check", "postgres://${REMOTE}:5432/db", ""},
		{"go run ./cmd/check", "${ABSENT}", "ABSENT"},
		{"make -f named.mk check", "./cmd/other", "runs go run"},
		{"make -f pkg.mk check", "./cmd/other", ""},
		{"go vet ./...; go test ./...", "postgres://${HOST}:5432/db", ""},
	} {
		task := &config.Task{Env: map[string]string{"DATABASE_URL": tc.value}, Run: []config.Step{{Shell: tc.text}}}
		if got := r.boundTask(task, r.Root, nil); tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
			t.Errorf("%s with %s: bound %q, want %q", tc.text, tc.value, got, tc.want)
		}
	}
}
