package config

import (
	"slices"
	"strings"
	"testing"
)

func TestParseRemoteHeavy(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "remote_heavy: {host: pc, up: [pc, up], run: [pc, run], threads: 8}\ntasks:\n  build:\n    heavy: true\n    remote: false\n    run: [go build]\n"))
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.RemoteHeavy
	if r.Host != "pc" || !slices.Equal(r.Up, []string{"pc", "up"}) || !slices.Equal(r.Run, []string{"pc", "run"}) || r.Threads != 8 || r.Git {
		t.Errorf("remote_heavy: %+v", r)
	}
	if rm := cfg.Tasks["build"].Remote; rm == nil || *rm {
		t.Errorf("remote: %v", rm)
	}
}

func TestParseRemoteHeavyGit(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "remote_heavy: {host: pc, up: [a], run: [b], git: true}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RemoteHeavy.Git {
		t.Fatal("remote_heavy.git did not enable Git metadata")
	}
}

func TestParseRemoteHeavyRunGit(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "remote_heavy: {host: pc, up: [a], run: [b], run_git: [c, --git] }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.RemoteHeavy.RunGit, []string{"c", "--git"}) {
		t.Fatalf("remote_heavy.run_git = %q", cfg.RemoteHeavy.RunGit)
	}
}

func TestReview3RunGitWithoutRootMustNotEscapeGuard(t *testing.T) {
	for _, data := range []string{
		`remote_heavy: {host: pc, up: [a], run: [b, "{root}"], run_git: [c]}` + "\n",
		`remote_heavy: {host: pc, up: [a], run: [b], run_git: [c, "{root}"]}` + "\n",
	} {
		_, err := Parse([]byte(minimal + data))
		if err == nil || !strings.Contains(err.Error(), "remote_heavy.run and remote_heavy.run_git must both name {root} or both omit it") {
			t.Errorf("Parse(%q) error = %v", data, err)
		}
	}
}

func TestParseRemoteHeavyErrors(t *testing.T) {
	cases := map[string]struct{ data, want string }{
		"empty load":              {"remote_heavy: {host: pc, up: [a], run: [b], load: []}\n", "remote_heavy.load"},
		"no host":                 {"remote_heavy: {up: [a], run: [b]}\n", "remote_heavy.host"},
		"no up":                   {"remote_heavy: {host: pc, run: [b]}\n", "remote_heavy.up"},
		"empty up":                {"remote_heavy: {host: pc, up: [''], run: [b]}\n", "remote_heavy.up"},
		"no run":                  {"remote_heavy: {host: pc, up: [a]}\n", "remote_heavy.run"},
		"negative threads":        {"remote_heavy: {host: pc, up: [a], run: [b], threads: -1}\n", "remote_heavy.threads"},
		"nonboolean git":          {"remote_heavy: {host: pc, up: [a], run: [b], git: copy}\n", "bool"},
		"empty run_git":           {"remote_heavy: {host: pc, up: [a], run: [b], run_git: []}\n", "remote_heavy.run_git"},
		"run_git with git":        {"remote_heavy: {host: pc, up: [a], run: [b], run_git: [c], git: true}\n", "run_git cannot be used"},
		"run_git status mismatch": {"remote_heavy: {host: pc, up: [a], run: [b, '{status}'], run_git: [c]}\n", "must both name {status}"},

		"unknown key": {"remote_heavy: {host: pc, up: [a], run: [b], dir: x}\n", "dir"},
	}
	for name, c := range cases {
		_, err := Parse([]byte(minimal + c.data))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error naming %s", name, err, c.want)
		}
	}
}
