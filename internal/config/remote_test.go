package config

import (
	"slices"
	"strings"
	"testing"
)

func TestParseRemoteHeavy(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "remote_heavy: {host: pc, up: [pc, up], run: [pc, run], programs: [toolA], threads: 8}\ntasks:\n  build:\n    heavy: true\n    remote: false\n    run: [go build]\n"))
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.RemoteHeavy
	if r.Host != "pc" || !slices.Equal(r.Up, []string{"pc", "up"}) || !slices.Equal(r.Run, []string{"pc", "run"}) || r.Threads != 8 || r.Git || !slices.Equal(r.Programs, []string{"toolA"}) {
		t.Errorf("remote_heavy: %+v", r)
	}
	if r.When != "always" {
		t.Errorf("remote_heavy.when = %q, want always when unset", r.When)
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

func TestParseRemoteHeavyControlParity(t *testing.T) {
	for _, tc := range []struct {
		name, run, runGit string
		wantErr           bool
	}{
		{"both", "[b, '{status}', '{control}']", "[c, '{status}', '{control}']", false},
		{"run only", "[b, '{status}', '{control}']", "[c, '{status}']", true},
		{"git only", "[b, '{status}']", "[c, '{status}', '{control}']", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := "remote_heavy: {host: pc, up: [a], run: " + tc.run + ", run_git: " + tc.runGit + "}\n"
			_, err := Parse([]byte(minimal + data))
			if (err != nil) != tc.wantErr {
				t.Fatalf("Parse error = %v, want error %v", err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "both name {control}") {
				t.Fatalf("Parse error = %v, want control mismatch", err)
			}
		})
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
		"when: busy":              {"remote_heavy: {host: pc, up: [a], run: [b], when: busy}\n", `remote_heavy.when: want always, got "busy"`},
		"no host":                 {"remote_heavy: {up: [a], run: [b]}\n", "remote_heavy.host"},
		"no up":                   {"remote_heavy: {host: pc, run: [b]}\n", "remote_heavy.up"},
		"empty up":                {"remote_heavy: {host: pc, up: [''], run: [b]}\n", "remote_heavy.up"},
		"no run":                  {"remote_heavy: {host: pc, up: [a]}\n", "remote_heavy.run"},
		"negative threads":        {"remote_heavy: {host: pc, up: [a], run: [b], threads: -1}\n", "remote_heavy.threads"},
		"nonboolean git":          {"remote_heavy: {host: pc, up: [a], run: [b], git: copy}\n", "bool"},
		"program by a path":       {"remote_heavy: {host: pc, up: [a], run: [b], programs: [bin/toolA]}\n", "remote_heavy.programs"},
		"empty program":           {"remote_heavy: {host: pc, up: [a], run: [b], programs: ['']}\n", "remote_heavy.programs"},
		"empty run_git":           {"remote_heavy: {host: pc, up: [a], run: [b], run_git: []}\n", "remote_heavy.run_git"},
		"run_git with git":        {"remote_heavy: {host: pc, up: [a], run: [b], run_git: [c], git: true}\n", "run_git cannot be used"},
		"run_git status mismatch": {"remote_heavy: {host: pc, up: [a], run: [b, '{status}'], run_git: [c]}\n", "must both name {status}"},
		"env after --":            {"remote_heavy: {host: pc, up: [a], run: [b, --, '--env={env}', c]}\n", "{env} after --"},
		"run_git env mismatch":    {"remote_heavy: {host: pc, up: [a], run: [b, '--env={env}'], run_git: [c]}\n", "must both name {env}"},

		"unknown key": {"remote_heavy: {host: pc, up: [a], run: [b], dir: x}\n", "dir"},
	}
	for name, c := range cases {
		_, err := Parse([]byte(minimal + c.data))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error naming %s", name, err, c.want)
		}
	}
}

func TestRemoteHeavyControlRequiresStatus(t *testing.T) {
	for _, commands := range []string{
		"run: [b, '--control-fd={control}']",
		"run: [b, '{control}'], run_git: [c, '{control}']",
		"run: [b], run_git: [c, '{control}']",
	} {
		_, err := Parse([]byte(minimal + "remote_heavy: {host: pc, up: [a], " + commands + "}\n"))
		if err == nil || !strings.Contains(err.Error(), "{control}") || !strings.Contains(err.Error(), "{status}") {
			t.Errorf("%s: got %v, want control requiring status", commands, err)
		}
	}
}

func TestRemoteFirstPlaceholder(t *testing.T) {
	const run = "[pc, '--queue-first={first}', --]"
	const late = "[pc, --, '--queue-first={first}']"
	for _, tc := range []struct{ run, runGit, want string }{
		{run, run, ""},
		{run, "[pc]", "must both name {first}"},
		{"[pc]", run, "must both name {first}"},
		{late, run, "remote_heavy.run: {first} after --"},
		{run, late, "remote_heavy.run_git: {first} after --"},
	} {
		data := "remote_heavy: {host: pc, up: [a], run: " + tc.run + ", run_git: " + tc.runGit + "}\n"
		_, err := Parse([]byte(minimal + data))
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Parse(%q) error = %v, want %q", data, err, tc.want)
		}
	}
}

func TestRemoteTestDBPlaceholderParity(t *testing.T) {
	for _, tc := range []struct {
		run, git string
		wantErr  bool
	}{
		{"[b, '{test_db}']", "[c, '{test_db}']", false},
		{"[b, '{test_db}']", "[c]", true},
		{"[b]", "[c]", false},
	} {
		_, err := Parse([]byte(minimal + "remote_heavy: {host: pc, up: [a], run: " + tc.run + ", run_git: " + tc.git + "}\n"))
		if (err != nil) != tc.wantErr {
			t.Errorf("run %s, run_git %s: error %v, wantErr %v", tc.run, tc.git, err, tc.wantErr)
		}
	}
}
