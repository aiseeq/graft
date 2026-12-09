package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/app"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// workerAcceptWrap is the shape of a test runner's acceptance wrapper as the
// stats journal records it: shell setup, a printf, then the real command
// hidden in "$7".
const workerAcceptWrap = `unset GRAFT_HEAVY; printf '%s\n' "$1"; if [ "$5" = 1 ]; then printf '%s\n' "$6" >>"$3"; graft gate >>"$3" 2>&1 || exit $?; fi; if [ -n "$7" ]; then : >"$4"; bash -c "$7" >>"$2" 2>&1; rc=$?; touch "$2"; exit "$rc"; fi`

func TestExecForm(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		form string
	}{
		{[]string{"go", "test", "./x"}, "go test"},
		{[]string{"go", "test", "-run", "Foo", "./x"}, "go test"},
		{[]string{"go", "test", "-run", "Bar", "./x"}, "go test"},
		{[]string{"go", "test", "-run=Foo", "./x"}, "go test"},
		{[]string{"go", "test", "-tags", "integration", "./x"}, "go test"},
		{[]string{"go", "test", "-tags", "x", "./..."}, "go test"},
		{[]string{"go", "test", "-p", "4", "./x"}, "go test"},
		{[]string{"go", "test", "-run", "-count=1", "./x"}, "go test"},
		{[]string{"go", "build", "-o", "bin/x", "./cmd/x"}, "go build"},
		{[]string{"go", "-C", "sub", "test", "./x"}, "go"},
		{[]string{"/usr/local/go/bin/go", "vet", "./..."}, "go vet"},
		{[]string{"jest", "-t", "y"}, "jest"},
		{[]string{"npx", "jest", "-t", "some name", "src"}, "jest"},
		{[]string{"npx", "jest", "--grep", "Foo", "test"}, "jest"},
		{[]string{"npx", "--yes", "jest", "test"}, "jest test"},
		{[]string{"npx", "playwright", "test", "-g", "Login"}, "playwright test"},
		{[]string{"pytest", "-k", "z"}, "pytest"},
		{[]string{"pytest", "-k", "login", "tests"}, "pytest"},
		{[]string{"env", "-i", "PATH=/bin", "go", "test", "./x"}, "go test"},
		{[]string{"timeout", "600", "go", "test", "./x"}, "go test"},
		{[]string{"/usr/bin/timeout", "--kill-after=10s", "300s", "glint", "check", "."}, "glint check"},
		{[]string{"nice", "-n", "10", "ionice", "-c", "3", "go", "test", "./x"}, "go test"},
		{[]string{"sh", "-c", "go test -run Foo ./x"}, "go test"},
		{[]string{"bash", "-c", "go test ./x"}, "go test"},
		{[]string{"sh", "-c", "set -e; go test ./x"}, "go test"},
		{[]string{"bash", "-c", "cd /tmp/x; go test ./x"}, "go test"},
		{[]string{"bash", "-lc", "go test ./x"}, "go test"},
		{[]string{"bash", "-euo", "pipefail", "-c", "go test ./x"}, "go test"},
		{[]string{"bash", "-c", "unset GRAFT_HEAVY; go test ./x"}, "go test"},
		{[]string{"sh", "-c", "go test ./x 2>&1 | tail -20"}, "go test"},
		{[]string{"sh", "-c", "cd \"$TMPDIR/a b\" && go test ./x"}, "go test"},
		{[]string{"sh", "-c", "cd /tmp && env FOO=bar exec npx --yes go test -run Foo ./x"}, "go test"},
		{[]string{"bash", "-c", "FOO=bar cd /tmp && go test ./x"}, "go test"},
		{[]string{"sh", "-c", "export A=1 && B=2 && true && : && timeout 60 nice go vet ./..."}, "go vet"},
		{[]string{"sh", "-c", "false || go test ./x"}, "false"},
		{[]string{"sh", "-c", "# setup\ncd /srv/projectA\ngo test ./x"}, "go test"},
		{[]string{"sh", "-c", "sh -c 'go build ./...'"}, "go build"},
		{[]string{"bash", "-c", "cd /srv/projectA; set -e"}, "sh"},
		{[]string{"sh", "-c", "A=1"}, "sh"},
		{[]string{"sh", "-c", "cd /srv/projectA >/dev/null 2>&1 && go test ./x"}, "go test"},
		{[]string{"sh", "-c", "cd '/srv/a;b' && go test ./x"}, "go test"},
		{[]string{"sh", "-c", "cd \"/srv/a|b\" && go test ./x"}, "go test"},
		{[]string{"bash", "-c", workerAcceptWrap, "bash", "label", "out", "gate", "done", "1", "head", "go test ./x"}, "printf"},
	} {
		class, form := execForm(tc.argv)
		if class != tc.form || form != tc.form {
			t.Errorf("execForm(%q) = %q, %q; want %q", tc.argv, class, form, tc.form)
		}
	}
}

