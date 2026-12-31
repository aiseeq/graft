package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/akit/v2/shellcmd"
	"mvdan.cc/sh/v3/syntax"
)

func TestExecRefusesGoWorkspaceWithMissingNeighbourBeforeAdmission(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{"go.work": "go 1.26.0\n\nuse ../neighbour\n"})
	cache := f.env[0][len("XDG_CACHE_HOME="):]
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"direct", []string{"go", "test", "./..."}},
		{"shell", []string{"sh", "-c", "go vet ./...; echo done"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, code := f.graft("", append([]string{"exec", "--heavy", "--"}, tc.args...)...)
			if code == 0 || !strings.Contains(out, "../neighbour") || !strings.Contains(out, "go.work") || !strings.Contains(out, "graft worktree add") {
				t.Fatalf("missing workspace neighbour: exit %d\n%s", code, out)
			}
		})
	}
	if data, err := os.ReadFile(filepath.Join(cache, "graft", "admissions.jsonl")); err == nil && strings.TrimSpace(string(data)) != "" {
		t.Fatalf("refused commands created admission records:\n%s", data)
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	statsData, err := os.ReadFile(filepath.Join(cache, "graft", "stats.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var commandRows int
	for line := range strings.SplitSeq(strings.TrimSpace(string(statsData)), "\n") {
		var row struct {
			Kind string `json:"kind"`
			Exit int    `json:"exit"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row.Kind == "command" {
			commandRows++
			if row.Exit != 125 {
				t.Fatalf("refused command stats exit = %d, want 125", row.Exit)
			}
		} else {
			t.Fatalf("preflight created non-command stats row: %s", line)
		}
	}
	if commandRows != 2 {
		t.Fatalf("command stats rows = %d, want 2", commandRows)
	}
}

func TestExecGoWorkspacePreflightSkipsExplicitGOWORKOff(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{"go.work": "go 1.26.0\n\nuse ../neighbour\n"})
	for _, args := range [][]string{
		{"env", "GOWORK=off", "go", "test", "./missing-package"},
		{"sh", "-c", "GOWORK=off go test ./missing-package"},
	} {
		out, code := f.graft("", append([]string{"exec", "--heavy", "--local", "--"}, args...)...)
		if code == 0 || strings.Contains(out, "graft worktree add") || !strings.Contains(out, "missing-package") {
			t.Errorf("GOWORK=off command did not run: exit %d\n%s", code, out)
		}
	}
}

// Without modules go does not load go.work, whatever go env GOWORK says.
func TestMissingGoWorkNeighbourWithoutModules(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.work"), []byte("go 1.26.0\n\nuse ../neighbour\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := []string{"go", "list", "."}
	t.Setenv("GOWORK", "")
	if err := missingGoWorkNeighbour(dir, command); err == nil {
		t.Error("a missing neighbour passes")
	}
	t.Setenv("GO111MODULE", "off")
	if err := missingGoWorkNeighbour(dir, command); err != nil {
		t.Errorf("GO111MODULE=off: %v", err)
	}
}

func TestExecGoWorkspacePreflightSkipsPresentNeighbour(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{"go.work": "go 1.26.0\n\nuse ../neighbour\n"})
	if err := os.Mkdir(filepath.Join(f.base, "neighbour"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, code := f.graft("", "exec", "--heavy", "--local", "--", "go", "test", "./missing-package")
	if code == 0 || strings.Contains(out, "graft worktree add") || !strings.Contains(out, "missing-package") {
		t.Fatalf("present neighbour was refused or command did not run: exit %d\n%s", code, out)
	}
}

// Refusing a command that would have run is worse than letting one fail: only
// a Go command nothing can have helped counts.
func TestNeedsGoWorkspace(t *testing.T) {
	t.Parallel()
	sh := func(script string) []string { return []string{"sh", "-c", script} }
	for _, tc := range []struct {
		argv []string
		want bool
	}{
		{[]string{"nice", "-n", "5", "go", "test", "./..."}, true},
		{[]string{"env", "CGO_ENABLED=0", "go", "build", "./..."}, true},
		{[]string{"env", "GOWORK=off", "go", "build", "./..."}, false},
		{[]string{"env", "-C", "dir", "go", "test"}, false},
		{[]string{"env", "--chdir=/else", "go", "test", "./..."}, false},
		{[]string{"env", "--chdir", "/else", "go", "test", "./..."}, false},
		{[]string{"env", "--chd=/else", "go", "test", "./..."}, false},
		{[]string{"nice", "env", "--chdir=/else", "go", "test", "./..."}, false},
		{[]string{"A=1", "nice", "-n", "5", "env", "B=1", "/usr/bin/env", "--chd=/else", "go", "test", "./..."}, false},
		{[]string{"run0", "--chdir=/else", "go", "test", "./..."}, false},
		{[]string{"env", "--chd=/else", "mut", "--group", "H4sI"}, false},
		{[]string{"nice", "env", "-u", "NAME", "go", "test", "./..."}, true},
		{[]string{"go", "-C", "dir", "test"}, false},
		{[]string{"go", "test", "-C", "dir"}, false},
		{[]string{"go", "test", "--C", "dir"}, false},
		{[]string{"go", "test", "--C=dir"}, false},
		{[]string{"go", "test", "-args", "--chdir=/else"}, true},
		{[]string{"go", "test", "-modfile=x.mod"}, false},
		{[]string{"go", "install", "x@v1"}, false},
		{[]string{"go", "install", "./cmd/x"}, true},
		{[]string{"go", "version"}, false},
		{[]string{"gofmt"}, false},
		{[]string{"echo", "a; go test"}, false},
		{[]string{"make", "test"}, false},
		{[]string{"mut", "--test-db", "--group", "H4sI"}, true},
		{[]string{"mut", "--group=H4sI"}, true},
		{[]string{"env", "-C", "dir", "mut", "--group", "H4sI"}, false},
		{[]string{"mut", "-F", "spec", "--", "-C", "dir", "test"}, false},
		{[]string{"mut", "--group=H4sI", "--", "--C", "dir", "-run", "--chdir"}, false},
		{[]string{"sh", "script.sh"}, false},
		{sh(`go vet ./a ./b ; go test ./a -run "TestA|TestB"; echo rc=$?`), true},
		{sh("go test ./... | tail -5"), true},
		{sh("set -e; echo start && go test ./...; mkdir ../x"), true},
		{sh("nice go test $PACKAGES"), false},
		{sh("go test -run $NAME ./..."), true},
		{sh("go run $TOOL"), false},
		{sh("echo 'a; go test'"), false},
		{sh("cd ../x && go test ./..."), false},
		{sh("./prepare.sh && go test ./..."), false},
		{sh("$PREPARE; go test ./..."), false},
		{sh("if [ -d ../x ]; then go test ./...; fi"), false},
		{sh("[ -d ../x ] && go test ./..."), false},
		{sh("(cd ../x; go test ./...)"), false},
		{sh("export GOWORK=off; go test ./..."), false},
		{sh("go() { true; }; go test ./..."), false},
		{sh("echo $(mkdir ../x); go test ./..."), false},
		{sh("go test ./... $(./prepare.sh)"), false},
		{sh("true || go test ./..."), false},
		{sh("go test ./... || echo failed"), true},
		{sh("printf 'go 1.26.0' > go.work; go test ./..."), false},
		{sh("GO111MODULE=off go test ./..."), false},
		{sh("N=1; go test ./..."), true},
		{[]string{"bash", "-ec", "go test ./..."}, true},
		{[]string{"bash", "-e", "-o", "pipefail", "-c", "go test ./... | tail"}, true},
		{[]string{"bash", "-c"}, false},
		{[]string{"bash", "script.sh", "-c", "go test ./..."}, false},
		{sh("go test ("), false},
	} {
		if got := needsGoWorkspace(tc.argv); got != tc.want {
			t.Errorf("needsGoWorkspace(%q) = %v, want %v", tc.argv, got, tc.want)
		}
	}
}

func TestNeedsGoWorkspaceShellOptions(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want bool
	}{
		{[]string{"bash", "-c", "--", "go test"}, true},
		{[]string{"sudo", "bash", "-c", "go test"}, false},
		{[]string{"systemd-run", "bash", "-c", "go test"}, false},
	} {
		if got := needsGoWorkspace(tc.argv); got != tc.want {
			t.Errorf("needsGoWorkspace(%q) = %t, want %t", tc.argv, got, tc.want)
		}
	}
}

func TestPlainWordEscapes(t *testing.T) {
	file, err := syntax.NewParser().Parse(strings.NewReader(`echo $'a\x20b'`), "")
	if err != nil {
		t.Fatal(err)
	}
	call := file.Stmts[0].Cmd.(*syntax.CallExpr)
	got, ok := shellcmd.WordValue(call.Args[1])
	if !ok || got != "a b" {
		t.Fatalf("WordValue = %q, %t; want %q, true", got, ok, "a b")
	}
}
