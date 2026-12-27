package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/app"
	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// wrapperScript is a synthetic wrapper of the shape some tools give graft
// exec: shell setup, a printf of a positional argument, then the real command
// hidden in another positional argument.
const wrapperScript = `unset X; printf '%s\n' "$1"; if [ -n "$2" ]; then bash -c "$2" >>"$3" 2>&1; fi`

func TestExecForm(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		argv        []string
		class, form string
	}{
		{[]string{"go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "test", "-run", "Foo", "./x"}, "go test", "go test -run ./x"},
		{[]string{"go", "test", "-run", "Bar", "./x"}, "go test", "go test -run ./x"},
		{[]string{"go", "test", "-run=Foo", "./x"}, "go test", "go test -run ./x"},
		{[]string{"go", "test", "./api/..."}, "go test", "go test ./api/..."},
		{[]string{"go", "test", "./..."}, "go test", "go test ./..."},
		{[]string{"go", "test", "-tags", "integration", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "test", "-tags", "x", "./..."}, "go test", "go test ./..."},
		{[]string{"go", "test", "-p", "4", "-count", "1", "-timeout", "20s", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "test", "-race", "-v", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "test", "-run", "-count=1", "./x"}, "go test", "go test -run ./x"},
		{[]string{"go", "build", "-o", "bin/x", "./cmd/x"}, "go build", "go build ./cmd/x"},
		{[]string{"go", "-C", "sub", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "-C=sub", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "--C", "sub", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "test", "-bench", ".", "./x"}, "go test", "go test -bench ./x"},
		{[]string{"go", "test", "-bench=.", "-run", "^$", "./x"}, "go test", "go test -bench -run ./x"},
		{[]string{"go", "test", "-benchmem", "-benchtime", "3s", "-bench", "Foo", "./x"}, "go test", "go test -bench ./x"},
		{[]string{"go", "test", "-benchtime=3s", "-bench=Foo", "./x"}, "go test", "go test -bench ./x"},
		{[]string{"go", "test", "-fuzz=FuzzA", "-fuzztime=30s", "./x"}, "go test", "go test -fuzz ./x"},
		{[]string{"go", "test", "-fuzz", "FuzzA", "-fuzztime", "30s", "-fuzzminimizetime", "10s", "./x"}, "go test", "go test -fuzz ./x"},
		{[]string{"go", "test", "-c", "-o", "bin", "./x"}, "go test", "go test -c ./x"},
		{[]string{"go", "test", "-list", ".", "./x"}, "go test", "go test -list ./x"},
		{[]string{"go", "test", "-skip", "TestB", "./x"}, "go test", "go test -skip ./x"},
		{[]string{"go", "test", "-memprofile", "/tmp/m.123.out", "-cpuprofile", "c.out", "-outputdir", "prof", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "test", "-memprofile=/tmp/m.123.out", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "test", "-shuffle", "on", "-vet", "off", "-failfast", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "test", "-coverpkg", "./...", "-trace", "t.out", "-blockprofile", "b.out", "-mutexprofile", "m.out", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "build", "-ldflags", "all=-s -w", "-gcflags", "all=-N", "-modfile", "alt.mod", "./cmd/x"}, "go build", "go build ./cmd/x"},
		{[]string{"make", "-C", "sub", "test"}, "make", "make sub test"},
		{[]string{"time", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"time", "-p", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"/usr/bin/time", "-f", "%e %M", "-o", "time.log", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"command", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"stdbuf", "-oL", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"stdbuf", "-o", "L", "-e", "L", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"nohup", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "time go test ./x"}, "go test", "go test ./x"},
		{[]string{"kubectl", "apply", "-f", "-"}, "kubectl apply", "kubectl apply -"},
		{[]string{"/usr/local/go/bin/go", "vet", "./..."}, "go vet", "go vet ./..."},
		{[]string{"npm", "run", "lint"}, "npm run", "npm run lint"},
		{[]string{"npm", "run", "test:e2e"}, "npm run", "npm run test:e2e"},
		{[]string{"npm", "--prefix", "web", "run", "test"}, "npm", "npm run test"},
		{[]string{"jest", "-t", "y"}, "jest", "jest -t"},
		{[]string{"jest", "--testNamePattern", "y", "-c", "jest.config.js", "src"}, "jest", "jest --testNamePattern src"},
		{[]string{"npx", "jest", "-t", "some name", "src"}, "jest", "jest -t src"},
		{[]string{"npx", "jest", "--grep", "Foo", "test"}, "jest", "jest --grep test"},
		{[]string{"npx", "--yes", "jest", "test"}, "jest", "jest test"},
		{[]string{"npx", "playwright", "test", "-g", "Login", "--project", "chromium", "e2e/login.spec.ts"}, "playwright test", "playwright test -g e2e/login.spec.ts"},
		{[]string{"pytest", "-k", "z"}, "pytest", "pytest -k"},
		{[]string{"pytest", "-k", "login", "-m", "slow", "tests"}, "pytest", "pytest -k tests"},
		{[]string{"python", "-m", "pytest", "tests"}, "python", "python pytest tests"},
		{[]string{"node", "scripts/x.js"}, "node", "node scripts/x.js"},
		{[]string{"mytool", "--unknown", "value", "path"}, "mytool", "mytool value path"},
		{[]string{"env", "-i", "PATH=/bin", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"timeout", "600", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"/usr/bin/timeout", "--kill-after=10s", "300s", "glint", "check", "."}, "glint check", "glint check ."},
		{[]string{"nice", "-n", "10", "ionice", "-c", "3", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "go test -run Foo ./x"}, "go test", "go test -run ./x"},
		{[]string{"bash", "-c", "go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "set -e; go test ./x"}, "go test", "go test ./x"},
		{[]string{"bash", "-c", "cd /tmp/x; go test ./x"}, "go test", "go test ./x"},
		{[]string{"bash", "-lc", "go test ./x"}, "go test", "go test ./x"},
		{[]string{"bash", "-euo", "pipefail", "-c", "go test ./x"}, "go test", "go test ./x"},
		{[]string{"bash", "-c", "unset GRAFT_HEAVY; go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "go test ./x 2>&1 | tail -20"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "go test ./x > out.log 2> err.log"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "go test ./x >>out.log"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "go test ./x &> out.log"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "go test ./x &>out.log"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "go test ./x &>> out.log"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "cd \"$TMPDIR/a b\" && go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "cd /tmp && env FOO=bar exec npx --yes go test -run Foo ./x"}, "go test", "go test -run ./x"},
		{[]string{"bash", "-c", "FOO=bar cd /tmp && go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "export A=1 && B=2 && true && : && timeout 60 nice go vet ./..."}, "go vet", "go vet ./..."},
		{[]string{"sh", "-c", "false || go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "# setup\ncd /srv/projectA\ngo test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "sh -c 'go build ./...'"}, "go build", "go build ./..."},
		{[]string{"bash", "-c", "cd /srv/projectA; set -e"}, "sh", "sh"},
		{[]string{"sh", "-c", "A=1"}, "sh", "sh"},
		{[]string{"sh", "-c", "cd /srv/projectA >/dev/null 2>&1 && go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "cd '/srv/a;b' && go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "cd \"/srv/a|b\" && go test ./x"}, "go test", "go test ./x"},
		{[]string{"bash", "-c", wrapperScript, "bash", "label", "go test ./x", "out.log"}, "go test", "go test ./x"},
		{[]string{"bash", "-c", "cd x && go test ./x"}, "go test", "go test ./x"},
		{[]string{"command", "-v", "go"}, "", ""},
		{[]string{"sh", "-c", "echo start; go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "date; go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "command -v go >/dev/null && go test ./x"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "if go test ./x; then echo ok; fi"}, "go test", "go test ./x"},
		{[]string{"sh", "-c", "if ! go vet ./x; then exit 1; fi"}, "go vet", "go vet ./x"},
		{[]string{"npx", "jest", "unit"}, "jest", "jest unit"},
		{[]string{"bash", "-c", wrapperScript, "bash", "label", "npm run test", "out.log"}, "npm run", "npm run test"},
		{[]string{"bash", "-c", `mkdir "$1" || exit 1; shift; exec "$@"`, "_", "/tmp/x", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"env", "A=1", "bash", "-c", "slot=$1\nshift 2\ntidy \"$slot\"\nB=2 setsid \"$@\" 8>&- &\nwait", "_", "1", "work", "tools/x.sh", "lint"}, "x.sh lint", "x.sh lint"},
		{[]string{"bash", "-c", `shift; "$@"`, "_", "1", "bash", "-c", "cd y && go vet ./x"}, "go vet", "go vet ./x"},
		{[]string{"bash", "-c", `shift; tidy; shift 9`, "_", "1"}, "tidy", "tidy"},
		{[]string{"sh", "-c", "for p in a b; do go vet $p; done"}, "go vet", "go vet $p"},
		{[]string{"sh", "-c", "while read p; do go test $p; done"}, "go test", "go test $p"},
		{[]string{"stdbuf", "--output", "L", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"./time", "go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"./time", "./run.sh"}, "run.sh", "run.sh"},
	} {
		class, form := execForm(tc.argv)
		if class != tc.class || form != tc.form {
			t.Errorf("execForm(%q) = %q, %q; want %q, %q", tc.argv, class, form, tc.class, tc.form)
		}
	}
}

func TestExecFormShellParameters(t *testing.T) {
	for _, argv := range [][]string{
		{"bash", "-c", "--", "go test $1", "_", "./api"},
		{"bash", "--rcfile", "rc", "-c", "go test $1", "_", "./api"},
		{"bash", "-oc", "pipefail", "go test"},
	} {
		class, form := execForm(argv)
		wantForm := "go test ./api"
		if argv[1] == "-oc" {
			wantForm = "go test"
		}
		if class != "go test" || form != wantForm {
			t.Errorf("execForm(%q) = %q, %q; want %q, %q", argv, class, form, "go test", wantForm)
		}
	}
}

func TestExecFormOfShellPrograms(t *testing.T) {
	for _, tc := range []struct {
		name, script, class, form string
	}{
		{"heredoc", "cat <<'EOF'\ngo build ./...\nEOF", "cat", "cat"},
		{"command substitution", "x=$(go test ./... 2>&1); echo $x", "go test", "go test ./..."},
		{"subshell", "(cd a && go test ./...)", "go test", "go test ./..."},
		{"brace group", "{ go test ./...; }", "go test", "go test ./..."},
		{"flock", "flock /tmp/l go test ./...", "go test", "go test ./..."},
		{"positional", "go test $1", "go test", "go test ./api"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argv := []string{"sh", "-c", tc.script}
			if tc.name == "positional" {
				argv = []string{"bash", "-o", "pipefail", "-c", tc.script, "_", "./api"}
			}
			class, form := execForm(argv)
			if class != tc.class || form != tc.form {
				t.Errorf("execForm(%q) = %q, %q; want %q, %q", argv, class, form, tc.class, tc.form)
			}
		})
	}
}

func TestExecFormRunners(t *testing.T) {
	for _, tc := range []struct {
		argv        []string
		class, form string
	}{
		{[]string{"pnpm", "dlx", "jest", "unit"}, "jest", "jest unit"},
		{[]string{"npx", "jest", "unit"}, "jest", "jest unit"},
		{[]string{"ssh", "pc", "go test ./..."}, "ssh pc", "ssh pc go test ./..."},
		{[]string{"bash", "-c", `shift; "$@"`, "_", "skip", "go", "test", "./api"}, "go test", "go test ./api"},
		{[]string{"timeout", "9", "bwrap", "--ro-bind", "/", "/", "--", "sh", "-c", `rm -f "$0"; exec "$@"`, "f", "go", "vet", "./..."}, "go vet", "go vet ./..."},
		{[]string{"bwrap", "--ro-bind", "/", "/", "toolA"}, "bwrap", "bwrap / / toolA"},
		{[]string{"sh", "-c", `make prep; "$@"; tidy log`, "_", "toolA", "check"}, "toolA check", "toolA check"},
		{[]string{"sh", "-c", `echo "$@"; toolA check`, "_", "x"}, "toolA check", "toolA check"},
		{[]string{"sh", "-c", `d=$(mktemp -d); trap 'rm -r "$d"' EXIT; toolA "$d/out"`}, "toolA", "toolA $d/out"},
		{[]string{"sh", "-c", `echo "unclosed`}, "sh", "sh"},
		{[]string{"flock", "/tmp/l", "echo", "ok"}, "flock", "flock /tmp/l echo ok"},
		{[]string{"timeout", "5", "echo", "ok"}, "", ""},
		{[]string{"strace", "-f", "-c", "-o", "log", "go", "test"}, "go test", "go test"},
		{[]string{"sh", "-c", `strace -f -c -o log "$bin" account pick --for 2m`}, "$bin account", "$bin account pick 2m"},
		{[]string{"mktemp", "-d"}, "mktemp", "mktemp"},
		{[]string{"sh", "-c", `bash -c '"$@"' _ go test ./api`}, "go test", "go test ./api"},
		{[]string{"sh", "-c", `echo '; shift;'; "$@"`, "_", "go", "test", "./api"}, "go test", "go test ./api"},
		{[]string{"sh", "-c", `trap 'go test ./...' EXIT; :`}, "go test", "go test ./..."},
		{[]string{"sh", "-c", `clean() { rm -r x; }; trap clean EXIT; toolA`}, "toolA", "toolA"},
		{[]string{"sh", "-c", `f() { toolA check; }; f`}, "toolA check", "toolA check"},
		{[]string{"sh", "-c", `run() { echo "+ $*"; "$@"; }; run go test ./api`}, "go test", "go test ./api"},
		{[]string{"sh", "-c", "go test '${2}'", "_", "x", "./api"}, "go test", "go test ${2}"},
		{[]string{"sh", "-c", "go test ${10}", "_", "1", "2", "3", "4", "5", "6", "7", "8", "9", "./api"}, "go test", "go test ./api"},
		{[]string{"sh", "-c", `go test "./$1/..."`, "_", "api"}, "go test", "go test ./api/..."},
		{[]string{"sh", "-c", ""}, "sh", "sh"},
		{[]string{"sh", "-c", `toolA "" "$1"`, "_", ""}, "toolA", "toolA  "},
		{[]string{"command"}, "", ""},
		{[]string{"mktemp"}, "mktemp", "mktemp"},
	} {
		class, form := execForm(tc.argv)
		if class != tc.class || form != tc.form {
			t.Errorf("execForm(%q) = %q, %q; want %q, %q", tc.argv, class, form, tc.class, tc.form)
		}
	}
}

func TestExecLightSubstitutionIsNotRefused(t *testing.T) {
	class, form := execForm([]string{"sh", "-c", `d=$(mktemp -d); ls "$d"; rmdir "$d"; echo ok`})
	if class == "-d)" || class == "" {
		t.Fatalf("shell class = %q, form %q", class, form)
	}
}

func TestExecFormPrefersHeavyHistoricalClassInsideWrapper(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "exec", "npm run", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 12, CPUS: 11,
		}); err != nil {
			t.Fatal(err)
		}
	}
	argv := []string{"bash", "-c", `node setup.js; bash -c "$2"`, "bash", "label", "npm run test"}
	class, form := execFormWithHistory(argv)
	if class != "npm run" || form != "npm run test" {
		t.Fatalf("historical wrapper class = %q, %q; want npm run", class, form)
	}
}

func TestCommandTopNamesOnlyTheCommandAndItsSubcommand(t *testing.T) {
	t.Parallel()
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

func TestWriteCommandRecordIncludesWorkerJob(t *testing.T) {
	workerJob, hasWorkerJob := os.LookupEnv("WORKER_JOB")
	graftWorkerJob, hasGraftWorkerJob := os.LookupEnv(stats.EnvWorkerJob)
	t.Cleanup(func() {
		if hasWorkerJob {
			_ = os.Setenv("WORKER_JOB", workerJob)
		} else {
			_ = os.Unsetenv("WORKER_JOB")
		}
		if hasGraftWorkerJob {
			_ = os.Setenv(stats.EnvWorkerJob, graftWorkerJob)
		} else {
			_ = os.Unsetenv(stats.EnvWorkerJob)
		}
		_ = stats.StartRun()
	})
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("WORKER_JOB", "X")
	t.Setenv("GRAFT_WORKER_JOB", "")
	if err := stats.StartRun(); err != nil {
		t.Fatal(err)
	}
	writeCommandRecord(&app.App{}, t.TempDir(), []string{"leaks"}, time.Now().Add(-time.Second), 0, 0, nil, false, 0)
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := stats.Load(path, time.Time{})
	if err != nil || malformed != 0 || len(rows) != 1 || rows[0].WorkerJob != "X" {
		t.Fatalf("command rows=%+v malformed=%d err=%v; want worker_job X", rows, malformed, err)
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
	t.Parallel()
	line := lightOverLimitLine("build", 1.25, 500*time.Millisecond)
	for _, want := range []string{"light over the limit", "1.2s without waits", "user config limits.light", "if this goes on, its next runs need --heavy"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q missing %q", line, want)
		}
	}
}

func TestLightOverLimitWarningOnlyNamesMarkableExecFormEvenOnFailure(t *testing.T) {
	lightLimitUserConfig(t)
	wd := t.TempDir()
	var stderr bytes.Buffer
	writeCommandRecord(&app.App{Stderr: &stderr}, wd, []string{"exec", "--", "go", "test", "-run", "PrivatePattern", "./x"}, time.Now().Add(-time.Second), 0, 0, nil, false, 1)
	line := stderr.String()
	if !strings.Contains(line, "light over the limit: exec go test took 1.0s without waits") || strings.Contains(line, "PrivatePattern") {
		t.Fatalf("exec warning = %q", line)
	}
	stderr.Reset()
	writeCommandRecord(&app.App{Stderr: &stderr}, wd, []string{"leaks"}, time.Now().Add(-time.Second), 0, 0, nil, false, 1)
	if stderr.Len() != 0 {
		t.Fatalf("builtin command got a mark recommendation: %q", stderr.String())
	}
}

// heavyWorkEnv are the variables under which a graft runs inside heavy work,
// a deploy or the gate.
var heavyWorkEnv = []string{deploystate.Env, tasks.AdmittedEnv, tasks.AdmissionEnv, tasks.HeldScopeEnv, tasks.ExecHeavyEnv, tasks.GateBaseEnv}

// lightLimitUserConfig gives the in-process graft a user config with a tiny
// limits.light, so any run is over it, and takes away the variables of heavy
// work the tests themselves may run under (graft exec --heavy, the gate).
func lightLimitUserConfig(t *testing.T) {
	t.Helper()
	for _, name := range heavyWorkEnv {
		t.Setenv(name, "")
	}
	t.Setenv(tasks.HeavyOriginEnv, "")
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

// The quick successes of help and the pre-push hook leave no row; their
// failures, their slow runs and other commands do.
func TestWriteCommandRecordSkipsQuickQuietCommands(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		took        time.Duration
		interrupted bool
		exit        int
		want        string
	}{
		{name: "quick help", args: []string{"help", "--json"}},
		{name: "quick help elsewhere", args: []string{"-C", "/srv/projectA", "help"}},
		{name: "quick pre-push", args: []string{"hook", "pre-push", "origin", "url"}},
		{name: "failed help", args: []string{"help", "missing"}, exit: 2, want: "help missing"},
		{name: "failed pre-push", args: []string{"hook", "pre-push", "origin", "url"}, exit: 1, want: "hook pre-push"},
		{name: "slow help", args: []string{"help"}, took: 2 * time.Second, want: "help"},
		{name: "slow pre-push", args: []string{"hook", "pre-push", "origin", "url"}, took: 2 * time.Second, want: "hook pre-push"},
		{name: "interrupted pre-push", args: []string{"hook", "pre-push", "origin", "url"}, interrupted: true, want: "hook pre-push"},
		{name: "another hook", args: []string{"hook", "post-merge", "0"}, want: "hook post-merge"},
		{name: "another command", args: []string{"leaks"}, want: "leaks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			writeCommandRecord(&app.App{}, t.TempDir(), tc.args, time.Now().Add(-tc.took), 0, 0, nil, tc.interrupted, tc.exit)
			path, err := stats.Path()
			if err != nil {
				t.Fatal(err)
			}
			rows, malformed, err := stats.Load(path, time.Time{})
			if err != nil || malformed != 0 {
				t.Fatalf("rows = %+v, malformed %d, %v", rows, malformed, err)
			}
			if tc.want == "" {
				if len(rows) != 0 {
					t.Fatalf("a quick success was recorded: %+v", rows)
				}
				return
			}
			if len(rows) != 1 || rows[0].Top != tc.want || rows[0].Exit != tc.exit {
				t.Fatalf("rows = %+v, want one of %q with exit %d", rows, tc.want, tc.exit)
			}
		})
	}
}

// Under a deploy, inside admitted heavy work, under graft exec --heavy and
// inside the gate a light command over the limit will not be refused, so it
// gets no line.
func TestLightOverLimitLineNotUnderHeavyWork(t *testing.T) {
	lightLimitUserConfig(t)
	root := t.TempDir()
	config := "schema: 1\nversion: {mode: none}\ntasks:\n  build:\n    run: [{sh: 'true'}]\n"
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range heavyWorkEnv {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "1")
			var stderr bytes.Buffer
			a := &app.App{Stderr: &stderr}
			warnLightCommand(a, []string{"build"}, stats.Record{}, root, "build", 5, false)
			warnLightCommand(a, []string{"exec", "--", "go", "test", "./x"}, stats.Record{ExecClass: "go test", ExecForm: "go test ./x"}, root, "", 5, false)
			if stderr.Len() != 0 {
				t.Fatalf("%s set: light line %q", name, stderr.String())
			}
		})
	}
	// A step of heavy work on the remote_heavy host runs with
	// GRAFT_HEAVY_ORIGIN=host; exec --local sets the same variable to exec,
	// which is not heavy work.
	for origin, wantLine := range map[string]bool{"host": false, "exec": true} {
		t.Run(tasks.HeavyOriginEnv+"="+origin, func(t *testing.T) {
			t.Setenv(tasks.HeavyOriginEnv, origin)
			var stderr bytes.Buffer
			warnLightCommand(&app.App{Stderr: &stderr}, []string{"build"}, stats.Record{}, root, "build", 5, false)
			if got := strings.Contains(stderr.String(), "light over the limit: build"); got != wantLine {
				t.Fatalf("%s=%s: light line %q, want one: %v", tasks.HeavyOriginEnv, origin, stderr.String(), wantLine)
			}
		})
	}
	var stderr bytes.Buffer
	warnLightCommand(&app.App{Stderr: &stderr}, []string{"build"}, stats.Record{}, root, "build", 5, false)
	if !strings.Contains(stderr.String(), "light over the limit: build") {
		t.Fatalf("no variable of heavy work set: line %q", stderr.String())
	}
}

// graft exec -- graft build leaves the line to the nested graft: the outer
// exec, whose command is graft, prints none.
func TestLightOverLimitLineNotForExecOfGraft(t *testing.T) {
	lightLimitUserConfig(t)
	var stderr bytes.Buffer
	a := &app.App{Stderr: &stderr}
	warnLightCommand(a, []string{"exec", "--", "graft", "build"}, stats.Record{ExecClass: "graft build", ExecForm: "graft build"}, t.TempDir(), "", 5, false)
	warnLightCommand(a, []string{"exec", "--", "/srv/bin/graft", "build"}, stats.Record{ExecClass: "graft build", ExecForm: "graft build"}, t.TempDir(), "", 5, false)
	if stderr.Len() != 0 {
		t.Fatalf("exec of graft printed a line: %q", stderr.String())
	}
	warnLightCommand(a, []string{"exec", "--", "grafter", "build"}, stats.Record{ExecClass: "grafter build", ExecForm: "grafter build"}, t.TempDir(), "", 5, false)
	if !strings.Contains(stderr.String(), "light over the limit: exec grafter build") {
		t.Fatalf("exec of another program: line %q", stderr.String())
	}
}

// The exec history keeps a run's own time and CPU; a run on the host keeps
// its own time with no CPU and is marked as a host run; an interrupted run is
// left out.
func TestExecHistoryRecordsHostRunsWithoutCPUAndSkipsInterrupted(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now()
	rec := stats.Record{Time: now, Project: "/srv/projectA", Repo: "/srv/projectA/.git", ExecClass: "go test", ExecForm: "go test ./x"}
	key := rec.Repo + "\x00go test\x00go test ./x"
	appendExecHistory(path, rec, 4, 3, false, true)
	rec.Time = now.Add(time.Second)
	appendExecHistory(path, rec, 5, 7, false, false)
	rec.Time = now.Add(2 * time.Second)
	appendExecHistory(path, rec, 6, 2, true, true)
	rows, err := stats.LoadHeavyHistory(path, "exec", key, now.Add(time.Minute))
	if err != nil || len(rows) != 2 {
		t.Fatalf("exec history = %+v, %v; want two rows", rows, err)
	}
	if rows[0].OwnS != 4 || rows[0].CPUS != 3 || rows[0].Host {
		t.Errorf("local row = %+v, want own 4s, CPU 3s, not a host run", rows[0])
	}
	if rows[1].OwnS != 5 || rows[1].CPUS != 0 || !rows[1].Host {
		t.Errorf("host row = %+v, want own 5s, CPU 0s, a host run", rows[1])
	}
	// The class is kept for the whole machine too: no repository, no form.
	classRows, err := stats.LoadHeavyHistory(path, "exec", "go test", now.Add(time.Minute))
	if err != nil || len(classRows) != 2 || classRows[0].OwnS != 4 || classRows[1].OwnS != 5 || !classRows[1].Host {
		t.Fatalf("exec class history = %+v, %v; want the same two rows", classRows, err)
	}
}

// The usage of an exec command comes from its exec task row: own time without
// waits, and a run on the host is not local.
func TestCommandUsageOfAHostRun(t *testing.T) {
	t.Parallel()
	task := stats.Record{Project: "/srv/projectA", WallS: 9, WaitS: 2, UserS: 3, SysS: 1, Host: "remote_heavy"}
	wall, user, sys, interrupted, local, project := commandUsage("/srv/other", task, true, time.Now(), 0, 0, nil, false)
	if wall != 7 || user != 3 || sys != 1 || interrupted || local || project != "/srv/projectA" {
		t.Fatalf("host usage = wall %g, user %g, sys %g, interrupted %v, local %v, project %q", wall, user, sys, interrupted, local, project)
	}
	task.Host, task.Interrupted = "", true
	if _, _, _, interrupted, local, _ := commandUsage("/srv/other", task, true, time.Now(), 0, 0, nil, false); !interrupted || !local {
		t.Fatalf("interrupted local usage = interrupted %v, local %v", interrupted, local)
	}
}