func TestCommandTopNamesOnlyTheCommandAndItsSubcommand(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"commit", "-m", "feat: a private message"}, "commit"},
		{[]string{"deploy", "check"}, "deploy check"},
		{[]string{"worktree", "clean", "--all"}, "worktree clean"},
		{[]string{"exec", "--heavy", "--", "go", "test", "./x"}, "exec"},
		{[]string{"leaks", "v1.0.0..HEAD"}, "leaks"},
		{[]string{"build", "--", "--flag", "value"}, "build"},
		{[]string{"stats", "--all"}, "stats"},
	} {
		if got := commandTop(tc.args); got != tc.want {
			t.Errorf("commandTop(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestWriteCommandRecordIncludesFailureAndInterruptedCommand(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	wd := t.TempDir()
	started := time.Now().Add(-time.Second)
	writeCommandRecord(&app.App{}, wd, []string{"leaks"}, started, 0, 0, nil, true, 1)
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := stats.Load(filepath.Clean(path), time.Time{})
	if err != nil || malformed != 0 || len(rows) != 1 {
		t.Fatalf("command records = %+v, malformed %d, error %v", rows, malformed, err)
	}
	if rows[0].Kind != stats.KindCommand || rows[0].Command != "leaks" || rows[0].Exit != 1 || !rows[0].Interrupted || rows[0].WallS <= 0 {
		t.Errorf("command record = %+v", rows[0])
	}
}

func TestWriteCommandRecordStoresOwnTimeAndCPU(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	wd := t.TempDir()
	started := time.Now().Add(-2 * time.Second)
	writeCommandRecord(&app.App{}, wd, []string{"exec", "--", "go", "test", "./x"}, started, -123, -456, nil, false, 1)
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := stats.Load(path, time.Time{})
	if err != nil || malformed != 0 || len(rows) != 1 {
		t.Fatalf("command records = %+v, malformed %d, err %v", rows, malformed, err)
	}
	row := rows[0]
	if row.Kind != stats.KindCommand || row.Task != "" || row.WallS < 1 || row.UserS <= 123 || row.SysS <= 456 || row.Exit != 1 {
		t.Fatalf("command record did not retain own time and CPU: %+v", row)
	}
}

func TestLightOverLimitLineNamesFutureBehaviorAndLimit(t *testing.T) {
	line := lightOverLimitLine("build", 1.25, 500*time.Millisecond)
	for _, want := range []string{"light over the limit", "1.2s without waits", "user config limits.light", "will need --heavy after the next update of graft"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q missing %q", line, want)
		}
	}
}

func TestLightOverLimitWarningOnlyNamesMarkableExecFormEvenOnFailure(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	configDir := filepath.Join(base, ".config", "graft")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("limits:\n  light: 1ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	var stderr bytes.Buffer
	writeCommandRecord(&app.App{Stderr: &stderr}, wd, []string{"exec", "--", "go", "test", "-run", "PrivatePattern", "./x"}, time.Now().Add(-time.Second), 0, 0, nil, false, 1)
	line := stderr.String()
	if !strings.Contains(line, "light over the limit: exec go test") || !strings.Contains(line, "took 1.0s without waits") || strings.Contains(line, "PrivatePattern") {
		t.Fatalf("exec warning = %q", line)
	}
	stderr.Reset()
	writeCommandRecord(&app.App{Stderr: &stderr}, wd, []string{"leaks"}, time.Now().Add(-time.Second), 0, 0, nil, false, 1)
	if stderr.Len() != 0 {
		t.Fatalf("builtin command got a mark recommendation: %q", stderr.String())
	}
}

// lightLimitUserConfig gives the in-process graft a user config with a tiny
// limits.light, so any run is over it.
func lightLimitUserConfig(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	configDir := filepath.Join(base, ".config", "graft")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("limits:\n  light: 1ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// graft exec asks for heavy only with its own --heavy, before the --; the
// line advises that flag, since exec has no mark in a config.
func TestLightOverLimitExecLineHonorsOnlyGraftsHeavyFlag(t *testing.T) {
	lightLimitUserConfig(t)
	wd := t.TempDir()
	var stderr bytes.Buffer
	writeCommandRecord(&app.App{Stderr: &stderr}, wd, []string{"exec", "--heavy", "--", "go", "test", "./x"}, time.Now().Add(-time.Second), 0, 0, nil, false, 0)
	if stderr.Len() != 0 {
		t.Fatalf("exec --heavy got the light line: %q", stderr.String())
	}
	writeCommandRecord(&app.App{Stderr: &stderr}, wd, []string{"exec", "--", "mytool", "--heavy"}, time.Now().Add(-time.Second), 0, 0, nil, false, 0)
	line := stderr.String()
	if !strings.Contains(line, "light over the limit: exec mytool took") {
		t.Fatalf("a --heavy of the command itself hid the line: %q", line)
	}
	if !strings.Contains(line, "graft exec --heavy") || strings.Contains(line, "heavy: true") {
		t.Fatalf("exec line does not advise graft exec --heavy: %q", line)
	}
}

// The line of a task of .graft.yaml names the task and its mark; a task
// already marked heavy gets none.
func TestLightOverLimitLineForConfiguredTasks(t *testing.T) {
	lightLimitUserConfig(t)
	root := t.TempDir()
	config := "schema: 1\nversion: {mode: none}\ntasks:\n  build:\n    run: [{sh: 'true'}]\n  test:\n    heavy: true\n    run: [{sh: 'true'}]\n"
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	a := &app.App{Stderr: &stderr}
	warnLightCommand(a, []string{"build"}, stats.Record{}, root, "build", 5, false)
	if line := stderr.String(); !strings.Contains(line, "light over the limit: build took 5.0s without waits") || !strings.Contains(line, "mark it heavy: true") {
		t.Fatalf("unmarked task line = %q", line)
	}
	stderr.Reset()
	warnLightCommand(a, []string{"test"}, stats.Record{}, root, "test", 5, false)
	warnLightCommand(a, []string{"build"}, stats.Record{}, root, "build", 5, true)
	warnLightCommand(a, []string{"missing"}, stats.Record{}, root, "missing", 5, false)
	if stderr.Len() != 0 {
		t.Fatalf("marked, interrupted or undeclared task got a line: %q", stderr.String())
	}
}

// A command row names the command and its subcommand in top, without the
// commit message.
func TestWriteCommandRecordTopHasNoArguments(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	writeCommandRecord(&app.App{}, t.TempDir(), []string{"-C", "/srv/projectA", "commit", "-m", "feat: a private message"}, time.Now(), 0, 0, nil, false, 0)
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := stats.Load(path, time.Time{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if rows[0].Top != "commit" {
		t.Fatalf("command row top = %q, want commit", rows[0].Top)
	}
}
