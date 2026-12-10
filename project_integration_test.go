package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/hooks"
)

func TestVersionDescribeAndTaskVersion(t *testing.T) {
	f := tasksRepo(t, "", map[string]string{"a.txt": "a\n"})
	out := f.path("out.txt")
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  stamp:
    run:
      - `+helperStep("env", out, "GRAFT_VERSION")+`
      - `+helperStep("append", out, "argv=${GRAFT_VERSION}")+`
  env-only:
    run: [`+helperStep("env", out, "GRAFT_VERSION")+`]
`)
	// No commits yet: there is no version, and a step asking for it fails.
	f.mustGraft("env-only")
	if got := f.read("out.txt"); got != "GRAFT_VERSION unset\n" {
		t.Errorf("before the first commit: %q", got)
	}
	if res, code := f.graft("", "stamp"); code != 1 || !strings.Contains(res, "GRAFT_VERSION is not set") {
		t.Errorf("${GRAFT_VERSION} without commits: exit %d\n%s", code, res)
	}
	if res, code := f.graft("", "version", "--describe"); code != 1 || !strings.Contains(res, "no commits yet") {
		t.Errorf("describe without commits: exit %d\n%s", code, res)
	}

	f.git("add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "init")
	short := f.git("rev-parse", "--short=7", "HEAD")
	if got := strings.TrimSpace(f.mustGraft("version", "--describe")); got != "v0.0.0-1-g"+short {
		t.Errorf("untagged describe = %q", got)
	}
	f.write("a.txt", "changed\n")
	want := "v0.0.0-1-g" + short + "-dirty"
	if got := strings.TrimSpace(f.mustGraft("version", "--describe")); got != want {
		t.Errorf("dirty describe = %q, want %q", got, want)
	}
	os.Remove(out)
	f.mustGraft("stamp")
	if got := strings.Join(f.lines("out.txt"), ","); got != "GRAFT_VERSION="+want+",argv="+want {
		t.Errorf("task saw %s", got)
	}
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-am", "second")
	f.git("tag", "-a", "v0.3.0", "-m", "v0.3.0")
	if got := strings.TrimSpace(f.mustGraft("version", "--describe")); got != "v0.3.0" {
		t.Errorf("tagged describe = %q", got)
	}
}

func TestVersionDescribeIgnoresTicketJournalDirt(t *testing.T) {
	f := tasksRepo(t, "", map[string]string{"a.txt": "a\n", "docs/tasks/x.md": "note\n"})
	f.git("add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "init")
	short := f.git("rev-parse", "--short=7", "HEAD")
	f.write("docs/tasks/x.md", "note\nupdated\n")
	if got, want := strings.TrimSpace(f.mustGraft("version", "--describe")), "v0.0.0-1-g"+short; got != want {
		t.Fatalf("journal dirty describe = %q, want %q", got, want)
	}
	f.write("a.txt", "changed\n")
	if got, want := strings.TrimSpace(f.mustGraft("version", "--describe")), "v0.0.0-1-g"+short+"-dirty"; got != want {
		t.Fatalf("code dirty describe = %q, want %q", got, want)
	}
}

func TestGlobalPreCommit(t *testing.T) {
	runs, version, err := hooks.GitRunsConfigHooks()
	if err != nil {
		t.Fatal(err)
	}
	if !runs {
		t.Skipf("git %s predates global config hooks", version)
	}
	f := tasksRepo(t, "", map[string]string{"file.txt": "contents\n"})
	global := filepath.Join(f.base, "global.gitconfig")
	if err := gittest.WriteGlobalConfig(global, "[user]\n\tname = Test\n\temail = test@example.com\n"); err != nil {
		t.Fatal(err)
	}
	setFixtureEnv(f, "GIT_CONFIG_GLOBAL="+global)
	if out, code := f.graft("", "init", "--global"); code != 0 {
		t.Fatalf("init --global: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "init", "--global"); code != 0 || !strings.Contains(out, "nothing changed") {
		t.Fatalf("second init --global: exit %d\n%s", code, out)
	}
	f.git("add", "-A")
	if out, code := f.tryGit("commit", "-m", "raw"); code == 0 || !strings.Contains(out, "plain git commit is not used") {
		t.Fatalf("raw commit: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "commit", "-m", "fix: gated"); code != 0 {
		t.Fatalf("graft commit: exit %d\n%s", code, out)
	}

	plain := newRepo(t, map[string]string{"file.txt": "contents\n"})
	// Outside a graft project no graft starts: a stub graft first on the
	// PATH, as a test of another tool puts there, fails the commit if run.
	stub := filepath.Join(plain.base, "stub")
	if err := os.MkdirAll(stub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stub, "graft"), []byte("#!/bin/sh\necho stub graft ran >&2\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	setFixtureEnv(plain, "GIT_CONFIG_GLOBAL="+global, "PATH="+stub+string(os.PathListSeparator)+os.Getenv("PATH"))
	plain.git("add", "-A")
	if out, code := plain.tryGit("commit", "-m", "plain"); code != 0 || strings.Contains(out, "stub graft ran") {
		t.Fatalf("commit outside a graft project: exit %d\n%s", code, out)
	}
	// A subdirectory of a graft project is still checked.
	if err := os.MkdirAll(filepath.Join(f.work, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("sub/more.txt", "more\n")
	f.git("add", "-A")
	if out, code := f.exec(filepath.Join(f.work, "sub"), "", "git", "commit", "-m", "raw in sub"); code == 0 || !strings.Contains(out, "plain git commit is not used") {
		t.Fatalf("raw commit in a subdirectory: exit %d\n%s", code, out)
	}

	local := tasksRepo(t, "", map[string]string{"file.txt": "contents\n"})
	setFixtureEnv(local, "GIT_CONFIG_GLOBAL="+global)
	if out, code := local.graft("", "init"); code != 0 {
		t.Fatalf("local init: exit %d\n%s", code, out)
	}
	local.git("add", "-A")
	out, code := local.tryGit("commit", "-m", "raw")
	if code == 0 || !strings.Contains(out, "plain git commit is not used") || strings.Count(out, "plain git commit is not used") != 1 {
		t.Fatalf("local shim refusal: exit %d\n%s", code, out)
	}

	// A shim that lost its executable bit is not run by git: the global
	// hook checks instead of taking it for done.

	stale, err := filepath.Glob(filepath.Join(local.work, "*", hooks.PreCommit))
	if err != nil || len(stale) != 1 {
		t.Fatalf("local pre-commit shim: %v %v", stale, err)
	}
	if err := os.Chmod(stale[0], 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := local.tryGit("commit", "-m", "raw"); code == 0 || !strings.Contains(out, "plain git commit is not used") {
		t.Fatalf("shim without the executable bit: exit %d\n%s", code, out)
	}
}

func TestVersionDescribeFileMode(t *testing.T) {
	f := fileModeRepo(t, gateStep("ok"))
	f.git("add", "-A")
	f.git("-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "init")
	if got := strings.TrimSpace(f.mustGraft("version", "--describe")); got != "1.2.3" {
		t.Errorf("describe = %q", got)
	}
	f.write("main.go", "package main\n\nfunc main() {}\n")
	if got := strings.TrimSpace(f.mustGraft("version", "--describe")); got != "1.2.3-dirty" {
		t.Errorf("dirty describe = %q", got)
	}
}

func TestMinimumGraftVersion(t *testing.T) {
	f := tasksRepo(t, "graft: '>=1.2.3'\n", nil)
	f.mustGraft("init")
	if shim := f.read(".githooks/pre-commit"); !strings.Contains(shim, "git pull && go run . install") {
		t.Errorf("shim hint:\n%s", shim)
	}
	f.write(".graft.yaml", strings.Replace(f.read(".graft.yaml"), ">=1.2.3", ">=1.3.0", 1))
	out, code := f.graft("", "version", "--describe")
	if code != 1 || !strings.Contains(out, "this project needs graft >= 1.3.0, this is graft "+testGraftVersion) ||
		!strings.Contains(out, "install it, in a checkout of github.com/aiseeq/graft: git pull && go run . install") {
		t.Errorf("older graft: exit %d\n%s", code, out)
	}
	f.write(".graft.yaml", strings.Replace(f.read(".graft.yaml"), ">=1.3.0", "1.3", 1))
	if out, code := f.graft("", "gate"); code != 1 || !strings.Contains(out, `is not a minimum version`) {
		t.Errorf("bad constraint: exit %d\n%s", code, out)
	}
}

func TestInitRewritesShimsOfOtherGraftVersions(t *testing.T) {
	f := tasksRepo(t, "", nil)
	old := "#!/bin/sh\n# Installed by graft init. The hook logic lives in graft itself.\nif ! command -v graft >/dev/null 2>&1; then\n\techo \"graft: not found in PATH, the pre-commit hook cannot run.\" >&2\n\techo \"Install it: go install github.com/aiseeq/graft@latest (or make install in a graft checkout)\" >&2\n\texit 1\nfi\nexec graft hook pre-commit \"$@\"\n"
	f.write(".githooks/pre-commit", old)
	out := f.mustGraft("init")
	if !strings.Contains(out, "rewrote .githooks/pre-commit") || strings.Contains(f.read(".githooks/pre-commit"), "make install") {
		t.Errorf("init:\n%s\n%s", out, f.read(".githooks/pre-commit"))
	}
}

func TestHelpAndHookFollowTheConfig(t *testing.T) {
	f := tasksRepo(t, "", nil)
	f.write(".graft.yaml", f.read(".graft.yaml")+`tasks:
  build:
    desc: build it
    run: [`+helperStep("ok")+`]
  helper:
    run: [`+helperStep("ok")+`]
`)
	help := f.mustGraft("help")
	for _, absent := range []string{"graft commit [--minor", "bump the version", "work item key", "graft flags", "graft deploy", "graft start", "testdb", "  helper"} {
		if strings.Contains(help, absent) {
			t.Errorf("help of a git-tag project without those sections mentions %q:\n%s", absent, help)
		}
	}
	for _, want := range []string{"graft commit (-m", "graft tasks", "build  build it"} {
		if !strings.Contains(help, want) {
			t.Errorf("help lacks %q:\n%s", want, help)
		}
	}
	if tasks := f.mustGraft("tasks"); !strings.Contains(tasks, "helper") {
		t.Errorf("tasks does not list building blocks:\n%s", tasks)
	}

	f.mustGraft("init")
	f.git("add", "-A")
	out, code := f.tryGit("commit", "-m", "plain")
	if code == 0 || strings.Contains(out, "--minor") || strings.Contains(out, "bumps") || !strings.Contains(out, "graft commit: stage all, check, commit, push to every remote") {
		t.Errorf("hook refusal in git-tag mode: exit %d\n%s", code, out)
	}
	g := fileModeRepo(t, gateStep("ok"))
	g.mustGraft("init")
	g.git("add", "-A")
	out, _ = g.tryGit("commit", "-m", "plain")
	if !strings.Contains(out, "--minor") || !strings.Contains(out, "bump the version") || !strings.Contains(out, "work item key") {
		t.Errorf("hook refusal in file mode:\n%s", out)
	}
}

func TestUsageErrorsAreOneLine(t *testing.T) {
	f := tasksRepo(t, "", nil)
	for _, args := range [][]string{{"nosuch"}, {"commit", "--bogus"}, {"testdb", "sideways"}} {
		out, code := f.graft("", args...)
		if code != 2 || strings.Count(strings.TrimSpace(out), "\n") != 0 || !strings.HasSuffix(strings.TrimSpace(out), "(see graft help)") {
			t.Errorf("graft %s: exit %d\n%s", strings.Join(args, " "), code, out)
		}
	}
	out, code := f.graft("", "commit", "-h")
	if code != 0 || !strings.Contains(out, "-minor") {
		t.Errorf("commit -h: exit %d\n%s", code, out)
	}
	if out := f.mustGraft("tasks"); !regexp.MustCompile(`no tasks`).MatchString(out) {
		t.Errorf("tasks without tasks:\n%s", out)
	}
	_ = filepath.Join
}

func TestUsageErrorsMatchHelpSyntax(t *testing.T) {
	f := tasksRepo(t, `services:
  web:
    run: [true]
    pidfile: tmp/web.pid
    log: tmp/web.log
    build: build
tasks:
  build:
    run: [true]
test_db:
  image: postgres:18-alpine
  container: projectA-test-pg
  port: 55432
  database: sampledb
  user: sampleuser
  password: test
  tmpfs: 2G
tools:
  sample:
    manual: install sample
    check: [true]
    expect: ok
envs:
  local: {}
deploy:
  remote: origin
  targets:
    sample: {env: local, run: [true]}
`, nil)
	cases := []struct {
		command string
		args    []string
		section string
		prefix  string
	}{
		{command: "leaks", args: []string{"leaks"}, section: "leaks"},
		{command: "run", args: []string{"run"}, section: "run", prefix: "graft run"},
		{command: "start", args: []string{"start", "web", "extra"}, section: "start", prefix: "graft start|stop|restart"},
		{command: "logs", args: []string{"logs", "web", "extra"}, section: "start", prefix: "graft logs"},
		{command: "testdb", args: []string{"testdb", "unknown"}, section: "testdb"},
		{command: "gocache", args: []string{"gocache"}, section: "gocache"},
		{command: "worktree", args: []string{"worktree", "unknown"}, section: "worktree"},
		{command: "tools", args: []string{"tools", "unknown"}, section: "tools"},
		{command: "hook", args: []string{"hook", "pre-push"}, section: "hook", prefix: "graft hook pre-push"},
		{command: "deploy", args: []string{"deploy"}, section: "deploy"},
	}
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			help, code := f.graft("", "help", tc.section)
			if code != 0 {
				t.Fatalf("graft help %s: exit %d\n%s", tc.section, code, help)
			}
			var syntax []string
			for line := range strings.SplitSeq(help, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "graft ") {
					syntax = append(syntax, line)
				}
			}
			if tc.prefix != "" {
				for _, line := range syntax {
					if strings.HasPrefix(line, tc.prefix) {
						syntax = []string{line}
						break
					}
				}
			}
			want := strings.Join(syntax, " | ")
			out, code := f.graft("", tc.args...)
			const marker = "graft: "
			got := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(out), marker), " (see graft help)")
			if code != 2 || got != want {
				t.Errorf("graft %s: exit %d, usage %q, want %q\n%s", strings.Join(tc.args, " "), code, got, want, out)
			}
		})
	}
	t.Run("worktree with invalid config", func(t *testing.T) {
		f.write(".graft.yaml", "schema: [\n")
		section, ok := sectionOf("worktree")
		if !ok {
			t.Fatal("worktree help section is missing")
		}
		want := strings.Join(section.syntax(nil), " | ")
		out, code := f.graft("", "worktree", "unknown")
		got := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(out), "graft: "), " (see graft help)")
		if code != 2 || got != want {
			t.Errorf("graft worktree unknown with invalid config: exit %d, usage %q, want %q\n%s", code, got, want, out)
		}
	})
}

func TestEveryCommandAnswersHelpWithItsSection(t *testing.T) {
	f := tasksRepo(t, "", nil)
	names := []string{"stop", "restart", "logs", "-h"}
	for _, c := range commands {
		names = append(names, c.name)
	}
	for _, name := range names {
		section, code := f.graft("", "help", name)
		if code != 0 || !strings.HasPrefix(section, "Usage:\n  graft ") {
			t.Errorf("help %s: exit %d\n%s", name, code, section)
			continue
		}
		if out, code := f.graft("", name, "-h"); code != 0 || !strings.HasPrefix(out, section) {
			t.Errorf("%s -h: exit %d, want the section of help %s first\n%s", name, code, name, out)
		}
	}
	for _, args := range [][]string{{"exec", "--help"}, {"help", "exec"}} {
		if out, code := f.graft("", args...); code != 0 || !strings.Contains(out, "--local") || !strings.Contains(out, "  125  ") || !strings.Contains(out, "  127  ") {
			t.Errorf("%s: exit %d, want --local and the exit codes\n%s", strings.Join(args, " "), code, out)
		}
	}
	if out, code := f.graft("", "commit", "--help"); code != 0 || !strings.Contains(out, "\nFlags:\n") || !strings.Contains(out, "-minor") {
		t.Errorf("commit --help: exit %d, want its flags after the section\n%s", code, out)
	}
	if out, code := f.graft("", "help", "nosuch"); code != 2 {
		t.Errorf("help nosuch: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "exec", "--bogus"); code != 125 {
		t.Errorf("exec --bogus: exit %d, want the usage error\n%s", code, out)
	}
}

func TestInitCopiesDotEnvTemplate(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml":       "schema: 1\nversion:\n  mode: none\ndotenv: local.env\ndotenv_template: local.env.example\n",
		".gitignore":        "local.env\n",
		"local.env.example": "API_URL=http://localhost:8080\nAPI_KEY=\n",
	})
	out := f.mustGraft("init")
	if !strings.Contains(out, "created local.env from local.env.example") {
		t.Errorf("first init:\n%s", out)
	}
	if got := f.read("local.env"); got != "API_URL=http://localhost:8080\nAPI_KEY=\n" {
		t.Errorf("local.env = %q", got)
	}

	st, err := os.Stat(f.path("local.env"))
	if err != nil {
		t.Fatal(err)
	}
	if mode := st.Mode().Perm(); mode != 0o600 {
		t.Errorf("local.env mode %o, want 600", mode)
	}

	f.write("local.env", "API_KEY=mine\n")
	out = f.mustGraft("init")
	if !strings.Contains(out, "local.env exists, local.env.example not copied") {
		t.Errorf("second init:\n%s", out)
	}
	if got := f.read("local.env"); got != "API_KEY=mine\n" {
		t.Errorf("init overwrote local.env: %q", got)
	}

	if err := os.Remove(f.path("local.env.example")); err != nil {
		t.Fatal(err)
	}
	if out, code := f.graft("", "init"); code == 0 || !strings.Contains(out, "local.env.example") {
		t.Errorf("missing template: exit %d\n%s", code, out)
	}
}
